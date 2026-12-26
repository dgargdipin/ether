package scan

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"
)

// linkedLibrary is a folder of links into a mount beside it.
type linkedLibrary struct {
	t                    *testing.T
	base, mount, library string
	state                *memState
	scanner              *Scanner
	allowed              []string
	full                 bool // check every link in full on every scan
}

func newLinkedLibrary(t *testing.T, full bool) *linkedLibrary {
	base := t.TempDir()
	l := &linkedLibrary{t: t, full: full, base: base, mount: filepath.Join(base, "mount"), library: filepath.Join(base, "library")}
	l.allowed = []string{l.mount}
	for _, name := range []string{"One", "Two", "Three"} {
		writeOld(t, filepath.Join(l.mount, name, "file.mkv"), name)
		l.link(filepath.Join(l.mount, name, "file.mkv"), name+".mkv")
	}
	writeOld(t, filepath.Join(l.library, "Movies", "Plain.mkv"), "plain")
	l.state = newMemState()
	l.scanner = newScanner(l.state, l.library)
	l.scanner.LinkPaths = func(context.Context, Root) LinkPaths { return LinkPaths{Mounts: l.allowed} }
	return l
}

func (l *linkedLibrary) link(target, name string) {
	l.t.Helper()
	at := filepath.Join(l.library, "Movies", name)
	if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
		l.t.Fatal(err)
	}
	_ = os.Remove(at)
	if err := os.Symlink(target, at); err != nil {
		l.t.Skipf("symlinks unavailable: %v", err)
	}
}

func (l *linkedLibrary) rename(from, to string) {
	l.t.Helper()
	if err := os.Rename(from, to); err != nil {
		l.t.Fatal(err)
	}
}

type pollResult struct {
	Changes         map[string]Op
	Sizes           map[string]int64
	Skipped         []string
	Broken          int
	Incomplete      bool
	Online          bool
	FilesSeen       int64
	Struck, Pending int
}

func (l *linkedLibrary) poll() (pollResult, int) {
	l.t.Helper()
	if l.full {
		l.scanner.linkScopes = nil
	}
	sum, err := l.scanner.PollOnce(context.Background(), "r1")
	if err != nil {
		l.t.Fatal(err)
	}
	l.state.snapshotCount()
	r := pollResult{
		Changes: ops(l.state.drain()), Sizes: map[string]int64{}, Skipped: sum.SkippedLinks, Broken: sum.BrokenLinkCount,
		Incomplete: sum.Incomplete, Online: sum.Status.Online, FilesSeen: sum.FilesSeen, Struck: len(l.state.struck), Pending: len(sum.Pending),
	}
	for rel, e := range l.state.files {
		r.Sizes[rel] = e.Size
	}
	return r, sum.linksFollowed
}

// A poll of links whose files have not changed does not follow each of them
// through all its folders again.
func TestPollLeavesUnchangedLinksAlone(t *testing.T) {
	l := newLinkedLibrary(t, false)
	if r, followed := l.poll(); followed != 3 || len(r.Changes) != 4 {
		t.Fatalf("first scan followed %d links and found %v", followed, r.Changes)
	}
	want := 0
	if runtime.GOOS == "windows" {
		want = 3 // every link keeps the full check there
	}
	if r, followed := l.poll(); followed != want || len(r.Changes) != 0 || r.FilesSeen != 4 {
		t.Fatalf("a poll without changes followed %d links, saw %d files and reports %v", followed, r.FilesSeen, r.Changes)
	}
	// A folder that is no longer allowed is noticed although no file changed.
	l.allowed = nil
	if r, followed := l.poll(); followed != 3 || len(r.Skipped) != 3 {
		t.Fatalf("after the mount was withdrawn: %d followed, %d reported", followed, len(r.Skipped))
	}
}

// A link that no scan could check against today's allowed folders is not taken
// for an unchanged one later.
func TestIncompleteScanLeavesLinksUnchecked(t *testing.T) {
	restarted := func(allowed ...string) *linkedLibrary {
		l := newLinkedLibrary(t, false)
		l.poll()
		l.scanner = newScanner(l.state, l.library)
		l.scanner.LinkPaths = func(context.Context, Root) LinkPaths { return LinkPaths{Mounts: l.allowed} }
		l.allowed = allowed
		return l
	}
	refused := func(l *linkedLibrary) {
		t.Helper()
		if r, followed := l.poll(); followed != 3 || len(r.Skipped) != 3 {
			t.Fatalf("%d links followed and %d refused, want all 3 outside the allowed folders", followed, len(r.Skipped))
		}
	}
	t.Run("a folder that cannot be read", func(t *testing.T) {
		l := restarted()
		l.scanner.readDirFn = func(abs string) ([]os.DirEntry, error) {
			if filepath.Base(abs) == "Movies" {
				return nil, os.ErrPermission
			}
			return readDirOS(abs)
		}
		if r, followed := l.poll(); followed != 0 || !r.Incomplete {
			t.Fatalf("the first scan followed %d links, incomplete %t", followed, r.Incomplete)
		}
		l.scanner.readDirFn = nil
		refused(l)
	})
	t.Run("a mount that is away", func(t *testing.T) {
		l := restarted()
		l.rename(l.mount, l.mount+"-away")
		l.poll()
		l.rename(l.mount+"-away", l.mount)
		refused(l)
	})
	t.Run("folders allowed for one incomplete scan", func(t *testing.T) {
		l := newLinkedLibrary(t, false)
		l.poll()
		outside := filepath.Join(l.base, "outside")
		writeOld(t, filepath.Join(outside, "file.mkv"), "Four")
		l.allowed = append(l.allowed, outside)
		l.link(filepath.Join(outside, "file.mkv"), "Four.mkv")
		l.link(filepath.Join(l.mount, "nothing.mkv"), "Broken.mkv")
		if r, _ := l.poll(); !r.Incomplete || r.Changes["Movies/Four.mkv"] != Added {
			t.Fatalf("the wider scan: incomplete %t, %v", r.Incomplete, r.Changes)
		}
		l.allowed = l.allowed[:1]
		if r, _ := l.poll(); len(r.Skipped) != 2 {
			t.Fatalf("refused %v, want the broken link and the one outside", r.Skipped)
		}
	})
}

// What happens behind a link is noticed by the next poll exactly as when
// every link is followed in full. A mount that is away deletes nothing.
func TestPollNoticesEveryChangeBehindLinks(t *testing.T) {
	one := func(l *linkedLibrary) string { return filepath.Join(l.mount, "One", "file.mkv") }
	for _, tc := range []struct {
		name  string
		steps []func(*linkedLibrary)
		want  map[string]Op // changes of the last step, nil when the filesystem decides
		files int
	}{
		{"the file grows", []func(*linkedLibrary){func(l *linkedLibrary) { writeOld(l.t, one(l), "One, longer") }}, map[string]Op{"Movies/One.mkv": Modified}, 4},
		{"another file of the same size and time takes its name", []func(*linkedLibrary){func(l *linkedLibrary) {
			other := filepath.Join(l.mount, "One", "new")
			writeOld(l.t, other, "0ne")
			l.rename(other, one(l))
		}}, map[string]Op{"Movies/One.mkv": Modified}, 4},
		// Some filesystems give the new file the number of the deleted one.
		{"it is deleted and written again with the same size and time", []func(*linkedLibrary){func(l *linkedLibrary) {
			if err := os.Remove(one(l)); err != nil {
				l.t.Fatal(err)
			}
			writeOld(l.t, one(l), "0ne")
		}}, nil, 4},
		{"only its time changes", []func(*linkedLibrary){func(l *linkedLibrary) {
			at := testNow.Add(-2 * time.Hour)
			if err := os.Chtimes(one(l), at, at); err != nil {
				l.t.Fatal(err)
			}
		}}, map[string]Op{"Movies/One.mkv": Modified}, 4},
		{"the link points at another file", []func(*linkedLibrary){func(l *linkedLibrary) {
			other := filepath.Join(l.mount, "Four", "file.mkv")
			writeOld(l.t, other, "Four")
			l.link(other, "One.mkv")
		}}, map[string]Op{"Movies/One.mkv": Modified}, 4},
		{"the link points outside to a file of the same size and time", []func(*linkedLibrary){func(l *linkedLibrary) {
			other := filepath.Join(l.base, "outside", "file.mkv")
			writeOld(l.t, other, "One")
			l.link(other, "One.mkv")
		}}, map[string]Op{}, 4},
		{"the file moves away", []func(*linkedLibrary){func(l *linkedLibrary) {
			l.rename(one(l), filepath.Join(l.mount, "elsewhere.mkv"))
		}}, map[string]Op{}, 4},
		{"the file moves away and comes back", []func(*linkedLibrary){
			func(l *linkedLibrary) { l.rename(one(l), filepath.Join(l.mount, "elsewhere.mkv")) },
			func(l *linkedLibrary) { l.rename(filepath.Join(l.mount, "elsewhere.mkv"), one(l)) },
		}, map[string]Op{}, 4},
		{"the link itself is removed", []func(*linkedLibrary){func(l *linkedLibrary) {
			if err := os.Remove(filepath.Join(l.library, "Movies", "One.mkv")); err != nil {
				l.t.Fatal(err)
			}
		}}, map[string]Op{"Movies/One.mkv": Missing}, 3},
		{"the mount is away", []func(*linkedLibrary){func(l *linkedLibrary) { l.rename(l.mount, l.mount+"-away") }}, map[string]Op{}, 4},
		{"the mount is empty for a while", []func(*linkedLibrary){func(l *linkedLibrary) {
			l.rename(l.mount, l.mount+"-away")
			if err := os.Mkdir(l.mount, 0o755); err != nil {
				l.t.Fatal(err)
			}
		}}, map[string]Op{}, 4},
		{"the mount comes back", []func(*linkedLibrary){
			func(l *linkedLibrary) { l.rename(l.mount, l.mount+"-away") },
			func(l *linkedLibrary) { l.rename(l.mount+"-away", l.mount) },
		}, map[string]Op{}, 4},
		{"the mount comes back with another file", []func(*linkedLibrary){
			func(l *linkedLibrary) { l.rename(l.mount, l.mount+"-away") },
			func(l *linkedLibrary) {
				l.rename(l.mount+"-away", l.mount)
				writeOld(l.t, one(l), "One, replaced meanwhile")
			},
		}, map[string]Op{"Movies/One.mkv": Modified}, 4},
		{"the file becomes a folder", []func(*linkedLibrary){func(l *linkedLibrary) {
			if err := os.Remove(one(l)); err != nil {
				l.t.Fatal(err)
			}
			writeOld(l.t, filepath.Join(one(l), "inside.mkv"), "inside")
		}}, map[string]Op{"Movies/One.mkv": Missing, "Movies/One.mkv/inside.mkv": Added}, 4},
		{"the owner ignores it", []func(*linkedLibrary){func(l *linkedLibrary) {
			writeOld(l.t, filepath.Join(l.library, ".etherignore"), "One.mkv\n")
		}}, map[string]Op{"Movies/One.mkv": Missing}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quick, full := newLinkedLibrary(t, false), newLinkedLibrary(t, true)
			for range 2 {
				quick.poll()
				full.poll()
			}
			var got pollResult
			for step, change := range append(tc.steps, func(*linkedLibrary) {}) {
				change(quick)
				change(full)
				now, _ := quick.poll()
				want, _ := full.poll()
				if !reflect.DeepEqual(now, want) {
					t.Fatalf("step %d differs from following every link:\n%+v\n%+v", step+1, now, want)
				}
				if step == len(tc.steps)-1 {
					got = now
				}
			}
			if tc.want != nil && !reflect.DeepEqual(got.Changes, tc.want) || len(got.Sizes) != tc.files {
				t.Fatalf("the poll reports %v with %d files left, want %v and %d", got.Changes, len(got.Sizes), tc.want, tc.files)
			}
		})
	}
}
