package localmedia_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func openSvcDB(t *testing.T, opts localmedia.Options) (*sql.DB, *localmedia.Service) {
	t.Helper()
	db := store.OpenTest(t)
	if opts.Now == nil {
		now := time.Unix(1_700_000_000, 0).UTC()
		opts.Now = func() time.Time { return now }
	}
	if opts.Yield == nil {
		opts.Yield = func(context.Context) error { return nil }
	}
	svc, err := localmedia.New(db, opts)
	if err != nil {
		t.Fatal(err)
	}
	return db, svc
}

func TestApplyRootStatusPreservesDeviceAndDirTimesWhenOffline(t *testing.T) {
	ctx := context.Background()
	_, svc := openSvcDB(t, localmedia.Options{})
	root, err := svc.CreateRoot(ctx, 7, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rid := strconv.FormatInt(root.ID, 10)

	if err := svc.ApplyRootStatus(ctx, localmedia.RootStatus{
		RootID: rid, Online: true, Device: "dev-nas-1", Network: true, DirTimesUnreliable: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Going offline with an empty or different device must NOT wipe stored
	// device_id, network, or dir_times_unreliable.
	if err := svc.ApplyRootStatus(ctx, localmedia.RootStatus{
		RootID: rid, Online: false, Reason: "different device", Device: "wrong-dev", Network: false, DirTimesUnreliable: false,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := svc.GetRoot(ctx, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Online || got.OfflineReason != "different device" {
		t.Fatalf("offline status not stored: %+v", got)
	}
	if got.DeviceID != "dev-nas-1" || !got.Network || !got.DirTimesUnreliable {
		t.Fatalf("offline status wiped root metadata: %+v", got)
	}

	// Returning online without repeating Device or DirTimesUnreliable preserves them.
	if err := svc.ApplyRootStatus(ctx, localmedia.RootStatus{
		RootID: rid, Online: true, Network: true,
	}); err != nil {
		t.Fatal(err)
	}
	got, err = svc.GetRoot(ctx, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Online || got.OfflineReason != "" || got.DeviceID != "dev-nas-1" || !got.DirTimesUnreliable {
		t.Fatalf("online status did not preserve metadata: %+v", got)
	}
}

func TestRootDeviceUpgradeChecksPreviousIdentity(t *testing.T) {
	ctx := context.Background()
	for _, nodeID := range []string{"", "node-a"} {
		name := "standalone"
		if nodeID != "" {
			name = "shared"
		}
		t.Run(name, func(t *testing.T) {
			_, svc := openSvcDB(t, localmedia.Options{NodeID: nodeID})
			root, err := svc.CreateRoot(ctx, 7, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			st := localmedia.RootStatus{
				RootID: strconv.FormatInt(root.ID, 10), Online: true, Device: "vol:63", Network: true,
			}
			if err := svc.ApplyRootStatus(ctx, st); err != nil {
				t.Fatal(err)
			}
			film := localmedia.Entry{RelPath: "movies/film.mkv", Size: 100, ModTime: time.Unix(10, 0),
				Kind: localmedia.KindVideo, Key: localmedia.FileKey{Volume: 63, Index: 1}}
			linked := film
			linked.RelPath, linked.Key.Volume = "linked/film.mkv", 300
			if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{{Op: localmedia.OpAdded, Entry: film}, {Op: localmedia.OpAdded, Entry: linked}}); err != nil {
				t.Fatal(err)
			}
			file := onlyFile(t, svc, root.ID, "movies")
			if err := svc.ResolveNeedsLook(ctx, file.ID, localmedia.ManualMatch{
				Kind: "movie", Candidate: &localmedia.Candidate{TMDB: 999, Kind: "movie"},
			}); err != nil {
				t.Fatal(err)
			}
			if err := svc.SetProbe(ctx, file.ID, json.RawMessage(`{"codec":"h264"}`)); err != nil {
				t.Fatal(err)
			}
			before := onlyFile(t, svc, root.ID, "movies")
			st.PreviousDevice, st.Device, st.SameStorage = st.Device, "mount:original", true
			for _, volume := range []uint64{62, 61} {
				st.FileKeyVolume = volume
				if err := svc.ApplyRootStatus(ctx, st); err != nil {
					t.Fatalf("re-stamp verified mount to volume %d: %v", volume, err)
				}
				got := onlyFile(t, svc, root.ID, "movies")
				if got.Key.Volume != volume || got.ID != before.ID || got.Key.Index != before.Key.Index ||
					!got.Manual || got.TitleKey != core.MovieKey(999) || got.Probe == "" || got.Probe != before.Probe {
					t.Fatalf("volume %d changed the file's match or probe: %+v", volume, got)
				}
				if got := onlyFile(t, svc, root.ID, "linked"); got.Key != linked.Key {
					t.Fatalf("re-stamp changed a linked volume's key: %+v", got.Key)
				}
				st.PreviousDevice = ""
			}
			st.Device, st.PreviousDevice = "mount:replacement", "vol:63"
			if err := svc.ApplyRootStatus(ctx, st); !errors.Is(err, localmedia.ErrRootOffline) {
				t.Fatalf("stale upgrade must fail, got %v", err)
			}
			got, err := svc.GetRoot(ctx, root.ID)
			if err != nil || got.DeviceID != "mount:original" || !got.Online {
				t.Fatalf("root after stale upgrade: %+v, %v", got, err)
			}
		})
	}
}

func TestOfflineInterruptBlocksConfirmMissingUntilFreshOnlineScan(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	_, svc := openSvcDB(t, localmedia.Options{Now: func() time.Time { return now }})
	root, err := svc.CreateRoot(ctx, 7, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rid := strconv.FormatInt(root.ID, 10)
	add(t, svc, root.ID, "Movies/A.mkv", 1)

	// Scan 1 strikes A at T=0.
	if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{{
		Op: localmedia.OpMissing, Entry: localmedia.Entry{RelPath: "Movies/A.mkv"},
	}}); err != nil {
		t.Fatal(err)
	}

	// Scan 2 starts after the grace period, then drops offline mid-walk.
	now = now.Add(25 * time.Hour)
	if err := svc.MarkScanStarted(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyRootStatus(ctx, localmedia.RootStatus{RootID: rid, Online: false, Reason: "drive offline"}); err != nil {
		t.Fatal(err)
	}
	// MarkScanStarted / MarkScanFinished while offline do nothing.
	now = now.Add(time.Hour)
	if err := svc.MarkScanStarted(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.MarkScanFinished(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	if files, _ := svc.ListFilesInDir(ctx, root.ID, "Movies"); len(files) != 1 {
		t.Fatalf("offline scan deleted struck row: %+v", files)
	}

	// Root returns online, but no fresh post-recovery online scan has started yet:
	// ConfirmMissing and MarkScanFinished must still refuse to delete A.
	if err := svc.ApplyRootStatus(ctx, localmedia.RootStatus{RootID: rid, Online: true}); err != nil {
		t.Fatal(err)
	}
	if n, err := svc.ConfirmMissing(ctx, root.ID, ""); err != nil || n != 0 {
		t.Fatalf("ConfirmMissing after interrupted scan removed %d (err=%v), want 0", n, err)
	}
	if err := svc.MarkScanFinished(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	if files, _ := svc.ListFilesInDir(ctx, root.ID, "Movies"); len(files) != 1 {
		t.Fatalf("MarkScanFinished after interrupted scan deleted row: %+v", files)
	}

	// Once a fresh online scan actually starts and finishes, A is confirmed gone.
	now = now.Add(time.Hour)
	if err := svc.MarkScanStarted(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.MarkScanFinished(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	if files, _ := svc.ListFilesInDir(ctx, root.ID, "Movies"); len(files) != 0 {
		t.Fatalf("fresh online scan did not confirm removal: %+v", files)
	}
}

func TestConfirmMissingDirPrefixNormalizationAndMidBatchOffline(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	var svc *localmedia.Service
	dropOfflineAfterFirst := false
	var rootID int64
	_, svc = openSvcDB(t, localmedia.Options{
		Now:       func() time.Time { return now },
		BatchSize: 1,
		Yield: func(ctx context.Context) error {
			if dropOfflineAfterFirst {
				dropOfflineAfterFirst = false
				return svc.ApplyRootStatus(ctx, localmedia.RootStatus{
					RootID: strconv.FormatInt(rootID, 10), Online: false, Reason: "unplugged",
				})
			}
			return nil
		},
	})
	root, err := svc.CreateRoot(ctx, 7, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rootID = root.ID

	add(t, svc, root.ID, "Movies/A.mkv", 1)
	add(t, svc, root.ID, "Movies/Sub/B.mkv", 2)
	add(t, svc, root.ID, "Movies 2/C.mkv", 3)
	add(t, svc, root.ID, "Other/D.mkv", 4)
	add(t, svc, root.ID, "Other/E.mkv", 5)

	// Strike all five.
	for _, rel := range []string{"Movies/A.mkv", "Movies/Sub/B.mkv", "Movies 2/C.mkv", "Other/D.mkv", "Other/E.mkv"} {
		if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{{
			Op: localmedia.OpMissing, Entry: localmedia.Entry{RelPath: rel},
		}}); err != nil {
			t.Fatal(err)
		}
	}

	now = now.Add(25 * time.Hour)
	if err := svc.MarkScanStarted(ctx, root.ID); err != nil {
		t.Fatal(err)
	}

	// Bad prefix rejected.
	if _, err := svc.ConfirmMissing(ctx, root.ID, "../escape"); !errors.Is(err, localmedia.ErrInvalid) {
		t.Fatalf("bad prefix err = %v, want ErrInvalid", err)
	}

	// Trailing slash normalizes cleanly; Movies 2 must NOT be touched.
	removed, err := svc.ConfirmMissing(ctx, root.ID, "Movies/")
	if err != nil || removed != 2 {
		t.Fatalf("ConfirmMissing(Movies/) = %d, %v; want 2, nil", removed, err)
	}
	if files, _ := svc.ListFilesInDir(ctx, root.ID, "Movies 2"); len(files) != 1 {
		t.Fatalf("Movies 2 was affected by Movies/ prefix: %+v", files)
	}

	// Going offline between ConfirmMissing batches stops deletion immediately.
	dropOfflineAfterFirst = true
	removed, err = svc.ConfirmMissing(ctx, root.ID, "Other")
	if err != nil || removed != 1 {
		t.Fatalf("mid-batch offline ConfirmMissing = %d, %v; want 1, nil", removed, err)
	}
	if files, _ := svc.ListFilesInDir(ctx, root.ID, "Other"); len(files) != 1 {
		t.Fatalf("remaining Other file should survive mid-batch offline: %+v", files)
	}
}

func TestHardlinksInSameRootDoNotHijackEachOther(t *testing.T) {
	ctx := context.Background()
	_, svc := openSvcDB(t, localmedia.Options{})
	root, err := svc.CreateRoot(ctx, 7, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Two hardlinks sharing the exact same FileKey in one root.
	add(t, svc, root.ID, "a/movie.mkv", 777)
	add(t, svc, root.ID, "b/movie.mkv", 777)

	fa, _ := svc.ListFilesInDir(ctx, root.ID, "a")
	fb, _ := svc.ListFilesInDir(ctx, root.ID, "b")
	if len(fa) != 1 || len(fb) != 1 || fa[0].ID == fb[0].ID {
		t.Fatalf("hardlinks collided: a=%+v b=%+v", fa, fb)
	}

	// Strike a/movie.mkv, then add c/movie.mkv with same FileKey: only the
	// struck row moves to c/movie.mkv; active hardlink b/movie.mkv stays put.
	if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{{
		Op: localmedia.OpMissing, Entry: localmedia.Entry{RelPath: "a/movie.mkv"},
	}}); err != nil {
		t.Fatal(err)
	}
	add(t, svc, root.ID, "c/movie.mkv", 777)

	fa, _ = svc.ListFilesInDir(ctx, root.ID, "a")
	fb, _ = svc.ListFilesInDir(ctx, root.ID, "b")
	fc, _ := svc.ListFilesInDir(ctx, root.ID, "c")
	if len(fa) != 0 || len(fb) != 1 || len(fc) != 1 {
		t.Fatalf("unexpected hardlink state: a=%d b=%d c=%d", len(fa), len(fb), len(fc))
	}

	// Replaying OpMoved(a->c) must not hijack b/movie.mkv.
	if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{{
		Op: localmedia.OpMoved, FromRelPath: "a/movie.mkv",
		Entry: localmedia.Entry{RelPath: "c/movie.mkv", Size: 100, ModTime: time.Unix(10, 0), Key: localmedia.FileKey{Volume: 1, Index: 777}, Kind: localmedia.KindVideo},
	}}); err != nil {
		t.Fatal(err)
	}
	fb, _ = svc.ListFilesInDir(ctx, root.ID, "b")
	fc, _ = svc.ListFilesInDir(ctx, root.ID, "c")
	if len(fb) != 1 || len(fc) != 1 {
		t.Fatalf("replayed OpMoved hijacked hardlink: b=%d c=%d", len(fb), len(fc))
	}
}

func TestOpMovedSwapAndChainPreserveManualMatches(t *testing.T) {
	ctx := context.Background()
	// BatchSize: 1 also verifies swap detection across batch boundaries.
	_, svc := openSvcDB(t, localmedia.Options{BatchSize: 1})
	root, err := svc.CreateRoot(ctx, 7, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	add(t, svc, root.ID, "dir/a.mkv", 10)
	add(t, svc, root.ID, "dir/b.mkv", 20)
	files, _ := svc.ListFilesInDir(ctx, root.ID, "dir")
	if len(files) != 2 {
		t.Fatalf("got %d files", len(files))
	}
	idA, idB := files[0].ID, files[1].ID
	if err := svc.ResolveNeedsLook(ctx, idA, localmedia.ManualMatch{
		Kind: "movie", Candidate: &localmedia.Candidate{TMDB: 101, Kind: "movie"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.ResolveNeedsLook(ctx, idB, localmedia.ManualMatch{
		Kind: "movie", Candidate: &localmedia.Candidate{TMDB: 202, Kind: "movie"},
	}); err != nil {
		t.Fatal(err)
	}

	// Swap a <-> b in one batch.
	if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{
		{Op: localmedia.OpMoved, FromRelPath: "dir/a.mkv", Entry: localmedia.Entry{RelPath: "dir/b.mkv", Size: 100, ModTime: time.Unix(10, 0), Key: localmedia.FileKey{Volume: 1, Index: 10}, Kind: localmedia.KindVideo}},
		{Op: localmedia.OpMoved, FromRelPath: "dir/b.mkv", Entry: localmedia.Entry{RelPath: "dir/a.mkv", Size: 100, ModTime: time.Unix(10, 0), Key: localmedia.FileKey{Volume: 1, Index: 20}, Kind: localmedia.KindVideo}},
	}); err != nil {
		t.Fatal(err)
	}
	gotA, err := svc.GetFile(ctx, idA)
	if err != nil {
		t.Fatal(err)
	}
	gotB, err := svc.GetFile(ctx, idB)
	if err != nil {
		t.Fatal(err)
	}
	if gotA.RelPath != "dir/b.mkv" || !gotA.Manual || gotA.TMDB != 101 {
		t.Fatalf("after swap, A = %+v", gotA)
	}
	if gotB.RelPath != "dir/a.mkv" || !gotB.Manual || gotB.TMDB != 202 {
		t.Fatalf("after swap, B = %+v", gotB)
	}

	// Chain: a->b, b->c.
	if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{
		{Op: localmedia.OpMoved, FromRelPath: "dir/a.mkv", Entry: localmedia.Entry{RelPath: "dir/b.mkv", Size: 100, ModTime: time.Unix(10, 0), Key: localmedia.FileKey{Volume: 1, Index: 20}, Kind: localmedia.KindVideo}},
		{Op: localmedia.OpMoved, FromRelPath: "dir/b.mkv", Entry: localmedia.Entry{RelPath: "dir/c.mkv", Size: 100, ModTime: time.Unix(10, 0), Key: localmedia.FileKey{Volume: 1, Index: 10}, Kind: localmedia.KindVideo}},
	}); err != nil {
		t.Fatal(err)
	}
	gotA, _ = svc.GetFile(ctx, idA)
	gotB, _ = svc.GetFile(ctx, idB)
	if gotA.RelPath != "dir/c.mkv" || gotA.TMDB != 101 || gotB.RelPath != "dir/b.mkv" || gotB.TMDB != 202 {
		t.Fatalf("after chain: A=%+v B=%+v", gotA, gotB)
	}
}

func TestReplaceAndModifyClearStaleProbe(t *testing.T) {
	ctx := context.Background()
	_, svc := openSvcDB(t, localmedia.Options{})
	root, err := svc.CreateRoot(ctx, 7, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	add(t, svc, root.ID, "m/film.mkv", 1)
	f := onlyFile(t, svc, root.ID, "m")
	if err := svc.ResolveNeedsLook(ctx, f.ID, localmedia.ManualMatch{
		Kind: "movie", Candidate: &localmedia.Candidate{TMDB: 603, Kind: "movie"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetProbe(ctx, f.ID, json.RawMessage(`{"codec":"h264"}`)); err != nil {
		t.Fatal(err)
	}

	// Strike then replace with new FileKey: manual match stays, probe clears.
	if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{{
		Op: localmedia.OpMissing, Entry: localmedia.Entry{RelPath: "m/film.mkv"},
	}}); err != nil {
		t.Fatal(err)
	}
	add(t, svc, root.ID, "m/film.mkv", 2)
	got, err := svc.GetFile(ctx, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Manual || got.TMDB != 603 {
		t.Fatalf("manual match lost on replacement while missing: %+v", got)
	}
	if got.Probe != "" {
		t.Fatalf("stale probe retained on replacement: %q", got.Probe)
	}

	// OpModified with new size also clears probe.
	if err := svc.SetProbe(ctx, f.ID, json.RawMessage(`{"codec":"hevc"}`)); err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{{
		Op: localmedia.OpModified, Entry: localmedia.Entry{
			RelPath: "m/film.mkv", Size: 200, ModTime: time.Unix(20, 0),
			Key: localmedia.FileKey{Volume: 1, Index: 2}, Kind: localmedia.KindVideo,
		},
	}}); err != nil {
		t.Fatal(err)
	}
	got, _ = svc.GetFile(ctx, f.ID)
	if got.Probe != "" {
		t.Fatalf("stale probe retained on OpModified: %q", got.Probe)
	}
}

func TestUpdateRootPathResetsDeviceAndValidatesPaths(t *testing.T) {
	ctx := context.Background()
	_, svc := openSvcDB(t, localmedia.Options{})
	base := t.TempDir()
	traversal := filepath.Join(base, "media") + string(filepath.Separator) + "../etc"
	for _, bad := range []string{"", "relative/path", traversal, `\\.\PhysicalDrive0`, `\\?\C:\media`, filepath.Join(base, "media", "\x00bad")} {
		if _, err := svc.CreateRoot(ctx, 7, bad); !errors.Is(err, localmedia.ErrInvalid) {
			t.Fatalf("CreateRoot(%q) = %v, want ErrInvalid", bad, err)
		}
	}
	root, err := svc.CreateRoot(ctx, 7, filepath.Join(base, "old-drive", "media"))
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyRootStatus(ctx, localmedia.RootStatus{
		RootID: strconv.FormatInt(root.ID, 10), Online: true, Device: "old-dev", DirTimesUnreliable: true,
	}); err != nil {
		t.Fatal(err)
	}
	newPath := filepath.Join(base, "new-drive", "media")
	if err := svc.UpdateRootPath(ctx, root.ID, newPath); err != nil {
		t.Fatal(err)
	}
	got, err := svc.GetRoot(ctx, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Path != newPath || got.DeviceID != "" || got.DirTimesUnreliable {
		t.Fatalf("UpdateRootPath did not reset device metadata: %+v", got)
	}
	if runtime.GOOS == "windows" {
		for _, folder := range []string{`C:\`, `\\server\share`} {
			got, err := svc.CreateRoot(ctx, 7, folder)
			if err != nil || got.Path != folder {
				t.Fatalf("CreateRoot(%q) = %+v, %v", folder, got, err)
			}
		}
	}
}

func TestArrSplitNeverNeedsLookAndNeverRematchedByEther(t *testing.T) {
	ctx := context.Background()
	_, svc := openSvcDB(t, localmedia.Options{})
	root, err := svc.CreateRoot(ctx, 7, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	add(t, svc, root.ID, "arr/empty.mkv", 1)
	add(t, svc, root.ID, "arr/managed.mkv", 2)

	// Arr proposal with empty candidates or personal kind must never land in Needs a look.
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{
		{RelPath: "arr/empty.mkv", Kind: "movie", Source: "arr", Candidates: nil},
		{RelPath: "arr/empty.mkv", Kind: "personal", Source: "arr"},
	}); err != nil {
		t.Fatal(err)
	}
	if nl, err := svc.NeedsLook(ctx, 0, 10); err != nil || len(nl) != 0 {
		t.Fatalf("arr proposal landed in NeedsLook: %+v, %v", nl, err)
	}

	// Arr match is authoritative and must never be overwritten or demoted by non-Arr proposals.
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{{
		RelPath: "arr/managed.mkv", Kind: "movie", Source: "arr", Confidence: 0,
		Candidates: []localmedia.Candidate{{TMDB: 550, Kind: "movie"}},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{
		{RelPath: "arr/managed.mkv", Kind: "movie", Source: "parse+search", Confidence: 0.99, Candidates: []localmedia.Candidate{{TMDB: 999, Kind: "movie"}}},
		{RelPath: "arr/managed.mkv", Kind: "movie", Source: "parse+search", Confidence: 0.2, Candidates: []localmedia.Candidate{{TMDB: 888, Kind: "movie"}}},
	}); err != nil {
		t.Fatal(err)
	}
	files, _ := svc.ListFilesInDir(ctx, root.ID, "arr")
	var managed localmedia.File
	for _, f := range files {
		if f.RelPath == "arr/managed.mkv" {
			managed = f
		}
	}
	if managed.MatchState != localmedia.StateMatched || managed.MatchSource != "arr" || managed.TMDB != 550 {
		t.Fatalf("non-Arr proposal altered Arr-managed file: %+v", managed)
	}
}

func TestClientQueriesUseIndexesAndNoWrongTitleKeyZeroMatch(t *testing.T) {
	ctx := context.Background()
	db, svc := openSvcDB(t, localmedia.Options{})
	root, err := svc.CreateRoot(ctx, 7, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// File A: matched by AniDB only (title_key == 0).
	add(t, svc, root.ID, "anime/ep1.mkv", 1)
	// File B: matched by IMDB only (title_key == 0).
	add(t, svc, root.ID, "movies/indie.mkv", 2)
	// File C: matched by TMDB.
	add(t, svc, root.ID, "movies/matrix.mkv", 3)
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{
		{RelPath: "anime/ep1.mkv", Kind: "movie", Confidence: 0.95, Source: "tag", Candidates: []localmedia.Candidate{{AniDB: 1234, Kind: "movie"}}},
		{RelPath: "movies/indie.mkv", Kind: "movie", Confidence: 0.95, Source: "nfo", Candidates: []localmedia.Candidate{{IMDB: "tt1111111", Kind: "movie"}}},
		{RelPath: "movies/matrix.mkv", Kind: "movie", Confidence: 0.95, Source: "nfo", Candidates: []localmedia.Candidate{{TMDB: 603, IMDB: "tt0133093", Kind: "movie"}}},
	}); err != nil {
		t.Fatal(err)
	}

	// Searching by an unrelated IMDB with Key==0 must NOT return files whose title_key is 0.
	unmatchedID := localmedia.TitleIdentity{IMDB: "tt9999999"}
	if rels, err := svc.LocalReleases(ctx, unmatchedID, -1, 0); err != nil || len(rels) != 0 {
		t.Fatalf("title_key=0 leaked into unrelated IMDB lookup: %+v, %v", rels, err)
	}
	if svc.HasLocalFile(ctx, unmatchedID, -1, 0) {
		t.Fatal("HasLocalFile leaked title_key=0 match")
	}

	// Searching by IMDB alone finds only indie.mkv.
	imdbID := localmedia.TitleIdentity{IMDB: "tt1111111"}
	rels, err := svc.LocalReleases(ctx, imdbID, -1, 0)
	if err != nil || len(rels) != 1 || rels[0].Name != "indie.mkv" {
		t.Fatalf("IMDB lookup = %+v, %v", rels, err)
	}

	// Verify ScanStateDirs returns only direct children using parent index.
	if err := svc.UpsertDirs(ctx, root.ID, []localmedia.DirFingerprint{
		{RelPath: "", EntryCount: 2},
		{RelPath: "Movies", EntryCount: 1},
		{RelPath: "Movies/2020", EntryCount: 1},
		{RelPath: "Movies 2", EntryCount: 1},
	}); err != nil {
		t.Fatal(err)
	}
	top, err := svc.ScanStateDirs(ctx, root.ID, "")
	if err != nil || !slices.Equal(top, []string{"Movies", "Movies 2"}) {
		t.Fatalf("ScanStateDirs('') = %v, %v", top, err)
	}
	sub, err := svc.ScanStateDirs(ctx, root.ID, "Movies")
	if err != nil || !slices.Equal(sub, []string{"Movies/2020"}) {
		t.Fatalf("ScanStateDirs('Movies') = %v, %v", sub, err)
	}

	// SQLite EXPLAIN QUERY PLAN: verify hot client & scanner queries use SEARCH, never SCAN local_files/local_dirs.
	if store.DialectOf(db) == store.SQLite {
		queries := []struct {
			name string
			sql  string
			args []any
		}{
			{
				name: "LocalReleases movie",
				sql: `EXPLAIN QUERY PLAN
					WITH matches(id) AS (
						SELECT id FROM local_files WHERE match_state='matched' AND title_key<>0 AND title_key=?
						UNION SELECT id FROM local_files WHERE match_state='matched' AND tmdb<>0 AND tmdb=?
						UNION SELECT id FROM local_files WHERE match_state='matched' AND imdb<>'' AND imdb=?
					)
					SELECT f.id, f.relpath, f.size, f.mtime, f.match_kind, f.season, f.edition, -1, 0
					FROM matches m JOIN local_files f ON f.id=m.id JOIN local_roots r ON r.id=f.root_id
					WHERE r.online<>0 AND f.match_state='matched' AND f.missing_since=0 AND f.unreadable=0 AND f.size>0
					AND f.kind IN (1, 5) AND f.match_kind='movie'
					ORDER BY f.size DESC, f.id`,
				args: []any{int64(core.MovieKey(603)), int64(603), "tt0133093"},
			},
			{
				name: "HasLocalFile episode",
				sql: `EXPLAIN QUERY PLAN
					WITH matches(id) AS (
						SELECT id FROM local_files WHERE match_state='matched' AND title_key<>0 AND title_key=?
					)
					SELECT 1 FROM matches m JOIN local_files f ON f.id=m.id JOIN local_roots r ON r.id=f.root_id
					WHERE r.online<>0 AND f.match_state='matched' AND f.missing_since=0 AND f.unreadable=0 AND f.size>0
					AND f.kind IN (1, 5) AND f.match_kind='episode'
					AND EXISTS (SELECT 1 FROM local_file_episodes e WHERE e.file_id=f.id AND e.season=? AND e.episode=?)
					LIMIT 1`,
				args: []any{int64(core.ShowKey(100)), 1, 2},
			},
			{
				name: "ScanStateDirs",
				sql:  `EXPLAIN QUERY PLAN SELECT relpath FROM local_dirs WHERE root_id=? AND parent=? AND relpath<>'' ORDER BY relpath`,
				args: []any{root.ID, "Movies"},
			},
			{
				name: "ConfirmMissing",
				sql:  `EXPLAIN QUERY PLAN SELECT id FROM local_files WHERE root_id=? AND missing_since>0 AND missing_since<?`,
				args: []any{root.ID, int64(1_700_000_100)},
			},
		}
		for _, q := range queries {
			rows, err := db.QueryContext(ctx, q.sql, q.args...)
			if err != nil {
				t.Fatalf("%s explain: %v", q.name, err)
			}
			var plans []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					t.Fatal(err)
				}
				plans = append(plans, detail)
				if strings.Contains(detail, "SCAN local_files") || strings.Contains(detail, "SCAN local_dirs") {
					t.Errorf("%s did full scan: %s", q.name, detail)
				}
			}
			_ = rows.Close()
			if len(plans) == 0 {
				t.Errorf("%s returned empty query plan", q.name)
			}
		}
	}
}

func TestOpenFileSecurityContainmentAndPlayableOnly(t *testing.T) {
	ctx := context.Background()
	db, svc := openSvcDB(t, localmedia.Options{})

	base := t.TempDir()
	rootDir := filepath.Join(base, "root")
	if err := os.MkdirAll(filepath.Join(rootDir, "Movies"), 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(base, "secret.mkv")
	if err := os.WriteFile(outsideFile, []byte("secret-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	okFile := filepath.Join(rootDir, "Movies", "ok.mkv")
	if err := os.WriteFile(okFile, []byte("movie-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	unmatchedFile := filepath.Join(rootDir, "Movies", "unmatched.mkv")
	if err := os.WriteFile(unmatchedFile, []byte("unmatched-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	subFile := filepath.Join(rootDir, "Movies", "ok.srt")
	if err := os.WriteFile(subFile, []byte("1\n00:00:01,000 --> 00:00:02,000\nhi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlink pointing outside the root.
	symlinkFile := filepath.Join(rootDir, "Movies", "escape.mkv")
	if err := os.Symlink(outsideFile, symlinkFile); err != nil {
		t.Fatal(err)
	}
	// NFD filename on disk (e + combining acute).
	nfdName := "Cafe\u0301.mkv"
	if err := os.WriteFile(filepath.Join(rootDir, "Movies", nfdName), []byte("nfd-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	root, err := svc.CreateRoot(ctx, 7, rootDir)
	if err != nil {
		t.Fatal(err)
	}

	// DiskRelPath traversal rejected on write.
	for _, badDisk := range []string{"../secret.mkv", "/etc/passwd", `Movies\ok.mkv`, "Movies/./ok.mkv", "Movies/\x00ok.mkv"} {
		err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{{
			Op: localmedia.OpAdded, Entry: localmedia.Entry{
				RelPath: "Movies/bad.mkv", DiskRelPath: badDisk, Size: 10, Kind: localmedia.KindVideo,
			},
		}})
		if !errors.Is(err, localmedia.ErrInvalid) {
			t.Fatalf("bad DiskRelPath %q err = %v, want ErrInvalid", badDisk, err)
		}
	}

	// Add valid entries.
	if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "Movies/ok.mkv", Size: 11, Kind: localmedia.KindVideo, Key: localmedia.FileKey{Volume: 1, Index: 1}}},
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "Movies/unmatched.mkv", Size: 15, Kind: localmedia.KindVideo, Key: localmedia.FileKey{Volume: 1, Index: 2}}},
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "Movies/ok.srt", Size: 30, Kind: localmedia.KindSubtitle, Key: localmedia.FileKey{Volume: 1, Index: 3}}},
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "Movies/escape.mkv", Size: 12, Kind: localmedia.KindVideo, Key: localmedia.FileKey{Volume: 1, Index: 4}}},
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "Movies/Caf\u00e9.mkv", DiskRelPath: "Movies/" + nfdName, Size: 9, Kind: localmedia.KindVideo, Key: localmedia.FileKey{Volume: 1, Index: 5}}},
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "Movies/unreadable.mkv", Size: 11, Kind: localmedia.KindVideo, Unreadable: true, Key: localmedia.FileKey{Volume: 1, Index: 6}}},
	}); err != nil {
		t.Fatal(err)
	}

	// Match ok, ok.srt, escape, Café, and unreadable.
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{
		{RelPath: "Movies/ok.mkv", Kind: "movie", Confidence: 0.95, Source: "nfo", Candidates: []localmedia.Candidate{{TMDB: 1, Kind: "movie"}}},
		{RelPath: "Movies/ok.srt", Kind: "movie", Confidence: 0.95, Source: "nfo", Candidates: []localmedia.Candidate{{TMDB: 1, Kind: "movie"}}},
		{RelPath: "Movies/escape.mkv", Kind: "movie", Confidence: 0.95, Source: "nfo", Candidates: []localmedia.Candidate{{TMDB: 2, Kind: "movie"}}},
		{RelPath: "Movies/Caf\u00e9.mkv", Kind: "personal", Source: "parse+search"},
		{RelPath: "Movies/unreadable.mkv", Kind: "movie", Confidence: 0.95, Source: "nfo", Candidates: []localmedia.Candidate{{TMDB: 3, Kind: "movie"}}},
	}); err != nil {
		t.Fatal(err)
	}

	files, _ := svc.ListFilesInDir(ctx, root.ID, "Movies")
	byRel := map[string]localmedia.File{}
	for _, f := range files {
		byRel[f.RelPath] = f
	}

	// Matched regular video opens.
	of, err := svc.OpenGUID(ctx, localmedia.GUIDFor(byRel["Movies/ok.mkv"].ID))
	if err != nil {
		t.Fatalf("OpenGUID(ok.mkv): %v", err)
	}
	b, _ := io.ReadAll(of)
	_ = of.Close()
	if string(b) != "movie-bytes" {
		t.Fatalf("ok.mkv bytes = %q", string(b))
	}

	// Personal NFD file opens via DiskRelPath.
	of, err = svc.OpenFile(ctx, byRel["Movies/Caf\u00e9.mkv"].ID)
	if err != nil {
		t.Fatalf("OpenFile(NFD): %v", err)
	}
	b, _ = io.ReadAll(of)
	_ = of.Close()
	if string(b) != "nfd-bytes" {
		t.Fatalf("NFD bytes = %q", string(b))
	}

	// Escaping symlink MUST be blocked by os.OpenRoot.
	if f, err := svc.OpenFile(ctx, byRel["Movies/escape.mkv"].ID); err == nil {
		_ = f.Close()
		t.Fatal("OpenFile followed escaping symlink outside root")
	}

	// Unmatched, subtitle, and unreadable rows must NOT open.
	for _, rel := range []string{"Movies/unmatched.mkv", "Movies/ok.srt", "Movies/unreadable.mkv"} {
		if f, err := svc.OpenFile(ctx, byRel[rel].ID); !errors.Is(err, core.ErrNotAvailable) {
			if f != nil {
				_ = f.Close()
			}
			t.Fatalf("OpenFile(%s) = %v, want ErrNotAvailable", rel, err)
		}
	}

	// Defense-in-depth: even if DB disk_relpath were tampered with, OpenFile rejects it.
	if _, err := db.ExecContext(ctx, `UPDATE local_files SET disk_relpath='../secret.mkv' WHERE id=?`, byRel["Movies/ok.mkv"].ID); err != nil {
		t.Fatal(err)
	}
	if f, err := svc.OpenFile(ctx, byRel["Movies/ok.mkv"].ID); err == nil {
		_ = f.Close()
		t.Fatal("OpenFile allowed tampered disk_relpath traversal")
	}
}

func TestViewerAllowedLibrariesEnforced(t *testing.T) {
	ctx := context.Background()
	_, svc := openSvcDB(t, localmedia.Options{})

	dir7, dir8 := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir7, "m7.mkv"), []byte("seven"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir8, "m8.mkv"), []byte("eight"), 0o600); err != nil {
		t.Fatal(err)
	}
	r7, err := svc.CreateRoot(ctx, 7, dir7)
	if err != nil {
		t.Fatal(err)
	}
	r8, err := svc.CreateRoot(ctx, 8, dir8)
	if err != nil {
		t.Fatal(err)
	}
	add(t, svc, r7.ID, "m7.mkv", 1)
	add(t, svc, r7.ID, "p7.mkv", 2)
	add(t, svc, r8.ID, "m8.mkv", 3)
	if err := svc.ApplyProposals(ctx, r7.ID, []localmedia.Proposal{
		{RelPath: "m7.mkv", Kind: "movie", Confidence: 0.95, Source: "nfo", Candidates: []localmedia.Candidate{{TMDB: 603, Kind: "movie"}}},
		{RelPath: "p7.mkv", Kind: "personal", Source: "parse+search"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyProposals(ctx, r8.ID, []localmedia.Proposal{
		{RelPath: "m8.mkv", Kind: "movie", Confidence: 0.95, Source: "nfo", Candidates: []localmedia.Candidate{{TMDB: 604, Kind: "movie"}}},
	}); err != nil {
		t.Fatal(err)
	}

	restrictedCtx := core.WithCatalogViewer(ctx, &core.User{ID: 2, AllowedLibraries: []core.LibraryID{8}})
	ownerCtx := core.WithCatalogViewer(ctx, &core.User{ID: 1, IsOwner: true, AllowedLibraries: []core.LibraryID{8}})

	id603 := localmedia.IdentityFromIDs(core.IDs{TMDB: 603}, "movie")
	id604 := localmedia.IdentityFromIDs(core.IDs{TMDB: 604}, "movie")

	// Restricted viewer cannot see library 7's file, but can see library 8's.
	if rels, err := svc.LocalReleases(restrictedCtx, id603, -1, 0); err != nil || len(rels) != 0 {
		t.Fatalf("restricted viewer saw library 7 releases: %+v, %v", rels, err)
	}
	if svc.HasLocalFile(restrictedCtx, id603, -1, 0) {
		t.Fatal("restricted viewer got HasLocalFile=true for disallowed library")
	}
	if !svc.HasLocalFile(restrictedCtx, id604, -1, 0) {
		t.Fatal("restricted viewer could not see allowed library 8")
	}
	if personal, err := svc.ListPersonal(restrictedCtx, 0, 10, 0); err != nil || len(personal) != 0 {
		t.Fatalf("restricted viewer saw disallowed personal items: %+v, %v", personal, err)
	}

	// Opening library 7's file directly by GUID fails for restricted viewer, succeeds for owner.
	var f7 localmedia.File
	files, err := svc.ListFilesInDir(ctx, r7.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.RelPath == "m7.mkv" {
			f7 = f
		}
	}
	if f7.ID == 0 {
		t.Fatalf("m7.mkv not found in %+v", files)
	}
	if f, err := svc.OpenGUID(restrictedCtx, localmedia.GUIDFor(f7.ID)); !errors.Is(err, localmedia.ErrNotFound) {
		if f != nil {
			_ = f.Close()
		}
		t.Fatalf("restricted viewer OpenGUID(lib 7) = %v, want ErrNotFound", err)
	}
	if f, err := svc.OpenGUID(ownerCtx, localmedia.GUIDFor(f7.ID)); err != nil {
		t.Fatalf("owner OpenGUID(lib 7) = %v", err)
	} else {
		_ = f.Close()
	}
}

func TestExpandAllowedLibrariesScopesMatchKind(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	for _, name := range []string{"movie.mkv", "ep.mkv", "personal.mkv"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("video"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, svc := openSvcDB(t, localmedia.Options{
		ExpandAllowedLibraries: func(_ context.Context, allowed []core.LibraryID, matchKind string) []core.LibraryID {
			if matchKind == "movie" && slices.Contains(allowed, core.LibraryMovies) {
				return []core.LibraryID{8}
			}
			return nil
		},
	})
	root, err := svc.CreateRoot(ctx, 8, dir)
	if err != nil {
		t.Fatal(err)
	}
	add(t, svc, root.ID, "movie.mkv", 1)
	add(t, svc, root.ID, "ep.mkv", 2)
	add(t, svc, root.ID, "personal.mkv", 3)
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{
		{RelPath: "movie.mkv", Kind: "movie", Confidence: 0.95, Source: "nfo", Candidates: []localmedia.Candidate{{TMDB: 603, Kind: "movie"}}},
		{RelPath: "ep.mkv", Kind: "episode", Confidence: 0.95, Source: "nfo", Season: 1, Episodes: []int{1}, Candidates: []localmedia.Candidate{{TMDB: 1396, Kind: "episode"}}},
		{RelPath: "personal.mkv", Kind: "personal", Source: "parse+search"},
	}); err != nil {
		t.Fatal(err)
	}

	files, err := svc.ListFilesInDir(ctx, root.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]localmedia.File{}
	for _, f := range files {
		byName[f.RelPath] = f
	}

	movieViewerCtx := core.WithCatalogViewer(ctx, &core.User{ID: 2, AllowedLibraries: []core.LibraryID{core.LibraryMovies}})
	otherViewerCtx := core.WithCatalogViewer(ctx, &core.User{ID: 3, AllowedLibraries: []core.LibraryID{core.LibraryShows}})

	idMovie := localmedia.IdentityFromIDs(core.IDs{TMDB: 603}, "movie")
	idShow := localmedia.IdentityFromIDs(core.IDs{TMDB: 1396}, "episode")

	// Movie viewer gets matched movies in expanded library 8, never episodes or personal items.
	if !svc.HasLocalFile(movieViewerCtx, idMovie, -1, 0) {
		t.Fatal("movie viewer expected HasLocalFile=true via ExpandAllowedLibraries")
	}
	if rels, err := svc.LocalReleases(movieViewerCtx, idMovie, -1, 0); err != nil || len(rels) != 1 {
		t.Fatalf("movie viewer LocalReleases = %+v, %v", rels, err)
	}
	if src, err := svc.OpenSourceGUID(movieViewerCtx, byName["movie.mkv"].ReleaseGUID(), localmedia.ReleaseIDFor(byName["movie.mkv"].ReleaseGUID())); err != nil {
		t.Fatalf("movie viewer OpenSourceGUID(movie) = %v", err)
	} else {
		_ = src.Close()
	}

	if svc.HasLocalFile(movieViewerCtx, idShow, 1, 1) {
		t.Fatal("movie viewer unexpectedly saw episode via movie expansion")
	}
	if src, err := svc.OpenSourceGUID(movieViewerCtx, localmedia.GUIDFor(byName["ep.mkv"].ID), "r2"); !errors.Is(err, localmedia.ErrNotFound) {
		if src != nil {
			_ = src.Close()
		}
		t.Fatalf("movie viewer OpenSourceGUID(ep) = %v, want ErrNotFound", err)
	}
	if personal, err := svc.ListPersonal(movieViewerCtx, 0, 10, 0); err != nil || len(personal) != 0 {
		t.Fatalf("movie viewer saw personal items via expansion: %+v, %v", personal, err)
	}
	if src, err := svc.OpenSourceGUID(movieViewerCtx, localmedia.GUIDFor(byName["personal.mkv"].ID), "r3"); !errors.Is(err, localmedia.ErrNotFound) {
		if src != nil {
			_ = src.Close()
		}
		t.Fatalf("movie viewer OpenSourceGUID(personal) = %v, want ErrNotFound", err)
	}

	// Viewer without Movies access cannot see or open the movie when hook returns nil.
	if svc.HasLocalFile(otherViewerCtx, idMovie, -1, 0) {
		t.Fatal("shows-only viewer saw movie when hook did not expand")
	}
	if src, err := svc.OpenSourceGUID(otherViewerCtx, localmedia.GUIDFor(byName["movie.mkv"].ID), "r4"); !errors.Is(err, localmedia.ErrNotFound) {
		if src != nil {
			_ = src.Close()
		}
		t.Fatalf("shows-only viewer OpenSourceGUID(movie) = %v, want ErrNotFound", err)
	}
}

type stubPreviewIdentifier struct {
	fn func(relDir string, entries []localmedia.Entry) []localmedia.Proposal
}

func (s stubPreviewIdentifier) Propose(_ context.Context, _, relDir string, entries []localmedia.Entry) ([]localmedia.Proposal, error) {
	return s.fn(relDir, entries), nil
}

func TestFolderBrowserAndPreviewSecurity(t *testing.T) {
	_, svc := openSvcDB(t, localmedia.Options{})
	root := t.TempDir()
	realSub := filepath.Join(root, "SubDir")
	if err := os.MkdirAll(realSub, 0o755); err != nil {
		t.Fatal(err)
	}
	regFile := filepath.Join(root, "plain.txt")
	if err := os.WriteFile(regFile, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realSub, filepath.Join(root, "LinkToDir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(regFile, filepath.Join(root, "LinkToFile")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "does-not-exist"), filepath.Join(root, "BrokenLink")); err != nil {
		t.Fatal(err)
	}

	h := localmedia.Handler(localmedia.HandlerDeps{Service: svc})

	// Reject traversal, relative, Windows device paths, and non-directories.
	for _, bad := range []string{"relative/dir", filepath.Join(root, "..", "etc"), `\\.\PhysicalDrive0`, `\\?\C:\Windows`, regFile} {
		req := httptest.NewRequest(http.MethodGet, "/folders?path="+url.QueryEscape(bad), nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("/folders?path=%q status = %d, want 400", bad, w.Code)
		}
	}

	// Valid dir lists SubDir and LinkToDir ONLY (excludes plain.txt, LinkToFile, BrokenLink).
	req := httptest.NewRequest(http.MethodGet, "/folders?path="+url.QueryEscape(root), nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("/folders valid status = %d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Folders []struct {
			Name string `json:"name"`
		} `json:"folders"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range resp.Folders {
		names = append(names, f.Name)
	}
	if !slices.Equal(names, []string{"LinkToDir", "SubDir"}) {
		t.Fatalf("/folders returned %v, want [LinkToDir SubDir]", names)
	}

	// Preview: disc cap, root BDMV, and Arr empty candidates never counted as NeedsLook.
	discRoot := t.TempDir()
	for _, d := range []string{"BDMV", "Disc1/BDMV", "Disc2/VIDEO_TS"} {
		if err := os.MkdirAll(filepath.Join(discRoot, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var seenRels []string
	counts, err := localmedia.Preview(context.Background(), stubPreviewIdentifier{
		fn: func(_ string, entries []localmedia.Entry) []localmedia.Proposal {
			var out []localmedia.Proposal
			for _, e := range entries {
				seenRels = append(seenRels, e.RelPath)
				out = append(out, localmedia.Proposal{RelPath: e.RelPath, Kind: "movie", Source: "arr"})
			}
			return out
		},
	}, discRoot, 2)
	if err != nil {
		t.Fatal(err)
	}
	if !counts.Capped || counts.Sampled != 2 {
		t.Fatalf("Preview disc cap = %+v, want Sampled=2 Capped=true", counts)
	}
	if counts.NeedsLook != 0 {
		t.Fatalf("Preview counted Arr proposal as NeedsLook: %+v", counts)
	}
	for _, rel := range seenRels {
		if rel == "." {
			t.Fatalf("Preview emitted '.' RelPath for root BDMV: %v", seenRels)
		}
	}
}

func TestMultiEpisodeNoDuplicatesAndVersionGroups(t *testing.T) {
	ctx := context.Background()
	_, svc := openSvcDB(t, localmedia.Options{})
	root, err := svc.CreateRoot(ctx, 7, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Filename says S01E02E03: Info.Episodes must be [2, 3], NOT [2, 3, 2, 3].
	add(t, svc, root.ID, "Show/Show S01E02E03 1080p.mkv", 1)
	// Version group: 4K and 1080p copies of same movie.
	if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "Movies/Matrix 2160p.mkv", Size: 40_000, Kind: localmedia.KindVideo, Key: localmedia.FileKey{Volume: 1, Index: 2}}},
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "Movies/Matrix 1080p.mkv", Size: 10_000, Kind: localmedia.KindVideo, Key: localmedia.FileKey{Volume: 1, Index: 3}}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{
		{
			RelPath: "Show/Show S01E02E03 1080p.mkv", Kind: "episode", Confidence: 0.95, Source: "parse+search",
			Season: 1, Episodes: []int{2, 3}, Candidates: []localmedia.Candidate{{TMDB: 100, Kind: "episode"}},
		},
		{
			RelPath: "Movies/Matrix 2160p.mkv", Kind: "movie", Confidence: 0.95, Source: "tag",
			VersionGroup: "matrix", Candidates: []localmedia.Candidate{{TMDB: 603, Kind: "movie"}},
		},
		{
			RelPath: "Movies/Matrix 1080p.mkv", Kind: "movie", Confidence: 0.95, Source: "tag",
			VersionGroup: "matrix", Candidates: []localmedia.Candidate{{TMDB: 603, Kind: "movie"}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	showID := localmedia.IdentityFromIDs(core.IDs{TMDB: 100}, "episode")
	for _, ep := range []int{2, 3} {
		rels, err := svc.LocalReleases(ctx, showID, 1, ep)
		if err != nil || len(rels) != 1 {
			t.Fatalf("ep %d releases = %+v, %v", ep, rels, err)
		}
		if !slices.Equal(rels[0].Info.Episodes, []int{2, 3}) {
			t.Fatalf("ep %d Info.Episodes = %v, want [2 3]", ep, rels[0].Info.Episodes)
		}
	}

	movieID := localmedia.IdentityFromIDs(core.IDs{TMDB: 603}, "movie")
	mrels, err := svc.LocalReleases(ctx, movieID, -1, 0)
	if err != nil || len(mrels) != 2 || mrels[0].Size != 40_000 || mrels[1].Size != 10_000 {
		t.Fatalf("version group releases = %+v, %v", mrels, err)
	}

	// A single page can mix movies, episodes sharing the same file, and
	// known misses without changing release order or version identity.
	for _, viewer := range []*core.Viewer{nil, {ID: 1, AllowedLibraries: []core.LibraryID{8}}} {
		page := svc.WithReleasePage(ctx, viewer, []core.SearchRequest{
			{Type: core.TypeMovie, IDs: core.IDs{TMDB: 603}},
			{Type: core.TypeEpisode, IDs: core.IDs{TMDB: 100}, Season: 1, Episode: 2},
			{Type: core.TypeEpisode, IDs: core.IDs{TMDB: 100}, Season: 1, Episode: 3},
			{Type: core.TypeEpisode, IDs: core.IDs{TMDB: 100}, Season: 1, Episode: 4},
		})
		for _, slot := range []struct {
			id              localmedia.TitleIdentity
			season, episode int
		}{
			{movieID, -1, 0}, {showID, 1, 2}, {showID, 1, 3}, {showID, 1, 4},
		} {
			want, err := svc.LocalReleases(core.WithCatalogViewer(ctx, viewer), slot.id, slot.season, slot.episode)
			if err != nil {
				t.Fatal(err)
			}
			readCtx, stats := store.WithQueryStats(core.WithCatalogViewer(page, viewer))
			got, err := svc.LocalReleases(readCtx, slot.id, slot.season, slot.episode)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("slot %v versions = %+v (%v), want %+v", slot, got, err, want)
			}
			if stats.Queries() > 0 {
				t.Fatalf("slot %v reread the database after preparation", slot)
			}
		}
	}
}

func TestResolveNeedsLookSameTitleKeepsMembershipAndClearsStaleFields(t *testing.T) {
	ctx := context.Background()
	db, svc := openSvcDB(t, localmedia.Options{})
	root, err := svc.CreateRoot(ctx, 7, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	add(t, svc, root.ID, "m/film.mkv", 1)
	f := onlyFile(t, svc, root.ID, "m")

	cand := localmedia.Candidate{TMDB: 603, IMDB: "tt0133093", Kind: "movie"}
	if err := svc.ResolveNeedsLook(ctx, f.ID, localmedia.ManualMatch{Kind: "movie", Candidate: &cand}); err != nil {
		t.Fatal(err)
	}
	// Re-resolving to the SAME title (e.g. adding Edition) must NOT drop catalogue membership.
	if err := svc.ResolveNeedsLook(ctx, f.ID, localmedia.ManualMatch{Kind: "movie", Candidate: &cand, Edition: "Director's Cut"}); err != nil {
		t.Fatal(err)
	}
	var count int
	src := core.CatalogueSourceStorageKey(core.LocalCatalogueSource(root.LibraryID))
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM libraries_catalogue_members WHERE source_id=? AND key=?`,
		src, int64(core.MovieKey(603))).Scan(&count); err != nil || count != 1 {
		t.Fatalf("same-title ResolveNeedsLook dropped membership: count=%d err=%v", count, err)
	}

	// Resolving to ignored clears stale IDs and drops membership.
	if err := svc.ResolveNeedsLook(ctx, f.ID, localmedia.ManualMatch{Kind: "ignored"}); err != nil {
		t.Fatal(err)
	}
	got, _ := svc.GetFile(ctx, f.ID)
	if got.MatchState != localmedia.StateIgnored || got.TMDB != 0 || got.IMDB != "" || got.TitleKey != 0 {
		t.Fatalf("ResolveNeedsLook(ignored) left stale match fields: %+v", got)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM libraries_catalogue_members WHERE source_id=? AND key=?`,
		src, int64(core.MovieKey(603))).Scan(&count); err != nil || count != 0 {
		t.Fatalf("ResolveNeedsLook(ignored) kept membership: count=%d err=%v", count, err)
	}
}

func TestOpMissingIdempotentBatchYieldingAndRemoveRootPreservesDisk(t *testing.T) {
	ctx := context.Background()
	yields := 0
	_, svc := openSvcDB(t, localmedia.Options{
		BatchSize: 3,
		Yield: func(context.Context) error {
			yields++
			return nil
		},
	})
	dir := t.TempDir()
	diskFile := filepath.Join(dir, "f0.mkv")
	if err := os.WriteFile(diskFile, []byte("keep-me"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := svc.CreateRoot(ctx, 7, dir)
	if err != nil {
		t.Fatal(err)
	}

	// 10 changes with BatchSize=3 => 4 batches => 3 yields.
	changes := make([]localmedia.Change, 10)
	for i := range changes {
		changes[i] = localmedia.Change{
			Op: localmedia.OpAdded,
			Entry: localmedia.Entry{
				RelPath: "f" + strconv.Itoa(i) + ".mkv", Size: 7,
				Kind: localmedia.KindVideo, Key: localmedia.FileKey{Volume: 1, Index: uint64(i + 1)},
			},
		}
	}
	if err := svc.ApplyChanges(ctx, root.ID, changes); err != nil {
		t.Fatal(err)
	}
	if yields != 3 {
		t.Fatalf("yields = %d, want 3", yields)
	}

	// Replaying OpMissing 3 times is idempotent (strikes stays 1).
	miss := []localmedia.Change{{Op: localmedia.OpMissing, Entry: localmedia.Entry{RelPath: "f0.mkv"}}}
	for range 3 {
		if err := svc.ApplyChanges(ctx, root.ID, miss); err != nil {
			t.Fatal(err)
		}
	}
	files, _ := svc.ListFilesInDir(ctx, root.ID, "")
	if files[0].Strikes != 1 {
		t.Fatalf("replayed OpMissing incremented strikes to %d, want 1", files[0].Strikes)
	}

	// RemoveRoot removes DB rows and never touches disk.
	if err := svc.RemoveRoot(ctx, root.ID, true); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(diskFile)
	if err != nil || string(b) != "keep-me" {
		t.Fatalf("RemoveRoot touched disk file: %q, %v", string(b), err)
	}
}

func TestMemoizedLocalReleasesUsesCurrentNodeRootStatus(t *testing.T) {
	ctx := t.Context()
	db, online := openSvcDB(t, localmedia.Options{NodeID: "online-node"})
	offline, err := localmedia.New(db, localmedia.Options{NodeID: "offline-node"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	root, err := online.CreateRoot(ctx, 7, dir)
	if err != nil {
		t.Fatal(err)
	}
	rootID := strconv.FormatInt(root.ID, 10)
	legacy, err := localmedia.New(db, localmedia.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.ApplyRootStatus(ctx, localmedia.RootStatus{RootID: rootID, Reason: "offline"}); err != nil {
		t.Fatal(err)
	}
	if err := online.ApplyRootStatus(ctx, localmedia.RootStatus{RootID: rootID, Online: true}); err != nil {
		t.Fatal(err)
	}
	const name = "movie.mkv"
	addFile(t, online, root.ID, name, 100, localmedia.KindVideo)
	matchMovie(t, online, root.ID, name, localmedia.Proposal{Confidence: 1})

	// An offline node's negative result must not hide a title on an
	// online node, even when both readers use the same request memo.
	ctx = reqmemo.With(ctx)
	id := localmedia.IdentityFromIDs(core.IDs{TMDB: 603}, "movie")
	if releases, err := offline.LocalReleases(ctx, id, -1, 0); err != nil || len(releases) != 0 {
		t.Fatalf("offline node offered releases: %v, %v", releases, err)
	}
	if releases, err := online.LocalReleases(ctx, id, -1, 0); err != nil || len(releases) != 1 {
		t.Fatalf("online node did not offer its release: %v, %v", releases, err)
	}
}
