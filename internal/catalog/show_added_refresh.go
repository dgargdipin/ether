package catalog

import (
	"context"
	"sort"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// refreshShowAdded advances the durable air-date cursor. Each transaction
// reads at most 16 entries from either range and applies at most 16 changes.
func (c *Catalog) refreshShowAdded(ctx context.Context) (bool, error) {
	const batchSize = 16
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var ts, key int64
	cursor := `SELECT ts,episode_key FROM catalog_show_added_cursor WHERE id=1`
	if store.DialectOf(c.db) == store.Postgres {
		cursor += " FOR UPDATE"
	}
	if err = tx.QueryRowContext(ctx, cursor).Scan(&ts, &key); err != nil {
		return false, err
	}
	now := c.now().Unix()
	type airDate struct {
		ts, key, show int64
		season        int
		typ           string
	}
	var batch []airDate
	// Each arm reads a bounded ordered range. Merge the two ranges before
	// advancing the existing cursor so it also visits season premieres.
	for _, source := range []struct{ typ, index string }{
		{"episode", "catalog_titles_episode_recent"},
		{"season", "catalog_season_air_cursor"},
	} {
		var dates []airDate
		read := func(predicate string, args ...any) error {
			args = append(args, batchSize-len(dates))
			rows, err := tx.QueryContext(ctx, `SELECT released_ts,key,show_key,season FROM catalog_titles`+c.indexedBy(source.index)+` WHERE type='`+source.typ+`' AND release_known=1 AND `+predicate+` ORDER BY released_ts ASC,key DESC LIMIT ?`, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				date := airDate{typ: source.typ}
				if err := rows.Scan(&date.ts, &date.key, &date.show, &date.season); err != nil {
					return err
				}
				dates = append(dates, date)
			}
			return rows.Err()
		}
		if ts <= now {
			if err = read(`released_ts=? AND key<?`, ts, key); err != nil {
				return false, err
			}
			if len(dates) < batchSize {
				if err = read(`released_ts>? AND released_ts<=?`, ts, now); err != nil {
					return false, err
				}
			}
		}
		batch = append(batch, dates...)
	}
	sort.Slice(batch, func(i, j int) bool {
		if batch[i].ts == batch[j].ts {
			return batch[i].key > batch[j].key
		}
		return batch[i].ts < batch[j].ts
	})
	batch = batch[:min(len(batch), batchSize)]
	for _, date := range batch {
		if date.typ == "episode" {
			// A recomputation handles a premiere later than an earlier aired episode.
			_, err = tx.ExecContext(ctx, `UPDATE catalog_titles SET show_added_ts=COALESCE((SELECT e.released_ts FROM catalog_titles e`+c.indexedBy("catalog_titles_episode_aired")+` WHERE e.type='episode' AND e.show_key=catalog_titles.key AND e.release_known=1 AND e.released_ts<=? ORDER BY e.released_ts DESC LIMIT 1),released_ts) WHERE type='show' AND key=?`, now, date.show)
			if err != nil {
				return false, err
			}
		}
		// Inline the clock value since the expression uses it more than once.
		var values string
		if store.DialectOf(c.db) == store.Postgres {
			values = seasonSortValues(strconv.FormatInt(now, 10))
		} else {
			added, premiere := sqliteSeasonSortDates(strconv.FormatInt(now, 10))
			values = "season_added_ts=" + added + ", season_premiere_ts=" + premiere
		}
		_, err = tx.ExecContext(ctx, "UPDATE catalog_titles SET "+values+" WHERE type='season' AND show_key=? AND season=?", date.show, date.season)
		if err != nil {
			return false, err
		}
		ts, key = date.ts, date.key
	}
	if len(batch) < batchSize {
		ts = now
		key = 1<<63 - 1
	}
	if _, err = tx.ExecContext(ctx, `UPDATE catalog_show_added_cursor SET ts=?,episode_key=? WHERE id=1`, ts, key); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	if len(batch) > 0 {
		c.writeGen.Add(1)
	}
	return len(batch) == batchSize, nil
}

func (c *Catalog) refreshShowAddedLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		for ctx.Err() == nil {
			more, err := c.refreshShowAdded(ctx)
			if err != nil {
				if ctx.Err() == nil {
					c.log.Warn("catalog: refresh show date added", "err", err)
				}
				break
			}
			if !more {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
