package scan

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/text/unicode/norm"
)

// hookState wraps memState to trigger an action on a specific Dir() call,
// simulating a share dropping mid-walk after rootOnline already passed.
type hookState struct {
	*memState
	onDir func(rel string)
}

func (h *hookState) Dir(rootID, rel string) (DirFingerprint, bool, error) {
	if h.onDir != nil {
		h.onDir(rel)
	}
	return h.memState.Dir(rootID, rel)
}

func TestMidWalkShareDropEmitsNoMissing(t *testing.T) {
	root := t.TempDir()
	writeOld(t, filepath.Join(root, "A", "a.mkv"), "aaa")
	writeOld(t, filepath.Join(root, "B", "b.mkv"), "bbb")

	st := newMemState()
	s := newScanner(st, root)
	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	st.drain()
	st.snapshotCount()

	// Simulate the SMB/NFS share unmounting after A is visited and before B:
	// the mount point becomes empty, so B no longer exists.
	dropped := false
	hs := &hookState{
		memState: st,
		onDir: func(rel string) {
			if rel == "B" && !dropped {
				dropped = true
				_ = os.RemoveAll(filepath.Join(root, "A"))
				_ = os.RemoveAll(filepath.Join(root, "B"))
			}
		},
	}
	s.State = hs
	s.Full = true

	sum, err := s.ScanRoot(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	if sum.Status.Online {
		t.Fatalf("expected offline after mid-walk drop, got %+v", sum.Status)
	}
	if got := st.drain(); len(got) != 0 {
		t.Fatalf("mid-walk share drop emitted changes (must be none): %+v", got)
	}
}

func TestReadDirMidWalkIOErrorEmitsNoMissing(t *testing.T) {
	root := t.TempDir()
	writeOld(t, filepath.Join(root, "a.mkv"), "aaa")
	writeOld(t, filepath.Join(root, "b.mkv"), "bbb")

	st := newMemState()
	s := newScanner(st, root)
	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	st.drain()
	st.snapshotCount()

	// Inject a mid-ReadDir EIO error on the next full scan.
	s.Full = true
	s.readDirFn = func(abs string) ([]os.DirEntry, error) {
		return nil, syscall.EIO
	}
	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if got := st.drain(); len(got) != 0 {
		t.Fatalf("ReadDir I/O error emitted changes (must be none): %+v", got)
	}
}

func TestPermissionDeniedSubfolderAndDiscNotMissing(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 000 permission test requires non-root unix")
	}
	root := t.TempDir()
	sub := filepath.Join(root, "Locked")
	disc := filepath.Join(root, "Bluray")
	writeOld(t, filepath.Join(sub, "ep.mkv"), "ep")
	writeOld(t, filepath.Join(disc, "BDMV", "STREAM", "00000.m2ts"), "m2ts")
	writeOld(t, filepath.Join(root, "ok.mkv"), "ok")

	st := newMemState()
	s := newScanner(st, root)
	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	st.drain()
	st.snapshotCount()

	if err := os.Chmod(sub, 0o000); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(disc, 0o000); err != nil {
		_ = os.Chmod(sub, 0o755)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(sub, 0o755)
		_ = os.Chmod(disc, 0o755)
	})

	s.Full = true
	sum, err := s.ScanRoot(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Status.Online {
		t.Fatalf("root should stay online when only subfolders are unreadable: %+v", sum.Status)
	}
	if got := st.drain(); len(got) != 0 {
		t.Fatalf("unreadable subfolder/disc emitted changes (must be none): %+v", got)
	}
}

func TestCaseOnlyFileAndDirRename(t *testing.T) {
	root := t.TempDir()
	writeOld(t, filepath.Join(root, "Movie.mkv"), "movie")
	writeOld(t, filepath.Join(root, "Show", "Ep1.mkv"), "ep1")
	initialDirTime := testNow.Add(-time.Hour)
	setDirTime := func(dir string, stamp time.Time) {
		t.Helper()
		if err := os.Chtimes(dir, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	setDirTime(root, initialDirTime)
	setDirTime(filepath.Join(root, "Show"), initialDirTime)

	st := newMemState()
	s := newScanner(st, root)
	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	st.drain()
	st.snapshotCount()

	if err := os.Rename(filepath.Join(root, "Movie.mkv"), filepath.Join(root, "movie.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "Show"), filepath.Join(root, "show")); err != nil {
		t.Fatal(err)
	}
	// On Windows, reproduce the flake by keeping the parent mtime fixed.
	// Elsewhere, explicitly exercise the normal changed-mtime scan path.
	renamedDirTime := initialDirTime
	if runtime.GOOS != "windows" {
		renamedDirTime = initialDirTime.Add(time.Minute)
	}
	setDirTime(root, renamedDirTime)

	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	changes := st.drain()
	moves := map[string]string{}
	for _, c := range changes {
		if c.Op != Moved {
			t.Fatalf("expected Moved only for case-only rename, got %+v", changes)
		}
		moves[c.FromRelPath] = c.Entry.RelPath
	}
	if moves["Movie.mkv"] != "movie.mkv" || moves["Show/Ep1.mkv"] != "show/Ep1.mkv" {
		t.Fatalf("unexpected moves: %v", moves)
	}
	// Adding a new file under the renamed dir on a later scan must not
	// resurrect ghost entries under the old casing ("Show").
	writeOld(t, filepath.Join(root, "show", "Ep2.mkv"), "ep2")
	setDirTime(filepath.Join(root, "show"), initialDirTime.Add(2*time.Minute))
	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	got := ops(st.drain())
	if len(got) != 1 || got["show/Ep2.mkv"] != Added {
		t.Fatalf("post-rename scan emitted unexpected changes: %v", got)
	}
}

func TestNFDSubdirDiskRelPreservedAcrossSkippedParent(t *testing.T) {
	root := t.TempDir()
	nfdDir := norm.NFD.String("Café")
	writeOld(t, filepath.Join(root, nfdDir, "ep1.mkv"), "1")
	old := testNow.Add(-time.Hour)
	_ = os.Chtimes(filepath.Join(root, nfdDir), old, old)
	_ = os.Chtimes(root, old, old)

	st := newMemState()
	s := newScanner(st, root)
	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	st.drain()

	// Check what DiskRel was recorded for the NFC dir key.
	fp, ok := st.dirs["Café"]
	if !ok {
		t.Fatalf("expected NFC dir key Café, got %v", st.dirs)
	}
	// Add a new file inside the subdir while keeping the root's mtime
	// unchanged so root is skipped on scan 2.
	writeOld(t, filepath.Join(root, nfdDir, "ep2.mkv"), "2")
	newDirTime := testNow.Add(-30 * time.Minute)
	_ = os.Chtimes(filepath.Join(root, nfdDir), newDirTime, newDirTime)
	_ = os.Chtimes(root, old, old)

	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	changes := st.drain()
	if len(changes) != 1 || changes[0].Entry.RelPath != "Café/ep2.mkv" {
		t.Fatalf("expected Café/ep2.mkv Added, got %+v", changes)
	}
	// If the OS preserved NFD on disk, DiskRel must stay NFD across the skipped parent.
	if fp.DiskRel != "" && changes[0].Entry.DiskRelPath != fp.DiskRel+"/ep2.mkv" {
		t.Fatalf("DiskRelPath = %q, want %q", changes[0].Entry.DiskRelPath, fp.DiskRel+"/ep2.mkv")
	}
}

func TestFileKeyZeroIndexAndFallbackTimezone(t *testing.T) {
	// Volume non-zero with Index 0 must be treated as no stable FileKey.
	k := FileKey{Volume: 42, Index: 0}
	if !k.IsZero() {
		t.Fatalf("FileKey{Volume:42, Index:0}.IsZero() = false, want true")
	}
	// Unrelated files with {Volume:42, Index:0} must NOT pair as Moved.
	buf := newMoveBuffer(8)
	old := testNow.Add(-time.Hour)
	a := Entry{RelPath: "Inception.mkv", Size: 1000, ModTime: old, Key: k, Kind: Video}
	b := Entry{RelPath: "Matrix.mkv", Size: 2000, ModTime: old, Key: k, Kind: Video}
	if cs := buf.addMissing(a); len(cs) != 0 {
		t.Fatalf("unexpected spill: %+v", cs)
	}
	if cs := buf.addAdded(b); len(cs) != 0 {
		t.Fatalf("unrelated zero-index files paired as Moved: %+v", cs)
	}

	// Fallback move pairing must match identical instants across different
	// time.Location values (e.g. UTC from DB vs Local from os.Stat).
	est := time.FixedZone("EST", -5*3600)
	buf2 := newMoveBuffer(8)
	m := Entry{RelPath: "A/Film.mkv", Size: 500, ModTime: old.UTC(), Kind: Video}
	n := Entry{RelPath: "B/Film.mkv", Size: 500, ModTime: old.In(est), Kind: Video}
	buf2.addMissing(m)
	cs := buf2.addAdded(n)
	if len(cs) != 1 || cs[0].Op != Moved || cs[0].FromRelPath != "A/Film.mkv" {
		t.Fatalf("timezone-differing fallback move failed: %+v", cs)
	}

	// Fallback move pairing must not pair entries of different Kinds.
	buf3 := newMoveBuffer(8)
	buf3.addMissing(Entry{RelPath: "A/X", Size: 0, ModTime: old, Kind: Disc})
	if cs := buf3.addAdded(Entry{RelPath: "B/X", Size: 0, ModTime: old, Kind: Video}); len(cs) != 0 {
		t.Fatalf("different kinds paired as Moved: %+v", cs)
	}
}

func TestMoveBufferFIFOEviction(t *testing.T) {
	buf := newMoveBuffer(2)
	old := testNow.Add(-time.Hour)
	// Insert missing first, then two adds: capacity 2 must evict the globally
	// oldest entry (the missing one), NOT the newest add.
	buf.addMissing(Entry{RelPath: "m1.mkv", Size: 1, ModTime: old, Key: FileKey{1, 1}, Kind: Video})
	buf.addAdded(Entry{RelPath: "a1.mkv", Size: 2, ModTime: old, Key: FileKey{1, 2}, Kind: Video})
	spilled := buf.addAdded(Entry{RelPath: "a2.mkv", Size: 3, ModTime: old, Key: FileKey{1, 3}, Kind: Video})
	if len(spilled) != 1 || spilled[0].Op != Missing || spilled[0].Entry.RelPath != "m1.mkv" {
		t.Fatalf("expected oldest Missing m1.mkv to spill first, got %+v", spilled)
	}
}

func TestSettleGrowingFileAndDiscSubdir(t *testing.T) {
	root := t.TempDir()
	now := testNow
	p := filepath.Join(root, "copy.mkv")
	if err := os.WriteFile(p, []byte("part1"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(p, now, now)

	st := newMemState()
	s := &Scanner{State: st, Sink: st, Clock: func() time.Time { return now }}
	s.AddRoot(Root{ID: "r1", Path: root})

	// Scan 1: fresh file held pending.
	sum, err := s.ScanRoot(context.Background(), "r1")
	if err != nil || len(st.drain()) != 0 || len(sum.Pending) != 1 {
		t.Fatalf("scan 1: err=%v pending=%+v", err, sum.Pending)
	}

	// Scan 2: file grew while a copy tool set an old preserved mtime.
	// Must STILL stay pending because its size grew since scan 1.
	if err := os.WriteFile(p, []byte("part1-part2-growing"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-time.Hour)
	_ = os.Chtimes(p, old, old)
	now = now.Add(time.Minute)
	sum, err = s.ScanRoot(context.Background(), "r1")
	if err != nil || len(st.drain()) != 0 || len(sum.Pending) != 1 {
		t.Fatalf("scan 2 (still growing): err=%v changes=%v pending=%+v", err, st.changes, sum.Pending)
	}

	// Scan 3: size and mtime unchanged and past settle age -> emitted.
	now = now.Add(time.Minute)
	sum, err = s.ScanRoot(context.Background(), "r1")
	if err != nil || len(sum.Pending) != 0 {
		t.Fatalf("scan 3: err=%v pending=%+v", err, sum.Pending)
	}
	if got := ops(st.drain()); got["copy.mkv"] != Added {
		t.Fatalf("scan 3 changes = %v", got)
	}

	// Disc folder with old outer dir mtime but fresh BDMV/STREAM mtime must stay pending.
	disc := filepath.Join(root, "Rip")
	stream := filepath.Join(disc, "BDMV", "STREAM")
	if err := os.MkdirAll(stream, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(disc, old, old)
	_ = os.Chtimes(filepath.Join(disc, "BDMV"), old, old)
	_ = os.Chtimes(stream, now, now)
	sum, err = s.ScanRoot(context.Background(), "r1")
	if err != nil || len(st.drain()) != 0 || len(sum.Pending) != 1 || sum.Pending[0].RelPath != "Rip" {
		t.Fatalf("disc settle: err=%v pending=%+v", err, sum.Pending)
	}
}

func TestIgnoreInheritancePrecedenceAndDoubleStar(t *testing.T) {
	root := t.TempDir()
	writeOld(t, filepath.Join(root, ".plexignore"), "*.sample.mkv\nfoo/**/bar.mkv\nfoo/**/*.mkv\n!foo/dir.mkv/\nExtras/\n")
	writeOld(t, filepath.Join(root, "Show", ".etherignore"), "!keep.sample.mkv\n")
	writeOld(t, filepath.Join(root, "Show", "drop.sample.mkv"), "x")
	writeOld(t, filepath.Join(root, "Show", "keep.sample.mkv"), "x")
	writeOld(t, filepath.Join(root, "Show", "Extras", "t.mkv"), "x")
	writeOld(t, filepath.Join(root, "foobar", "bar.mkv"), "x")
	writeOld(t, filepath.Join(root, "foo", "dir.mkv", "keep.mp4"), "x")
	writeOld(t, filepath.Join(root, "foo", "sub", "drop.mkv"), "x")

	st := newMemState()
	s := newScanner(st, root)
	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	got := ops(st.drain())
	want := map[string]Op{
		"Show/keep.sample.mkv": Added,
		"foobar/bar.mkv":       Added,
		"foo/dir.mkv/keep.mp4": Added,
	}
	if len(got) != len(want) {
		t.Fatalf("got = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("got[%q] = %v, want %v (all=%v)", k, got[k], v, got)
		}
	}

	// Targeted Rescan on an ignored subdirectory must not emit files inside it.
	if _, err := s.Rescan(context.Background(), "r1", "Show/Extras"); err != nil {
		t.Fatal(err)
	}
	if got := st.drain(); len(got) != 0 {
		t.Fatalf("targeted rescan of ignored dir emitted: %+v", got)
	}
}

func TestIncrementalSymlinkEscapeBlocked(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	writeOld(t, filepath.Join(outside, "secret.mkv"), "secret")
	writeOld(t, filepath.Join(root, "target", "ok.mkv"), "ok")
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	inner := filepath.Join(root, "sub", "inner")
	if err := os.Symlink(filepath.Join(root, "target"), inner); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(inner, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	old := testNow.Add(-time.Hour)
	_ = os.Chtimes(root, old, old)

	st := newMemState()
	s := newScanner(st, root)
	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	st.drain()

	// Repoint sub/inner -> outside without touching root's mtime, so scan 2
	// skips listing root and visits alias from knownSubs.
	if err := os.Remove(inner); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, inner); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(root, old, old)

	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	for _, c := range st.drain() {
		if filepath.Base(c.Entry.RelPath) == "secret.mkv" {
			t.Fatalf("symlink escaped root on incremental rescan: %+v", c)
		}
	}
}

func TestWindowsLongPathAndLinuxDevMajorMinor(t *testing.T) {
	longTail := strings.Repeat("a", 260)
	if got := windowsLongPath(`C:\` + longTail); got != `\\?\C:\`+longTail {
		t.Fatalf("drive longPath = %q", got)
	}
	if got := windowsLongPath(`\\server\share\` + longTail); got != `\\?\UNC\server\share\`+longTail {
		t.Fatalf("UNC longPath = %q", got)
	}
	if got := windowsLongPath(`relative/path/` + longTail); got != `relative\path\`+longTail {
		t.Fatalf("relative path must not get \\\\?\\ prefix, got %q", got)
	}

	// Extended minor > 255 (e.g. major=259 NVMe, minor=259):
	// dev = (major & 0xfff)<<8 | (minor & 0xff) | ((minor &^ 0xff)<<12)
	const wantMaj, wantMin uint64 = 259, 259
	dev := ((wantMaj & 0xfff) << 8) | (wantMin & 0xff) | ((wantMin & 0xffffff00) << 12)
	gotMaj, gotMin := linuxDevMajorMinor(dev)
	if gotMaj != wantMaj || gotMin != wantMin {
		t.Fatalf("linuxDevMajorMinor(%#x) = (%d, %d), want (%d, %d)", dev, gotMaj, gotMin, wantMaj, wantMin)
	}
}

func TestConcurrentMultiRootScanNoRace(t *testing.T) {
	r1 := t.TempDir()
	r2 := t.TempDir()
	writeOld(t, filepath.Join(r1, "a.mkv"), "a")
	writeOld(t, filepath.Join(r2, "b.mkv"), "b")

	st := newMemState()
	s := &Scanner{State: st, Sink: st, Clock: func() time.Time { return testNow }}
	s.AddRoot(Root{ID: "r1", Path: r1})
	s.AddRoot(Root{ID: "r2", Path: r2})

	var wg sync.WaitGroup
	for _, id := range []string{"r1", "r2"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.ScanRoot(context.Background(), id); err != nil {
				t.Errorf("scan %s: %v", id, err)
			}
		}()
	}
	wg.Wait()
}
