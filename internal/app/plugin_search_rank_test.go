package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// A plugin library can hold hundreds of songs called "Home". In Vela's search
// they rank beside films and shows by their score, as in 0.4.1, so Home Alone
// is not behind all of them. A search inside the library, and a name only a song
// has, stay as they are.
func TestPluginItemsDoNotLeadASearchByName(t *testing.T) {
	ctx := context.Background()
	a := setupTestAppIn(t, t.TempDir(), true, Options{fixtureDisablePluginWriteChunkBudget: true}, nil)
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "vela": {Enabled: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, film := range []core.Title{
		{Key: core.MovieKey(1), Title: "Home", VoteCount: 4400, Popularity: 8},
		{Key: core.MovieKey(2), Title: "Home Alone", VoteCount: 13400, Popularity: 120},
		{Key: core.MovieKey(3), Title: "Home Alone 2: Lost in New York", VoteCount: 11200, Popularity: 60},
	} {
		film.Type, film.Released, film.Year = core.TypeMovie, time.Now().Add(-20*365*24*time.Hour), 2005
		if err := a.catalog.UpsertTitle(ctx, film, true); err != nil {
			t.Fatal(err)
		}
	}
	preview, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Files: map[string][]byte{"dist/plugin.js": []byte(`function handle(req) { return {status: 200, body: {status: "ok"}}; }`)}, Manifest: []byte(`{
		"id": "community.example.songs", "version": "1.0.0", "name": "Songs", "description": "Songs for a search",
		"ether": {"protocol": 1, "kind": "content", "summary": "Songs",
			"settings": {"fields": [{"key": "globalSearch", "kind": "bool", "label": "Include in global search", "default": true}]},
			"search": {"globalSetting": "globalSearch"},
			"runtime": {"kind": "hosted", "entry": "dist/plugin.js"},
			"capabilities": ["catalog_provider", "kind_resolver"],
			"contributes": {"mediaKinds": [{"key": "song", "label": "Songs", "library": {"name": "Songs"},
				"levels": [{"key": "song", "label": "Song", "playable": true}],
				"present": {"plex": {"base": "movie"}, "mediaBrowser": {"collectionType": "movies"}, "silo": {"type": "Movie"}},
				"browse": {"search": true}, "sync": {"mode": "push"}}]}}}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginsRT.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
	const songs = 150
	var items []core.KindItem
	for i := range songs + 1 {
		item := core.KindItem{ID: fmt.Sprint("song-", i), Level: "song", Title: "Home", Year: 2001, Released: 1704067200}
		if i == songs {
			item.Title = "Quiet Lanterns"
		}
		items = append(items, item)
	}
	if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, "community.example.songs", "song", items); err != nil {
		t.Fatal(err)
	}
	_, library, err := a.pluginsRT.pluginitems.GetByExternal(ctx, "community.example.songs", "song", "song-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	device := core.Device{ID: "d"}
	token, err := grants.Issue(ctx, owner.ID, nil, "vela", device)
	if err == nil {
		_, err = grants.IssueRefresh(ctx, "vela", token, device)
	}
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(a.Handler())
	defer server.Close()
	a.frontends.start(ctx, server.Listener.Addr())
	call := func(method, path, body string, head map[string]string, out any) {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		for k, v := range head {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		if err := json.Unmarshal(w.Body.Bytes(), out); w.Code != 200 || err != nil {
			t.Fatalf("%s: %d %v %.400s", path, w.Code, err, w.Body.String())
		}
	}
	vela := map[string]string{"Authorization": "Bearer " + token, "X-Vela-Device-Id": device.ID}
	type answer struct {
		Items             []struct{ ID, Name string }
		Match, NextCursor string
	}
	search := func(rest string) (out answer) {
		t.Helper()
		call(http.MethodPost, "/vela/v0/search", `{"idempotencyKey":"k",`+rest+`}`, vela, &out)
		return out
	}
	names := func(a answer) (out []string) {
		for _, item := range a.Items {
			out = append(out, item.Name)
		}
		return out
	}
	want := []string{"Home", "Home Alone", "Home Alone 2: Lost in New York", "Home"}
	for _, mode := range []string{`"mode":"fast"`, `"mode":"auto"`, `"mode":"typeahead","intent":"typing","generation":1`} {
		if got := names(search(`"query":"home","limit":12,` + mode)); len(got) != 12 || !slices.Equal(got[:4], want) {
			t.Errorf("home, %s: %q, want %q first", mode, got, want)
		}
	}
	// Every page goes on where the one before it ended.
	var ids []string
	for cursor := ""; ; {
		page := search(fmt.Sprintf(`"query":"home","limit":40,"mode":"auto","cursor":%q`, cursor))
		if page.Match != "title" {
			t.Fatalf("home does not name a title: match %q", page.Match)
		}
		for _, item := range page.Items {
			ids = append(ids, item.ID)
		}
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	slices.Sort(ids)
	if all := len(ids); all != songs+3 || len(slices.Compact(ids)) != all {
		t.Errorf("the pages have %d titles, %d of them different, want %d", all, len(slices.Compact(ids)), songs+3)
	}
	// A name that only a song has still names a title.
	if got := search(`"query":"quiet lanterns","mode":"auto"`); got.Match != "title" || !slices.Equal(names(got), []string{"Quiet Lanterns"}) {
		t.Errorf("quiet lanterns: match %q, %q", got.Match, names(got))
	}
	if got := names(search(fmt.Sprintf(`"query":"home","mode":"fast","limit":50,"library":"%d"`, library))); len(got) != 50 || slices.ContainsFunc(got, func(n string) bool { return n != "Home" }) {
		t.Errorf("inside the library: %q", got)
	}
	var section struct {
		MediaContainer struct{ Metadata []struct{ Title string } }
	}
	call(http.MethodGet, fmt.Sprintf("/library/sections/%d/search?query=home", library), "", map[string]string{"X-Plex-Token": "test-owner", "X-Plex-Client-Identifier": "p"}, &section)
	if n := len(section.MediaContainer.Metadata); n != songs {
		t.Errorf("Plex finds %d songs in the library, want %d", n, songs)
	}
}
