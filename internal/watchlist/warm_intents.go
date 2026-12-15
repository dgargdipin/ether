package watchlist

import (
	"context"
	"database/sql"
	"math/rand/v2"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("watchlist", 13, `CREATE INDEX watchlist_items_newest ON watchlist_items(added DESC);`)
	store.Register("watchlist", 8, `CREATE TABLE watchlist_warm_intents(user_id INTEGER NOT NULL,item_key INTEGER NOT NULL,added INTEGER NOT NULL,PRIMARY KEY(user_id,item_key)); CREATE INDEX watchlist_warm_intents_newest ON watchlist_warm_intents(added);`)
	// Titles already on watchlists when warm intents were introduced were never
	// queued, so Prewarm skipped them. Queue the newest once; the consumer reads
	// intents only while Prewarm is on.
	store.Register("watchlist", 9, `INSERT INTO watchlist_warm_intents(user_id,item_key,added) SELECT user_id,item_key,MAX(added) FROM watchlist_items WHERE 1=1 GROUP BY user_id,item_key ORDER BY MAX(added) DESC LIMIT 100 ON CONFLICT(user_id,item_key) DO NOTHING;`)
	store.Register("watchlist", 16, `ALTER TABLE watchlist_warm_intents ADD COLUMN revision INTEGER NOT NULL DEFAULT 0;
ALTER TABLE watchlist_warm_intents ADD COLUMN next_attempt INTEGER NOT NULL DEFAULT 0;
CREATE INDEX watchlist_warm_intents_due ON watchlist_warm_intents(next_attempt,added DESC,user_id,item_key);`)
}

type WarmIntent struct {
	UserID   int64
	Key      core.RatingKey
	Revision int64
	Added    time.Time
}

// A fresh seed prevents a receipt for a removed membership from matching
// the first revision after the same membership is added again.
func warmRevision() int64 { return 1 + rand.Int64N(1<<62) }

type intentWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// Queue only a new membership, before inserting its first source. Snapshot
// refreshes and duplicate sources never recreate a consumed warming intent.
func queueWarmAdd(ctx context.Context, db intentWriter, uid int64, key core.RatingKey, added int64) error {
	_, err := db.ExecContext(ctx, `INSERT INTO watchlist_warm_intents(user_id,item_key,added,revision,next_attempt) SELECT ?,?,?,?,? WHERE NOT EXISTS(SELECT 1 FROM watchlist_items WHERE user_id=? AND item_key=?) ON CONFLICT(user_id,item_key) DO NOTHING`, uid, key, added, warmRevision(), added, uid, key)
	return err
}

func (s *Service) RefreshWarmIntent(ctx context.Context, uid int64, key core.RatingKey, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO watchlist_warm_intents(user_id,item_key,added,revision,next_attempt) VALUES(?,?,?,?,?) ON CONFLICT(user_id,item_key) DO UPDATE SET added=excluded.added,revision=watchlist_warm_intents.revision+1,next_attempt=excluded.next_attempt`, uid, key, at.Unix(), warmRevision(), at.Unix())
	return err
}

func (s *Service) DueWarmIntents(ctx context.Context, now time.Time) ([]WarmIntent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT user_id,item_key,revision,added FROM watchlist_warm_intents q WHERE next_attempt<=? AND EXISTS(SELECT 1 FROM watchlist_items w WHERE w.user_id=q.user_id AND w.item_key=q.item_key) ORDER BY next_attempt,added DESC,user_id,item_key LIMIT 200`, now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WarmIntent
	for rows.Next() {
		var item WarmIntent
		var added int64
		if err := rows.Scan(&item.UserID, &item.Key, &item.Revision, &added); err != nil {
			return nil, err
		}
		item.Added = time.Unix(added, 0)
		out = append(out, item)
	}
	return out, rows.Err()
}

// Move the selected page behind other due work before planning. Rows that
// cannot be warmed remain queued, and a newer event is immediately due.
func (s *Service) DeferWarmIntents(ctx context.Context, batch []WarmIntent, until time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `UPDATE watchlist_warm_intents SET next_attempt=? WHERE user_id=? AND item_key=? AND revision=?`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, item := range batch {
		if _, err := stmt.ExecContext(ctx, until.Unix(), item.UserID, item.Key, item.Revision); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Service) AcknowledgeWarmIntent(ctx context.Context, uid int64, key core.RatingKey, revision int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM watchlist_warm_intents WHERE user_id=? AND item_key=? AND revision=?`, uid, key, revision)
	return err
}

// Start with the newest rows and keep one source per membership. The added
// index lets an activation stop after 100 memberships without grouping every
// watchlist in the database.
func queueRecentWarmAdds(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO watchlist_warm_intents(user_id,item_key,added,revision,next_attempt)
        SELECT w.user_id,w.item_key,w.added,?,w.added FROM watchlist_items w
        WHERE NOT EXISTS (
            SELECT 1 FROM watchlist_items other WHERE other.user_id=w.user_id AND other.item_key=w.item_key
            AND (other.added>w.added OR (other.added=w.added AND other.source<w.source))
        )
        ORDER BY w.added DESC LIMIT 100 ON CONFLICT(user_id,item_key) DO NOTHING`, warmRevision())
	return err
}
