package atomicfile

import (
	"context"
	"io/fs"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"golang.org/x/sys/windows"
)

// The sharing violation is simulated: whether another handle's share mode
// blocks an open depends on the filesystem under the test's temp directory.
func TestReadRetriesSharingViolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path, marker = `C:\ether\ready.json`, `{"ready":true}`
		var locked atomic.Bool
		var attempts atomic.Int32
		locked.Store(true)
		previous := readFile
		readFile = func(name string) ([]byte, error) {
			attempts.Add(1)
			if locked.Load() {
				return nil, &fs.PathError{Op: "open", Path: name, Err: windows.ERROR_SHARING_VIOLATION}
			}
			return []byte(marker), nil
		}
		defer func() { readFile = previous }()

		type result struct {
			data []byte
			err  error
		}
		done := make(chan result, 1)
		go func() {
			data, err := Read(context.Background(), path)
			done <- result{data: data, err: err}
		}()

		synctest.Wait()
		select {
		case got := <-done:
			t.Fatalf("read returned while the file was locked: %q, %v", got.data, got.err)
		default:
		}
		locked.Store(false)
		got := <-done
		if got.err != nil || string(got.data) != marker {
			t.Fatalf("read after the lock was released = %q, %v", got.data, got.err)
		}
		if attempts.Load() < 2 {
			t.Fatalf("read attempts = %d, want a retry", attempts.Load())
		}
	})
}
