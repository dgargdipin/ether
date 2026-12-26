package localmedia_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/libraries" // registers libraries_catalogue_members
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

var testNow = time.Unix(1_700_000_000, 0).UTC()

func newSvc(t *testing.T) (*localmedia.Service, localmedia.Root) {
	t.Helper()
	db := store.OpenTest(t)
	svc, err := localmedia.New(db, localmedia.Options{
		Now:   func() time.Time { return testNow },
		Yield: func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	root, err := svc.CreateRoot(context.Background(), 7, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return svc, root
}

func add(t *testing.T, svc *localmedia.Service, rootID int64, rel string, key uint64) {
	t.Helper()
	err := svc.ApplyChanges(context.Background(), rootID, []localmedia.Change{{Op: localmedia.OpAdded,
		Entry: localmedia.Entry{RelPath: rel, Size: 100, ModTime: time.Unix(10, 0),
			Key: localmedia.FileKey{Volume: 1, Index: key}, Kind: localmedia.KindVideo}}})
	if err != nil {
		t.Fatal(err)
	}
}

func onlyFile(t *testing.T, svc *localmedia.Service, rootID int64, dir string) localmedia.File {
	t.Helper()
	files, err := svc.ListFilesInDir(context.Background(), rootID, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("dir %q: got %d files, want 1", dir, len(files))
	}
	return files[0]
}

func TestTwoStrikeMissingAndOffline(t *testing.T) {
	ctx := context.Background()
	svc, root := newSvc(t)
	add(t, svc, root.ID, "Movie (2020)/Movie.mkv", 1)

	miss := []localmedia.Change{{Op: localmedia.OpMissing, Entry: localmedia.Entry{RelPath: "Movie (2020)/Movie.mkv"}}}
	if err := svc.ApplyChanges(ctx, root.ID, miss); err != nil {
		t.Fatal(err)
	}
	f := onlyFile(t, svc, root.ID, "Movie (2020)")
	if f.Strikes != 1 || f.MissingSince.IsZero() {
		t.Fatalf("after one miss: strikes=%d missing=%v", f.Strikes, f.MissingSince)
	}

	// Root drops offline: a further miss changes nothing.
	if err := svc.ApplyRootStatus(ctx, localmedia.RootStatus{RootID: "1", Online: false, Reason: "drive offline"}); err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyChanges(ctx, root.ID, miss); err != nil {
		t.Fatal(err)
	}
	f = onlyFile(t, svc, root.ID, "Movie (2020)")
	if f.Strikes != 1 {
		t.Fatalf("offline miss recorded a strike: %d", f.Strikes)
	}

	// Struck rows leave the scanner's state.
	stateFiles, err := svc.ScanStateFiles(ctx, root.ID, "Movie (2020)")
	if err != nil || len(stateFiles) != 0 {
		t.Fatalf("struck row still in scan state: %v, %v", stateFiles, err)
	}

	// A later online scan that completes without the file reappearing
	// keeps the row during the grace period and only then confirms removal.
	if err := svc.ApplyRootStatus(ctx, localmedia.RootStatus{RootID: "1", Online: true}); err != nil {
		t.Fatal(err)
	}
	testNow = testNow.Add(time.Hour)
	if err := svc.MarkScanStarted(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.MarkScanFinished(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	if got := onlyFile(t, svc, root.ID, "Movie (2020)"); got.ID != f.ID {
		t.Fatalf("grace period changed file identity: got %d, want %d", got.ID, f.ID)
	}
	testNow = testNow.Add(24 * time.Hour)
	if err := svc.MarkScanStarted(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.MarkScanFinished(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	files, _ := svc.ListFilesInDir(ctx, root.ID, "Movie (2020)")
	if len(files) != 0 {
		t.Fatalf("confirmed removal kept the row: %v", files)
	}
}

func TestMoveKeepsManualMatchAndArrShortCircuit(t *testing.T) {
	ctx := context.Background()
	svc, root := newSvc(t)
	add(t, svc, root.ID, "old/name.mkv", 42)

	// Below the bar: needs a look, with the candidate stored.
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{{
		RelPath: "old/name.mkv", Kind: "movie", Confidence: 0.5, Source: "parse+search",
		Candidates: []localmedia.Candidate{{TMDB: 603, Title: "The Matrix", Year: 1999, Kind: "movie"}},
	}}); err != nil {
		t.Fatal(err)
	}
	items, err := svc.NeedsLook(ctx, 0, 10)
	if err != nil || len(items) != 1 || len(items[0].Candidates) != 1 {
		t.Fatalf("needs look = %v, %v", items, err)
	}
	fileID := items[0].FileID

	// Owner picks the candidate: manual match, keyed by row.
	cand := items[0].Candidates[0]
	if err := svc.ResolveNeedsLook(ctx, fileID, localmedia.ManualMatch{Kind: "movie", Candidate: &cand}); err != nil {
		t.Fatal(err)
	}

	// Moved: the row, and the manual match, survive.
	if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{{Op: localmedia.OpMoved,
		FromRelPath: "old/name.mkv",
		Entry:       localmedia.Entry{RelPath: "new/name.mkv", Size: 100, Key: localmedia.FileKey{Volume: 1, Index: 42}, Kind: localmedia.KindVideo}}}); err != nil {
		t.Fatal(err)
	}
	f, err := svc.GetFile(ctx, fileID)
	if err != nil {
		t.Fatal(err)
	}
	if f.RelPath != "new/name.mkv" || !f.Manual || f.MatchState != localmedia.StateMatched || f.TitleKey != core.MovieKey(603) {
		t.Fatalf("after move: %+v", f)
	}

	// A later proposal never overwrites the manual match.
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{{
		RelPath: "new/name.mkv", Kind: "movie", Confidence: 0.99, Source: "parse+search",
		Candidates: []localmedia.Candidate{{TMDB: 999, Kind: "movie"}},
	}}); err != nil {
		t.Fatal(err)
	}
	f, _ = svc.GetFile(ctx, fileID)
	if f.TMDB != 603 {
		t.Fatalf("proposal moved a manual match: tmdb=%d", f.TMDB)
	}

	// Arr source is authoritative at any confidence, on a fresh file.
	add(t, svc, root.ID, "arr/show.mkv", 7)
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{{
		RelPath: "arr/show.mkv", Kind: "episode", Confidence: 0, Source: "arr",
		Season: 1, Episodes: []int{2, 3},
		Candidates: []localmedia.Candidate{{TMDB: 100, Kind: "episode"}},
	}}); err != nil {
		t.Fatal(err)
	}
	af := onlyFile(t, svc, root.ID, "arr")
	if af.MatchState != localmedia.StateMatched || af.TitleKey != core.ShowKey(100) {
		t.Fatalf("arr file: %+v", af)
	}
}

func TestLocalReleasesAndOfflineFallback(t *testing.T) {
	ctx := context.Background()
	svc, root := newSvc(t)
	add(t, svc, root.ID, "The Matrix (1999)/The Matrix (1999) 2160p.mkv", 3)
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{{
		RelPath: "The Matrix (1999)/The Matrix (1999) 2160p.mkv", Kind: "movie",
		Confidence: 0.95, Source: "tag",
		Candidates: []localmedia.Candidate{{TMDB: 603, Kind: "movie"}},
	}}); err != nil {
		t.Fatal(err)
	}
	id := localmedia.IdentityFromIDs(core.IDs{TMDB: 603}, "movie")
	rels, err := svc.LocalReleases(ctx, id, -1, 0)
	if err != nil || len(rels) != 1 {
		t.Fatalf("releases = %v, %v", rels, err)
	}
	r := rels[0]
	if !r.GrantedLocalFile() || r.Protocol != "direct" || r.GUID[:11] != "local-file:" || r.Info.Height != 2160 {
		t.Fatalf("release = %+v info=%+v", r, r.Info)
	}
	if !svc.HasLocalFile(ctx, id, -1, 0) {
		t.Fatal("presence check false")
	}
	// The SearchRequest adapter agrees.
	sr := svc.ReleasesForSearch(ctx, core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{TMDB: 603}, Title: "The Matrix", Year: 1999})
	if err := svc.CheckPlaybackRelease(ctx, r); err != nil {
		t.Fatalf("online release eligibility = %v", err)
	}
	if len(sr) != 1 || sr[0].Info.Title != "The Matrix" {
		t.Fatalf("search releases = %v", sr)
	}

	// Offline root: nothing offered, playback falls back silently.
	if err := svc.ApplyRootStatus(ctx, localmedia.RootStatus{RootID: "1", Online: false, Reason: "drive offline"}); err != nil {
		t.Fatal(err)
	}
	rels, _ = svc.LocalReleases(ctx, id, -1, 0)
	if len(rels) != 0 || svc.HasLocalFile(ctx, id, -1, 0) {
		t.Fatalf("offline root still offers files: %v", rels)
	}
	if err := svc.CheckPlaybackRelease(ctx, r); !errors.Is(err, core.ErrLocalRootOffline) {
		t.Fatalf("cached release eligibility after root went offline = %v", err)
	}
	search := core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{TMDB: 603}}
	if !svc.HasOfflineFileForSearch(ctx, search) {
		t.Fatal("matched offline file unavailable as a failure reason")
	}
	restricted := core.WithCatalogViewer(ctx, &core.User{ID: 2, AllowedLibraries: []core.LibraryID{1}})
	if svc.HasOfflineFileForSearch(restricted, search) {
		t.Fatal("offline reason exposed a file outside the viewer's libraries")
	}
}

func TestReplacementRuleAndPersonalAndRemoveRoot(t *testing.T) {
	ctx := context.Background()
	svc, root := newSvc(t)
	add(t, svc, root.ID, "home/birthday.mp4", 5)
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{{
		RelPath: "home/birthday.mp4", Kind: "personal", Source: "parse+search",
	}}); err != nil {
		t.Fatal(err)
	}
	personal, err := svc.ListPersonal(ctx, 7, 10, 0)
	if err != nil || len(personal) != 1 || personal[0].Title != "birthday" || len(personal[0].FolderChain) != 1 {
		t.Fatalf("personal = %+v, %v", personal, err)
	}

	// Removing a root needs confirmation and deletes only Ether's rows.
	if err := svc.RemoveRoot(ctx, root.ID, false); !errors.Is(err, localmedia.ErrConfirmNeeded) {
		t.Fatalf("remove without confirm: %v", err)
	}
	if err := svc.RemoveRoot(ctx, root.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetRoot(ctx, root.ID); !errors.Is(err, localmedia.ErrNotFound) {
		t.Fatalf("root after remove: %v", err)
	}
}

func TestIdempotentApply(t *testing.T) {
	ctx := context.Background()
	svc, root := newSvc(t)
	ch := []localmedia.Change{{Op: localmedia.OpAdded, Entry: localmedia.Entry{
		RelPath: "a/b.mkv", Size: 5, ModTime: time.Unix(1, 0), Kind: localmedia.KindVideo,
		Key: localmedia.FileKey{Volume: 1, Index: 9}}}}
	for range 3 {
		if err := svc.ApplyChanges(ctx, root.ID, ch); err != nil {
			t.Fatal(err)
		}
	}
	files, _ := svc.ListFilesInDir(ctx, root.ID, "a")
	if len(files) != 1 {
		t.Fatalf("replayed adds made %d rows", len(files))
	}
	proposal := []localmedia.Proposal{{RelPath: "a/b.mkv", Kind: "movie", Confidence: 0.9, Source: "nfo",
		Candidates: []localmedia.Candidate{{TMDB: 1, Kind: "movie"}},
		Sidecars:   []localmedia.Sidecar{{RelPath: "a/b.en.srt", Language: "en"}}}}
	for range 2 {
		if err := svc.ApplyProposals(ctx, root.ID, proposal); err != nil {
			t.Fatal(err)
		}
	}
	sidecars, err := svc.SidecarsOf(ctx, files[0].ID)
	if err != nil || len(sidecars) != 1 {
		t.Fatalf("sidecars = %v, %v", sidecars, err)
	}
}

func TestReappearClearsStrike(t *testing.T) {
	ctx := context.Background()
	svc, root := newSvc(t)
	add(t, svc, root.ID, "d/f.mkv", 11)
	miss := []localmedia.Change{{Op: localmedia.OpMissing, Entry: localmedia.Entry{RelPath: "d/f.mkv"}}}
	if err := svc.ApplyChanges(ctx, root.ID, miss); err != nil {
		t.Fatal(err)
	}
	// It reappears at a new path with the same key: matched back, strike cleared.
	testNow = testNow.Add(time.Minute)
	if err := svc.MarkScanStarted(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{{Op: localmedia.OpAdded,
		Entry: localmedia.Entry{RelPath: "d/g.mkv", Size: 100, Key: localmedia.FileKey{Volume: 1, Index: 11}, Kind: localmedia.KindVideo}}}); err != nil {
		t.Fatal(err)
	}
	if err := svc.MarkScanFinished(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	f := onlyFile(t, svc, root.ID, "d")
	if f.RelPath != "d/g.mkv" || f.Strikes != 0 || !f.MissingSince.IsZero() {
		t.Fatalf("reappeared file: %+v", f)
	}
}

func TestPlaybackRechecksReconnectedRoot(t *testing.T) {
	for _, cached := range []bool{false, true} {
		name := "cold"
		if cached {
			name = "cached"
		}
		t.Run(name, func(t *testing.T) {
			now := testNow
			_, svc := openSvcDB(t, localmedia.Options{Now: func() time.Time { return now }})
			ctx := core.WithExplicitPlay(reqmemo.With(t.Context()))
			parent := t.TempDir()
			dir := filepath.Join(parent, "library")
			const film = "movie.mkv"
			writeRel(t, dir, film, "film")
			root, err := svc.CreateRoot(ctx, 7, dir)
			if err != nil {
				t.Fatal(err)
			}
			addFile(t, svc, root.ID, film, 4, localmedia.KindVideo)
			matchMovie(t, svc, root.ID, film, localmedia.Proposal{Confidence: 1})
			search := core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{TMDB: 603}}
			releases := svc.ReleasesForSearch(ctx, search)
			if len(releases) != 1 {
				t.Fatalf("initial releases = %v", releases)
			}
			pressPlay := func(ctx context.Context) bool {
				if cached {
					return svc.CheckPlaybackRelease(ctx, releases[0]) == nil
				}
				return svc.RecheckOfflineFileForSearch(ctx, search)
			}

			detached := filepath.Join(parent, "detached")
			if err := os.Rename(dir, detached); err != nil {
				t.Fatal(err)
			}
			if err := svc.ApplyRootStatus(ctx, localmedia.RootStatus{
				RootID: strconv.FormatInt(root.ID, 10), Reason: "drive offline",
			}); err != nil {
				t.Fatal(err)
			}
			// Seed the negative request memo in the cold path.
			ctx = core.WithExplicitPlay(reqmemo.With(t.Context()))
			if len(svc.ReleasesForSearch(ctx, search)) != 0 || pressPlay(ctx) {
				t.Fatal("disconnected root allowed playback")
			}
			if err := os.Rename(detached, dir); err != nil {
				t.Fatal(err)
			}
			if pressPlay(ctx) {
				t.Fatal("second press bypassed the root's probe rate limit")
			}

			now = now.Add(4 * time.Second)
			if !pressPlay(ctx) {
				t.Fatal("Play did not rediscover the root after reconnection")
			}
			if online := svc.ReleasesForSearch(ctx, search); len(online) != 1 || online[0].ID != releases[0].ID {
				t.Fatalf("recovered root did not yield the same release: %v", online)
			}
		})
	}
}

// One fixed statement serves any number of episodes in a page.
func TestEpisodeSidecarPage(t *testing.T) {
	ctx := context.Background()
	svc, root := newSvc(t)
	add(t, svc, root.ID, "show/s01e01.mkv", 1)
	add(t, svc, root.ID, "show/s01e02.mkv", 2)
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{
		{RelPath: "show/s01e01.mkv", Kind: "episode", Confidence: 0.95, Source: "nfo", Season: 1, Episodes: []int{1},
			Candidates: []localmedia.Candidate{{TMDB: 1396, Kind: "episode"}},
			Sidecars:   []localmedia.Sidecar{{RelPath: "show/s01e01.en.srt", Language: "en"}}},
		{RelPath: "show/s01e02.mkv", Kind: "episode", Confidence: 0.95, Source: "nfo", Season: 1, Episodes: []int{2},
			Candidates: []localmedia.Candidate{{TMDB: 1396, Kind: "episode"}},
			Sidecars:   []localmedia.Sidecar{{RelPath: "show/s01e02.fr.srt", Language: "fr"}}},
	}); err != nil {
		t.Fatal(err)
	}
	show := localmedia.IdentityFromIDs(core.IDs{TMDB: 1396}, "episode")
	targets := []localmedia.EpisodeSidecarTarget{
		{Identity: show, Season: 1, Episode: 2},
		{Identity: show, Season: 1, Episode: 3},
		{Identity: show, Season: 1, Episode: 1},
		{Identity: localmedia.IdentityFromIDs(core.IDs{TMDB: 7}, "episode"), Season: 1, Episode: 1},
	}
	page, err := svc.EpisodeSidecarPage(ctx, targets)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != len(targets) {
		t.Fatalf("page has %d targets, want %d", len(page), len(targets))
	}
	languages := func(target localmedia.EpisodeSidecarTarget) []string {
		var out []string
		for _, stream := range page[target] {
			out = append(out, stream.Language)
		}
		return out
	}
	if got := languages(targets[0]); len(got) != 1 || got[0] != "fr" {
		t.Fatalf("S01E02 sidecars = %v, want [fr]", got)
	}
	if got := languages(targets[2]); len(got) != 1 || got[0] != "en" {
		t.Fatalf("S01E01 sidecars = %v, want [en]", got)
	}
	if got := languages(targets[1]); len(got) != 0 {
		t.Fatalf("S01E03 sidecars = %v, want none", got)
	}
	if got := languages(targets[3]); len(got) != 0 {
		t.Fatalf("other show sidecars = %v, want none", got)
	}
}
