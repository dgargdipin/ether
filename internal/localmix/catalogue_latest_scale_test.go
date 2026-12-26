package localmix

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/jackc/pgx/v5"
)

// The newest-first page of a local library, with the viewer's watched
// titles left out, runs the same statements without a sort however large
// the library and the viewer's history grow.
func TestLocalLatestPageScale(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	const viewer = 7
	day := func(n int) time.Time { return time.Unix(int64(1_600_000_000+n*86400), 0).UTC() }
	seeded := 0
	seed := func(to int) {
		t.Helper()
		for n := seeded + 1; n <= to; n++ {
			movie, show := core.MovieKey(int64(n)), core.ShowKey(int64(n))
			for _, title := range []core.Title{
				{Key: movie, Type: core.TypeMovie, Title: movie.String(), Released: day(n)},
				{Key: show, Type: core.TypeShow, Title: show.String(), Released: day(n)},
			} {
				if err := c.UpsertTitle(ctx, title, false); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO libraries_catalogue_members(source_id,key) VALUES ('local:10',?),('local:10',?)`, movie, show); err != nil {
				t.Fatal(err)
			}
			// Every third series and movie is watched; every fifth series
			// has a played episode the catalogue does not hold.
			var played []core.RatingKey
			if n%3 == 0 {
				played = append(played, movie, show)
			}
			if n%5 == 0 {
				played = append(played, core.EpisodeKey(int64(n), 1, 1))
			}
			for _, key := range played {
				if _, err := db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count) VALUES(?,?,1)`, viewer, key); err != nil {
					t.Fatal(err)
				}
			}
		}
		seeded = to
		c.CatalogueSourcesChanged()
	}
	unwatched := true
	page := func(typ core.MediaType) int64 {
		t.Helper()
		measured, stats := store.WithQueryStats(ctx)
		got, err := c.Browse(measured, core.BrowseQuery{
			Filter: core.Filter{CatalogueSources: []string{"local:10"}, Type: typ, Group: &core.FilterGroup{UserID: viewer, Unwatched: &unwatched}},
			Sort:   core.SortAdded, Desc: true, Limit: 20, NoTotal: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		var want []core.RatingKey
		for n := seeded; n > 0 && len(want) < 20; n-- {
			if n%3 == 0 {
				continue
			}
			if typ == core.TypeMovie {
				want = append(want, core.MovieKey(int64(n)))
			} else {
				want = append(want, core.ShowKey(int64(n)))
			}
		}
		var keys []core.RatingKey
		for _, title := range got.Items {
			keys = append(keys, title.Key)
		}
		if !slices.Equal(keys, want) {
			t.Fatalf("%s at %d: got %v, want %v", typ, seeded, keys, want)
		}
		var count int64
		walked := false
		for _, st := range stats.Statements() {
			count += st.Count
			if strings.Contains(st.SQL, "ORDER BY m.title_added_ts DESC") {
				walked = true
				checkNoSort(t, db, st.SQL)
			}
		}
		if !walked {
			t.Fatalf("%s at %d did not walk the membership projection", typ, seeded)
		}
		return count
	}
	seed(100)
	if ready, err := store.Applied(ctx, db, core.LocalCatalogueLatestComponent, core.LocalCatalogueLatestVersion); err != nil || !ready {
		t.Fatalf("latest projection not built: %v %v", ready, err)
	}
	small := map[core.MediaType]int64{core.TypeMovie: page(core.TypeMovie), core.TypeShow: page(core.TypeShow)}
	seed(1000)
	for typ, n := range small {
		if got := page(typ); got != n {
			t.Fatalf("%s: %d statements at 100 titles, %d at 1000", typ, n, got)
		}
	}
}

// checkNoSort fails when the plan of query sorts: the page must come from
// the index in order. The plans leave the values out: SQLite plans unbound
// parameters, and PostgreSQL gives the generic plan any value could get.
func checkNoSort(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	var plan strings.Builder
	if store.DialectOf(db) == store.Postgres {
		var schema string
		if err := db.QueryRowContext(t.Context(), `SELECT current_schema()`).Scan(&schema); err != nil {
			t.Fatal(err)
		}
		// GENERIC_PLAN takes $n without values, which only a plain
		// simple-protocol query sends.
		cfg, err := pgx.ParseConfig(os.Getenv(store.TestPostgresEnv))
		if err != nil {
			t.Fatal(err)
		}
		conn, err := pgx.ConnectConfig(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(context.Background())
		if _, err := conn.Exec(t.Context(), `SET search_path TO `+pgx.Identifier{schema}.Sanitize()); err != nil {
			t.Fatal(err)
		}
		// The page reads with sorting disallowed (browseLocalLatestPage); a
		// plan that still sorts is one the index cannot order.
		if _, err := conn.Exec(t.Context(), `SET enable_sort = off`); err != nil {
			t.Fatal(err)
		}
		n := 0
		numbered := regexp.MustCompile(`\?`).ReplaceAllStringFunc(query, func(string) string {
			n++
			return "$" + strconv.Itoa(n)
		})
		results, err := conn.PgConn().Exec(t.Context(), "EXPLAIN (GENERIC_PLAN) "+numbered).ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		for _, result := range results {
			for _, row := range result.Rows {
				fmt.Fprintln(&plan, string(row[0]))
			}
		}
	} else {
		rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, make([]any, strings.Count(query, "?"))...)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&plan, detail)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	text := plan.String()
	t.Logf("plan:\n%s", text)
	if strings.Contains(text, "TEMP B-TREE") || regexp.MustCompile(`(?m)^\s*(->\s*)?(Incremental )?Sort\b`).MatchString(text) {
		t.Fatalf("latest page sorts:\n%s", text)
	}
}
