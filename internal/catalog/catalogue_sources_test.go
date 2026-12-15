package catalog

import (
	"context"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/store"
	"testing"
	"time"
)

func TestCatalogueSourceUnionAndNarrowing(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 3; i++ {
		if err = c.UpsertTitle(ctx, core.Title{Key: core.MovieKey(i), Type: core.TypeMovie, Title: "Movie", Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), IDs: core.IDs{TMDB: i}, Year: int(2000 + i)}, true); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct {
		source string
		id     int64
	}{{"a", 1}, {"a", 2}, {"b", 2}, {"b", 3}} {
		if _, err = db.ExecContext(ctx, `INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?)`, row.source, int64(core.MovieKey(row.id))); err != nil {
			t.Fatal(err)
		}
	}
	// A compatible union deduplicates shared members before pagination, and
	// a saved rule narrows that union rather than replacing its membership.
	f := core.Filter{Type: core.TypeMovie, LocalOnly: true, CatalogueSources: []string{"a", "b"}, YearTo: 2002}
	page, err := c.Browse(ctx, core.BrowseQuery{Filter: f, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 || len(page.Items) != 2 {
		t.Fatalf("union: total=%d items=%d", page.Total, len(page.Items))
	}
	f.CatalogueSources = []string{"a"}
	f.YearFrom = 2002
	page, err = c.Browse(ctx, core.BrowseQuery{Filter: f, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].Key != core.MovieKey(2) {
		t.Fatalf("narrowed: %+v", page)
	}
}

func TestArrCatalogueMembershipUsesDownloadedFiles(t *testing.T) {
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
	future := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	downloaded, missing := core.MovieKey(1), core.MovieKey(2)
	show, season, episode := core.ShowKey(3), core.SeasonKey(3, 2), core.EpisodeKey(3, 2, 1)
	for _, title := range []core.Title{
		{Key: downloaded, Type: core.TypeMovie},
		{Key: missing, Type: core.TypeMovie},
		{Key: show, Type: core.TypeShow},
		{Key: core.SeasonKey(3, 1), Type: core.TypeSeason, ShowKey: show, Season: 1},
		{Key: season, Type: core.TypeSeason, ShowKey: show, Season: 2},
		{Key: episode, Type: core.TypeEpisode, ShowKey: show, Season: 2, Episode: 1, IDs: core.IDs{TVDB: 31}},
		{Key: core.EpisodeKey(3, 1, 2), Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: 2},
	} {
		title.Title, title.Released = "Fixture", future
		if err := c.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for i, row := range []struct {
		source string
		key    core.RatingKey
		data   string
	}{
		{"arr:radarr", downloaded, `{"hasFile":true}`},
		{"arr:radarr", missing, `{"hasFile":false,"monitored":true}`},
		{"arr:sonarr", show, `{"statistics":{"episodeFileCount":1},"etherEpisodePaths":[{"season":1,"episode":2,"tvdbId":31}]}`},
	} {
		exec("INSERT INTO arr_titles(source_id,arr_id,key,arr_url,data) VALUES (?,?,?,'',?)", row.source, i+1, row.key, row.data)
		exec("INSERT INTO libraries_catalogue_members(source_id,key) VALUES (?,?)", row.source, row.key)
	}
	for _, tc := range []struct {
		source string
		kind   core.MediaType
		key    core.RatingKey
	}{
		{"arr:radarr", core.TypeMovie, downloaded},
		{"arr:sonarr", core.TypeShow, show},
		{"arr:sonarr", core.TypeSeason, season},
		{"arr:sonarr", core.TypeEpisode, episode},
	} {
		f := core.Filter{Type: tc.kind, CatalogueSources: []string{tc.source}, GatePolicy: "no evidence", MovieGateCutoff: 1, ShowGateCutoff: 1, EpisodeGateCutoff: 1}
		page, err := c.Browse(ctx, core.BrowseQuery{Filter: f, Limit: 10})
		if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Key != tc.key {
			t.Errorf("%s: page=%+v err=%v", tc.kind, page, err)
		}
		member, err := c.TitleInFilter(ctx, f, tc.key)
		if err != nil || !member {
			t.Errorf("%s: downloaded title missing from direct membership, err=%v", tc.kind, err)
		}
	}
	// Sonarr's original episode numbers need not match the catalogue's.
	f := core.Filter{Type: core.TypeEpisode, CatalogueSources: []string{"arr:sonarr"}}
	member, err := c.TitleInFilter(ctx, f, core.EpisodeKey(3, 1, 2))
	if err != nil || member {
		t.Fatalf("episode at the old numbering admitted, err=%v", err)
	}
}
