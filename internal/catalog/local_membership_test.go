package catalog

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestLocalLibraryBrowseIgnoresStreamedAdmission(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	hide := func(scope, language string) core.LibraryExclusion {
		value, _ := json.Marshal(language)
		return core.LibraryExclusion{Action: "hide", Scope: scope, MediaType: "movie", Match: "all",
			Rules: []core.CollectionRule{{Field: "language", Op: "is", Value: value}}}
	}
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	c, err := New(db, nil, config.Catalog{ReleaseMode: config.ModeDigital}, nil, WithNow(func() time.Time { return now }), WithLibraryPolicies(LibraryPolicies{
		MovieRules: []core.LibraryExclusion{hide(core.VisibilityDiscovery, "fr"), hide(core.VisibilityEverywhere, "ja")},
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	const libraryID = core.LibraryID(37)
	source := core.LocalCatalogueSource(libraryID)
	unknown, future, adult, everywhere, elsewhere := core.MovieKey(101), core.MovieKey(102), core.MovieKey(103), core.MovieKey(104), core.MovieKey(105)
	show := core.ShowKey(106)
	cinema := core.MovieKey(107)
	for _, title := range []core.Title{
		{Key: unknown, Type: core.TypeMovie, Title: "No date, language or poster", Year: 1913},
		{Key: future, Type: core.TypeMovie, Title: "Owned future release", Released: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC), Language: "fr"},
		{Key: cinema, Type: core.TypeMovie, Title: "Cinema release with no home date", Released: now.AddDate(0, 0, -1)},
		{Key: adult, Type: core.TypeMovie, Title: "Adult title", Adult: true},
		{Key: everywhere, Type: core.TypeMovie, Title: "Hidden everywhere", Language: "ja"},
		{Key: elsewhere, Type: core.TypeMovie, Title: "Outside this library"},
		{Key: show, Type: core.TypeShow, Title: "Undated local series"},
	} {
		if err := c.UpsertTitle(ctx, title, false); err != nil {
			t.Fatal(err)
		}
		if title.Key != elsewhere {
			if _, err := db.ExecContext(ctx, `INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?)`, source, title.Key); err != nil {
				t.Fatal(err)
			}
		}
	}
	f := core.Filter{Type: core.TypeMovie, CatalogueSources: []string{source}}
	c.ClearTitleSnapshots()
	// Cached titles still have to pass the scoped membership and policy query.
	c.PreloadStored(ctx, []core.RatingKey{unknown, adult, everywhere, elsewhere, show})
	readCtx, stats := store.WithQueryStats(ctx)
	items, err := c.LocalLibraryTitles(readCtx, f, []core.RatingKey{unknown, future, cinema, adult, everywhere, elsewhere, show})
	if err != nil || len(items) != 3 || items[unknown].Key != unknown || items[future].Key != future || items[cinema].Key != cinema {
		t.Fatalf("local library hydration: titles=%v err=%v", items, err)
	}
	var payloadQueries, payloadRows int64
	for _, stmt := range stats.Statements() {
		if strings.Contains(stmt.SQL, "detail_at FROM catalog_titles WHERE key IN") {
			payloadQueries += stmt.Count
			payloadRows += stmt.Rows
		}
	}
	if payloadQueries != 1 || payloadRows != 2 {
		t.Fatalf("local library hydration read %d title rows in %d batches, want two cold rows in one batch", payloadRows, payloadQueries)
	}
	admitted := []core.RatingKey{unknown, future, cinema}
	warmCtx, warmStats := store.WithQueryStats(ctx)
	items, err = c.CachedAdmittedLocalTitles(warmCtx, admitted)
	if err != nil || len(items) != len(admitted) || warmStats.Queries() != 0 {
		t.Fatalf("warm rank hydration: titles=%v queries=%d err=%v", items, warmStats.Queries(), err)
	}
	streamed, err := c.CachedGetMany(ctx, admitted)
	if err != nil || len(streamed) != 0 {
		t.Fatalf("streamed hydration admitted locally available titles: titles=%v err=%v", streamed, err)
	}
	for _, sort := range []core.SortOrder{core.SortTitle, core.SortReleased, core.SortPopularity} {
		page, err := c.Browse(ctx, core.BrowseQuery{Filter: f, Sort: sort, Limit: 10})
		if err != nil || !page.TotalExact || page.Total != 3 || len(page.Items) != 3 {
			t.Fatalf("local browse (%s): page=%+v err=%v", sort, page, err)
		}
	}
	t.Run("bounded union", func(t *testing.T) {
		request := core.WithBoundedItemTotals(ctx)
		filters := []core.Filter{{Type: core.TypeMovie}, f}
		q := core.BrowseQuery{Sort: core.SortKey, Limit: 2}
		page, err := c.BrowseTitleUnion(request, q, filters)
		if err != nil || !page.TotalExact || page.Total != 3 || len(page.Items) != 2 ||
			page.Items[0].Key != unknown || page.Items[1].Key != future {
			t.Fatalf("first union page: page=%+v err=%v", page, err)
		}
		q.Offset = 2
		page, err = c.BrowseTitleUnion(request, q, filters)
		if err != nil || !page.TotalExact || page.Total != 3 || len(page.Items) != 1 || page.Items[0].Key != cinema {
			t.Fatalf("second union page: page=%+v err=%v", page, err)
		}
	})
	t.Run("membership SQL", func(t *testing.T) {
		const members = " FROM libraries_catalogue_members lcm WHERE lcm.source_id IN (?)"
		listing := "t.key IN (SELECT lcm.key" + members + ")"
		filmography := listing
		if store.DialectOf(db) == store.Postgres {
			listing = "t.key = ANY(ARRAY(SELECT lcm.key" + members + " ORDER BY lcm.key))"
			filmography = "EXISTS (SELECT 1" + members + " AND lcm.key=t.key LIMIT 1 OFFSET 0)"
		}
		for _, tc := range []struct {
			filter core.Filter
			want   string
		}{
			{f, listing},
			{core.Filter{Type: f.Type, CatalogueSources: f.CatalogueSources, Person: 1}, filmography},
		} {
			where, _, err := c.browseWhere(ctx, tc.filter)
			if err != nil || !strings.Contains(where, tc.want) {
				t.Fatalf("person=%d: membership SQL missing %q in %q, err=%v", tc.filter.Person, tc.want, where, err)
			}
		}
	})
	year := f
	year.YearFrom, year.YearTo, year.LocalOnly = 1913, 1913, true
	page, err := c.Browse(ctx, core.BrowseQuery{Filter: year, Sort: core.SortTitle, Limit: 10, NoTotal: true})
	if err != nil || len(page.Items) != 1 || page.Items[0].Key != unknown {
		t.Fatalf("local year with no browsable catalogue titles: page=%+v err=%v", page, err)
	}
	parents, err := c.ResolveShowParents(core.WithLibraryVisibilityScope(ctx, f), []core.RatingKey{show})
	if err != nil || parents[show].Key != show {
		t.Fatalf("undated local parent: parents=%+v err=%v", parents, err)
	}
}

func TestLocalFoldersCatalogueMembership(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	c, err := New(db, nil, config.Catalog{ReleaseMode: config.ModeDigital}, nil)
	if err != nil {
		t.Fatal(err)
	}

	var changed atomic.Int32
	lm, err := localmedia.New(db, localmedia.Options{
		OnMembershipChanged: func(core.LibraryID) {
			changed.Add(1)
			c.CatalogueSourcesChanged()
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	future := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	matchedMovie, otherMovie := core.MovieKey(101), core.MovieKey(102)
	show := core.ShowKey(201)
	season1, season2 := core.SeasonKey(201, 1), core.SeasonKey(201, 2)
	ep1, ep2 := core.EpisodeKey(201, 1, 1), core.EpisodeKey(201, 2, 1)
	for _, title := range []core.Title{
		{Key: matchedMovie, Type: core.TypeMovie, Title: "Local Movie", Released: future, Year: 2024},
		{Key: otherMovie, Type: core.TypeMovie, Title: "Remote Movie", Released: future, Year: 2024},
		{Key: show, Type: core.TypeShow, Title: "Local Show", Released: future, Year: 2023},
		{Key: season1, Type: core.TypeSeason, ShowKey: show, Season: 1, Title: "Season 1", Released: future},
		{Key: season2, Type: core.TypeSeason, ShowKey: show, Season: 2, Title: "Season 2", Released: future},
		{Key: ep1, Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: 1, Title: "Pilot", Released: future},
		{Key: ep2, Type: core.TypeEpisode, ShowKey: show, Season: 2, Episode: 1, Title: "Premiere", Released: future},
	} {
		if err := c.UpsertTitle(ctx, title, false); err != nil {
			t.Fatal(err)
		}
	}

	const libID = core.LibraryID(7)
	if _, err := db.ExecContext(ctx,
		`INSERT INTO libraries(id, key, name, source, media_type, created_at, updated_at)
		 VALUES(?, 'home-media', 'Home Media', 'local-folders', '', 1, 1)`,
		int64(libID)); err != nil {
		t.Fatal(err)
	}

	rootDir := t.TempDir()
	root, err := lm.CreateRoot(ctx, libID, rootDir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_700_000_000, 0).UTC()
	changes := []localmedia.Change{
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "Movies/Local Movie (2024).mkv", Size: 1024, ModTime: now, Kind: localmedia.KindVideo}},
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "TV/Local Show/S02E01.mkv", Size: 2048, ModTime: now, Kind: localmedia.KindVideo}},
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "Family/2019/Birthday.mp4", Size: 512, ModTime: now, Kind: localmedia.KindVideo}},
	}
	if err := lm.ApplyChanges(ctx, root.ID, changes); err != nil {
		t.Fatal(err)
	}
	proposals := []localmedia.Proposal{
		{
			RelPath:    "Movies/Local Movie (2024).mkv",
			Kind:       "movie",
			Candidates: []localmedia.Candidate{{TMDB: 101, Kind: "movie", Title: "Local Movie", Year: 2024, Score: 0.99}},
			Confidence: 0.99,
			Source:     "parse+search",
		},
		{
			RelPath:    "TV/Local Show/S02E01.mkv",
			Kind:       "episode",
			Candidates: []localmedia.Candidate{{TMDB: 201, Kind: "episode", Title: "Local Show", Year: 2023, Score: 0.99}},
			Confidence: 0.99,
			Source:     "parse+search",
			Season:     2,
			Episodes:   []int{1},
		},
		{
			RelPath:      "Family/2019/Birthday.mp4",
			Kind:         "personal",
			Source:       "personal",
			PersonalPath: []string{"Family", "2019"},
		},
	}
	if err := lm.ApplyProposals(ctx, root.ID, proposals); err != nil {
		t.Fatal(err)
	}
	if changed.Load() == 0 {
		t.Fatalf("expected OnMembershipChanged callback after ApplyProposals")
	}

	source := core.LocalCatalogueSource(libID)
	for _, tc := range []struct {
		kind core.MediaType
		keys []core.RatingKey
	}{
		{core.TypeSeason, []core.RatingKey{season1, season2}},
		{core.TypeEpisode, []core.RatingKey{ep1, ep2}},
	} {
		members, err := c.TitlesInFilter(ctx, core.Filter{Type: tc.kind, CatalogueSources: []string{source}}, tc.keys)
		if err != nil || len(members) != 1 || !members[tc.keys[1]] {
			t.Fatalf("%s direct membership: %+v, err=%v", tc.kind, members, err)
		}
	}
	for _, tc := range []struct {
		name string
		kind core.MediaType
		want []core.RatingKey
	}{
		{"movie", core.TypeMovie, []core.RatingKey{matchedMovie}},
		{"show", core.TypeShow, []core.RatingKey{show}},
		{"season", core.TypeSeason, []core.RatingKey{season2}},
		{"episode", core.TypeEpisode, []core.RatingKey{ep2}},
		{"mixed", "", []core.RatingKey{matchedMovie, show}},
	} {
		f := core.Filter{
			Type:              tc.kind,
			CatalogueSources:  []string{source},
			GatePolicy:        "no evidence",
			MovieGateCutoff:   1,
			ShowGateCutoff:    1,
			EpisodeGateCutoff: 1,
		}
		page, err := c.Browse(ctx, core.BrowseQuery{Filter: f, Sort: core.SortKey, Limit: 10})
		if err != nil {
			t.Fatalf("%s browse: %v", tc.name, err)
		}
		if page.Total != len(tc.want) || len(page.Items) != len(tc.want) {
			t.Fatalf("%s browse: got total=%d len=%d, want %d (%+v)", tc.name, page.Total, len(page.Items), len(tc.want), page.Items)
		}
		for i, k := range tc.want {
			if page.Items[i].Key != k {
				t.Fatalf("%s browse[%d]: got %v, want %v", tc.name, i, page.Items[i].Key, k)
			}
		}
	}

	// ArrChildren / CountStoredEpisodes / ArrLibraryDownloaded / VisibleForViewerContext
	seasons, err := c.ArrChildren(ctx, core.Title{Key: show, Type: core.TypeShow}, false, []string{source})
	if err != nil || len(seasons) != 1 || seasons[0].Key != season2 {
		t.Fatalf("ArrChildren seasons: %+v err=%v", seasons, err)
	}
	eps, err := c.ArrChildren(ctx, core.Title{Key: season2, Type: core.TypeSeason, ShowKey: show, Season: 2}, false, []string{source})
	if err != nil || len(eps) != 1 || eps[0].Key != ep2 {
		t.Fatalf("ArrChildren episodes: %+v err=%v", eps, err)
	}
	if !c.ArrLibraryDownloaded(ctx, matchedMovie) || !c.ArrLibraryDownloaded(ctx, ep2) || c.ArrLibraryDownloaded(ctx, ep1) || c.ArrLibraryDownloaded(ctx, otherMovie) {
		t.Fatalf("ArrLibraryDownloaded mismatch")
	}

	movieTitle, err := c.Get(ctx, matchedMovie)
	if err != nil || !c.VisibleForViewerContext(ctx, nil, movieTitle) {
		t.Fatalf("expected matched local movie visible in ModeDigital: title=%+v err=%v", movieTitle, err)
	}
	allowedViewer := &core.User{ID: 99, AllowedLibraries: []core.LibraryID{libID}}
	deniedViewer := &core.User{ID: 99, AllowedLibraries: []core.LibraryID{999}}
	if !c.VisibleForViewerContext(ctx, allowedViewer, movieTitle) {
		t.Fatalf("expected allowed viewer to see matched local movie")
	}
	if c.VisibleForViewerContext(ctx, deniedViewer, movieTitle) {
		t.Fatalf("expected viewer without local library access not to see future unreleased movie")
	}

	if err := c.RefreshLibraryMembership(ctx, source); err != nil {
		t.Fatal(err)
	}
	_, _, matchFn := c.bindLibraryMembership(libID, "is")
	if !matchFn(ctx, movieTitle) {
		t.Fatalf("expected bindLibraryMembership matchFn true for matched local movie")
	}

	// Unmatching invalidates browse cache immediately via OnMembershipChanged.
	movieFiles, err := lm.ListFilesInDir(ctx, root.ID, "Movies")
	if err != nil || len(movieFiles) != 1 {
		t.Fatalf("ListFilesInDir: %+v err=%v", movieFiles, err)
	}
	if err := lm.Unmatch(ctx, movieFiles[0].ID); err != nil {
		t.Fatal(err)
	}
	page, err := c.Browse(ctx, core.BrowseQuery{
		Filter: core.Filter{Type: core.TypeMovie, CatalogueSources: []string{source}},
		Limit:  10,
	})
	if err != nil || page.Total != 0 || len(page.Items) != 0 {
		t.Fatalf("after Unmatch: page=%+v err=%v (root=%s)", page, err, filepath.Base(rootDir))
	}
}
