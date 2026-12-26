package experience

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/store"
)

type lastViewedShelfPluginLibs struct {
	fakePluginLibraries
	pres       PluginPresentation
	lastQuery  frontend.ItemQuery
	emptyWhen  func(q frontend.ItemQuery) bool
	itemsByLvl map[string][]core.Title
}

func (f *lastViewedShelfPluginLibs) Presentation(_ context.Context, _ core.Library) (PluginPresentation, bool) {
	return f.pres, true
}

func (f *lastViewedShelfPluginLibs) FacetBuckets(context.Context, core.Library, string) ([]frontend.FacetBucket, error) {
	return nil, nil
}

func (f *lastViewedShelfPluginLibs) FacetCollections(context.Context, core.Library, string, string, string, int, int) (frontend.FacetCollectionPage, error) {
	return frontend.FacetCollectionPage{}, nil
}

func (f *lastViewedShelfPluginLibs) FacetPeople(context.Context, core.Library, string, string, string, int, int) (PluginFacetPeoplePage, error) {
	return PluginFacetPeoplePage{}, nil
}

func (f *lastViewedShelfPluginLibs) Browse(_ context.Context, _ core.Library, q frontend.ItemQuery, _ string, _ int) (PluginBrowsePage, error) {
	f.lastQuery = q
	if f.emptyWhen != nil && f.emptyWhen(q) {
		return PluginBrowsePage{Items: []core.Title{}}, nil
	}
	items := f.itemsByLvl[q.Level]
	return PluginBrowsePage{Items: items, Total: len(items), TotalExact: true}, nil
}

func TestDeclaredLastViewedShelfRequiresViewerHistoryAndHidesWhenEmpty(t *testing.T) {
	ctx := context.Background()
	lib := core.Library{
		ID:        88,
		Key:       "plugin:community.music:music",
		Name:      "Music",
		Source:    core.LibraryPlugin,
		PluginID:  "community.music",
		KindKey:   "music",
		MediaType: core.TypeShow,
	}
	album := core.Title{
		Key:        core.PluginKey(501),
		LibraryID:  88,
		Type:       core.TypeSeason,
		Title:      "Kind of Blue",
		MediaClass: core.MediaClassMusic,
		MediaRole:  core.MediaRoleAlbum,
	}
	var seenHistoryRule bool
	plug := &lastViewedShelfPluginLibs{
		fakePluginLibraries: fakePluginLibraries{
			libs: []core.Library{lib},
		},
		pres: PluginPresentation{
			Media: core.MediaClassMusic,
			Card:  "square",
			Shelves: []PluginShelf{
				{Key: "recent", Label: "Jump back in", Level: "album", Sort: core.SortLastViewed, Direction: "desc"},
			},
		},
		itemsByLvl: map[string][]core.Title{"album": {album}},
		emptyWhen: func(q frontend.ItemQuery) bool {
			for _, g := range q.Filter.TabRules {
				for _, r := range g.Rules {
					if r.Field == "viewer" && r.Op == "is" {
						var v map[string]any
						if json.Unmarshal(r.Value, &v) == nil && v["history"] == true {
							seenHistoryRule = true
						}
					}
				}
			}
			// Simulate viewer having no watch history yet.
			return true
		},
	}

	svc, _ := peopleFixture()
	svc.d.PluginLibraries = plug
	svc.d.LibraryPresentation = func(_ core.Presentations, mt core.MediaType) (core.MediaType, string, bool) {
		return mt, "shows", true
	}
	owner := &core.User{ID: 1, IsOwner: true}

	// Views propagates Media class onto frontend.View.
	views, err := svc.Views(ctx, owner)
	if err != nil {
		t.Fatalf("Views: %v", err)
	}
	var gotMedia core.MediaClass
	for _, vw := range views {
		if vw.ID == "88" {
			gotMedia = vw.Media
		}
	}
	if gotMedia != core.MediaClassMusic {
		t.Fatalf("View.Media = %q, want %q", gotMedia, core.MediaClassMusic)
	}

	// Empty history: shelf must inject viewer history filter AND hide cleanly (0 rows).
	rowsResult, err := svc.PluginLibraryRows(ctx, owner, core.Device{}, "88", "")
	rows := rowsResult.Rows
	if err != nil {
		t.Fatalf("PluginLibraryRows err=%v", err)
	}
	if !seenHistoryRule {
		t.Fatalf("expected sort:lastViewed shelf to inject viewer history TabRules, got %+v (fallback=%q)", plug.lastQuery.Filter.TabRules, plug.lastQuery.Filter.TabFallback)
	}
	if plug.lastQuery.Filter.TabFallback != "hide" {
		t.Fatalf("TabFallback = %q, want hide", plug.lastQuery.Filter.TabFallback)
	}
	if len(rows) != 0 {
		t.Fatalf("empty lastViewed shelf should hide, got %d rows: %+v", len(rows), rows)
	}

	// Once viewer has history, the shelf appears with the rolled-up album.
	plug.emptyWhen = nil
	rowsResult, err = svc.PluginLibraryRows(ctx, owner, core.Device{}, "88", "")
	rows = rowsResult.Rows
	if err != nil {
		t.Fatalf("PluginLibraryRows with history err=%v", err)
	}
	if len(rows) != 1 || rows[0].Title != "Jump back in" || len(rows[0].Items) != 1 || rows[0].Items[0].Title != "Kind of Blue" {
		t.Fatalf("unexpected rows with history: %+v", rows)
	}
}

type failingShelfLibraries struct {
	lastViewedShelfPluginLibs
	batchErr, browseErr error
}

func (f *failingShelfLibraries) BrowseBatch(_ context.Context, _ core.Library, qs []frontend.ItemQuery) ([]PluginBrowsePage, error) {
	return make([]PluginBrowsePage, len(qs)), f.batchErr
}

func (f *failingShelfLibraries) Browse(context.Context, core.Library, frontend.ItemQuery, string, int) (PluginBrowsePage, error) {
	return PluginBrowsePage{}, f.browseErr
}

func TestPluginLibraryRowsPropagatesReadFailures(t *testing.T) {
	failure := errors.New("catalogue read failed")
	for _, tc := range []struct {
		name                string
		batchErr, browseErr error
	}{
		{name: "batch", batchErr: failure},
		{name: "individual history shelf", browseErr: failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lib := core.Library{ID: 88, Source: core.LibraryPlugin, PluginID: "community.music", KindKey: "music", MediaType: core.TypeShow}
			plug := &failingShelfLibraries{
				lastViewedShelfPluginLibs: lastViewedShelfPluginLibs{
					fakePluginLibraries: fakePluginLibraries{libs: []core.Library{lib}},
					pres: PluginPresentation{Media: core.MediaClassMusic, Shelves: []PluginShelf{
						{Key: "recent", Level: "album", Sort: core.SortLastViewed},
					}},
				},
				batchErr: tc.batchErr, browseErr: tc.browseErr,
			}
			svc, _ := peopleFixture()
			svc.d.PluginLibraries = plug
			svc.d.LibraryPresentation = func(_ core.Presentations, mt core.MediaType) (core.MediaType, string, bool) {
				return mt, "shows", true
			}
			rowsResult, err := svc.PluginLibraryRows(context.Background(), &core.User{ID: 1, IsOwner: true}, core.Device{}, "88", "")
			rows := rowsResult.Rows
			if !errors.Is(err, failure) || len(rows) != 0 {
				t.Fatalf("rows = %v, err = %v, want read failure", rows, err)
			}
		})
	}
}

type indexedShelfLibraries struct {
	fakePluginLibraries
	items *pluginitems.Service
}

func (f *indexedShelfLibraries) BrowseBatch(ctx context.Context, lib core.Library, queries []frontend.ItemQuery) ([]PluginBrowsePage, error) {
	policy, _ := PluginShelfPolicy(ctx)
	rank := pluginitems.TitleRankPolicy{
		Viewer: policy, LevelTypes: map[core.MediaType][]string{core.TypeMovie: {"movie"}},
	}
	batch := make([]pluginitems.BrowseQuery, len(queries))
	for i, q := range queries {
		direction := ":asc"
		if q.Desc {
			direction = ":desc"
		}
		batch[i] = pluginitems.BrowseQuery{
			LibraryID: lib.ID, Level: "movie", Sort: string(q.Sort) + direction,
			Limit: q.Limit, NoTotal: q.NoTotal, OrderedLibrary: true, ShelfPolicy: &rank,
		}
	}
	result, err := f.items.BrowseBatch(ctx, batch)
	if err != nil {
		return nil, err
	}
	pages := make([]PluginBrowsePage, len(result))
	for i, page := range result {
		pages[i].Total, pages[i].TotalExact = page.Total, page.TotalExact
		for _, item := range page.Items {
			pages[i].Items = append(pages[i].Items, core.Title{Key: item.Key, Type: core.TypeMovie, Title: item.Title})
		}
	}
	return pages, nil
}

func TestPluginShelfAppliesViewerRestrictionsBeforeSQLLimit(t *testing.T) {
	for _, tc := range []struct {
		name          string
		size, blocked int
		wantItems     int
	}{
		{name: "fills past the old window", size: 540, blocked: 520, wantItems: 20},
		{name: "exhausts with a short shelf", size: 525, blocked: 520, wantItems: 5},
		{name: "fills at the candidate cap", size: 5_100, blocked: 4_980, wantItems: 20},
		{name: "all titles blocked", size: 5_100, blocked: 5_100, wantItems: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			lib := core.Library{ID: 88, Source: core.LibraryPlugin, PluginID: "test", KindKey: "test", MediaType: core.TypeMovie}
			db := store.OpenTest(t)
			if _, err := db.ExecContext(ctx, `
WITH RECURSIVE fixture(n) AS (
	SELECT 1
	UNION ALL SELECT n+1 FROM fixture WHERE n<CAST(? AS INTEGER)
)
INSERT INTO plugin_items(item_ref,seq,plugin_id,kind_key,library_id,external_id,level,title,sort_title,rating_level,released,added_at,updated_at,seen_at)
SELECT 'pk:test:test:'||CAST(n AS TEXT), n, 'test', 'test', CAST(? AS BIGINT), CAST(n AS TEXT), 'movie',
	'Movie '||CAST(n AS TEXT), 'movie '||CAST(n AS TEXT),
	CASE WHEN n<=CAST(? AS INTEGER) THEN CAST(? AS INTEGER) ELSE CAST(? AS INTEGER) END, 10000-n, 10000-n, 10000-n, 10000-n
FROM fixture`, tc.size, lib.ID, tc.blocked, int(contentrating.EnforceLevelOf("R")), int(contentrating.EnforceLevelOf("PG"))); err != nil {
				t.Fatal(err)
			}
			items, err := pluginitems.New(ctx, db, pluginitems.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer items.Close()
			svc, _ := peopleFixture()
			svc.d.PluginLibraries = &indexedShelfLibraries{
				fakePluginLibraries: fakePluginLibraries{libs: []core.Library{lib}},
				items:               items,
			}
			svc.d.LibraryPresentation = func(_ core.Presentations, mt core.MediaType) (core.MediaType, string, bool) {
				return mt, "movies", true
			}
			svc.d.PageExclusions = func(context.Context, *core.User, core.MediaType) LibraryPageExclusions {
				return LibraryPageExclusions{}
			}
			viewer := &core.User{ID: 1, IsOwner: true, MaxContentRating: "PG"}
			svc.d.Active = func(context.Context, int64) (*core.User, error) { return viewer, nil }
			rowsResult, err := svc.PluginLibraryRows(ctx, viewer, core.Device{}, "88", "")
			rows := rowsResult.Rows
			if err != nil || rowsResult.ScanTruncated {
				t.Fatalf("shelves: truncated=%v err=%v", rowsResult.ScanTruncated, err)
			}
			if tc.wantItems == 0 {
				if len(rows) != 0 {
					t.Fatalf("all titles blocked: got %d rows", len(rows))
				}
				return
			}
			if len(rows) == 0 {
				t.Fatal("eligible shelf missing")
			}
			row := rows[0]
			if len(row.Items) != tc.wantItems || row.Items[0].Key != core.PluginKey(int64(tc.blocked+1)) || row.ScanTruncated {
				t.Fatalf("eligible shelf: items=%d truncated=%v", len(row.Items), row.ScanTruncated)
			}
		})
	}
}
