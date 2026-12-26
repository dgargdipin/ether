package localmedia_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/libraries" // registers libraries_catalogue_members
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRunnerPublishesPersonalIndexesOnUnchangedRetry(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	const library, clips = 7, 20
	for i := range clips {
		writeFile(t, dir, fmt.Sprintf("Family/VID_%03d.mp4", i), "video")
	}
	writeFile(t, dir, "The Matrix (1999).mkv", "video")
	svc, err := localmedia.New(store.OpenTest(t), localmedia.Options{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := svc.CreateRoot(ctx, library, dir)
	if err != nil {
		t.Fatal(err)
	}
	ready, promote := false, false
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{
		SettleAge: time.Millisecond,
		Searcher: identify.SearcherFunc(func(context.Context, string, int, string) ([]identify.Candidate, error) {
			if !ready {
				return nil, errors.New("metadata unavailable")
			}
			return nil, nil
		}),
		ArrForRoot: func(context.Context, localmedia.Root) (map[string]identify.ArrInfo, error) {
			if !ready {
				return nil, nil
			}
			mappings := map[string]identify.ArrInfo{
				"The Matrix (1999).mkv": {IDs: identify.IDs{TMDB: 603}, Kind: "movie"},
			}
			if promote {
				mappings["Family/VID_000.mp4"] = identify.ArrInfo{IDs: identify.IDs{TMDB: 550}, Kind: "movie"}
			}
			return mappings, nil
		},
	})
	rootID := strconv.FormatInt(root.ID, 10)
	if _, err = runner.ScanRoot(ctx, rootID); err != nil {
		t.Fatal(err)
	}
	if total, err := svc.CountPersonalItems(ctx, library); err != nil || total != 0 {
		t.Fatalf("personal items after unavailable metadata: %d, %v", total, err)
	}
	ready = true
	sum, err := runner.ScanRoot(ctx, rootID)
	if err != nil || sum.Changes != 0 {
		t.Fatalf("unchanged retry: %+v, %v", sum, err)
	}
	page, err := svc.BrowsePersonal(ctx, library, localmedia.PersonalBrowse{
		Scope: "Family", Videos: true, Limit: 1, Secondary: localmedia.PersonalSecondarySort(core.SortTitle, true),
	})
	if err != nil || page.Total != clips || len(page.Items) != 1 || page.Items[0].Title != "VID 019" {
		t.Fatalf("ranked retry page: %+v, %v", page, err)
	}
	search, err := svc.BrowsePersonal(ctx, library, localmedia.PersonalBrowse{Scope: "Family", Videos: true, Query: "019", Limit: 2})
	if err != nil || len(search.Items) != 1 || search.Items[0].FileID != page.Items[0].FileID {
		t.Fatalf("indexed retry search: %+v, %v", search, err)
	}
	files, err := svc.ListFilesInDir(ctx, root.ID, "")
	if err != nil || len(files) != 1 || files[0].MatchSource != "arr" || files[0].TitleKey != core.MovieKey(603) {
		t.Fatalf("late Arr mapping: %+v, %v", files, err)
	}
	promote = true
	sum, err = runner.ScanRoot(ctx, rootID)
	if err != nil || sum.Changes != 0 {
		t.Fatalf("unchanged Arr rematch: %+v, %v", sum, err)
	}
	if total, err := svc.CountPersonalItems(ctx, library); err != nil || total != clips-1 {
		t.Fatalf("personal items after Arr rematch: %d, %v", total, err)
	}
	search, err = svc.BrowsePersonal(ctx, library, localmedia.PersonalBrowse{Scope: "Family", Videos: true, Query: "000", Limit: 2})
	if err != nil || len(search.Items) != 0 {
		t.Fatalf("personal search retained the Arr match: %+v, %v", search, err)
	}
}

// fakeTMDB answers searches from a two-title universe and knows which
// episodes exist, so the run exercises scoring and tie-breaking, not
// the fake.
type fakeTMDB struct {
	mu     sync.Mutex
	search int
}

func (f *fakeTMDB) searches() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.search
}

func (f *fakeTMDB) Search(_ context.Context, query string, _ int, kind string) ([]identify.Candidate, error) {
	f.mu.Lock()
	f.search++
	f.mu.Unlock()
	q := strings.ToLower(query)
	var out []identify.Candidate
	if strings.Contains(q, "matrix") && kind == "movie" {
		out = append(out, identify.Candidate{IDs: identify.IDs{TMDB: 603, IMDB: "tt0133093"}, Title: "The Matrix", Year: 1999, Kind: "movie"})
	}
	if strings.Contains(q, "breaking") && kind == "tv" {
		out = append(out, identify.Candidate{IDs: identify.IDs{TMDB: 1396}, Title: "Breaking Bad", Year: 2008, Kind: "tv"})
	}
	if strings.Contains(q, "inception") && kind == "movie" {
		out = append(out, identify.Candidate{IDs: identify.IDs{TMDB: 27205}, Title: "Inception", Year: 2010, Kind: "movie"})
	}
	return out, nil
}

func (f *fakeTMDB) EpisodeExists(_ context.Context, ids identify.IDs, season, episode int) (bool, bool) {
	return ids.TMDB == 1396 && season == 1 && episode == 1, true
}

func writeFile(t *testing.T, root, rel, body string) string {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRunnerEndToEnd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	video := strings.Repeat("v", 4096)

	writeFile(t, dir, "The Matrix (1999)/The Matrix (1999).mkv", video)
	writeFile(t, dir, "The Matrix (1999)/The Matrix (1999).en.srt", "1\n00:00:00,000 --> 00:00:01,000\nhi\n")
	writeFile(t, dir, "The Matrix (1999)/Trailers/teaser.mkv", video)
	writeFile(t, dir, "Short copy/The Matrix (1999).mkv", video)
	episodePath := writeFile(t, dir, "Breaking Bad/Season 01/Breaking Bad - S01E01 - Pilot.mkv", video)
	writeFile(t, dir, "Family/beach day.mp4", video)
	writeFile(t, dir, "Odd/odd.mkv", video)
	writeFile(t, dir, "Odd/odd.nfo", `<movie><title>Inception</title></movie>`)
	writeFile(t, dir, "Odd/movie.nfo", `<movie><uniqueid type="imdb">tt1375666</uniqueid></movie>`)
	writeFile(t, dir, "arr.mkv", video)

	now := time.Unix(1_700_000_000, 0).UTC()
	db := store.OpenTest(t)
	svc, err := localmedia.New(db, localmedia.Options{
		Now:   func() time.Time { return now },
		Yield: func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	root, err := svc.CreateRoot(ctx, 7, dir)
	if err != nil {
		t.Fatal(err)
	}

	fake := &fakeTMDB{}
	var materialized []localmedia.MatchedTitle
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{
		Searcher:       fake,
		EpisodeChecker: fake.EpisodeExists,
		SettleAge:      time.Millisecond,
		ExpectedRuntime: func(context.Context, localmedia.Proposal) time.Duration {
			return 90 * time.Minute
		},
		ProbeFile: func(_ context.Context, path string) (localmedia.Probe, error) {
			duration := 90 * time.Minute
			if strings.Contains(path, "Short copy") || filepath.Base(path) == "arr.mkv" {
				duration = 30 * time.Second
			}
			return localmedia.NewProbe(core.MediaInfo{Duration: duration}), nil
		},
		ArrForRoot: func(context.Context, localmedia.Root) (map[string]identify.ArrInfo, error) {
			return map[string]identify.ArrInfo{
				"arr.mkv": {IDs: identify.IDs{TMDB: 603}, Kind: "movie"},
			}, nil
		},
		ResolveNFO: func(_ context.Context, ids identify.IDs, kind string) int64 {
			if ids.IMDB == "tt1375666" && kind == "movie" {
				return 27205
			}
			return 0
		},
		Materialize: func(_ context.Context, titles []localmedia.MatchedTitle) {
			materialized = append(materialized, titles...)
		},
	})
	rootID := strconv.FormatInt(root.ID, 10)
	sum, err := runner.ScanRoot(ctx, rootID)
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Status.Online || sum.Changes == 0 {
		t.Fatalf("first scan: %+v", sum)
	}

	find := func(dirRel, suffix string) localmedia.File {
		t.Helper()
		files, err := svc.ListFilesInDir(ctx, root.ID, dirRel)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if strings.HasSuffix(f.RelPath, suffix) {
				full, err := svc.GetFile(ctx, f.ID)
				if err != nil {
					t.Fatal(err)
				}
				return full
			}
		}
		t.Fatalf("no file ending %q in %q (have %v)", suffix, dirRel, files)
		return localmedia.File{}
	}

	movie := find("The Matrix (1999)", ".mkv")
	if movie.MatchState != localmedia.StateMatched || movie.TMDB != 603 || movie.TitleKey != core.MovieKey(603) {
		t.Fatalf("movie: %+v", movie)
	}
	sidecars, err := svc.SidecarsOf(ctx, movie.ID)
	if err != nil || len(sidecars) != 1 || sidecars[0].Language != "en" {
		t.Fatalf("sidecars: %+v, %v", sidecars, err)
	}

	episode := find("Breaking Bad/Season 01", ".mkv")
	if episode.MatchState != localmedia.StateMatched || episode.TMDB != 1396 ||
		len(episode.Episodes) != 1 || episode.Episodes[0].Season != 1 || episode.Episodes[0].Episode != 1 {
		t.Fatalf("episode: %+v", episode)
	}

	extra := find("The Matrix (1999)/Trailers", ".mkv")
	if extra.MatchKind != "extra" || extra.ExtraOf != "The Matrix (1999)" || extra.MatchState == localmedia.StateNeedsLook {
		t.Fatalf("extra: %+v", extra)
	}

	nfo := find("Odd", "odd.mkv")
	if nfo.MatchState != localmedia.StateMatched || nfo.MatchSource != "nfo" || nfo.TMDB != 27205 {
		t.Fatalf("nfo movie: %+v", nfo)
	}

	arr := find("", "arr.mkv")
	if arr.MatchState != localmedia.StateMatched || arr.MatchSource != "arr" || arr.TMDB != 603 {
		t.Fatalf("arr file: %+v", arr)
	}

	personal, err := svc.ListPersonal(ctx, 7, 10, 0)
	if err != nil || len(personal) != 1 || personal[0].RelPath != "Family/beach day.mp4" {
		t.Fatalf("personal: %+v, %v", personal, err)
	}
	short := find("Short copy", ".mkv")
	if items, err := svc.NeedsLook(ctx, 7, 10); err != nil || len(items) != 1 || items[0].FileID != short.ID ||
		len(items[0].Candidates) == 0 || items[0].Candidates[0].TMDB != 603 {
		t.Fatalf("needs look: %+v, %v", items, err)
	}

	// Matched titles were handed to the catalogue materialiser, and
	// the library's catalogue membership carries their keys.
	wantMat := map[localmedia.MatchedTitle]bool{
		{TMDB: 603, Kind: "movie", Season: -1}:   true,
		{TMDB: 1396, Kind: "episode", Season: 1}: true,
		{TMDB: 27205, Kind: "movie", Season: -1}: true,
	}
	for _, m := range materialized {
		delete(wantMat, m)
	}
	if len(wantMat) != 0 {
		t.Fatalf("materialized %v, still missing %v", materialized, wantMat)
	}
	var memberCount int
	src := core.CatalogueSourceStorageKey(core.LocalCatalogueSource(7))
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM libraries_catalogue_members WHERE source_id=? AND key IN (?,?,?)`,
		src, int64(core.MovieKey(603)), int64(core.ShowKey(1396)), int64(core.MovieKey(27205))).Scan(&memberCount); err != nil {
		t.Fatal(err)
	}
	if memberCount != 3 {
		t.Fatalf("catalogue members: %d", memberCount)
	}

	// Playback offers the files.
	movieID := localmedia.IdentityFromIDs(core.IDs{TMDB: 603}, "movie")
	if rels, err := svc.LocalReleases(ctx, movieID, -1, 0); err != nil || len(rels) != 2 { // own file + Arr copy
		t.Fatalf("movie releases: %d, %v", len(rels), err)
	}
	showID := localmedia.IdentityFromIDs(core.IDs{TMDB: 1396}, "episode")
	if rels, err := svc.LocalReleases(ctx, showID, 1, 1); err != nil || len(rels) != 1 {
		t.Fatalf("episode releases: %d, %v", len(rels), err)
	}

	// Simulate a saved match from before duration checks. A full scan
	// reviews the existing identity without looking up a new match.
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{{
		RelPath: short.RelPath, Kind: "movie", Source: "parse+search", Confidence: 1,
		Candidates: []localmedia.Candidate{{TMDB: 603, Kind: "movie"}},
	}}); err != nil {
		t.Fatal(err)
	}
	if restored := find("Short copy", ".mkv"); restored.MatchState != localmedia.StateMatched {
		t.Fatalf("saved match: %+v", restored)
	}

	// A rescan of an unchanged tree does no filename matching or searches.
	searches := fake.searches()
	now = now.Add(time.Hour)
	sum, err = runner.ScanRoot(ctx, rootID)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Changes != 0 || fake.searches() != searches {
		t.Fatalf("unchanged rescan: changes=%d searches %d -> %d", sum.Changes, searches, fake.searches())
	}

	if reviewed := find("Short copy", ".mkv"); reviewed.MatchState != localmedia.StateNeedsLook {
		t.Fatalf("saved short match after review: %+v", reviewed)
	}
	if rels, err := svc.LocalReleases(ctx, movieID, -1, 0); err != nil || len(rels) != 2 {
		t.Fatalf("movie releases after review: %d, %v", len(rels), err)
	}

	// Delete the episode: one scan strikes it, then a complete walk after the grace period confirms removal.
	if err := os.Remove(episodePath); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	if _, err := runner.ScanRoot(ctx, rootID); err != nil {
		t.Fatal(err)
	}
	struck := find("Breaking Bad/Season 01", ".mkv")
	if struck.Strikes != 1 || struck.MissingSince.IsZero() {
		t.Fatalf("after delete scan: %+v", struck)
	}
	if rels, _ := svc.LocalReleases(ctx, showID, 1, 1); len(rels) != 0 {
		t.Fatalf("struck file still offered: %v", rels)
	}
	now = now.Add(25 * time.Hour)
	if _, err := runner.ScanRoot(ctx, rootID); err != nil {
		t.Fatal(err)
	}
	if files, err := svc.ListFilesInDir(ctx, root.ID, "Breaking Bad/Season 01"); err != nil || len(files) != 0 {
		t.Fatalf("after confirm scan: %v, %v", files, err)
	}

	// Root offline: nothing is removed, nothing is offered.
	gone := dir + "-gone"
	if err := os.Rename(dir, gone); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	sum, err = runner.ScanRoot(ctx, rootID)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Status.Online {
		t.Fatalf("offline scan reported online: %+v", sum)
	}
	if files, err := svc.ListFilesInDir(ctx, root.ID, "The Matrix (1999)"); err != nil || len(files) == 0 {
		t.Fatalf("offline root lost rows: %v, %v", files, err)
	}
	if rels, _ := svc.LocalReleases(ctx, movieID, -1, 0); len(rels) != 0 {
		t.Fatalf("offline root still offers files: %v", rels)
	}
	if err := os.Rename(gone, dir); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	if _, err := runner.ScanRoot(ctx, rootID); err != nil {
		t.Fatal(err)
	}
	if rels, _ := svc.LocalReleases(ctx, movieID, -1, 0); len(rels) != 2 {
		t.Fatalf("back online, releases: %d", len(rels))
	}
}

func TestImportedMatchesUTF8FolderAndEpisodeSeasonMaterialization(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	svc, err := localmedia.New(db, localmedia.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeFile(t, dir, "Amélie (2001)/film.mkv", "video-bytes")
	writeFile(t, dir, "Café Show/Season 02/episode.S02E05.mkv", "ep-bytes")

	root, err := svc.CreateRoot(ctx, 7, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ImportMatch(ctx, localmedia.ImportedMatch{
		RootID: root.ID, Dir: "Amélie (2001)", TMDB: 194, Kind: "movie",
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.ImportMatch(ctx, localmedia.ImportedMatch{
		RootID: root.ID, Dir: "Café Show", TMDB: 555, Kind: "episode",
	}); err != nil {
		t.Fatal(err)
	}

	var materialized []localmedia.MatchedTitle
	var scanFinishedRoots []int64
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{
		SettleAge: time.Millisecond,
		Materialize: func(_ context.Context, titles []localmedia.MatchedTitle) {
			materialized = append(materialized, titles...)
		},
		OnScanFinished: func(_ context.Context, r localmedia.Root) {
			scanFinishedRoots = append(scanFinishedRoots, r.ID)
		},
	})
	if _, err := runner.ScanRoot(ctx, strconv.FormatInt(root.ID, 10)); err != nil {
		t.Fatal(err)
	}

	movieRels, err := svc.LocalReleases(ctx, localmedia.IdentityFromIDs(core.IDs{TMDB: 194}, "movie"), -1, 0)
	if err != nil || len(movieRels) != 1 {
		t.Fatalf("non-ASCII imported movie match missed: %+v %v", movieRels, err)
	}
	epRels, err := svc.LocalReleases(ctx, localmedia.IdentityFromIDs(core.IDs{TMDB: 555}, "episode"), 2, 5)
	if err != nil || len(epRels) != 1 {
		t.Fatalf("non-ASCII imported episode match missed: %+v %v", epRels, err)
	}
	wantEp := localmedia.MatchedTitle{TMDB: 555, Kind: "episode", Season: 2}
	foundSeason := false
	for _, mt := range materialized {
		if mt == wantEp {
			foundSeason = true
		}
	}
	if !foundSeason {
		t.Fatalf("imported episode did not materialize season 2: %+v", materialized)
	}
	if len(scanFinishedRoots) != 1 || scanFinishedRoots[0] != root.ID {
		t.Fatalf("OnScanFinished roots = %v, want [%d]", scanFinishedRoots, root.ID)
	}
}

func TestManualMatchProbeStartsOnPlay(t *testing.T) {
	ctx := context.Background()
	_, svc := openSvcDB(t, localmedia.Options{})
	root, err := svc.CreateRoot(ctx, 7, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeRel(t, root.Path, "m/film.mkv", "film")
	add(t, svc, root.ID, "m/film.mkv", 1)
	file := onlyFile(t, svc, root.ID, "m")
	played := make(chan struct{})
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{
		ProbeFile: func(context.Context, string) (localmedia.Probe, error) {
			return localmedia.NewProbe(core.MediaInfo{Duration: time.Hour}), nil
		},
		OnPlayed: func(context.Context, localmedia.File, core.EpisodeNumber) {
			close(played)
		},
	})
	t.Cleanup(runner.Close)
	match := localmedia.ManualMatch{Kind: "movie", Candidate: &localmedia.Candidate{TMDB: 603}}
	if err := svc.ResolveNeedsLook(ctx, file.ID, match); err != nil {
		t.Fatal(err)
	}
	saved, err := svc.GetFile(ctx, file.ID)
	if err != nil || !saved.Manual || saved.TitleKey != core.MovieKey(603) || saved.Probe != "" {
		t.Fatalf("manual match did not save independently of the probe: %+v, %v", saved, err)
	}
	runner.NotifyPlayed(file.ID)
	select {
	case <-played:
	case <-time.After(10 * time.Second):
		t.Fatal("playback analysis did not finish the played file")
	}
	if probe, ok, err := svc.FileProbe(ctx, file.ID); err != nil || !ok || probe.Info.Duration != time.Hour {
		t.Fatalf("played file probe: %+v, %v, %v", probe, ok, err)
	}
}

func TestLazyProbeFailureBeforeRootLifecycle(t *testing.T) {
	ctx := t.Context()
	_, svc := openSvcDB(t, localmedia.Options{})
	root, err := svc.CreateRoot(ctx, 7, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeRel(t, root.Path, "m/film.mkv", "film")
	add(t, svc, root.ID, "m/film.mkv", 1)
	file := onlyFile(t, svc, root.ID, "m")
	var calls int
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{
		ProbeFile: func(context.Context, string) (localmedia.Probe, error) {
			calls++
			return localmedia.Probe{}, errors.New("cannot probe file")
		},
	})
	t.Cleanup(runner.Close)
	for range 2 {
		if err := runner.EnsureProbed(ctx, file.ID); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("failed probe should be recorded, got %d attempts", calls)
	}
}

func TestRunnerCopyThenRemoveKeepsOwnerMatchAndRelease(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Now().Add(time.Hour)
	svc, err := localmedia.New(store.OpenTest(t), localmedia.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	root, err := svc.CreateRoot(ctx, 7, dir)
	if err != nil {
		t.Fatal(err)
	}
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{
		Clock: func() time.Time { return now },
		ProbeFile: func(context.Context, string) (localmedia.Probe, error) {
			return localmedia.NewProbe(core.MediaInfo{Duration: time.Hour}), nil
		},
	})
	rootID := strconv.FormatInt(root.ID, 10)
	writeFile(t, dir, "Before/Recording.mkv", "unique recording")
	if _, err := runner.ScanRoot(ctx, rootID); err != nil {
		t.Fatal(err)
	}
	before := onlyFile(t, svc, root.ID, "Before")
	match := localmedia.ManualMatch{Kind: "movie", Candidate: &localmedia.Candidate{TMDB: 603, Kind: "movie"}, Edition: "Director's cut"}
	if err := svc.ResolveNeedsLook(ctx, before.ID, match); err != nil {
		t.Fatal(err)
	}
	before = onlyFile(t, svc, root.ID, "Before")
	writeFile(t, dir, "After/New name.mkv", "unique recording")
	if err := os.Remove(filepath.Join(dir, "Before", "Recording.mkv")); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.ScanRoot(ctx, rootID); err != nil {
		t.Fatal(err)
	}
	after := onlyFile(t, svc, root.ID, "After")
	if after.ID != before.ID || !after.Manual || after.TMDB != 603 || after.Edition != match.Edition ||
		before.Probe == "" || after.Probe != before.Probe || after.ReleaseGUID() != before.ReleaseGUID() {
		t.Fatalf("rescan changed the recording or its metadata: before=%+v after=%+v", before, after)
	}
}
