package livestat

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// A file that is still open for writing reads at its current size. On
// Windows a stat by path reads 0 here until the writer closes it.
func TestStatSeesAFileOpenForWriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "open-wal")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, want := range []int64{4096, 3 * 4096} {
		if _, err := f.Write(make([]byte, want-int64(sizeOf(t, path)))); err != nil {
			t.Fatal(err)
		}
		if got := sizeOf(t, path); got != want {
			t.Fatalf("Size of a file open for writing = %d, want %d", got, want)
		}
	}
	// The handle Stat opens does not keep the writer from truncating,
	// or anyone from deleting the file.
	if err := f.Truncate(0); err != nil {
		t.Fatal(err)
	}
	if got := sizeOf(t, path); got != 0 {
		t.Fatalf("Size after truncating = %d, want 0", got)
	}
	st, err := Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Mode().IsRegular() || st.Name() != "open-wal" {
		t.Fatalf("Stat = %s %v, want the regular file open-wal", st.Name(), st.Mode())
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := Stat(path); !errors.Is(err, fs.ErrNotExist) || !os.IsNotExist(err) {
		t.Fatalf("Stat of a removed file: %v, want not-exist", err)
	}
}

func sizeOf(t *testing.T, path string) int64 {
	t.Helper()
	n, err := Size(path)
	if err != nil {
		t.Fatal(err)
	}
	return n
}
