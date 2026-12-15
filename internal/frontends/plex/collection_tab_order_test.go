package plex

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPlexAndJellyfinCollectionTabOrder(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.Catalog{HideFranchiseCollections: true}
	cat, err := catalog.New(db, nil, cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	cols, err := collections.New(db, cat, nil, collections.WithCatalogConfig(func() config.Catalog { return cfg }))
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for index, name := range []string{"Trending This Week", "New Releases", "Newly Created"} {
		id := index + 1
		key := core.MovieKey(int64(id))
		exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,released_ts,browsable)
			VALUES(?,'movie',?,'Movie','movie',1600000000,1)`, key, id)
		raw := fmt.Sprintf(`{"name":%q,"sortTitle":%q,"mediaType":"movie","folder":"From Add-on","sources":[{"kind":"catalog"}],"refresh":"daily","browseInApps":true}`, name, string(rune('A'+index)))
		exec(`INSERT INTO collections_specs(id,spec_json,browse_type,browse_mode,last_built_at,build_hash,item_count)
			VALUES(?,?,'movie',1,1600000000,'fixture',1)`, id, raw)
		exec(`INSERT INTO collections_members(spec_id,pos,key) VALUES(?,0,?)`, id, key)
		if id == 2 {
			if err := cols.SetCollectionTabOrder(ctx, core.CollectionOrderCustom, nil); err != nil {
				t.Fatal(err)
			}
			if err := cols.SetCollectionTabOrder(ctx, core.CollectionOrderCustom, []string{"2", "1"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	exec(`INSERT INTO collections_specs(id,spec_json) VALUES(4,'{"name":17}')`)
	active := func(context.Context, int64) (*core.User, error) { return &ownerUser, nil }
	exp := experience.NewDirectService(experience.ServiceDeps{
		Active: active, Catalog: cat, Collections: cols, Franchises: cat, CollectionMemberCounts: cat.CollectionMemberCounts,
		Libraries:  []experience.Library{{ID: 1, Type: core.TypeMovie}},
		Visibility: experience.Visibility{SectionFor: func(core.MediaType) (int, bool) { return 1, true }},
	})
	p := newFixture(func(d *testServerDeps) { d.Experience = exp })
	t.Cleanup(func() { _ = p.srv.Close() })
	j, err := (mediabrowser.Jellyfin{MachineID: "test"}).Mount(ctx, frontend.Host{
		Experience: exp,
		Identity:   frontendtest.Identity{ResolveFunc: func(ctx context.Context, _ string) (*core.User, error) { return active(ctx, ownerUser.ID) }},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close(context.Background()) })
	assertOrder := func(rec *httptest.ResponseRecorder, names ...string) {
		t.Helper()
		body := rec.Body.String()
		pos := -1
		for _, name := range names {
			at := strings.Index(body, `"`+name+`"`)
			if rec.Code != http.StatusOK || at <= pos {
				t.Fatalf("expected %v in HTTP %d: %s", names, rec.Code, body)
			}
			pos = at
		}
	}
	jellyfin := func(query string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/Items?IncludeItemTypes=BoxSet"+query, nil)
		r.Header.Set("X-Emby-Token", "grant")
		w := httptest.NewRecorder()
		j.Handler().ServeHTTP(w, r)
		return w
	}
	for _, mode := range []core.CollectionTabOrder{core.CollectionOrderAlphabetical, core.CollectionOrderCustom} {
		if err := cols.SetCollectionTabOrder(ctx, mode, nil); err != nil {
			t.Fatal(err)
		}
	}
	assertOrder(p.get(t, "/library/sections/1/collections", "Accept", "application/json"), "New Releases", "Trending This Week", "Newly Created")
	assertOrder(jellyfin(""), "New Releases", "Trending This Week", "Newly Created")
	assertOrder(p.get(t, "/library/sections/1/collections?sort=titleSort", "Accept", "application/json"), "New Releases", "Trending This Week", "Newly Created")
	assertOrder(p.get(t, "/library/sections/1/all?type=18&sort=titleSort:asc,addedAt:desc&X-Plex-Container-Start=0&X-Plex-Container-Size=50", "Accept", "application/json"), "New Releases", "Trending This Week", "Newly Created")
	assertOrder(jellyfin("&SortBy=SortName"), "New Releases", "Trending This Week", "Newly Created")
	if err := cols.SetCollectionTabOrder(ctx, core.CollectionOrderExisting, nil); err != nil {
		t.Fatal(err)
	}
	assertOrder(jellyfin("&SortBy=SortName"), "Trending This Week", "New Releases", "Newly Created")
}
