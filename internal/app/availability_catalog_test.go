package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
)

type premiereNoNetwork struct {
	t      *testing.T
	noFeed bool
}

func (f premiereNoNetwork) FeedSources() []core.ReleaseFeed {
	return []core.ReleaseFeed{{ID: "f", Name: "Fake", Generation: "one", Supported: !f.noFeed}}
}
func (f premiereNoNetwork) Recent(context.Context, string, int, int) ([]core.Release, error) {
	f.t.Fatal("unexpected feed request")
	return nil, nil
}

func TestPremiereVisibilityBeforePaginationAndSearch(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	cfg := config.Defaults(t.TempDir())
	cfg.Usenet.Providers = []config.UsenetProvider{{Host: "fake", Enabled: true}}
	c, err := catalog.New(db, nil, cfg.Catalog, slog.New(slog.DiscardHandler), catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"A Empty", "B Future Child", "C Unknown Child", "D Premiere", "E Classic"} {
		date := now.Add(-time.Hour)
		if i == 4 {
			date = now.Add(-48 * time.Hour)
		}
		title := core.Title{Key: core.ShowKey(int64(i + 1)), Type: core.TypeShow, Title: name, Released: date, Language: "en"}
		if err = c.UpsertTitle(t.Context(), title, true); err != nil {
			t.Fatal(err)
		}
	}
	// Preserve unknown/future children in the local metadata-only query;
	// neither may be treated as an unmirrored S01E01 premiere.
	for _, id := range []int64{2, 3, 4} {
		date := now.Add(-time.Hour)
		if id == 2 {
			date = now.Add(time.Hour)
		}
		if id == 3 {
			date = time.Time{}
		}
		ep := core.Title{Key: core.EpisodeKey(id, 1, 1), Type: core.TypeEpisode, ShowKey: core.ShowKey(id), ShowTitle: []string{"", "", "B Future Child", "C Unknown Child", "D Premiere"}[id], Season: 1, Episode: 1, Released: date}
		if err = c.UpsertTitle(t.Context(), ep, false); err != nil {
			t.Fatal(err)
		}
	}
	r := resolver.New(nil, nil, db, cfg, resolver.Options{PinVisibilityChanged: c.InvalidatePlaybackPinVisibility})
	defer r.Close()
	a, err := availability.New(availability.Deps{DB: db, Config: func() config.Config { return cfg }, Feeds: premiereNoNetwork{t: t}, Catalog: c, Validator: r, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	ep, err := c.CachedTitle(t.Context(), core.EpisodeKey(4, 1, 1))
	if err != nil {
		t.Fatal(err)
	}
	wrapped := availabilityCatalog{Catalog: c, availability: a}
	checkHidden := func() {
		t.Helper()
		if p, e := wrapped.Browse(t.Context(), core.BrowseQuery{Filter: core.Filter{Type: core.TypeShow}, Sort: core.SortTitle, Limit: 10}); e != nil || p.Total != 1 || len(p.Items) != 1 || p.Items[0].Key != core.ShowKey(5) {
			t.Fatalf("unverified RecordSearch opened premiere show: %+v %v", p, e)
		}
	}
	proof := core.Release{ID: "proof", Name: "D.Premiere.S01E01.1080p.WEB-DL", Indexer: "Fake"}
	a.RecordSearch(t.Context(), ep, []core.Release{proof})
	checkHidden()
	console := core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole)
	consoleRelease := proof
	consoleRelease.NZBURL = "https://example.invalid/release"
	a.RecordSearch(console, ep, []core.Release{consoleRelease})
	checkHidden()
	a.Observe(t.Context(), ep, proof)
	for offset, want := range []core.RatingKey{core.ShowKey(4), core.ShowKey(5)} {
		p, e := wrapped.Browse(t.Context(), core.BrowseQuery{Filter: core.Filter{Type: core.TypeShow}, Sort: core.SortTitle, Limit: 1, Offset: offset})
		if e != nil || p.Total != 2 || len(p.Items) != 1 || p.Items[0].Key != want {
			t.Fatalf("page %d: %+v %v", offset, p, e)
		}
	}
	// Saved smart-list limits apply to available source rows, before any
	// requested projection or outer page can hide unavailable candidates.
	source := core.BrowseQuery{Filter: core.Filter{Type: core.TypeShow}, Sort: core.SortTitle}
	smart, e := wrapped.Browse(t.Context(), core.BrowseQuery{PlaylistSource: &source, PlaylistSourceLimit: 1, Filter: core.Filter{Type: core.TypeShow}, Limit: 1})
	if e != nil || smart.Total != 1 || len(smart.Items) != 1 || smart.Items[0].Key != core.ShowKey(4) {
		t.Fatalf("smart source availability: %+v %v", smart, e)
	}
	got, err := wrapped.Search(t.Context(), "Empty", []core.MediaType{core.TypeShow}, 20)
	if err != nil || len(got) != 0 {
		t.Fatalf("empty premiere in search: %+v %v", got, err)
	}
	children, err := c.CachedDiscoveryEpisodes(t.Context(), []core.RatingKey{core.ShowKey(2), core.ShowKey(3)})
	if err != nil || len(children[core.ShowKey(2)]) != 1 || len(children[core.ShowKey(3)]) != 1 {
		t.Fatalf("lost unreleased metadata: %+v %v", children, err)
	}

	c.SetPlaybackPins(r.HasPlaybackPin)
	futureKey := core.EpisodeKey(2, 1, 1)
	if _, err := r.Pin(t.Context(), futureKey, "", core.Release{ID: "owner-copy", Name: "Owner copy"}, ""); err != nil {
		t.Fatal(err)
	}
	future, err := c.CachedGet(t.Context(), futureKey)
	if err != nil || future == nil || !future.IsFutureRelease(now) {
		t.Fatalf("pinned future episode: %+v %v", future, err)
	}
	if got := a.FilterDiscovery(t.Context(), []core.Title{*future}); len(got) != 1 {
		t.Fatalf("discovery hid the pinned future episode: %+v", got)
	}
	if p, err := wrapped.Browse(t.Context(), core.BrowseQuery{Filter: core.Filter{Type: core.TypeShow}, Sort: core.SortTitle, Limit: 1}); err != nil ||
		p.Total != 3 || len(p.Items) != 1 || p.Items[0].Key != core.ShowKey(2) {
		t.Fatalf("show with pinned premiere: %+v %v", p, err)
	}

}

func TestNoFeedSeriesRequiresAiredEpisodeAndPremiereEvidence(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	cfg := config.Defaults(t.TempDir())
	cfg.Usenet.Providers = []config.UsenetProvider{{Host: "fake", Enabled: true}}
	c, err := catalog.New(db, nil, cfg.Catalog, slog.New(slog.DiscardHandler), catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	old, premiere := time.Date(2008, 1, 20, 0, 0, 0, 0, time.UTC), now.Add(-time.Hour)
	var shows []core.Title
	for i, item := range []struct {
		title     string
		released  time.Time
		childType core.MediaType
		childAir  time.Time
		leafCount int
		lastAir   time.Time
	}{
		{title: "A Empty", released: old},
		{title: "B Future Child", released: old, childType: core.TypeEpisode, childAir: now.Add(72 * time.Hour)},
		{title: "C Unknown Child", released: old, childType: core.TypeEpisode},
		{title: "D Premiere", released: premiere, childType: core.TypeEpisode, childAir: premiere},
		{title: "E Old Opened", released: old, childType: core.TypeEpisode, childAir: old},
		{title: "F Recent", released: premiere, childType: core.TypeEpisode, childAir: premiere, leafCount: 1, lastAir: premiere},
		{title: "G Old Unopened", released: old, leafCount: 62},
		{title: "H Old With Season Row", released: old, childType: core.TypeSeason, childAir: old},
		{title: "I Old With Last Air Date", released: old, lastAir: old.AddDate(0, 6, 0)},
		{title: "J Future Season With Episode Count", released: old, childType: core.TypeSeason, childAir: now.Add(72 * time.Hour), leafCount: 10},
		{title: "K Undated Season With Episode Count", released: old, childType: core.TypeSeason, leafCount: 10},
	} {
		id := int64(i + 1)
		show := core.Title{Key: core.ShowKey(id), Type: core.TypeShow, Title: item.title, Released: item.released,
			Language: "en", LeafCount: item.leafCount, LastAirDate: item.lastAir}
		shows = append(shows, show)
		if err := c.UpsertTitle(ctx, show, true); err != nil {
			t.Fatal(err)
		}
		if item.childType != "" {
			child := core.Title{Key: core.SeasonKey(id, 1), Type: item.childType, ShowKey: show.Key,
				ShowTitle: show.Title, Season: 1, Released: item.childAir}
			if item.childType == core.TypeEpisode {
				child.Key, child.Episode = core.EpisodeKey(id, 1, 1), 1
			}
			if err := c.UpsertTitle(ctx, child, false); err != nil {
				t.Fatal(err)
			}
		}
	}
	movie := core.Title{Key: core.MovieKey(7), Type: core.TypeMovie, Title: "Recent Movie", Released: premiere}
	if err := c.UpsertTitle(ctx, movie, true); err != nil {
		t.Fatal(err)
	}
	r := resolver.New(nil, nil, db, cfg, resolver.Options{})
	defer r.Close()
	c.SetPlaybackPins(r.HasPlaybackPin)
	if _, err := r.Pin(ctx, core.EpisodeKey(2, 1, 1), "", core.Release{ID: "owner-copy", Name: "Owner copy"}, ""); err != nil {
		t.Fatal(err)
	}
	a, err := availability.New(availability.Deps{DB: db, Config: func() config.Config { return cfg },
		Feeds: premiereNoNetwork{t: t, noFeed: true}, Catalog: c, Validator: r, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	wrapped := availabilityCatalog{Catalog: c, availability: a}
	assertShows := func(want ...core.RatingKey) {
		t.Helper()
		want = append(want, core.ShowKey(7), core.ShowKey(8), core.ShowKey(9))
		p, err := wrapped.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeShow}, Sort: core.SortTitle, Limit: 10})
		if err != nil || p.Total != len(want) || len(p.Items) != len(want) {
			t.Fatalf("browse shows: got %+v, %v, want %v", p, err, want)
		}
		visible := a.FilterDiscoveryCurrent(ctx, shows)
		if len(visible) != len(want) {
			t.Fatalf("discovery shows: got %+v, want %v", visible, want)
		}
		for i, key := range want {
			if p.Items[i].Key != key || visible[i].Key != key {
				t.Fatalf("show %d: browse=%d discovery=%d want=%d", i, p.Items[i].Key, visible[i].Key, key)
			}
		}
	}
	assertShows(core.ShowKey(5))
	ep, err := c.CachedTitle(ctx, core.EpisodeKey(4, 1, 1))
	if err != nil {
		t.Fatal(err)
	}
	proof := core.Release{ID: "proof", Name: "D.Premiere.S01E01.1080p.WEB-DL", Indexer: "Fake"}
	a.RecordSearch(ctx, ep, []core.Release{proof})
	assertShows(core.ShowKey(5))
	a.Observe(ctx, ep, proof)
	assertShows(core.ShowKey(4), core.ShowKey(5))
	now = premiere.Add(24 * time.Hour)
	assertShows(core.ShowKey(4), core.ShowKey(5), core.ShowKey(6))
	if p, err := wrapped.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Limit: 10}); err != nil ||
		p.Total != 1 || len(p.Items) != 1 || p.Items[0].Key != movie.Key {
		t.Fatalf("recent movie date fallback: %+v, %v", p, err)
	}
}

func TestAvailabilityCatalogFirstCharacterMatchesBrowse(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	cfg := config.Defaults(t.TempDir())
	cfg.Usenet.Providers = []config.UsenetProvider{{Host: "fake", Enabled: true}}
	c, err := catalog.New(db, nil, cfg.Catalog, slog.New(slog.DiscardHandler), catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	oldRelease := now.Add(-120 * 24 * time.Hour)
	recentUnobserved := now.Add(-10 * 24 * time.Hour)
	var nextID int64 = 1
	add := func(title string, released time.Time) {
		id := nextID
		nextID++
		ti := core.Title{
			Key:      core.MovieKey(id),
			Type:     core.TypeMovie,
			Title:    title,
			Released: released,
			Language: "en",
		}
		if err := c.UpsertTitle(ctx, ti, true); err != nil {
			t.Fatal(err)
		}
	}
	// 6 visible "#" movies (outside the 60-day evidence window).
	for _, title := range []string{"#Alive", "(500) Days of Summer", "[REC]", "[REC]²", "[REC]³ Genesis", "[REC]⁴ Apocalypse"} {
		add(title, oldRelease)
	}
	// 6 hidden "#" movies (inside the 60-day evidence window without release observations).
	for _, title := range []string{"100 Days", "2 Valid IDs", "28 Kegs Later", "29 Seconds to Midnight", "The 3 Killer Pigs", "58th"} {
		add(title, recentUnobserved)
	}
	// First 7 visible "A" movies + 1 hidden "A" movie.
	for _, title := range []string{"A", "A", "The A-Team", "A-X-L", "A. Rimbaud", "A.C.A.B. - All Cops Are Bastards", "A.C.O.D."} {
		add(title, oldRelease)
	}
	add("A Hidden Recent Movie", recentUnobserved)
	for ch := byte('B'); ch <= 'Z'; ch++ {
		letter := string(ch)
		add(letter+" Visible Movie", oldRelease)
		add(letter+" Unobserved Recent", recentUnobserved)
	}

	r := resolver.New(nil, nil, nil, cfg, resolver.Options{})
	defer r.Close()
	a, err := availability.New(availability.Deps{DB: db, Config: func() config.Config { return cfg }, Feeds: premiereNoNetwork{t: t}, Catalog: c, Validator: r, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	wrapped := &availabilityCatalog{Catalog: c, availability: a}

	facets, err := wrapped.Facet(ctx, core.TypeMovie, "firstCharacter")
	if err != nil {
		t.Fatal(err)
	}
	page, err := wrapped.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: core.SortTitle, Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	offset := 0
	for _, fv := range facets {
		if fv.Key == "~" {
			continue
		}
		if offset >= len(page.Items) {
			t.Fatalf("bucket %s offset %d out of range (%d)", fv.Title, offset, len(page.Items))
		}
		first := page.Items[offset]
		// Leading non-alphanumerics are stripped from derived sort titles, so only
		// "(500) Days of Summer" remains in "#" (while #Alive -> A and [REC]* -> R),
		// and the 6 hidden numeric "#" titles must not inflate "#".
		if fv.Title == "#" && fv.Count != 1 {
			t.Fatalf("expected # count=1 (excluding 6 hidden recent movies), got %d", fv.Count)
		}
		if fv.Title == "A" && (offset != 1 || first.Title != "A") {
			t.Fatalf("expected A at offset 1 landing on \"A\", got offset %d title %q", offset, first.Title)
		}
		offset += fv.Count
	}
	if offset != page.Total {
		t.Fatalf("sum of firstCharacter counts (%d) != Browse total (%d)", offset, page.Total)
	}

	hidden := a.HiddenMovies(ctx)
	if len(hidden) == 0 {
		t.Fatal("expected hidden recent movies")
	}
	waiting, err := wrapped.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, IncludeKeys: hidden}, Sort: core.SortTitle, Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	if waiting.Total != len(hidden) {
		t.Fatalf("waiting page %d, hidden %d", waiting.Total, len(hidden))
	}
	for _, item := range waiting.Items {
		found := false
		for _, k := range hidden {
			if item.Key == k {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("waiting page included visible %q", item.Title)
		}
	}

	t.Run("LabCatalogReadOnly", func(t *testing.T) {
		const labPath = "/Users/braedonsaunders/.bb/thread-storage/thr_sm7nri5zya/local-prism/data/ether.db"
		if _, err := os.Stat(labPath); err != nil {
			t.Skipf("lab db not present: %v", err)
		}
		roDB, err := sql.Open("sqlite", "file:"+labPath+"?mode=ro&_query_only=1")
		if err != nil {
			t.Fatal(err)
		}
		defer roDB.Close()

		labCfg := config.Defaults(t.TempDir())
		labCfg.Catalog = config.Catalog{
			Exclusions: []core.LibraryExclusion{{
				Name:      "Foreign",
				MediaType: "movie",
				Match:     "all",
				Rules: []core.CollectionRule{
					{Field: "country", Op: "in", Value: json.RawMessage(`["IN","JP","CN"]`)},
				},
			}},
		}
		labCfg.Usenet.Providers = []config.UsenetProvider{{Host: "fake", Enabled: true}}
		labCat, err := catalog.New(roDB, nil, labCfg.Catalog, slog.New(slog.DiscardHandler), catalog.WithLibraryPolicies(catalog.LibraryPolicies{MovieRules: labCfg.Catalog.Exclusions}))
		if err != nil {
			t.Fatal(err)
		}
		labAvail, err := availability.New(availability.Deps{
			DB:        roDB,
			Config:    func() config.Config { return labCfg },
			Feeds:     premiereNoNetwork{t: t},
			Catalog:   labCat,
			Validator: r,
		})
		if err != nil {
			t.Fatal(err)
		}
		labWrapped := &availabilityCatalog{Catalog: labCat, availability: labAvail}

		fc, err := labWrapped.FacetFilter(ctx, core.Filter{Type: core.TypeMovie}, "firstCharacter")
		if err != nil {
			t.Fatal(err)
		}
		cum := 0
		for _, b := range fc {
			if b.Key == "~" {
				continue
			}
			p, err := labWrapped.Browse(ctx, core.BrowseQuery{
				Filter: core.Filter{Type: core.TypeMovie},
				Sort:   core.SortTitle,
				Offset: cum,
				Limit:  1,
			})
			if err != nil || len(p.Items) != 1 {
				t.Fatalf("bucket %s offset %d: %v (items=%d)", b.Title, cum, err, len(p.Items))
			}
			got := p.Items[0]
			if b.Title == "A" && got.Title != "A" {
				t.Fatalf("bucket A at offset %d landed on %q (want \"A\")", cum, got.Title)
			}
			if b.Title != "#" && !strings.HasPrefix(strings.ToLower(got.SortTitle), strings.ToLower(b.Title)) {
				t.Fatalf("bucket %s at offset %d landed on %q (sort %q)", b.Title, cum, got.Title, got.SortTitle)
			}
			cum += b.Count
		}
	})
}
