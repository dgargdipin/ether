package plex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/personalize"
)

func TestPlexHomeCollectionKeepsSourceOrderAfterVerification(t *testing.T) {
	verified := false
	f := newFixture(func(d *testServerDeps) {
		d.PrioritizeAvailable = func(_ context.Context, items []core.Title) []core.Title {
			if !verified {
				return items
			}
			items = slices.Clone(items)
			slices.SortStableFunc(items, func(a, b core.Title) int {
				if a.Key == alien.Key && b.Key != alien.Key {
					return -1
				}
				if b.Key == alien.Key && a.Key != alien.Key {
					return 1
				}
				return 0
			})
			return items
		}
	})
	defer f.srv.Close()
	second := alien
	second.BackdropPath = "/alien-backdrop.jpg"
	f.catalog.titles[second.Key] = second
	const title = "Fixed movie order"
	f.srv.setRecommender(&fakeRecommender{home: []core.Hub{{
		ID: "home.rsdfzf4yp", Title: title, Context: "hub.home.collection",
		Promoted: true, Type: core.TypeMovie, Items: []core.Title{fightClub, second},
	}}})
	headers := []string{"Accept", "application/json", "X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android"}
	type item struct {
		RatingKey string `json:"ratingKey"`
		ViewCount int    `json:"viewCount"`
	}
	read := func(path string) []item {
		t.Helper()
		res := f.get(t, path, headers...)
		if res.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d: %s", path, res.Code, res.Body)
		}
		var body struct {
			MediaContainer struct {
				Metadata []item `json:"Metadata"`
				Hub      []struct {
					Title    string `json:"title"`
					Key      string `json:"key"`
					Metadata []item `json:"Metadata"`
				} `json:"Hub"`
			} `json:"MediaContainer"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		for _, hub := range body.MediaContainer.Hub {
			if hub.Title == title {
				path = hub.Key
				more := f.get(t, path, headers...)
				if more.Code != http.StatusOK {
					t.Fatalf("%s: HTTP %d: %s", path, more.Code, more.Body)
				}
				if err := json.Unmarshal(more.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(hub.Metadata, body.MediaContainer.Metadata) {
					t.Fatalf("%s: continued row differs from hub: %+v vs %+v", path, body.MediaContainer.Metadata, hub.Metadata)
				}
				return hub.Metadata
			}
		}
		t.Fatalf("%s: missing %q hub", path, title)
		return nil
	}
	paths := []string{"/hubs", "/hubs/promoted"}
	want := []item{{RatingKey: fightClub.Key.String()}, {RatingKey: alien.Key.String()}}
	for _, path := range paths {
		if got := read(path); !slices.Equal(got, want) {
			t.Fatalf("%s before scrobble: got %+v, want %+v", path, got, want)
		}
	}
	verified = true // Movie details verified a playable source before the scrobble.
	if res := f.request(t, "PUT", "/:/scrobble?identifier=com.plexapp.plugins.library&key="+alien.Key.String(), nil); res.Code != http.StatusOK {
		t.Fatalf("scrobble: HTTP %d: %s", res.Code, res.Body)
	}
	want[1].ViewCount = 1
	for _, path := range paths {
		if got := read(path); !slices.Equal(got, want) {
			t.Fatalf("%s after scrobble: got %+v, want %+v", path, got, want)
		}
	}
}

func hubRows(t *testing.T, body []byte) []struct {
	ID   string `json:"hubIdentifier"`
	Size int    `json:"size"`
} {
	t.Helper()
	var v struct {
		MediaContainer struct {
			Hub []struct {
				ID   string `json:"hubIdentifier"`
				Size int    `json:"size"`
			} `json:"Hub"`
		} `json:"MediaContainer"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	return v.MediaContainer.Hub
}

type paintedHub struct {
	ID    string `json:"hubIdentifier"`
	Title string `json:"title"`
	Style string `json:"style"`
	Size  int    `json:"size"`
	Art   []string
}

func paintedHomeHubs(t *testing.T, body []byte) []paintedHub {
	t.Helper()
	var v struct {
		MediaContainer struct {
			Hub []struct {
				ID       string `json:"hubIdentifier"`
				Title    string `json:"title"`
				Style    string `json:"style"`
				Size     int    `json:"size"`
				Metadata []struct {
					Art   string `json:"art"`
					Thumb string `json:"thumb"`
				} `json:"Metadata"`
			} `json:"Hub"`
		} `json:"MediaContainer"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	out := make([]paintedHub, 0, len(v.MediaContainer.Hub))
	for _, h := range v.MediaContainer.Hub {
		row := paintedHub{ID: h.ID, Title: h.Title, Style: h.Style, Size: h.Size}
		for _, m := range h.Metadata {
			row.Art = append(row.Art, m.Art)
		}
		out = append(out, row)
	}
	return out
}

func iosHomeHeaders() []string {
	return []string{"Accept", "application/json", "X-Plex-Product", "Plex for iOS", "X-Plex-Platform", "iOS", "X-Plex-Device", "iPhone"}
}

func TestPromotedDropsEmptyRestrictedAndDuplicateHubs(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	blocked := fightClub
	blocked.Adult = true
	blocked.Title = "Not shown"
	f.srv.setRecommender(&fakeRecommender{home: []core.Hub{
		{ID: "home.movies.recent", Title: "Recent movies", Promoted: true, Items: []core.Title{fightClub}},
		{ID: "home.movies.recent", Title: "Recent movies again", Promoted: true, Items: []core.Title{alien}},
		{ID: "home.blocked", Title: "Blocked", Promoted: true, Items: []core.Title{blocked}},
		{ID: "home.continue", Title: "Continue Watching", Promoted: true},
	}})

	for _, path := range []string{"/hubs", "/hubs/promoted"} {
		rows := hubRows(t, f.get(t, path, "Accept", "application/json", "X-Plex-Product", "Plex for Android", "X-Plex-Platform", "Android").Body.Bytes())
		seen := map[string]int{}
		for _, h := range rows {
			if h.Size == 0 {
				t.Errorf("%s: empty hub %s", path, h.ID)
			}
			seen[h.ID]++
		}
		if seen["home.movies.recent"] != 1 {
			t.Errorf("%s: home.movies.recent count = %d, rows %+v", path, seen["home.movies.recent"], rows)
		}
		if seen["home.blocked"] != 0 || seen["home.continue"] != 0 {
			t.Errorf("%s: empty rows survived: %+v", path, rows)
		}
	}
}

func TestSectionHubIdentifierOnce(t *testing.T) {
	rec := &contextualRecommender{fakeRecommender: fakeRecommender{
		section: map[core.MediaType][]core.Hub{
			core.TypeMovie: {{ID: "movie.recentlyadded.1", Title: "Recently Added again", Type: core.TypeMovie, Promoted: true, Items: []core.Title{alien}}},
		},
	}}
	f := newContextualFixture(t, rec)
	rows := hubRows(t, f.get(t, "/hubs/sections/1", "Accept", "application/json").Body.Bytes())
	n := 0
	for _, h := range rows {
		if h.ID == "movie.recentlyadded.1" {
			n++
		}
		if h.Size == 0 {
			t.Errorf("empty section hub %s", h.ID)
		}
	}
	if n != 1 {
		t.Fatalf("movie.recentlyadded.1 appears %d times: %+v", n, rows)
	}
}

func TestHomeRowOrderStableAcrossSessionAndCount(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	for i := int64(1); i <= 80; i++ {
		title := fightClub
		title.Key = core.MovieKey(10000 + i)
		title.Title = fmt.Sprintf("Comedy %d", i)
		title.Genres = []string{"Comedy"}
		title.Rating = 8.5
		title.VoteCount = 10000
		title.Popularity = 100
		f.catalog.titles[title.Key] = title
	}
	e, err := personalize.New(personalize.Options{DB: discoveryDB(t), Catalog: f.catalog, State: f.srv.state(), RefreshEvery: -1, FlushEvery: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	f.srv.setRecommender(e)
	if err := e.Rebuild(context.Background(), &ownerUser); err != nil {
		t.Fatal(err)
	}
	headers := func(session string) []string {
		return []string{"Accept", "application/json", "X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android", "X-Plex-Device", "SHIELD Android TV", "X-Plex-Session-Identifier", session}
	}
	first := hubRows(t, f.get(t, "/hubs?count=12", headers("session-a")...).Body.Bytes())
	second := hubRows(t, f.get(t, "/hubs?count=4", headers("session-b")...).Body.Bytes())
	if len(first) == 0 || len(first) != len(second) {
		t.Fatalf("row counts %d and %d: %+v vs %+v", len(first), len(second), first, second)
	}
	for i := range first {
		if first[i].ID != second[i].ID || first[i].Size == 0 || second[i].Size == 0 {
			t.Fatalf("order changed or empty at %d: %+v vs %+v", i, first, second)
		}
	}
}

func TestIOSHomeKeepsArtlessRowsInDesignerOrder(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.srv.setRecommender(&fakeRecommender{home: []core.Hub{
		{ID: "home.trending", Title: "Trending Now", Promoted: true, Items: []core.Title{alien}},
		{ID: "home.because", Title: "Because You Watched", Promoted: true, Items: []core.Title{fightClub}},
		{ID: "home.shortontime", Title: "Short on Time", Promoted: true, Items: []core.Title{alien}},
	}})

	for _, path := range []string{"/hubs", "/hubs/promoted"} {
		rows := paintedHomeHubs(t, f.get(t, path, iosHomeHeaders()...).Body.Bytes())
		if len(rows) != 3 || rows[0].ID != "home.trending" || rows[1].ID != "home.because" || rows[2].ID != "home.shortontime" {
			t.Fatalf("%s: rows moved or omitted: %+v", path, rows)
		}
		for _, row := range rows {
			if row.Size != 1 || row.Style != "shelf" {
				t.Fatalf("%s: shelf lost a card or was made a hero: %+v", path, rows)
			}
		}
	}
}

func TestIOSHomeKeepsReadyHeroAndTrending(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.state.set(ownerUser.ID, core.WatchStatus{Key: fightClub.Key, ViewOffset: 60_000, LastViewedAt: fixedNow})
	f.srv.setRecommender(&fakeRecommender{home: []core.Hub{
		{ID: "home.trending", Title: "Trending Now", Promoted: true, Items: []core.Title{fightClub}},
		{ID: "home.because", Title: "Because You Watched", Promoted: true, Items: []core.Title{alien}},
	}})

	for _, path := range []string{"/hubs", "/hubs/promoted"} {
		rows := paintedHomeHubs(t, f.get(t, path, iosHomeHeaders()...).Body.Bytes())
		if len(rows) < 3 || rows[0].ID != "home.continue" || rows[0].Style != "hero" || rows[1].ID != "home.trending" || rows[1].Style != "shelf" {
			t.Fatalf("%s: ready rows = %+v", path, rows)
		}
		if rows[0].Size == 0 || rows[0].Art[0] == "" {
			t.Fatalf("%s: ready hero lost art: %+v", path, rows[0])
		}
	}
}

type brokenCollectionRows struct {
	calls atomic.Int32
	stall time.Duration
	err   error
}

func (b *brokenCollectionRows) HomeRowsFor(ctx context.Context, _ *core.User, _ core.HubContext) ([]core.CollectionRow, error) {
	b.calls.Add(1)
	if b.stall > 0 {
		select {
		case <-time.After(b.stall):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, b.err
}

func (b *brokenCollectionRows) LayoutRow(context.Context, *core.User, core.HubContext, string) (*core.CollectionRow, error) {
	return nil, b.err
}

func TestBrokenCollectionCannotStallOrEmptyHubs(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	for i := int64(1); i <= 40; i++ {
		title := fightClub
		title.Key = core.MovieKey(20000 + i)
		title.Title = fmt.Sprintf("Sci-Fi %d", i)
		title.Genres = []string{"Science Fiction"}
		title.Rating = 8.5
		title.VoteCount = 10000
		title.Popularity = 100
		f.catalog.titles[title.Key] = title
	}
	broken := &brokenCollectionRows{stall: 2 * time.Second, err: errors.New("broken collection")}
	e, err := personalize.New(personalize.Options{
		DB:            discoveryDB(t),
		Catalog:       f.catalog,
		State:         f.srv.state(),
		Collections:   broken,
		SourceTimeout: 80 * time.Millisecond,
		RefreshEvery:  -1,
		FlushEvery:    time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	f.srv.setRecommender(e)
	if err := e.Rebuild(context.Background(), &ownerUser); err != nil {
		t.Fatal(err)
	}

	headers := []string{"Accept", "application/json", "X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android", "X-Plex-Device", "SHIELD Android TV"}
	for _, path := range []string{"/hubs", "/hubs/promoted"} {
		res := f.get(t, path, headers...)
		rows := hubRows(t, res.Body.Bytes())
		if len(rows) == 0 {
			t.Fatalf("%s returned empty hubs when collection was broken", path)
		}
	}
	// Wait for the background owner-row attempt to finish (bounded by SourceTimeout=80ms),
	// then verify repeated /hubs and /hubs/promoted calls are served from cache without
	// re-invoking HomeRowsFor.
	time.Sleep(150 * time.Millisecond)
	callsAfterFirst := broken.calls.Load()
	for i := 0; i < 3; i++ {
		for _, path := range []string{"/hubs", "/hubs/promoted"} {
			rows := hubRows(t, f.get(t, path, headers...).Body.Bytes())
			if len(rows) == 0 {
				t.Fatalf("%s call %d returned empty hubs", path, i)
			}
		}
	}
	if got := broken.calls.Load(); got != callsAfterFirst {
		t.Fatalf("HomeRowsFor called %d times on cached hubs, want %d", got, callsAfterFirst)
	}
}

// Supply deterministic producer hubs while exercising the saved Designer layout.
type designerHomeRecommender struct {
	*fakeRecommender
	engine *personalize.Engine
}

func (r designerHomeRecommender) ViewerHomeLayoutStamp() string {
	return r.engine.ViewerHomeLayoutStamp()
}

func (r designerHomeRecommender) FinalizeNeutralHome(ctx context.Context, user *core.User, sit core.HomeSituation, section string, rows []core.NeutralHomeRow) ([]core.NeutralHomeRow, error) {
	return r.engine.FinalizeNeutralHome(ctx, user, sit, section, rows)
}

func (r designerHomeRecommender) HomeRowPinnedPosition(ctx context.Context, u *core.User, hc core.HubContext, id string) int {
	return r.engine.HomeRowPinnedPosition(ctx, u, hc, id)
}

func TestHomeExcludeContinueKeepsDesignerSlots(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	resume := core.WatchStatus{Key: fightClub.Key, ViewOffset: time.Minute, LastViewedAt: fixedNow}
	f.state.set(ownerUser.ID, resume)
	engine, err := personalize.New(personalize.Options{DB: discoveryDB(t), Catalog: f.catalog, State: f.srv.state(), RefreshEvery: -1, FlushEvery: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	audience := core.Audience{Mode: core.AudienceEveryone}
	page := core.RowPage{Key: core.PageHome, ListOrder: true, Rows: []core.Row{
		{Source: core.RowSource{Kind: personalize.KindTrending}, Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: audience}},
		{Source: core.RowSource{Kind: personalize.KindContinue}, Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: audience}},
	}}
	if page, err = engine.SavePage(t.Context(), page); err != nil {
		t.Fatal(err)
	}
	hubs := []core.Hub{
		{ID: "home.trending", Title: "Trending Today", Promoted: true, Type: core.TypeMovie, Items: []core.Title{alien}},
		{ID: "home.popular", Title: "Popular", Promoted: true, Type: core.TypeMovie, Items: []core.Title{alien}},
	}
	f.srv.setRecommender(designerHomeRecommender{engine: engine, fakeRecommender: &fakeRecommender{
		home: hubs, section: map[core.MediaType][]core.Hub{core.TypeMovie: hubs},
	}})
	for _, test := range []struct {
		path string
		want []string
	}{
		{"/hubs", []string{"home.trending", "home.continue"}},
		{"/hubs/promoted", []string{"home.trending", "home.continue"}},
		{"/hubs/promoted?contentDirectoryID=1,2&pinnedContentDirectoryID=1,2", []string{"home.trending@1", "home.continue"}},
		{"/hubs?excludeContinueWatching=1", []string{"home.trending"}},
		{"/hubs/promoted?excludeContinueWatching=1", []string{"home.trending"}},
	} {
		res := f.get(t, test.path, jsonAccept...)
		if got := hubIDs(t, res.Body.Bytes()); !slices.Equal(got, test.want) {
			t.Errorf("%s = %v, want %v", test.path, got, test.want)
		}
	}

	// Plex Web, Desktop, mobile and Apple TV still receive the moved shelf
	// in Designer order through promoted Home.
	const projection = "contentDirectoryID=1&excludeElements=Actor,Collection&excludeFields=file,tagline"
	products := []string{
		"Plex Web",
		"Plex Desktop",
		"Plex for iOS",
		"Plex for Android (Mobile)",
		"Plex for Apple TV",
	}
	for _, product := range products {
		headers := []string{"Accept", "application/json", "X-Plex-Product", product}
		home := projection + "&pinnedContentDirectoryID=1,2&count=20"
		if got := hubIDs(t, f.get(t, "/hubs/continueWatching?"+home, headers...).Body.Bytes()); len(got) != 0 {
			t.Errorf("%s returned a standalone Continue Watching deck with explicit pins: %v", product, got)
		}
		promoted := "/hubs/promoted?" + home + "&excludeContinueWatching=1"
		response := f.get(t, promoted, headers...)
		if got := hubIDs(t, response.Body.Bytes()); !slices.Equal(got, []string{"home.trending@1", movedContinueHubID}) {
			t.Fatalf("%s promoted hubs = %v", product, got)
		}
		var envelope struct{ MediaContainer model.MediaContainer }
		if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		row := envelope.MediaContainer.Hub[1]
		if row.Style != "shelf" || row.Type != "mixed" || row.Context != "hub."+movedContinueHubID ||
			row.Key != movedContinueItemURL || len(row.Metadata) != 1 ||
			row.Metadata[0].RatingKey != fightClub.Key.String() || row.Metadata[0].ViewOffset != resume.ViewOffset.Milliseconds() {
			t.Fatalf("%s did not return the ordinary shelf with the expected resume card", product)
		}
		queries := []string{
			"?pinnedContentDirectoryID=1",
			"",
			"?contentDirectoryID=1,2&pinnedContentDirectoryID=1,2&excludeContinueWatching=1",
			"?contentDirectoryID=1,2&excludeContinueWatching=1",
		}
		for _, query := range queries {
			if got := hubIDs(t, f.get(t, "/hubs/promoted"+query, headers...).Body.Bytes()); len(got) < 2 || got[1] != movedContinueHubID {
				t.Errorf("%s promoted hubs %q = %v", product, query, got)
			}
			if got := hubIDs(t, f.get(t, "/hubs/continueWatching"+query, headers...).Body.Bytes()); len(got) != 0 {
				t.Errorf("%s native deck %q = %v", product, query, got)
			}
		}
		for _, id := range []string{movedContinueHubID, "home.continue"} {
			if got := hubIDs(t, f.get(t, "/hubs/promoted?pinnedContentDirectoryID=1&identifier="+id, headers...).Body.Bytes()); !slices.Equal(got, []string{movedContinueHubID}) {
				t.Errorf("%s selected shelf %q = %v", product, id, got)
			}
		}

		// Plex Web and Desktop send their only pin this way for Home, which
		// already shows the moved row. In the other apps the same request may
		// be a library's own page.
		var want []string
		if product != "Plex Web" && product != "Plex Desktop" {
			want = []string{"continueWatching"}
		}
		if got := hubIDs(t, f.get(t, "/hubs/continueWatching?contentDirectoryID=1", headers...).Body.Bytes()); !slices.Equal(got, want) {
			t.Errorf("%s one directory: Continue Watching = %v, want %v", product, got, want)
		}
		items := row.Key + "?X-Plex-Container-Start=0&X-Plex-Container-Size=12"
		before := decodeJSON(t, f.get(t, items, headers...))
		if before["totalSize"] != float64(1) {
			t.Errorf("%s item refresh has totalSize %v, want 1", product, before["totalSize"])
		}
	}

	tvProducts := []string{"Plex for Android (TV)", "Plex for Amazon FireTV", "Plex for Fire TV"}
	for _, product := range tvProducts {
		headers := []string{"Accept", "application/json", "X-Plex-Product", product}
		for _, query := range []string{
			"",
			"?pinnedContentDirectoryID=1",
			"?" + projection,
			"?" + projection + "&pinnedContentDirectoryID=1,2&count=20&excludeContinueWatching=1",
			"?contentDirectoryID=1&excludeContinueWatching=1",
			"?contentDirectoryID=1,2&excludeContinueWatching=1",
		} {
			response := f.get(t, "/hubs/continueWatching"+query, headers...)
			var envelope struct{ MediaContainer model.MediaContainer }
			if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}
			deck := envelope.MediaContainer.Hub
			if len(deck) != 1 || deck[0].HubIdentifier != "continueWatching" || len(deck[0].Metadata) != 1 ||
				deck[0].Metadata[0].RatingKey != fightClub.Key.String() ||
				deck[0].Metadata[0].ViewOffset != resume.ViewOffset.Milliseconds() {
				t.Errorf("%s native deck %q did not return the expected resume card", product, query)
			}
			promoted := hubIDs(t, f.get(t, "/hubs/promoted"+query, headers...).Body.Bytes())
			if len(promoted) == 0 || slices.Contains(promoted, "home.continue") || slices.Contains(promoted, movedContinueHubID) {
				t.Errorf("%s promoted hubs %q = %v, want other Home rows without Continue Watching", product, query, promoted)
			}
		}
	}
	if rec := f.get(t, "/:/scrobble?key="+fightClub.Key.String()+"&identifier=com.plexapp.plugins.library"); rec.Code != http.StatusOK {
		t.Fatalf("scrobble: HTTP %d", rec.Code)
	}
	refreshed := decodeJSON(t, f.get(t, movedContinueItemURL+"?X-Plex-Container-Start=0&X-Plex-Container-Size=12",
		"Accept", "application/json", "X-Plex-Product", "Plex for Android (TV)"))
	if refreshed["totalSize"] != float64(0) {
		t.Errorf("item refresh after playback has totalSize %v, want 0", refreshed["totalSize"])
	}

	slices.Reverse(page.Rows)
	if _, err = engine.SavePage(t.Context(), page); err != nil {
		t.Fatal(err)
	}
	f.state.set(ownerUser.ID, resume)
	for _, product := range append(products, tvProducts...) {
		headers := []string{"Accept", "application/json", "X-Plex-Product", product}
		home := projection + "&pinnedContentDirectoryID=1,2&count=20"
		if got := hubIDs(t, f.get(t, "/hubs/continueWatching?"+home, headers...).Body.Bytes()); !slices.Equal(got, []string{"continueWatching"}) {
			t.Errorf("%s first-slot deck = %v", product, got)
		}
		if got := hubIDs(t, f.get(t, "/hubs/promoted?"+home+"&excludeContinueWatching=1", headers...).Body.Bytes()); !slices.Equal(got, []string{"home.trending@1"}) {
			t.Errorf("%s first-slot promoted hubs = %v", product, got)
		}
	}
}

func TestScopedHomeExcludeContinueMatchesHubsSlotOrder(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.state.set(ownerUser.ID, core.WatchStatus{Key: fightClub.Key, ViewOffset: 60_000, LastViewedAt: fixedNow})
	engine, err := personalize.New(personalize.Options{DB: discoveryDB(t), Catalog: f.catalog, State: f.srv.state(), RefreshEvery: -1, FlushEvery: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	audience := core.Audience{Mode: core.AudienceEveryone}
	pin2 := core.RowPlacement{Mode: core.PlacementPinned, Position: 2, Audience: audience}
	saved, err := engine.SavePage(t.Context(), core.RowPage{
		Key:       core.PageHome,
		ListOrder: true,
		Rows: []core.Row{
			{Source: core.RowSource{Kind: personalize.KindContinue}, Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: audience}},
			{Source: core.RowSource{Kind: personalize.KindPopular}, Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: audience}},
			{Source: core.RowSource{Kind: personalize.KindTrending}, Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: audience}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	saved.Variants = []core.PageVariant{{
		Viewer: ownerUser.ID,
		Rows:   []core.RowOverride{{Row: saved.Rows[2].ID, Placement: &pin2}},
	}}
	if _, err = engine.SavePage(t.Context(), saved); err != nil {
		t.Fatal(err)
	}
	movieHubs := []core.Hub{
		{ID: "home.popular", Title: "Popular", Promoted: true, Type: core.TypeMovie, Items: []core.Title{alien}},
		{ID: "home.trending", Title: "Trending Today", Promoted: true, Type: core.TypeMovie, Items: []core.Title{alien}},
	}
	f.srv.setRecommender(designerHomeRecommender{engine: engine, fakeRecommender: &fakeRecommender{
		home:    movieHubs,
		section: map[core.MediaType][]core.Hub{core.TypeMovie: movieHubs},
	}})
	for _, tc := range []struct {
		path string
		want []string
	}{
		{"/hubs?excludeContinueWatching=1", []string{"home.trending", "home.popular"}},
		{"/hubs/promoted?contentDirectoryID=1&pinnedContentDirectoryID=1,2&excludeContinueWatching=1", []string{"home.trending@1", "home.popular@1"}},
	} {
		res := f.get(t, tc.path, iosHomeHeaders()...)
		if got := hubIDs(t, res.Body.Bytes()); !slices.Equal(got, tc.want) {
			t.Errorf("%s = %v, want %v", tc.path, got, tc.want)
		}
	}
}
