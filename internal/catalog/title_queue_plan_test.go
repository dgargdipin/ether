package catalog

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// The commit work of a season or an episode reads the episodes of its series,
// never those of the library: on a new server, which has no statistics yet, and
// with statistics of a library that has only begun to fill.
func TestTitleQueueWorkStaysInItsSeries(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("PostgreSQL computes these dates with one read per batch")
	}
	c := &Catalog{db: db}
	check := func(state string) {
		t.Helper()
		for name, query := range map[string]string{
			"season dates": sqliteSeasonSortApply, "series latest episode": sqliteShowAddedApply, "episode sort title": sqliteEpisodeShowSortApply,
		} {
			for line := range strings.SplitSeq(explainPlanLines(t, t.Context(), c, query, 1000), " | ") {
				if (strings.Contains(line, "SEARCH e ") || strings.Contains(line, "SCAN e")) && !strings.Contains(line, "(show_key=?") {
					t.Errorf("%s, %s: %s", name, state, line)
				}
			}
		}
	}
	check("no statistics")
	for _, typ := range []string{"season", "episode"} {
		if _, err := db.ExecContext(t.Context(), `WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<300)
			INSERT INTO catalog_titles(key,type,title,show_key,show_tmdb,season,episode,released_ts)
			SELECT CASE WHEN ?1='season' THEN 3000000000000001+n*10000 ELSE 4000000000010001+n*10000000 END,?1,'x',2000000000000000+n,n,1,?1='episode',1700000000+n FROM seq`, typ); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), `ANALYZE`); err != nil {
			t.Fatal(err)
		}
		// SQLite reads new statistics when a connection opens the schema.
		if _, err := db.ExecContext(t.Context(), `ANALYZE sqlite_schema`); err != nil {
			t.Fatal(err)
		}
		check("statistics after the " + typ + "s")
	}
}
