package scan

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/text/unicode/norm"
)

// memState is an in-memory State+Sink implementing the two-strike contract:
// Missing entries leave Files and sit in struck until a later online scan
// completes without them reappearing.
type memState struct {
	mu       sync.Mutex
	dirs     map[string]DirFingerprint
	files    map[string]Entry
	rec      RootRecord
	haveRec  bool
	changes  []Change
	statuses []RootStatus
	struck   []Entry
}

func newMemState() *memState {
	return &memState{dirs: map[string]DirFingerprint{}, files: map[string]Entry{}}
}
func (m *memState) Dir(_ string, rel string) (DirFingerprint, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fp, ok := m.dirs[rel]
	return fp, ok, nil
}
func (m *memState) Files(_ string, dirRel string) ([]Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Entry
	for _, e := range m.files {
		if parentOf(e.RelPath) == dirRel {
			out = append(out, e)
		}
	}
	return out, nil
}
func (m *memState) Dirs(_ string, parentRel string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for rel := range m.dirs {
		if rel != parentRel && parentOf(rel) == parentRel {
			out = append(out, rel)
		}
	}
	return out, nil
}
func (m *memState) RootRecord(string) (RootRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rec, m.haveRec, nil
}
func (m *memState) Changes(_ context.Context, batch []Change) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range batch {
		m.changes = append(m.changes, c)
		switch c.Op {
		case Added, Modified:
			m.files[c.Entry.RelPath] = c.Entry
		case Moved:
			delete(m.files, c.FromRelPath)
			m.files[c.Entry.RelPath] = c.Entry
		case Missing:
			delete(m.files, c.Entry.RelPath)
			m.struck = append(m.struck, c.Entry)
		}
	}
	return nil
}
func (m *memState) DirSeen(_ string, rel string, fp DirFingerprint) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dirs[rel] = fp
	return nil
}
func (m *memState) DirRemoved(_ string, rel string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.dirs, rel)
	return nil
}
func (m *memState) RootStatus(st RootStatus) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statuses = append(m.statuses, st)
	if st.Online {
		m.rec.Device = st.Device
		m.rec.DirTimesUnreliable = st.DirTimesUnreliable
		m.haveRec = true
	}
	return nil
}
func (m *memState) snapshotCount() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rec.FileCount = int64(len(m.files))
}
func (m *memState) drain() []Change {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.changes
	m.changes = nil
	return c
}

func parentOf(rel string) string {
	d := path.Dir(rel)
	if d == "." {
		return ""
	}
	return d
}

var testNow = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

func newScanner(st *memState, root string) *Scanner {
	s := &Scanner{State: st, Sink: st, Clock: func() time.Time { return testNow }}
	s.AddRoot(Root{ID: "r1", Path: root})
	return s
}

// writeOld writes a file with an mtime well past the settle age.
func writeOld(t *testing.T, abs, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	old := testNow.Add(-time.Hour)
	if err := os.Chtimes(abs, old, old); err != nil {
		t.Fatal(err)
	}
}

func ops(changes []Change) map[string]Op {
	out := map[string]Op{}
	for _, c := range changes {
		out[c.Entry.RelPath] = c.Op
	}
	return out
}

func TestAddModifyMoveMissing(t *testing.T) {
	root := t.TempDir()
	writeOld(t, filepath.Join(root, "Movie.mkv"), "aaa")
	writeOld(t, filepath.Join(root, "Show", "ep.mkv"), "bbb")
	writeOld(t, filepath.Join(root, "Show", "ep.srt"), "sub")
	writeOld(t, filepath.Join(root, "notes.txt"), "ignored kind")
	st := newMemState()
	s := newScanner(st, root)
	sum, err := s.ScanRoot(context.Background(), "r1")
	if err != nil || !sum.Status.Online {
		t.Fatalf("scan: %v %+v", err, sum.Status)
	}
	got := ops(st.drain())
	if len(got) != 3 || got["Movie.mkv"] != Added || got["Show/ep.mkv"] != Added || got["Show/ep.srt"] != Added {
		t.Fatalf("first scan = %v", got)
	}
	st.snapshotCount()

	// Unchanged rescan: no changes, directories skipped by fingerprint.
	sum, err = s.ScanRoot(context.Background(), "r1")
	if err != nil || sum.DirsSkipped == 0 || len(st.drain()) != 0 {
		t.Fatalf("rescan: %v skipped=%d", err, sum.DirsSkipped)
	}

	// Modify (size+mtime change keeps dir listing via fingerprint: mtime
	// of the folder does not move, so use a targeted rescan).
	writeOld(t, filepath.Join(root, "Movie.mkv"), "aaa-longer")
	if _, err := s.Rescan(context.Background(), "r1", ""); err != nil {
		t.Fatal(err)
	}
	if got := ops(st.drain()); got["Movie.mkv"] != Modified || len(got) != 1 {
		t.Fatalf("modify = %v", got)
	}

	// Move within the root.
	if err := os.Rename(filepath.Join(root, "Show", "ep.mkv"), filepath.Join(root, "ep-moved.mkv")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	changes := st.drain()
	if len(changes) != 1 || changes[0].Op != Moved || changes[0].FromRelPath != "Show/ep.mkv" || changes[0].Entry.RelPath != "ep-moved.mkv" {
		t.Fatalf("move = %+v", changes)
	}

	// Delete: one Missing strike, entry struck but not confirmed by scan.
	if err := os.Remove(filepath.Join(root, "ep-moved.mkv")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if got := ops(st.drain()); got["ep-moved.mkv"] != Missing || len(got) != 1 {
		t.Fatalf("missing = %v", got)
	}
	if len(st.struck) != 1 {
		t.Fatalf("struck = %v", st.struck)
	}
	// Second online scan: no reappearance, no further Missing noise. The
	// caller now confirms the strike.
	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if len(st.drain()) != 0 {
		t.Fatalf("second scan should be quiet")
	}
}

func TestOfflineRoots(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, st *memState) string
	}{
		{"missing", func(t *testing.T, st *memState) string {
			return filepath.Join(t.TempDir(), "nope")
		}},
		{"empty after files", func(t *testing.T, st *memState) string {
			st.rec = RootRecord{FileCount: 10}
			st.haveRec = true
			return t.TempDir()
		}},
		{"device changed", func(t *testing.T, st *memState) string {
			root := t.TempDir()
			writeOld(t, filepath.Join(root, "a.mkv"), "x")
			st.rec = RootRecord{Device: "vol:424242", FileCount: 10}
			st.haveRec = true
			return root
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := newMemState()
			root := tc.setup(t, st)
			s := newScanner(st, root)
			sum, err := s.ScanRoot(context.Background(), "r1")
			if err != nil {
				t.Fatal(err)
			}
			if sum.Status.Online {
				t.Fatalf("expected offline, got %+v", sum.Status)
			}
			if len(st.drain()) != 0 {
				t.Fatalf("offline root must emit no changes")
			}
		})
	}
}

func TestUnreliableDirTimes(t *testing.T) {
	root := t.TempDir()
	f := filepath.Join(root, "a.mkv")
	writeOld(t, f, "short")
	st := newMemState()
	s := newScanner(st, root)
	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	st.drain()
	dirFP := st.dirs[""]
	// Change the file in place, then restore the folder mtime so the
	// fingerprint looks unmoved (as on some FUSE/SMB mounts).
	writeOld(t, f, "much longer content")
	if err := os.Chtimes(root, dirFP.ModTime, dirFP.ModTime); err != nil {
		t.Fatal(err)
	}
	s.Full = true
	sum, err := s.ScanRoot(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Status.DirTimesUnreliable {
		t.Fatalf("expected DirTimesUnreliable, changes=%v", ops(st.changes))
	}
	if got := ops(st.drain()); got["a.mkv"] != Modified {
		t.Fatalf("expected Modified, got %v", got)
	}
}

func TestSettleAndPartialNames(t *testing.T) {
	root := t.TempDir()
	fresh := filepath.Join(root, "fresh.mkv")
	if err := os.WriteFile(fresh, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(fresh, testNow, testNow); err != nil { // 0s old at testNow
		t.Fatal(err)
	}
	writeOld(t, filepath.Join(root, "film.mkv.part"), "p")
	writeOld(t, filepath.Join(root, "._film.mkv"), "p")
	writeOld(t, filepath.Join(root, ".DS_Store"), "p")
	writeOld(t, filepath.Join(root, "@eaDir", "thumb.mkv"), "p")
	st := newMemState()
	s := newScanner(st, root)
	sum, err := s.ScanRoot(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	if len(st.drain()) != 0 {
		t.Fatalf("nothing settled should be emitted")
	}
	if len(sum.Pending) != 1 || sum.Pending[0].RelPath != "fresh.mkv" {
		t.Fatalf("pending = %+v", sum.Pending)
	}
}

func TestIgnoreFiles(t *testing.T) {
	root := t.TempDir()
	writeOld(t, filepath.Join(root, ".plexignore"), "*.sample.mkv\nExtras/\n")
	writeOld(t, filepath.Join(root, "keep.mkv"), "x")
	writeOld(t, filepath.Join(root, "a.sample.mkv"), "x")
	writeOld(t, filepath.Join(root, "Extras", "t.mkv"), "x")
	st := newMemState()
	s := newScanner(st, root)
	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	got := ops(st.drain())
	if len(got) != 1 || got["keep.mkv"] != Added {
		t.Fatalf("ignore = %v", got)
	}
}

func TestSymlinkEscapeAndLoop(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	writeOld(t, filepath.Join(outside, "secret.mkv"), "x")
	writeOld(t, filepath.Join(root, "real.mkv"), "x")
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(root, filepath.Join(root, "loop")); err != nil {
		t.Fatal(err)
	}
	st := newMemState()
	s := newScanner(st, root)
	sum, err := s.ScanRoot(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	got := ops(st.drain())
	if len(got) != 1 || got["real.mkv"] != Added {
		t.Fatalf("symlink scan = %v", got)
	}
	if len(sum.SkippedLinks) != 2 {
		t.Fatalf("skipped links = %v", sum.SkippedLinks)
	}
}

func TestNFDNamesAndDisc(t *testing.T) {
	root := t.TempDir()
	nfd := norm.NFD.String("Café.mkv")
	writeOld(t, filepath.Join(root, nfd), "x")
	writeOld(t, filepath.Join(root, "Film", "BDMV", "STREAM", "00000.m2ts"), "x")
	writeOld(t, filepath.Join(root, "Film", "poster.jpg"), "x")
	// A disc entry takes its folders' newest mtime; age them like the files so the
	// test does not depend on the real clock.
	old := testNow.Add(-time.Hour)
	for _, dir := range []string{"Film/BDMV/STREAM", "Film/BDMV", "Film"} {
		if err := os.Chtimes(filepath.Join(root, filepath.FromSlash(dir)), old, old); err != nil {
			t.Fatal(err)
		}
	}
	st := newMemState()
	s := newScanner(st, root)
	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	changes := st.drain()
	byRel := map[string]Change{}
	for _, c := range changes {
		byRel[c.Entry.RelPath] = c
		if !norm.NFC.IsNormalString(c.Entry.RelPath) {
			t.Fatalf("relpath not NFC: %q", c.Entry.RelPath)
		}
	}
	if _, ok := byRel["Café.mkv"]; !ok {
		t.Fatalf("NFC entry missing: %v", byRel)
	}
	disc, ok := byRel["Film"]
	if !ok || disc.Entry.Kind != Disc {
		t.Fatalf("disc entry = %+v", byRel)
	}
	for rel := range byRel {
		if strings.HasPrefix(rel, "Film/") {
			t.Fatalf("disc folder was descended into: %s", rel)
		}
	}
}

func TestStrmAndKinds(t *testing.T) {
	root := t.TempDir()
	writeOld(t, filepath.Join(root, "remote.strm"), "http://x")
	writeOld(t, filepath.Join(root, "disc.iso"), "x")
	writeOld(t, filepath.Join(root, "movie.nfo"), "x")
	st := newMemState()
	s := newScanner(st, root)
	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]Kind{}
	for _, c := range st.drain() {
		kinds[c.Entry.RelPath] = c.Entry.Kind
	}
	if kinds["remote.strm"] != Strm || kinds["disc.iso"] != Disc || kinds["movie.nfo"] != NFO {
		t.Fatalf("kinds = %v", kinds)
	}
}

type fakeSource struct {
	events chan fsnotify.Event
	errs   chan error
}

func (f *fakeSource) Events() <-chan fsnotify.Event { return f.events }
func (f *fakeSource) Errors() <-chan error          { return f.errs }
func (f *fakeSource) Add(string) error              { return nil }
func (f *fakeSource) Close() error                  { return nil }

func TestWatcherDebounceSynctest(t *testing.T) {
	root := t.TempDir()
	st := newMemState()
	s := newScanner(st, root)
	synctest.Test(t, func(t *testing.T) {
		rescanned := make(chan string, 8)
		w := s.NewWatcher(WatchOptions{
			Debounce: time.Second,
			Rescan: func(_ context.Context, _ string, dirRel string) error {
				rescanned <- dirRel
				return nil
			},
		})
		w.stat = func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
		src := &fakeSource{events: make(chan fsnotify.Event), errs: make(chan error)}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go w.run(ctx, Root{ID: "r1", Path: root}, src)
		// Two events in the same folder inside one debounce window must
		// collapse into one targeted rescan of that folder.
		src.events <- fsnotify.Event{Name: filepath.Join(root, "Show", "a.mkv"), Op: fsnotify.Create}
		src.events <- fsnotify.Event{Name: filepath.Join(root, "Show", "b.mkv"), Op: fsnotify.Create}
		// Blocking here lets the fake clock run to the debounce timer.
		if dir := <-rescanned; dir != "Show" {
			t.Fatalf("rescanned %q, want Show", dir)
		}
		synctest.Wait()
		select {
		case dir := <-rescanned:
			t.Fatalf("duplicate rescan %q", dir)
		default:
		}
	})
}

type busyGate struct{ n int }

func (g *busyGate) Busy(string) bool {
	if g.n > 0 {
		g.n--
		return true
	}
	return false
}

func TestGateWaits(t *testing.T) {
	root := t.TempDir()
	writeOld(t, filepath.Join(root, "a.mkv"), "x")
	st := newMemState()
	s := newScanner(st, root)
	s.Gate = &busyGate{n: 3}
	s.GateWait = time.Millisecond
	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if len(st.drain()) != 1 {
		t.Fatal("scan should proceed once the gate opens")
	}
}
