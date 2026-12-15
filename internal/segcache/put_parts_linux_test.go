//go:build linux

package segcache

import (
	"bytes"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
)

// A write that fails after part of the payload reached the file leaves the
// previous record and its accounting in place, releases the media-pool
// reservation once and leaves no temporary file behind. The file-size limit
// is process-wide, so this test must not run in parallel. The limit stays well
// above the size of go test's own log, which is written during the window.
func TestPutPartsFailedWriteKeepsOldRecord(t *testing.T) {
	signal.Ignore(syscall.SIGXFSZ)
	defer signal.Reset(syscall.SIGXFSZ)
	shared, peer := openSharedT(t, t.TempDir(), 16<<20, "node-a")
	local := openT(t, t.TempDir(), 16<<20)
	old := []byte("old record")
	for _, c := range []*Cache{local, shared} {
		c.SetFilePool(&fixedFilePool{})
		if err := c.Put("film", 1, old); err != nil {
			t.Fatal(err)
		}
	}
	var saved syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &saved); err != nil {
		t.Fatal(err)
	}
	limit := saved
	limit.Cur = 2 << 20
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		t.Skipf("cannot lower the file-size limit: %v", err)
	}
	errs := map[string]error{}
	for name, c := range map[string]*Cache{"local": local, "shared": shared} {
		errs[name] = c.PutParts("film", 1, []byte("head"), bytes.Repeat([]byte("Z"), 4<<20))
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &saved); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]*Cache{"local": local, "shared": shared, "peer": peer} {
		if err, ok := errs[name]; ok && !errors.Is(err, syscall.EFBIG) {
			t.Fatalf("%s: expected a file-size error, got %v", name, err)
		}
		if got, ok := c.Get("film", 1); !ok || !bytes.Equal(got, old) || c.ReleaseBytes("film") != int64(len(old)) {
			t.Fatalf("%s: the failed write replaced the old record (found=%v)", name, ok)
		}
	}
	if used, _ := local.Usage(); used != int64(len(old)) || local.segmentReserved != 0 {
		t.Fatalf("local usage %d, reserved %d", used, local.segmentReserved)
	}
	var leases int
	if err := shared.shared.db.QueryRow(`SELECT COUNT(*) FROM segcache_writes`).Scan(&leases); err != nil || leases != 0 {
		t.Fatalf("shared reservations left: %d (err %v)", leases, err)
	}
	tmp, err := filepath.Glob(filepath.Join(local.dir, dataDirName, releaseDirRel("film"), "*"+tmpExt))
	if err != nil || len(tmp) > 0 {
		t.Fatalf("local temporary files %v (err %v)", tmp, err)
	}
}

// A rename that fails after the write also releases the reservation once and
// removes the temporary file.
func TestPutPartsFailedRenameReleasesReservation(t *testing.T) {
	c := openT(t, t.TempDir(), 1<<20)
	c.SetFilePool(&fixedFilePool{})
	if err := c.Put("film", 1, []byte("old record")); err != nil {
		t.Fatal(err)
	}
	// A non-empty directory where segment 2's file belongs makes the rename fail.
	blocker := filepath.Join(c.dir, dataDirName, releaseDirRel("film"), segName(2))
	if err := os.MkdirAll(filepath.Join(blocker, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := c.PutParts("film", 2, []byte("head"), []byte("data")); err == nil {
		t.Fatal("rename onto a directory succeeded")
	}
	if used, _ := c.Usage(); used != 10 || c.segmentReserved != 0 {
		t.Fatalf("usage %d, reserved %d", used, c.segmentReserved)
	}
	tmp, err := filepath.Glob(filepath.Join(c.dir, dataDirName, releaseDirRel("film"), "*"+tmpExt))
	if err != nil || len(tmp) > 0 {
		t.Fatalf("temporary files %v (err %v)", tmp, err)
	}
}
