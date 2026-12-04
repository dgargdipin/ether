package catalog

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestEpisodeScopeSQLiteSeeksRequestedShows(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("SQLite query plan")
	}
	ctx := context.Background()
	c := newChunkTestCatalog(t)
	_, err := c.db.ExecContext(ctx, `WITH RECURSIVE episodes(n) AS (
 VALUES (0) UNION ALL SELECT n+1 FROM episodes WHERE n<1999
 )
 INSERT INTO catalog_titles(key,type,show_key,show_tmdb,season,episode,released_ts)
 SELECT 4000000000000000+10000000*(1+n/100)+10000*((n%100)/10)+n%10+1,
 'episode',2000000000000001+n/100,1+n/100,(n%100)/10,n%10+1,1 FROM episodes`)
	if err != nil {
		t.Fatal(err)
	}

	scope, args := episodeScope([]core.RatingKey{core.ShowKey(1), core.ShowKey(2)}, nil)
	plan := explainPlanLines(t, ctx, c, scope+`SELECT e.key FROM scoped_episodes e`, args...)
	if !strings.Contains(plan, "catalog_plex_show_order (show_key=? AND key<?)") {
		t.Fatalf("expected a show-key seek in the canonical branch:\n%s", plan)
	}
	if _, err := c.db.ExecContext(ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}
	query := scope + `SELECT ` + prefixedCols("t") + scopedEpisodeTitles + `
 WHERE t.key=e.key AND t.adult=0 AND ` + scopedAired + ` ORDER BY e.show_key,e.season,e.episode,e.key`
	args = append(args, 2, "2026-01-01")
	plan = explainPlanLines(t, ctx, c, query, args...)
	if strings.Contains(plan, "SCAN t") || strings.Count(plan, "SEARCH t USING INTEGER PRIMARY KEY (rowid=?)") != 2 {
		t.Fatalf("expected primary-key lookups for both title joins:\n%s", plan)
	}
}
