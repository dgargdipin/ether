package state

import (
	"context"
	"database/sql"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("state_followed", "state")
	store.Register("state_followed", 1, `CREATE INDEX state_watch_followed ON state_watch(last_viewed_at DESC,rating_key) WHERE last_viewed_at>0;`)
}

// RecentlyViewedKeys returns up to limit distinct titles any viewer watched
// since the given time, newest first (all keys when limit <= 0).
func (s *State) RecentlyViewedKeys(ctx context.Context, since time.Time, limit int) ([]core.RatingKey, error) {
	rows, err := s.queryWindow(ctx, `SELECT rating_key FROM state_watch WHERE last_viewed_at>0 AND last_viewed_at>=? GROUP BY rating_key ORDER BY MAX(last_viewed_at) DESC, rating_key`, []any{since.UnixNano()}, 0, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.RatingKey
	for rows.Next() {
		var key int64
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		out = append(out, core.RatingKey(key))
	}
	return out, rows.Err()
}

// queryWindow appends a page to an ordered query. A nonpositive
// limit returns everything after offset.
func (s *State) queryWindow(ctx context.Context, query string, args []any, offset, limit int) (*sql.Rows, error) {
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	} else if offset > 0 && store.DialectOf(s.db) == store.SQLite {
		// SQLite requires a LIMIT before OFFSET.
		query += " LIMIT -1"
	}
	if offset > 0 {
		query += " OFFSET ?"
		args = append(args, offset)
	}
	return s.db.QueryContext(ctx, query, args...)
}
