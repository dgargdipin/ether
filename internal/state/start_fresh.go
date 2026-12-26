package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("state_fresh_titles", 1, `CREATE TABLE state_fresh_titles (
 key BIGINT PRIMARY KEY, kind INTEGER NOT NULL, tmdb BIGINT NOT NULL, tvdb BIGINT NOT NULL,
 imdb TEXT NOT NULL, season INTEGER NOT NULL, episode INTEGER NOT NULL,
 leaf_tmdb BIGINT NOT NULL, leaf_tvdb BIGINT NOT NULL, leaf_imdb TEXT NOT NULL
);`)
}

type FreshTitle struct {
	Key             core.RatingKey
	Kind            core.KeyKind
	TMDB, TVDB      int64
	IMDb            string
	Season, Episode int
	Leaf            core.IDs
}

// FreshTitles collects identity for every key that has viewer state, including
// history projections and titles whose catalogue details have gone cold.
func FreshTitles(ctx context.Context, tx *sql.Tx) ([]FreshTitle, error) {
	rows, err := tx.QueryContext(ctx, `
WITH watched AS (
 SELECT rating_key AS key FROM state_watch UNION SELECT rating_key FROM state_history
 UNION SELECT rating_key FROM state_lifetime_events UNION SELECT item_key FROM state_continue_hidden
)
SELECT w.key, COALESCE(t.tmdb_id,0), COALESCE(t.tvdb,0), COALESCE(t.imdb,''),
 COALESCE(a.season,t.season,0), COALESCE(a.episode,t.episode,0),
 COALESCE(a.show_key,NULLIF(t.show_key,0),s.key,0), COALESCE(NULLIF(s.tmdb_id,0),t.show_tmdb,0),
 COALESCE(s.tvdb,0), COALESCE(s.imdb,''),
 CASE WHEN t.key IS NULL THEN COALESCE((SELECT snapshot FROM state_history h
   WHERE h.rating_key=w.key AND h.snapshot<>'' ORDER BY h.id DESC LIMIT 1),'') ELSE '' END
FROM watched w
LEFT JOIN catalog_titles t ON t.key=w.key
LEFT JOIN catalog_allocated_child a ON a.key=w.key
LEFT JOIN catalog_titles s ON s.key=COALESCE(NULLIF(a.show_key,0),NULLIF(t.show_key,0),`+store.CatalogShowKeySQL("w.key", "NULL")+`)
WHERE w.key>0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var titles []FreshTitle
	for rows.Next() {
		var f FreshTitle
		var show core.RatingKey
		var showTMDB, showTVDB int64
		var showIMDb, snapshot string
		if err := rows.Scan(&f.Key, &f.TMDB, &f.TVDB, &f.IMDb, &f.Season, &f.Episode, &show, &showTMDB, &showTVDB, &showIMDb, &snapshot); err != nil {
			return nil, err
		}
		f.Kind = f.Key.Kind()
		var prior core.Title
		if snapshot != "" && json.Unmarshal([]byte(snapshot), &prior) == nil {
			f.TMDB, f.TVDB, f.IMDb = prior.IDs.TMDB, prior.IDs.TVDB, prior.IDs.IMDB
			if f.Kind == core.KindLocal {
				switch prior.Type {
				case core.TypeMovie:
					f.Kind = core.KindMovie
				case core.TypeShow:
					f.Kind = core.KindShow
				case core.TypeSeason:
					f.Kind = core.KindSeason
				case core.TypeEpisode:
					f.Kind = core.KindEpisode
				}
			}
		}
		switch f.Kind {
		case core.KindEpisode, core.KindSeason:
			f.Leaf = core.IDs{TMDB: f.TMDB, TVDB: f.TVDB, IMDB: f.IMDb}
			f.TMDB, f.TVDB, f.IMDb = showTMDB, showTVDB, showIMDb
			if prior.Type != "" {
				f.TMDB, f.TVDB, f.IMDb = prior.ShowIDs.TMDB, prior.ShowIDs.TVDB, prior.ShowIDs.IMDB
				f.Season, f.Episode = prior.Season, prior.Episode
			}
			if !f.Key.Allocated() && f.Key.Kind() == f.Kind {
				f.TMDB, f.Season, f.Episode = f.Key.TMDB(), f.Key.Season(), f.Key.Episode()
			} else if f.TMDB == 0 && !show.Allocated() {
				f.TMDB = show.TMDB()
			}
			if f.Leaf.TVDB == f.TVDB {
				f.Leaf.TVDB = 0
			}
			if f.Leaf.IMDB == f.IMDb {
				f.Leaf.IMDB = ""
			}
		case core.KindMovie, core.KindShow:
			if !f.Key.Allocated() && f.Key.Kind() == f.Kind && f.TMDB == 0 {
				f.TMDB = f.Key.TMDB()
			}
		}
		titles = append(titles, f)
	}
	return titles, rows.Err()
}

// ParkFreshTitles reserves a disjoint key space for old allocated, local and
// plugin keys. Packed TMDB keys are already stable and can resume lazily.
func ParkFreshTitles(ctx context.Context, db *sql.DB, titles []FreshTitle) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE fresh_key_move (old_key BIGINT PRIMARY KEY, new_key BIGINT NOT NULL)`); err != nil {
		return err
	}
	var parked int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MIN(key),0) FROM state_fresh_titles WHERE key<0`).Scan(&parked); err != nil {
		return err
	}
	for _, f := range titles {
		key := f.Key
		if f.Key.Allocated() || f.Key.Kind() < core.KindMovie || f.Key.Kind() > core.KindEpisode {
			parked--
			key = core.RatingKey(parked)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO state_fresh_titles(key,kind,tmdb,tvdb,imdb,season,episode,leaf_tmdb,leaf_tvdb,leaf_imdb)
 VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(key) DO NOTHING`, key, f.Kind, f.TMDB, f.TVDB, f.IMDb, f.Season, f.Episode, f.Leaf.TMDB, f.Leaf.TVDB, f.Leaf.IMDB); err != nil {
			return err
		}
		if key != f.Key {
			if _, err := tx.ExecContext(ctx, `INSERT INTO fresh_key_move VALUES (?,?)`, f.Key, key); err != nil {
				return err
			}
		}
	}
	for table, column := range map[string]string{
		"state_watch": "rating_key", "state_history": "rating_key", "state_history_events": "rating_key",
		"state_lifetime_events": "rating_key", "state_history_rank": "rating_key", "state_continue_hidden": "item_key",
	} {
		query := fmt.Sprintf("UPDATE %[1]s SET %[2]s=m.new_key FROM fresh_key_move m WHERE %[1]s.%[2]s=m.old_key", table, column)
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE fresh_key_move`); err != nil {
		return err
	}
	return tx.Commit()
}

// AttachFreshTitles reuses the title-rematch transaction so history rollups
// and Continue Watching dismissals move with the underlying playback state.
func AttachFreshTitles(ctx context.Context, db *sql.DB) (bool, error) {
	var pending bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM state_fresh_titles WHERE tmdb>0 OR tvdb>0 OR imdb<>'' OR leaf_tmdb>0 OR leaf_tvdb>0 OR leaf_imdb<>'')`).Scan(&pending); err != nil || !pending {
		return pending, err
	}
	const external = `(f.tmdb>0 AND f.tmdb=p.tmdb_id OR f.tvdb>0 AND f.tvdb=p.tvdb OR f.imdb<>'' AND f.imdb=p.imdb)
 AND (f.tmdb=0 OR p.tmdb_id=0 OR f.tmdb=p.tmdb_id)
 AND (f.tvdb=0 OR p.tvdb=0 OR f.tvdb=p.tvdb)
 AND (f.imdb='' OR p.imdb='' OR f.imdb=p.imdb)`
	rows, err := db.QueryContext(ctx, `
WITH possible AS (
 SELECT f.key,p.key AS target, CASE WHEN f.key=p.key THEN 4 ELSE 1 END AS priority
 FROM state_fresh_titles f JOIN catalog_titles p ON (`+external+`)
 WHERE (f.kind=1 AND p.type='movie') OR (f.kind=2 AND p.type='show')
 UNION
 SELECT f.key,c.key,CASE WHEN f.key=c.key THEN 4 ELSE 1 END
 FROM state_fresh_titles f JOIN catalog_titles p ON p.type='show' AND (`+external+`)
 JOIN catalog_titles c ON c.show_key=p.key AND c.season=f.season AND c.episode=f.episode
 WHERE ((f.kind=3 AND c.type='season') OR (f.kind=4 AND c.type='episode'))
   AND (f.leaf_tmdb=0 OR c.tmdb_id=0 OR f.leaf_tmdb=c.tmdb_id)
   AND (f.leaf_tvdb=0 OR c.tvdb=0 OR f.leaf_tvdb=c.tvdb)
   AND (f.leaf_imdb='' OR c.imdb='' OR f.leaf_imdb=c.imdb)
 UNION
 SELECT f.key,c.key,3 FROM state_fresh_titles f JOIN catalog_titles c
  ON (f.leaf_tmdb>0 AND f.leaf_tmdb=c.tmdb_id OR f.leaf_tvdb>0 AND f.leaf_tvdb=c.tvdb OR f.leaf_imdb<>'' AND f.leaf_imdb=c.imdb)
 WHERE ((f.kind=3 AND c.type='season') OR (f.kind=4 AND c.type='episode'))
   AND (f.leaf_tmdb=0 OR c.tmdb_id=0 OR f.leaf_tmdb=c.tmdb_id)
   AND (f.leaf_tvdb=0 OR c.tvdb=0 OR f.leaf_tvdb=c.tvdb)
   AND (f.leaf_imdb='' OR c.imdb='' OR f.leaf_imdb=c.imdb)
), ranked AS (
 SELECT key,target,DENSE_RANK() OVER (PARTITION BY key ORDER BY priority DESC) AS preference FROM possible
)
SELECT p.key, MIN(p.target), f.kind FROM ranked p JOIN state_fresh_titles f ON f.key=p.key
WHERE p.preference=1 GROUP BY p.key,f.kind HAVING COUNT(*)=1`)
	if err != nil {
		return true, err
	}
	type match struct {
		key, target int64
		kind        core.KeyKind
	}
	var matches []match
	for rows.Next() {
		var m match
		if err := rows.Scan(&m.key, &m.target, &m.kind); err != nil {
			rows.Close()
			return true, err
		}
		matches = append(matches, m)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return true, err
	}
	for _, m := range matches {
		if err := attachFreshTitle(ctx, db, m.key, m.target, m.kind); err != nil {
			return true, err
		}
	}
	return true, nil
}

func attachFreshTitle(ctx context.Context, db *sql.DB, key, target int64, kind core.KeyKind) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r, err := tx.ExecContext(ctx, `DELETE FROM state_fresh_titles WHERE key=?`, key)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	// When nothing has been played under the new key, move the whole row,
	// including progress fields that are outside the video merge policy.
	if key != target {
		if _, err := tx.ExecContext(ctx, `UPDATE state_watch AS parked SET rating_key=?
 WHERE parked.rating_key=? AND NOT EXISTS (SELECT 1 FROM state_watch dest
 WHERE dest.user_id=parked.user_id AND dest.rating_key=?)`, target, key, target); err != nil {
			return err
		}
	}
	if err := rekeyTitle(ctx, tx, []core.TitleKeyRange{{First: key, Last: key, Delta: target - key}}, kind); err != nil {
		return err
	}
	return tx.Commit()
}
