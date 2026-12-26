package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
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

func TestDigitalListLibraryPagesMatchViewerDiscovery(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	cfg := config.Defaults(t.TempDir())
	cfg.Availability.MovieMode = config.ModeDigital
	cfg.Availability.HomeReleaseOffsetDays = 7
	cfg.Availability.ApplyMode()
	c, err := catalog.New(db, nil, cfg.Catalog, nil, catalog.WithNow(clock))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	validator := resolver.New(nil, nil, db, cfg, resolver.Options{})
	t.Cleanup(func() { _ = validator.Close() })
	service, err := availability.New(availability.Deps{
		DB: db, Config: func() config.Config { return cfg }, Now: clock, Catalog: c, Validator: validator,
		Feeds: premiereNoNetwork{t: t, noFeed: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Close)

	const collectionID = 71
	if _, err := db.ExecContext(ctx, `INSERT INTO collections_specs(id,spec_json) VALUES(?,'{}')`, collectionID); err != nil {
		t.Fatal(err)
	}
	var members []core.Title
	for i, movie := range []struct {
		name       string
		cinemaDays int
		checked    bool
		homeDays   int
		shared     bool
	}{
		{"Alpha older with no date", -121, false, 0, true},
		{"Bravo older with a scheduled date", -200, true, 30, true},
		{"Charlie digital offset reached", -12, true, -7, true},
		{"Delta exactly 120 days old", -120, true, 0, true},
		{"Echo older with a checked missing date", -125, true, 0, true},
		{"Foxtrot digital offset still pending", -14, true, -6, true},
		{"Golf outside the shared list", -200, false, 0, false},
	} {
		title := core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie, Title: movie.name,
			Released: now.AddDate(0, 0, movie.cinemaDays), Popularity: 100, VoteCount: 500}
		if err := c.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
		if movie.checked {
			var date int64
			if movie.homeDays != 0 {
				date = now.AddDate(0, 0, movie.homeDays).Unix()
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO catalog_home_release(key,checked,earliest_ts) VALUES(?,1,?)`, title.Key, date); err != nil {
				t.Fatal(err)
			}
		}
		if movie.shared {
			if _, err := db.ExecContext(ctx, `INSERT INTO collections_members(spec_id,pos,key,shared) VALUES(?,?,?,1)`, collectionID, i, title.Key); err != nil {
				t.Fatal(err)
			}
			members = append(members, title)
		}
	}

	wrapped := &availabilityCatalog{Catalog: c, availability: service}
	filter := core.Filter{Type: core.TypeMovie, CollectionMembers: collectionID}
	keys := func(items []core.Title) []core.RatingKey {
		out := make([]core.RatingKey, 0, len(items))
		for _, item := range items {
			out = append(out, item.Key)
		}
		return out
	}
	assertPages := func(want []core.RatingKey) {
		t.Helper()
		const limit = 2
		var got []core.RatingKey
		for offset := 0; offset <= len(want); offset += limit {
			page, err := wrapped.Browse(ctx, core.BrowseQuery{Filter: filter, Sort: core.SortTitle, Offset: offset, Limit: limit})
			if err != nil || !page.TotalExact || page.Total != len(want) || len(page.Items) != min(limit, len(want)-offset) {
				t.Fatalf("offset %d: got %d items, total %d (exact=%v), err=%v", offset, len(page.Items), page.Total, page.TotalExact, err)
			}
			got = append(got, keys(page.Items)...)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("paged keys = %v, want %v", got, want)
		}
	}
	wantDigital := []core.RatingKey{core.MovieKey(1), core.MovieKey(3), core.MovieKey(5)}
	assertPages(wantDigital)
	for _, mode := range []context.Context{ctx, core.WithPublishedAvailability(ctx)} {
		if got := keys(service.FilterDiscovery(mode, members)); !slices.Equal(got, wantDigital) {
			t.Fatalf("viewer discovery keys = %v, want %v", got, wantDigital)
		}
	}
	cfg.Catalog.ReleaseMode = config.ModeDigital
	cfg.Catalog.HomeReleaseOffsetDays = cfg.Availability.HomeReleaseOffsetDays
	c.UpdateConfig(cfg.Catalog)
	assertPages(wantDigital)

	cfg.Availability.MovieMode = config.ModeImmediate
	cfg.Availability.ApplyMode()
	cfg.Catalog.ReleaseMode = config.ModeImmediate
	c.UpdateConfig(cfg.Catalog)
	assertPages(keys(members))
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
}

func TestMovieFeedGateRefreshesMediaBrowserRoot(t *testing.T) {
	for _, tc := range []struct {
		name    string
		adapter frontend.Frontend
	}{
		{"Jellyfin", mediabrowser.Jellyfin{MachineID: "feed-gate-test"}},
		{"Emby", mediabrowser.Emby{MachineID: "feed-gate-test"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
			clock := func() time.Time { return now }
			cfg := config.Defaults(t.TempDir())
			cfg.Usenet.Providers = []config.UsenetProvider{{Host: "fixture", Enabled: true}}
			c, err := catalog.New(db, nil, cfg.Catalog, nil, catalog.WithNow(clock))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(c.Close)
			r := resolver.New(nil, nil, db, cfg, resolver.Options{})
			t.Cleanup(func() { _ = r.Close() })
			service, err := availability.New(availability.Deps{
				DB: db, Config: func() config.Config { return cfg }, Now: clock,
				Feeds: premiereNoNetwork{t: t}, Catalog: c, Validator: r,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(service.Close)
			const evidencePolicy = "fixture-evidence"
			c.SetConsoleAvailabilityPolicy(func() string { return evidencePolicy })
			filter, err := service.PagingFilter(ctx, core.Filter{Type: core.TypeMovie})
			if err != nil || filter.MovieGateCutoff == 0 || filter.GatePolicy == "" {
				t.Fatalf("fixture movie feed did not enable the gate: %+v, %v", filter, err)
			}
			movies := []core.Title{
				{Key: core.MovieKey(1001), Type: core.TypeMovie, Title: "Known Film", Released: now.Add(-time.Hour)},
				{Key: core.MovieKey(1002), Type: core.TypeMovie, Title: "New Film", Released: now.Add(-time.Hour)},
			}
			for _, title := range movies {
				if err := c.UpsertTitle(ctx, title, true); err != nil {
					t.Fatal(err)
				}
			}

			var published uint64
			publish := func(key core.RatingKey, closed int) {
				t.Helper()
				if _, err := db.ExecContext(ctx, `INSERT INTO availability_gate(policy,rating_key,first_playable_at,updated_at,closed)
					VALUES(?,?,?,?,?) ON CONFLICT(policy,rating_key) DO UPDATE SET closed=excluded.closed`,
					filter.GatePolicy, key, now.Unix(), now.Unix(), closed); err != nil {
					t.Fatal(err)
				}
				c.ConsoleGateChanged()
				published++
			}
			publish(movies[0].Key, 0)
			reads := 0
			host := frontend.Host{
				Now: clock,
				PageFreshness: func() frontend.PageFreshness {
					return frontend.PageFreshness{Catalog: c.ContentGeneration(), Availability: published}
				},
				Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
					return &frontend.Viewer{ID: 1, IsOwner: true}, nil
				}},
				Experience: frontendtest.Experience{
					LibraryItemsFunc: func(ctx context.Context, viewer *frontend.Viewer, _ frontend.Device, view string, q frontend.ItemQuery) (core.Page, error) {
						reads++
						if view != "" {
							t.Fatalf("root request used scoped view %q", view)
						}
						f, err := service.PagingFilter(ctx, core.Filter{Type: core.TypeMovie})
						if err != nil {
							return core.Page{}, err
						}
						responseexpiry.ReportAvailabilityScope(ctx)
						ctx = core.WithCatalogViewer(ctx, viewer)
						return c.BrowseCachedTitleUnion(ctx, core.BrowseQuery{Sort: core.SortTitle, Limit: q.Limit}, []core.Filter{f})
					},
				},
			}
			inst, err := tc.adapter.Mount(ctx, host)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = inst.Close(context.Background()) })
			check := func(wantReads int, want ...string) {
				t.Helper()
				req := httptest.NewRequest(http.MethodGet, "/Items?Recursive=true&IncludeItemTypes=Movie&Limit=10", nil).WithContext(ctx)
				req.Header.Set("X-Emby-Token", "fixture")
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, req)
				var body struct {
					Items            []struct{ Name string }
					TotalRecordCount int
				}
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
					t.Fatalf("root response: %d %s", w.Code, w.Body.String())
				}
				var names []string
				for _, item := range body.Items {
					names = append(names, item.Name)
				}
				if reads != wantReads || body.TotalRecordCount != len(want) || !slices.Equal(names, want) {
					t.Fatalf("root reads=%d titles=%v total=%d, want reads=%d titles=%v", reads, names, body.TotalRecordCount, wantReads, want)
				}
			}
			check(1, "Known Film")
			for range 4 {
				now = now.Add(time.Minute)
				if err := c.RecordConsoleReleaseEvidence(ctx, movies[0].Key, core.Release{ID: "known"}, "f", evidencePolicy, now.Add(time.Hour).Unix(), 0, -1); err != nil {
					t.Fatal(err)
				}
				check(1, "Known Film")
			}
			publish(movies[1].Key, 0)
			check(2, "Known Film", "New Film")
			publish(movies[1].Key, 1)
			check(3, "Known Film")
		})
	}
}
