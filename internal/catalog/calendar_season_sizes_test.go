package catalog

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestCalendarSeasonSizesSeekOnlyRequestedSeasons(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	canonical, provider := core.ShowKey(1), core.ShowKey(2)
	canonicalSeason := core.SeasonKey(1, 1)
	providerSeason, _ := core.AllocatedKey(core.KindSeason, 1)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO catalog_titles(key,type,tmdb_id) VALUES(?,'show',1),(?,'show',2)`, []any{canonical, provider}},
		{`INSERT INTO catalog_titles(key,type,show_key,show_tmdb,season,episode)
		  VALUES(?,'episode',?,1,1,1),(?,'episode',?,1,1,8),(?,'episode',?,2,1,1),(?,'episode',?,2,1,2)`,
			[]any{core.EpisodeKey(1, 1, 1), canonical, core.EpisodeKey(1, 1, 8), canonical,
				core.EpisodeKey(2, 1, 1), provider, core.EpisodeKey(2, 1, 2), provider}},
		// Give the same show many other seasons and the library many unrelated
		// episodes. An all-season aggregate returns more groups than requested.
		{`WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<3000)
		  INSERT INTO catalog_titles(key,type,show_key,show_tmdb,season,episode)
		  SELECT 4100000000000000+n,'episode',2000000000000001+CASE WHEN n>1000 THEN n ELSE 0 END,1,2+n%50,n
		  FROM seq`, nil},
		{`INSERT INTO catalog_episode_order(show_key,provider,order_kind) VALUES(?,'tvdb','dvd')`, []any{provider}},
		{`INSERT INTO catalog_order_seasons(show_key,provider,order_kind,season,season_key,title,summary,poster,air_date,episode_count)
		  VALUES(?,'tvdb','dvd',3,?,'Season','','','',30)`, []any{provider, providerSeason}},
		// Episode 30's catalogue row is missing. The effective finale is 12,
		// the highest episode still mirrored in both tables.
		{`INSERT INTO catalog_order_episodes(show_key,provider,order_kind,season,episode,episode_key,absolute,air_date)
		  VALUES(?,'tvdb','dvd',3,4,?,0,''),(?,'tvdb','dvd',3,12,?,0,''),(?,'tvdb','dvd',3,30,?,0,'')`,
			[]any{provider, core.EpisodeKey(2, 1, 1), provider, core.EpisodeKey(2, 1, 2), provider, core.EpisodeKey(2, 1, 3)}},
	} {
		if _, err := c.db.ExecContext(ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}

	a := ScheduleEntry{Title: core.Title{Type: core.TypeEpisode, ShowKey: canonical, ParentKey: canonicalSeason}}
	b := ScheduleEntry{Title: core.Title{Type: core.TypeEpisode, ShowKey: provider, ParentKey: providerSeason}}
	sizes, err := c.seasonSizes(ctx, []ScheduleEntry{a, a, b})
	if err != nil || len(sizes) != 2 || sizes[canonicalSeason] != 8 || sizes[providerSeason] != 12 {
		t.Fatalf("wanted sizes of the two requested seasons only, got %v, %v", sizes, err)
	}

	if store.DialectOf(c.db) == store.SQLite {
		rows, err := c.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+c.seasonSizesQuery("(?,?,?,?,?,?)"),
			canonical, canonicalSeason, 1, "tmdb", "aired", 0)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var seek bool
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(detail, "SEARCH e USING INDEX catalog_titles_show (show_key=? AND season=?)") {
				seek = true
			}
			if strings.Contains(detail, "TEMP B-TREE") {
				t.Fatalf("unexpected season sort: %s", detail)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !seek {
			t.Fatal("missing indexed seek by show and season")
		}
	}
}
