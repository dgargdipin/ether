package plex

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/personalize"
)

func TestMergeLibraryPiecesInterleavesCombinedRow(t *testing.T) {
	items := func(keys ...string) []model.Metadata {
		out := make([]model.Metadata, len(keys))
		for i, k := range keys {
			out[i] = model.Metadata{RatingKey: k}
		}
		return out
	}
	rows := []model.Hub{
		{HubIdentifier: "movie.trending@1", Type: "movie", Title: "Trending", HubKey: "/library/metadata/m1,m2,m3?etherHub=movie.trending%401&contentDirectoryID=1", Key: "/hubs/items/movie.trending%401?contentDirectoryID=1", More: true, Metadata: items("m1", "m2", "m3")},
		{HubIdentifier: "home.continue", Type: "mixed", Metadata: items("c1")},
		{HubIdentifier: "tv.trending@2", Type: "show", Title: "Trending", Metadata: items("s1", "m2", "s2")},
		{HubIdentifier: "x.r1234abcd@1", Library: 1, Type: "movie", Metadata: items("p1")},
		{HubIdentifier: "x.r1234abcd@2", Library: 2, Type: "show", Metadata: items("p2")},
		{HubIdentifier: "collections@1", Type: "collection", Directory: []model.Directory{{Key: "col1"}}},
		{HubIdentifier: "collections@2", Type: "collection", Directory: []model.Directory{{Key: "col2"}}},
	}
	layoutIDs := map[string]string{
		"movie.trending@1": "movie.trending", "tv.trending@2": "tv.trending",
		"x.r1234abcd@1": "x.r1234abcd", "x.r1234abcd@2": "x.r1234abcd",
		"collections@1": "collections", "collections@2": "collections",
	}
	got := mergeLibraryPieces(rows, layoutIDs)
	var ids []string
	for _, h := range got {
		ids = append(ids, h.HubIdentifier)
	}
	if want := []string{"movie.trending@1", "home.continue", "x.r1234abcd@1", "x.r1234abcd@2", "collections@1", "collections@2"}; !slices.Equal(ids, want) {
		t.Fatalf("rows = %v, want %v", ids, want)
	}
	merged := got[0]
	var keys []string
	for _, m := range merged.Metadata {
		keys = append(keys, m.RatingKey)
	}
	if want := []string{"m1", "s1", "m2", "m3", "s2"}; !slices.Equal(keys, want) {
		t.Fatalf("merged items = %v, want %v", keys, want)
	}
	if merged.Type != "mixed" || merged.Size != 5 || merged.More || merged.TotalSize == nil || *merged.TotalSize != 5 {
		t.Fatalf("merged shape: type %q size %d more %v total %v", merged.Type, merged.Size, merged.More, merged.TotalSize)
	}
	if merged.HubKey != "/library/metadata/m1,s1,m2,m3,s2" || merged.Key != merged.HubKey+"?etherPage=1" {
		t.Fatalf("merged keys: hubKey %q key %q", merged.HubKey, merged.Key)
	}
	if rows[0].Size != 0 || len(rows[0].Metadata) != 3 {
		t.Fatal("merge changed the input row")
	}
}

func TestCombinedHomeMergesMixedRow(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	defer f.srv.Close()
	engine, err := personalize.New(personalize.Options{
		DB: discoveryDB(t), Catalog: recommendationsCatalog{f.catalog}, State: f.srv.state(),
		RefreshEvery: -1, FlushEvery: time.Hour, MinRowItems: -1, Now: func() time.Time { return fixedNow },
		PageLibraries: func(context.Context) []core.PageLibrary {
			return []core.PageLibrary{
				{ID: 1, Name: "Movies", MediaType: core.TypeMovie, Caps: []string{core.CapCatalogue, core.CapCharts}},
				{ID: 2, Name: "TV Shows", MediaType: core.TypeShow, Caps: []string{core.CapCatalogue, core.CapCharts}},
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	f.srv.setRecommender(engine)
	if err := engine.Rebuild(ctx, &ownerUser); err != nil {
		t.Fatal(err)
	}

	trending := core.Row{
		Name:      "Trending Today",
		Source:    core.RowSource{Kind: personalize.KindTrending, Params: map[string]string{"window": "day"}},
		Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1},
	}
	perLib := core.Row{
		Source:    core.RowSource{Kind: personalize.KindTrending, Params: map[string]string{"window": "day"}},
		Scope:     core.RowScope{PerLibrary: true},
		Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 2},
	}
	if _, err := engine.SavePage(ctx, core.RowPage{
		Key:  core.PageHome,
		Rows: []core.Row{trending, perLib},
	}); err != nil {
		t.Fatal(err)
	}

	readHubs := func(path string, client ...string) []model.Hub {
		t.Helper()
		headers := append([]string{"Accept", "application/json"}, client...)
		rec := f.get(t, path, headers...)
		var body struct{ MediaContainer model.MediaContainer }
		if err := json.Unmarshal(rec.Body.Bytes(), &body); rec.Code != 200 || err != nil {
			t.Fatalf("%s: status %d, decode %v: %s", path, rec.Code, err, rec.Body.String())
		}
		return body.MediaContainer.Hub
	}

	for _, tc := range []struct {
		name    string
		first   string
		second  string
		headers []string
		want    []string
	}{
		{
			name:    "Apple TV per-pin",
			first:   "/hubs/promoted?contentDirectoryID=1&pinnedContentDirectoryID=1,2&excludeContinueWatching=1&count=12",
			second:  "/hubs/promoted?contentDirectoryID=2&pinnedContentDirectoryID=1,2&excludeContinueWatching=1&count=12",
			headers: []string{"X-Plex-Product", "Plex for Apple TV", "X-Plex-Platform", "tvOS"},
		},
		{
			name:    "Android TV per-pin",
			first:   "/hubs/promoted?contentDirectoryID=1&pinnedContentDirectoryID=1,2&excludeContinueWatching=1&count=12",
			second:  "/hubs/promoted?contentDirectoryID=2&pinnedContentDirectoryID=1,2&excludeContinueWatching=1&count=12",
			headers: []string{"X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android"},
		},
		{
			name:    "Plex Web multi-directory",
			first:   "/hubs/promoted?contentDirectoryID=1,2&pinnedContentDirectoryID=1,2&excludeContinueWatching=1&count=12",
			headers: []string{"X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome"},
		},
		{
			name:    "Plex Web no pins",
			first:   "/hubs/promoted?contentDirectoryID=&pinnedContentDirectoryID=&excludeContinueWatching=1&count=12",
			headers: []string{"X-Plex-Product", "Plex Web"},
			want:    []string{"Trending Today"},
		},
		{
			name:    "Plex Web named directory with no pins",
			first:   "/hubs/promoted?contentDirectoryID=2&pinnedContentDirectoryID=&excludeContinueWatching=1&count=12",
			headers: []string{"X-Plex-Product", "Plex Web"},
			want:    []string{"Trending Today"},
		},
		{
			name:    "Android TV one pin",
			first:   "/hubs/promoted?contentDirectoryID=2&pinnedContentDirectoryID=2&excludeContinueWatching=1&count=12",
			headers: []string{"X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android"},
			want:    []string{"Trending Today", "Trending TV Shows"},
		},
		{
			name:    "iOS no pins",
			first:   "/hubs?contentDirectoryID=&pinnedContentDirectoryID=&excludeContinueWatching=1&count=12",
			headers: []string{"X-Plex-Product", "Plex for iOS", "X-Plex-Platform", "iOS"},
			want:    []string{"Trending Today"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hubs := readHubs(tc.first, tc.headers...)
			var titles []string
			for _, h := range hubs {
				titles = append(titles, h.Title)
			}
			wantTitles := []string{"Trending Today", "Trending Movies", "Trending TV Shows"}
			if tc.want != nil {
				wantTitles = tc.want
			}
			if !slices.Equal(titles, wantTitles) {
				t.Fatalf("titles = %q, want %q", titles, wantTitles)
			}
			merged := hubs[0]
			if merged.Type != "mixed" {
				t.Fatalf("merged hub %q type = %q, want mixed", merged.Title, merged.Type)
			}
			wantKeys := []string{fightClub.Key.String(), breakingBad.Key.String()}
			var keys []string
			for _, m := range merged.Metadata {
				keys = append(keys, m.RatingKey)
			}
			if !slices.Equal(keys, wantKeys) {
				t.Fatalf("merged keys = %v, want %v", keys, wantKeys)
			}
			// Paged expansion of the merged row must return both libraries' titles.
			expand := f.get(t, merged.Key, append([]string{"Accept", "application/json", "X-Plex-Container-Start", "0", "X-Plex-Container-Size", "12"}, tc.headers...)...)
			var detail struct {
				MediaContainer struct {
					Metadata []struct {
						RatingKey string `json:"ratingKey"`
					} `json:"Metadata"`
				} `json:"MediaContainer"`
			}
			if err := json.Unmarshal(expand.Body.Bytes(), &detail); expand.Code != 200 || err != nil {
				t.Fatalf("expand %s: status %d err %v", merged.Key, expand.Code, err)
			}
			var expandedKeys []string
			for _, m := range detail.MediaContainer.Metadata {
				expandedKeys = append(expandedKeys, m.RatingKey)
			}
			if !slices.Equal(expandedKeys, wantKeys) {
				t.Fatalf("expanded keys = %v, want %v", expandedKeys, wantKeys)
			}
			if tc.second != "" {
				if rest := readHubs(tc.second, tc.headers...); len(rest) != 0 {
					t.Fatalf("secondary pin returned %d rows, want 0", len(rest))
				}
			}
		})
	}
}
