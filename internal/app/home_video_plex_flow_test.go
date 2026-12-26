package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

// Mount the real Plex handler against a fresh, fully upgraded library. The
// viewer's token is already known locally, so a 200 response exercises the
// browse path without resolving a token against Plex's service.
func TestPlexContinueAndSearchWithHomeVideoFolder(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppConfigured(t, true, Options{fixtureDisableAvailability: true}, func(cfg *config.Config) {
		cfg.Catalog.TMDBDisabled = true
		cfg.Frontends = map[string]config.Frontend{"plex": {Enabled: true}}
	})
	if upgrade := store.OnlineUpgrade(ctx, a.db); upgrade.Pending() {
		t.Fatalf("fresh fixture has pending upgrade work: %+v", upgrade)
	}
	if store.DialectOf(a.db) == store.Postgres {
		a.catalog.RunPostgresStoredLexicon(ctx)
	}
	if ready, err := a.catalog.StoredSearchReady(ctx); err != nil || !ready {
		t.Fatalf("ready fixture has no stored search index: ready=%t err=%v", ready, err)
	}
	fixture := seedHomeVideoFlow(t, a)
	var err error
	inst, ok := a.frontends.registry.Instance("plex")
	if !ok {
		inst, err = a.frontends.registry.Mount(ctx, "plex")
		if err != nil {
			t.Fatal(err)
		}
	}
	type item struct {
		RatingKey  string `json:"ratingKey"`
		ViewOffset int64  `json:"viewOffset"`
	}
	type container struct {
		Directory []struct{ Key string }
		Metadata  []item
		Hub       []struct{ Metadata []item }
	}
	get := func(t *testing.T, path string) container {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.RemoteAddr = "192.0.2.20:1234"
		r.Header.Set("Accept", "application/json")
		r.Header.Set("X-Plex-Token", homeVideoPlexToken)
		r.Header.Set("X-Plex-Product", "Plex for Mac")
		r.Header.Set("X-Plex-Platform", "macOS")
		r.Header.Set("X-Plex-Client-Identifier", "home-video-mac")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		var body struct{ MediaContainer container }
		if err := json.Unmarshal(w.Body.Bytes(), &body); w.Code != http.StatusOK || err != nil {
			t.Fatalf("%s: HTTP %d, decode %v, body %s", path, w.Code, err, w.Body)
		}
		for _, hub := range body.MediaContainer.Hub {
			body.MediaContainer.Metadata = append(body.MediaContainer.Metadata, hub.Metadata...)
		}
		return body.MediaContainer
	}
	check := func(withHistory bool) {
		for _, moviesVisible := range []bool{false, true} {
			t.Run(fmt.Sprintf("history=%t/movies-visible=%t", withHistory, moviesVisible), func(t *testing.T) {
				present := core.Presentations{}
				if moviesVisible {
					present = libraries.DefaultCataloguePresentations(core.TypeMovie)
				}
				if err := a.libraries.SetPresent(ctx, core.LibraryMovies, present); err != nil {
					t.Fatal(err)
				}
				a.logs.Clear()
				sections := get(t, "/library/sections")
				hasSection := func(id core.LibraryID) bool {
					return slices.ContainsFunc(sections.Directory, func(dir struct{ Key string }) bool { return dir.Key == fmt.Sprint(id) })
				}
				if hasSection(core.LibraryMovies) != moviesVisible || !hasSection(fixture.library) {
					t.Fatalf("unexpected Plex sections: %+v", sections.Directory)
				}
				deck := get(t, "/hubs/home/continueWatching?count=12").Metadata
				search := func(query string) []item {
					return get(t, "/hubs/search?query="+url.QueryEscape(query)).Metadata
				}
				contains := func(items []item, key string) bool {
					return slices.ContainsFunc(items, func(it item) bool { return it.RatingKey == key })
				}
				movieSearch, personalSearch := search(homeVideoMovieName), search(homeVideoPersonalName)
				if contains(movieSearch, fixture.movie.String()) != moviesVisible || contains(personalSearch, fixture.personal.String()) {
					t.Errorf("search visibility: movie=%+v personal=%+v", movieSearch, personalSearch)
				}
				// For this all-library viewer the unscoped deck still admits movie
				// progress through the published mixed Home Video section.
				if !contains(deck, fixture.movie.String()) || contains(deck, fixture.personal.String()) || contains(deck, fixture.next.String()) != withHistory {
					t.Errorf("Continue Watching membership: %+v", deck)
				}
				for _, it := range deck {
					if it.RatingKey == fixture.movie.String() && it.ViewOffset != homeVideoResume.Milliseconds() {
						t.Errorf("Continue Watching movie offset %d, want %d", it.ViewOffset, homeVideoResume.Milliseconds())
					}
				}
				for _, entry := range a.logs.Entries(100, "", "load in-progress") {
					if strings.Contains(entry.Attrs["err"], `unsupported type "home-video"`) {
						t.Errorf("Plex Continue Watching sent a Home Video type to the catalogue: %v", entry.Attrs["err"])
					}
				}
			})
		}
	}
	check(false)
	// A single completed episode also exercises the owned successor lookup
	// behind the same deck. The movie remains the only unfinished item.
	if err := a.state.Scrobble(ctx, fixture.viewer.ID, fixture.first); err != nil {
		t.Fatal(err)
	}
	if err := a.state.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	check(true)
}

const (
	homeVideoPlexToken    = "home-video-plex-viewer"
	homeVideoMovieName    = "Orchard Paper Lantern"
	homeVideoShowName     = "Fixture series"
	homeVideoPersonalName = "Privately filmed reunion"
	homeVideoResume       = 10 * time.Minute
)

type homeVideoFlowFixture struct {
	viewer                   *core.User
	library                  core.LibraryID
	personal                 core.RatingKey
	movie, show, first, next core.RatingKey
}

func seedHomeVideoFlow(t *testing.T, a *App) homeVideoFlowFixture {
	t.Helper()
	ctx := t.Context()
	const plexID = 730
	if err := a.users.SyncFriends(ctx, []plextv.Friend{{PlexID: plexID, Username: "home-video-viewer", Token: homeVideoPlexToken, AllLibs: true}}); err != nil {
		t.Fatal(err)
	}
	viewer := a.users.ActivePlexUserByPlexID(plexID)
	if viewer == nil || viewer.IsOwner {
		t.Fatal("expected the synced non-owner Plex viewer")
	}
	lib, err := a.libraries.Create(ctx, "Family videos", core.TypeHomeVideo, nil, "show", libraries.DefaultCataloguePresentations(core.TypeHomeVideo), libraries.WithCatalogueSources([]string{}))
	if err != nil {
		t.Fatal(err)
	}
	svc := a.localMediaService()
	root, err := svc.CreateRoot(ctx, lib.ID, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const clip = "Family/" + homeVideoPersonalName + ".mp4"
	if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{{Op: localmedia.OpAdded, Entry: localmedia.Entry{
		RelPath: clip, Size: 1024, ModTime: time.Unix(1700000000, 0), Kind: localmedia.KindVideo,
		Key: localmedia.FileKey{Volume: 1, Index: 1},
	}}}); err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{{RelPath: clip, Kind: "personal"}}); err != nil {
		t.Fatal(err)
	}
	personal, err := svc.ListRecentPersonal(ctx, lib.ID, 2)
	if err != nil || len(personal) != 1 {
		t.Fatalf("Home Video fixture: %v, %v", personal, err)
	}
	personalKey := core.LocalKey(personal[0].FileID)
	movie := core.MovieKey(7301)
	show, first, next := core.ShowKey(7302), core.EpisodeKey(7302, 1, 1), core.EpisodeKey(7302, 1, 2)
	released := time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := a.catalog.UpsertDetailedTitles(ctx, []core.Title{
		{Key: movie, Type: core.TypeMovie, IDs: core.IDs{TMDB: 7301}, Title: homeVideoMovieName, Released: released, ContentRating: "PG"},
		{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: 7302}, Title: homeVideoShowName, Released: released, ContentRating: "TV-PG"},
		{Key: first, Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: 1, Title: "First episode", Released: released},
		{Key: next, Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: 2, Title: "Next episode", Released: released},
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.state.Progress(ctx, viewer.ID, movie, homeVideoResume, time.Hour, "paused"); err != nil {
		t.Fatal(err)
	}
	if err := a.state.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if saved, err := a.state.Get(ctx, viewer.ID, movie); err != nil || saved.ViewOffset != homeVideoResume {
		t.Fatalf("saved progress = %v, %v", saved, err)
	}
	return homeVideoFlowFixture{viewer: viewer, library: lib.ID, personal: personalKey, movie: movie, show: show, first: first, next: next}
}
