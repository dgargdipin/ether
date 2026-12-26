package watchlist

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("watchlist_title_match", "watchlist_episodes", "watchlist", "watchlist_availability_alerts")
	store.Register("watchlist_title_match", 1, `
CREATE INDEX IF NOT EXISTS watchlist_episodes_title_match ON watchlist_episodes(item_key);
`)
	store.Register("watchlist_title_match", 2, `
CREATE INDEX IF NOT EXISTS watchlist_items_title_match ON watchlist_items(item_key);
CREATE INDEX IF NOT EXISTS watchlist_warm_intents_title_match ON watchlist_warm_intents(item_key);
CREATE INDEX IF NOT EXISTS watchlist_rss_authors_title_match ON watchlist_rss_authors(item_key);
CREATE INDEX IF NOT EXISTS watchlist_title_alerts_title_match ON watchlist_title_alerts(item_key);
`)
	// PostgreSQL: watchlist_items_title_match is the same index as watchlist_items_item_key; every write
	// to the table kept both. PostgreSQL takes no index hints, so it goes,
	// concurrently and after the server listens on a populated database.
	store.RegisterPostgresIndexDrop("watchlist_title_match", 3, "watchlist_items_title_match")
}

// Preserve the first addition and the strongest lifecycle history on collision.
const mergeMembershipHistory = `added=CASE WHEN watchlist_items.added<excluded.added THEN watchlist_items.added ELSE excluded.added END,
	checked=CASE WHEN watchlist_items.checked>excluded.checked THEN watchlist_items.checked ELSE excluded.checked END,
	available=CASE WHEN watchlist_items.available>excluded.available THEN watchlist_items.available ELSE excluded.available END,
	notified=CASE WHEN watchlist_items.notified>excluded.notified THEN watchlist_items.notified ELSE excluded.notified END,
	warmed=CASE WHEN watchlist_items.warmed>excluded.warmed THEN watchlist_items.warmed ELSE excluded.warmed END`

// RekeyTitle moves watchlist entries, pending work, attribution and remembered episodes in the caller’s transaction.
func RekeyTitle(ctx context.Context, tx *sql.Tx, old, next *core.Title, ranges []core.TitleKeyRange) error {
	if old.Key == next.Key {
		return nil
	}
	snapshot, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO watchlist_items(user_id,item_key,source,title,added,checked,available,notified,warmed)
		SELECT user_id,?,source,?,added,checked,available,notified,warmed FROM watchlist_items WHERE item_key=?
		ON CONFLICT(user_id,item_key,source) DO UPDATE SET title=excluded.title,`+mergeMembershipHistory, int64(next.Key), string(snapshot), int64(old.Key)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM watchlist_items WHERE item_key=?`, int64(old.Key)); err != nil {
		return err
	}
	// Keep the newest event and earliest due time. A pending receipt for
	// either input must leave the combined work queued.
	if _, err := tx.ExecContext(ctx, `INSERT INTO watchlist_warm_intents(user_id,item_key,added,revision,next_attempt)
		SELECT user_id,?,added,?,next_attempt FROM watchlist_warm_intents WHERE item_key=?
		ON CONFLICT(user_id,item_key) DO UPDATE SET
			added=CASE WHEN watchlist_warm_intents.added>excluded.added THEN watchlist_warm_intents.added ELSE excluded.added END,
			revision=watchlist_warm_intents.revision+1,
			next_attempt=CASE WHEN watchlist_warm_intents.next_attempt<excluded.next_attempt THEN watchlist_warm_intents.next_attempt ELSE excluded.next_attempt END`, next.Key, warmRevision(), old.Key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM watchlist_warm_intents WHERE item_key=?`, old.Key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO watchlist_rss_authors(friend_id,item_key)
		SELECT friend_id,? FROM watchlist_rss_authors WHERE item_key=? ON CONFLICT DO NOTHING`, next.Key, old.Key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM watchlist_rss_authors WHERE item_key=?`, old.Key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO watchlist_title_alerts(user_id,item_key,generation,label,at)
		SELECT a.user_id,?,a.generation,?,a.at FROM watchlist_title_alerts a WHERE a.item_key=?
		AND EXISTS(SELECT 1 FROM watchlist_items i WHERE i.user_id=a.user_id AND i.item_key=? AND i.available>0)
		AND NOT EXISTS(SELECT 1 FROM watchlist_items i WHERE i.user_id=a.user_id AND i.item_key=? AND i.notified>0)
		ON CONFLICT DO NOTHING`, next.Key, next.Title, old.Key, next.Key, next.Key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM watchlist_title_alerts WHERE item_key=?`, old.Key); err != nil {
		return err
	}
	if old.Type == core.TypeShow {
		if _, err := tx.ExecContext(ctx, `UPDATE watchlist_episodes SET item_key=?
			WHERE item_key=? AND episode_key=0 AND NOT EXISTS (
				SELECT 1 FROM watchlist_episodes target WHERE target.user_id=watchlist_episodes.user_id AND target.item_key=? AND target.episode_key=0
			)`, next.Key, old.Key, next.Key); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM watchlist_episodes WHERE item_key=? AND episode_key=0`, old.Key); err != nil {
			return err
		}
		for _, r := range ranges {
			if core.RatingKey(r.First).Kind() != core.KindEpisode {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO watchlist_episodes(user_id,item_key,episode_key,at,last_checked)
				SELECT user_id,?,episode_key+?,at,last_checked FROM watchlist_episodes WHERE item_key=? AND episode_key BETWEEN ? AND ?
				ON CONFLICT(user_id,item_key,episode_key) DO NOTHING`, int64(next.Key), r.Delta, int64(old.Key), r.First, r.Last); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM watchlist_episodes WHERE item_key=? AND episode_key BETWEEN ? AND ?`,
				int64(old.Key), r.First, r.Last); err != nil {
				return err
			}
		}
	}
	return nil
}

// RepairTitleSnapshots restores snapshots written as plain display names by older rekeys.
func (s *Service) RepairTitleSnapshots(ctx context.Context, storedTitle func(context.Context, core.RatingKey) (*core.Title, error)) (bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT item_key,title FROM watchlist_items`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	damaged := make(map[core.RatingKey][]string)
	for rows.Next() {
		var key core.RatingKey
		var raw string
		if err := rows.Scan(&key, &raw); err != nil {
			return false, err
		}
		var snapshot core.Title
		if json.Unmarshal([]byte(raw), &snapshot) != nil || snapshot.Key == 0 {
			damaged[key] = append(damaged[key], raw)
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	repaired := false
	for key, snapshots := range damaged {
		title, err := storedTitle(ctx, key)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return repaired, err
		}
		if title == nil || title.Key != key {
			continue
		}
		raw, err := json.Marshal(title)
		if err != nil {
			return repaired, err
		}
		for _, previous := range snapshots {
			res, err := s.db.ExecContext(ctx, `UPDATE watchlist_items SET title=? WHERE item_key=? AND title=?`, string(raw), key, previous)
			if err != nil {
				return repaired, err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return repaired, err
			}
			repaired = repaired || n > 0
		}
	}
	return repaired, nil
}
