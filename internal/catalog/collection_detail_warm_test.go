package catalog_test

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// Keep collection schema fixtures local so other catalogue tests retain their
// standalone schema and query plans.
func openCollectionLibraryCatalogDB(t *testing.T) *sql.DB {
	t.Helper()
	db := store.OpenTest(t)
	for _, query := range []string{
		`CREATE TABLE collections_specs (id BIGINT PRIMARY KEY, spec_json TEXT NOT NULL, owner_user_id BIGINT NOT NULL DEFAULT 0, builtin INTEGER NOT NULL DEFAULT 0,
			last_built_at BIGINT NOT NULL DEFAULT 0)`,
		`CREATE TABLE collections_members (spec_id BIGINT NOT NULL, pos INTEGER NOT NULL, key BIGINT NOT NULL, shared INTEGER NOT NULL DEFAULT 1, PRIMARY KEY (spec_id, pos))`,
		`INSERT INTO schema_migrations(component,version) VALUES('collections',3)`,
	} {
		if _, err := db.ExecContext(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestCollectionLibraryWarmsHandPickedSummaryForRestrictedViewer(t *testing.T) {
	ctx := t.Context()
	db := openCollectionLibraryCatalogDB(t)
	client := tmdb.New("testkey", nil, tmdb.WithBaseURL(fakeTMDB(t).URL))
	t.Cleanup(client.Close)
	c, err := catalog.New(db, client, config.Catalog{Region: "US"}, nil,
		catalog.WithLibraryPolicies(catalog.LibraryPolicies{MovieRules: []core.LibraryExclusion{{
			Name: "Excluded keyword", Match: "all", Scope: core.VisibilityEverywhere,
			Rules: []core.CollectionRule{{Field: "keyword", Op: "in", Value: json.RawMessage(`["dual identity"]`)}},
		}}}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	libs, err := libraries.New(ctx, db, libraries.Options{})
	if err != nil {
		t.Fatal(err)
	}
	lib, err := libs.CreateCollection(ctx, "Kids Movies", 71, core.TypeMovie, core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	c.SetTMDBDemand(func() catalog.TMDBDemand { return catalog.TMDBDemand{} })
	key := core.MovieKey(551)
	title := core.Title{Key: key, Type: core.TypeMovie, IDs: core.IDs{TMDB: 551}, Title: "Family Fun",
		Released: time.Date(2020, 5, 1, 0, 0, 0, 0, time.UTC)}
	if err := c.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO collections_members(spec_id,pos,key,shared) VALUES (71,0,?,1)`, key); err != nil {
		t.Fatal(err)
	}

	owner := &core.User{ID: 1, IsOwner: true}
	viewer := &core.User{ID: 2, AllowedLibraries: []core.LibraryID{lib.ID}, MaxContentRating: "PG"}
	check := func(u *core.User, want int) {
		t.Helper()
		viewCtx := core.WithCatalogViewer(ctx, u)
		page, err := c.Browse(viewCtx, core.BrowseQuery{Filter: core.Filter{
			Type: core.TypeMovie, CollectionMembers: lib.CollectionID, MaxContentRating: u.MaxContentRating,
		}, Limit: 10})
		if err != nil || len(page.Items) != want {
			t.Fatalf("viewer %d browse: %+v, %v, want %d titles", u.ID, page, err, want)
		}
		searchCtx := core.WithSearchLocalOnly(core.WithExplicitSearch(viewCtx))
		items, err := c.Search(searchCtx, "family fun", []core.MediaType{core.TypeMovie}, 10)
		if err != nil || len(items) != want {
			t.Fatalf("viewer %d search: %+v, %v, want %d titles", u.ID, items, err, want)
		}
	}
	check(owner, 1)
	check(viewer, 0)
	if warmed, err := c.WarmDetails(ctx, 1); err != nil || warmed != 1 {
		t.Fatalf("warm collection member: count %d, error %v", warmed, err)
	}
	check(viewer, 1)
}

func TestPlexShareLabelsMatchOwnerCollectionMembership(t *testing.T) {
	ctx := t.Context()
	db := openCollectionLibraryCatalogDB(t)
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	policy, err := safety.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(policy.Close)
	owner := &core.User{ID: 1, IsOwner: true}
	kid := &core.User{ID: 2, AllowedLibraries: []core.LibraryID{17}, MaxContentRating: "PG"}
	filter := "label=Kids"
	policy.SetPlexShare(func(u *core.User) safety.PlexShare {
		if u.ID == kid.ID {
			return safety.PlexShare{FilterMovies: filter}
		}
		return safety.PlexShare{}
	})
	title := core.Title{Key: core.MovieKey(5255), Type: core.TypeMovie, Title: "The Polar Express",
		CollectionName: "The Polar Express Collection", ContentRating: "G",
		Released: time.Date(2004, 11, 10, 0, 0, 0, 0, time.UTC)}
	if err := c.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO collections_specs(id,spec_json) VALUES(71,'{"name":"Kids"}'),(72,'{"name":"Blocked"}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO collections_members(spec_id,pos,key,shared) VALUES(71,0,?,1),(72,0,?,0)`, title.Key, title.Key); err != nil {
		t.Fatal(err)
	}
	check := func(u *core.User, want bool) {
		t.Helper()
		f := policy.BrowseShareFilter(u, core.TypeMovie)
		f.Type, f.CollectionMembers = core.TypeMovie, 71
		page, err := c.Browse(core.WithCatalogViewer(ctx, u), core.BrowseQuery{Filter: f, Limit: 10})
		if err != nil || (len(page.Items) == 1) != want {
			t.Fatalf("viewer %d browse: %+v, %v, want visible=%t", u.ID, page, err, want)
		}
		if got := policy.PolicyAllowedContext(t.Context(), u, &title); got != want {
			t.Fatalf("viewer %d title policy=%t, want %t", u.ID, got, want)
		}
	}
	check(owner, true)
	check(kid, true)
	filter = "label=Kids|label!=Blocked"
	check(kid, true)
	if _, err := db.ExecContext(ctx, `UPDATE collections_members SET shared=1 WHERE spec_id=72`); err != nil {
		t.Fatal(err)
	}
	check(kid, false)
	check(owner, true)
}
