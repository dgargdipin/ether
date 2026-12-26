package catalog_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresMovieTitleOffsetPage(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("PostgreSQL movie title page plan")
	}
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	c.SetNow(func() time.Time { return time.Unix(1_800_000_000, 0) })
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const movies = 20000
	// Each insert retains the catalogue triggers and releases its title
	// locks before seeding the next part of the same fixture.
	const batch = 512
	for _, fixture := range []struct {
		key   core.RatingKey
		kind  string
		title string
	}{{core.MovieKey(0), "movie", "Movie"}, {core.ShowKey(0), "show", "Show"}} {
		for start := 1; start <= movies; start += batch {
			exec(`INSERT INTO catalog_titles(key,type,title,sort_title,browsable,released_ts)
				SELECT CAST(? AS BIGINT)+n,CAST(? AS TEXT),CAST(? AS TEXT),lpad(((n-1)/2)::text,6,'0'),1,1500000000
				FROM generate_series(CAST(? AS INTEGER),CAST(? AS INTEGER)) n`,
				fixture.key, fixture.kind, fixture.title, start, min(start+batch-1, movies))
		}
	}
	exec(`UPDATE catalog_titles SET manual_type='movie', manual_library=99 WHERE key=?`, core.MovieKey(1))
	exec(`UPDATE catalog_titles SET manual_type='movie' WHERE key=?`, core.MovieKey(2))
	exec(`UPDATE catalog_titles SET adult=1 WHERE key=?`, core.MovieKey(3))
	exec(`UPDATE catalog_titles SET released_ts=1900000000 WHERE key=?`, core.MovieKey(4))
	exec(`UPDATE catalog_titles SET manual_type='movie', manual_library=7 WHERE key=?`, core.MovieKey(5))
	exec(`UPDATE catalog_titles SET manual_library=99 WHERE key=?`, core.MovieKey(6))
	exec(`INSERT INTO state_watch(user_id,rating_key,view_count,view_offset_ns)
		VALUES (101,?,1,0),(202,?,1,0),(101,?,0,4000000000)`, core.MovieKey(5), core.MovieKey(6), core.MovieKey(7))
	exec(`VACUUM (ANALYZE) catalog_titles`)
	store.CaptureStatementArgs(true)
	defer store.CaptureStatementArgs(false)

	q := core.BrowseQuery{
		Filter: core.Filter{Type: core.TypeMovie, ManualLibraryID: 7},
		Sort:   core.SortTitle,
		Limit:  60,
	}
	check := func(request context.Context, wantFirst int64, total int, exact bool) {
		t.Helper()
		request, stats := store.WithQueryStats(request)
		page, err := c.Browse(request, q)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != q.Limit || page.TotalExact != exact || page.Total != total {
			t.Fatalf("offset %d: got %d items, total %d (exact %t), want %d items, total %d (exact %t)",
				q.Offset, len(page.Items), page.Total, page.TotalExact, q.Limit, total, exact)
		}
		for i, item := range page.Items {
			want := core.MovieKey(wantFirst + int64(i))
			if item.Key != want {
				t.Fatalf("offset %d item %d: got %d, want %d", q.Offset, i, item.Key, want)
			}
		}
		for _, stmt := range stats.Statements() {
			if !strings.Contains(stmt.SQL, "WITH movie_page AS") {
				continue
			}
			if stmt.Count != 1 || len(stmt.Args) != 1 {
				t.Fatalf("expected one movie page statement, got %+v", stmt)
			}
			var raw []byte
			if err := db.QueryRowContext(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+stmt.SQL, stmt.Args[0]...).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			type node struct {
				Kind     string `json:"Node Type"`
				Relation string `json:"Relation Name"`
				Index    string `json:"Index Name"`
				Rows     int    `json:"Actual Rows"`
				Loops    int    `json:"Actual Loops"`
				Plans    []node
			}
			var plan []struct{ Plan node }
			if err := json.Unmarshal(raw, &plan); err != nil || len(plan) != 1 {
				t.Fatalf("invalid PostgreSQL plan %s: %v", raw, err)
			}
			walked := 0
			var visit func(node)
			visit = func(n node) {
				if n.Relation == "catalog_titles" && n.Kind == "Seq Scan" {
					t.Errorf("catalogue sequential scan on offset %d", q.Offset)
				}
				if n.Index == "catalog_plex_cover_sort_title_asc" {
					walked += n.Rows * n.Loops
				}
				for _, child := range n.Plans {
					visit(child)
				}
			}
			visit(plan[0].Plan)
			if walked < q.Offset+q.Limit || walked > q.Offset+q.Limit+1 {
				t.Fatalf("offset %d: ordered walk emitted %d rows in %s", q.Offset, walked, raw)
			}
			return
		}
		t.Fatal("missing PostgreSQL movie title page statement")
	}

	plex := core.WithExactListingTotal(ctx)
	q.Offset = 6000
	check(plex, 6005, movies-4, true)
	q.Offset = 15000
	check(plex, 15005, movies-4, true)
	q.Offset = 50
	q.NoTotal = true
	check(core.WithBoundedItemTotals(ctx), 55, 110, false)
	q.Offset, q.NoTotal = 0, false
	unwatched := true
	q.Filter.Group = &core.FilterGroup{UserID: 101, Unwatched: &unwatched}
	check(plex, 6, movies-5, true)
}

func TestPostgresMovieTitleOffsetPageLiveGrants(t *testing.T) {
	ctx := t.Context()
	db := openCollectionLibraryCatalogDB(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("PostgreSQL restricted movie title page")
	}
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	c.SetNow(func() time.Time { return time.Unix(1_800_000_000, 0) })
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	movie := core.MovieKey
	parent := core.ShowKey(21)
	exec(`INSERT INTO catalog_titles(key,type,title,sort_title,browsable,released_ts,collection_name,show_key)
		VALUES (?,'movie','Name','a',1,1500000000,'  Allowed ',0),
		       (?,'movie','Tag','a',1,1500000000,'Other',0),
		       (?,'movie','Member','b',1,1500000000,'Other',?),
		       (?,'movie','Denial','c',1,1500000000,'Denied',0),
		       (?,'movie','Unnamed','a',1,1500000000,'',0),
		       (?,'movie','Private','a',1,1500000000,'Other',0)`,
		movie(1), movie(2), movie(3), parent, movie(4), movie(5), movie(6))
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES (?,'allowed'),(?,'allowed')`, movie(2), movie(4))
	exec(`INSERT INTO collections_specs(id,spec_json,owner_user_id) VALUES
		(71,'{"name":"Allowed"}',0),(72,'{"name":"Allowed"}',42)`)
	exec(`INSERT INTO collections_members(spec_id,pos,key) VALUES (71,0,?),(71,1,?),(72,0,?)`, parent, movie(2), movie(6))
	q := core.BrowseQuery{
		Filter: core.Filter{Type: core.TypeMovie, ManualLibraryID: 7,
			IncludeCollectionNames: []string{"Allowed"}, ExcludeCollectionNames: []string{"Denied"}},
		Sort: core.SortTitle, Limit: 2,
	}
	check := func(request context.Context, offset, total int, want ...core.RatingKey) {
		t.Helper()
		q.Offset = offset
		request, stats := store.WithQueryStats(request)
		page, err := c.Browse(request, q)
		if err != nil {
			t.Fatal(err)
		}
		keys := make([]core.RatingKey, 0, len(page.Items))
		for _, item := range page.Items {
			keys = append(keys, item.Key)
		}
		if !slices.Equal(keys, want) || !page.TotalExact || page.Total != total {
			t.Fatalf("offset %d: keys %v, total %d (exact %t), want %v and exact total %d",
				offset, keys, page.Total, page.TotalExact, want, total)
		}
		if len(want) != 0 && !slices.ContainsFunc(stats.Statements(), func(stmt store.StatementStat) bool {
			return strings.Contains(stmt.SQL, "WITH movie_page AS")
		}) {
			t.Fatal("missing PostgreSQL restricted movie title page statement")
		}
	}
	plex, jellyfin := core.WithExactListingTotal(ctx), core.WithBoundedItemTotals(ctx)
	check(plex, 0, 3, movie(1), movie(2))
	check(jellyfin, 1, 3, movie(2), movie(3))
	check(plex, 3, 3)
	exec(`UPDATE collections_members SET shared=0 WHERE spec_id=71`)
	check(jellyfin, 0, 2, movie(1), movie(2))
	exec(`DELETE FROM catalog_owner_tags WHERE tag='allowed'`)
	check(plex, 0, 2, movie(1), movie(5))
}
