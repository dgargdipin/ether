package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// archiveProvider answers a title search with library titles, whose genres it
// does not state, and one title the library does not have.
type archiveProvider struct{ searchDown }

func (archiveProvider) SearchMulti(context.Context, string, int) (*tmdb.Paged[tmdb.MultiResult], error) {
	found := &tmdb.Paged[tmdb.MultiResult]{Page: 1, TotalPages: 1}
	for id, title := range []string{"Archive Always", "Archive Changed", "Archive Allowed", "Archive Elsewhere"} {
		found.Results = append(found.Results, tmdb.MultiResult{ID: int64(id + 1), MediaType: "movie", Title: title, ReleaseDate: "2020-01-10", Popularity: 9, VoteCount: 400, VoteAverage: 7})
	}
	return found, nil
}

// A search also shows what the metadata provider answers. It must not bring
// back a title whose genre the viewer's parental controls block.
func TestSearchKeepsBlockedGenresOutOfProviderAnswers(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	a.catalog.SetTMDB(archiveProvider{})
	for id, title := range []core.Title{
		{Title: "Archive Always", Genres: []string{"Horror"}},
		{Title: "Archive Changed", Genres: []string{"Drama"}},
		{Title: "Archive Allowed", Genres: []string{"Drama"}},
	} {
		title.IDs.TMDB, title.Key, title.Type = int64(id+1), core.MovieKey(int64(id+1)), core.TypeMovie
		title.Released, title.Year = time.Date(2020, 1, 10, 0, 0, 0, 0, time.UTC), 2020
		title.ContentRating, title.Runtime, title.VoteCount, title.Rating = "PG", 90*time.Minute, 400, 7
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	local, _ := identity.NewLocal(a.db)
	viewer, err := local.CreateViewer(ctx, "child", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.safety.Put(ctx, viewer, safety.Policy{BlockedGenres: []string{"Horror"}}); err != nil {
		t.Fatal(err)
	}
	plex, _ := a.frontends.registry.Instance("plex")
	jellyfin, err := a.frontends.registry.Mount(ctx, "jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	vela, err := a.frontends.registry.Mount(ctx, "vela")
	if err != nil {
		t.Fatal(err)
	}
	plexToken, err := a.users.IssueDelegation(ctx, viewer)
	if err != nil {
		t.Fatal(err)
	}
	grants, _ := identity.NewGrants(a.db, a.users, time.Hour, nil)
	jellyfinToken, _ := grants.Issue(ctx, viewer, nil, "jellyfin", core.Device{ID: "tv"})
	velaToken, _ := grants.Issue(ctx, viewer, nil, "vela", core.Device{ID: "vela-device-0123456789"})
	search := map[string]func() string{}
	add := func(name string, h http.Handler, method, path, body string, header map[string]string) {
		search[name] = func() string {
			r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
			r.RemoteAddr = "192.168.1.20:1234"
			r.Header.Set("Accept", "application/json")
			r.Header.Set("Content-Type", "application/json")
			for k, v := range header {
				r.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("%s search: %d %s", name, w.Code, w.Body)
			}
			return w.Body.String()
		}
	}
	add("plex", plex.Handler(), "GET", "/hubs/search?query=archive&limit=20", "", map[string]string{"X-Plex-Token": plexToken, "X-Plex-Client-Identifier": "tv"})
	add("jellyfin", jellyfin.Handler(), "GET", "/Items?searchTerm=archive&Recursive=true&Limit=20", "", map[string]string{"Authorization": `MediaBrowser Client="TV", Device="tv", DeviceId="tv", Version="1", Token="` + jellyfinToken + `"`})
	add("vela", vela.Handler(), "POST", "/vela/v0/search", `{"query":"archive","mode":"fast","idempotencyKey":"k","limit":20}`, map[string]string{"Authorization": "Bearer " + velaToken, "X-Vela-Device-Id": "vela-device-0123456789"})

	// The provider's answer is there once its own title is.
	answered := func(name string) string {
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			body := search[name]()
			if strings.Contains(body, "Archive Elsewhere") {
				return body
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s search never showed the provider's answer: %s", name, body)
			}
		}
	}
	check := func(when string, changed bool) {
		t.Helper()
		for name := range search {
			body := answered(name)
			if strings.Contains(body, "Archive Always") {
				t.Errorf("%s, %s search: a title with a blocked genre came back with the provider's answer", when, name)
			}
			if !strings.Contains(body, "Archive Allowed") {
				t.Errorf("%s, %s search: an allowed title is missing", when, name)
			}
			if got := strings.Contains(body, "Archive Changed"); got == changed {
				t.Errorf("%s, %s search: the title that got a blocked genre is shown = %v", when, name, got)
			}
		}
	}
	check("before", false)
	if err := a.catalog.EditTitle(ctx, core.MovieKey(2), catalog.TitleEdit{Fields: map[string]json.RawMessage{"genres": json.RawMessage(`["Drama","Horror"]`)}}); err != nil {
		t.Fatal(err)
	}
	check("after", true)
}
