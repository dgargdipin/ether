package state

import (
	"context"
	"database/sql"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("state_watch_listing", "state")
	store.Register("state_watch_listing", 1, `
CREATE TABLE state_watch_listing (
  user_id INTEGER PRIMARY KEY,
  base INTEGER NOT NULL DEFAULT 0,
  absorbed INTEGER NOT NULL DEFAULT 0
);`)
	const schema = `
ALTER TABLE state_watch_listing ADD COLUMN committed BIGINT NOT NULL DEFAULT 0;
ALTER TABLE state_watch_listing ADD COLUMN membership BIGINT NOT NULL DEFAULT 0;
`
	migration := func(dialect store.Dialect) string {
		return schema + store.ViewerRevisionTriggers(dialect, "state_watch", "state_watch_listing", "committed,membership", "1,1",
			"committed=state_watch_listing.committed+1,membership=state_watch_listing.membership+1", "")
	}
	store.Register("state_watch_listing", 2, migration(store.SQLite))
	store.RegisterDialect("state_watch_listing", 2, store.Postgres, migration(store.Postgres))
	// SQLite stamps the PMS export sequence in a separate UPDATE. Only the
	// watch-state update should advance the revision that reviseListingTx
	// adjusts. PostgreSQL stamps the sequence on the original row write.
	store.Register("state_watch_listing", 3, `
DROP TRIGGER state_watch_listing_update;
CREATE TRIGGER state_watch_listing_update AFTER UPDATE OF
  user_id, rating_key, view_offset_ns, duration_ns, view_count, counted,
  last_viewed_at, user_rating, updated_at, version, watch_at, rating_at,
  reading_locator, reading_fraction, reading_label, reading_observed_at,
  reading_updated_at, listening_completions
ON state_watch BEGIN
  INSERT INTO state_watch_listing(user_id,committed,membership) VALUES(NEW.user_id,1,1)
  ON CONFLICT(user_id) DO UPDATE SET
    committed=state_watch_listing.committed+1,
    membership=state_watch_listing.membership+1;
END;
`)
	store.RegisterDialect("state_watch_listing", 3, store.Postgres, "")
	store.RegisterLocalTable("state_watch_listing")
	store.RegisterViewerTable("state_watch_listing", "state_watch_listing", "user_id", store.ViewerMergeDrop)
}

// playheadOnly reports whether the write from old to cur keeps every input of
// the viewer's lists except the playhead itself: same watched count and
// completion mark, rating, reading state, resume eligibility, and recency
// that only moves forward. Ordering is checked separately, with the database.
func playheadOnly(old, cur row, resumeAfter time.Duration) bool {
	o, n := old.ws, cur.ws
	if !old.exists || o.LastViewedAt.IsZero() || o.UpdatedAt.IsZero() {
		return false
	}
	if o.ViewCount != n.ViewCount || old.counted != cur.counted || o.UserRating != n.UserRating || !old.ratingAt.Equal(cur.ratingAt) {
		return false
	}
	if (o.ViewOffset > 0) != (n.ViewOffset > 0) || resumableStatus(o, resumeAfter) != resumableStatus(n, resumeAfter) {
		return false
	}
	ol, of, ola, oo, ou := readingColumns(o.Reading)
	nl, nf, nla, no, nu := readingColumns(n.Reading)
	if ol != nl || of != nf || ola != nla || oo != no || ou != nu {
		return false
	}
	return !n.LastViewedAt.Before(o.LastViewedAt) && !n.UpdatedAt.Before(o.UpdatedAt)
}

// reviseListingTx absorbs the membership increment for a playhead-only
// write that keeps recency order. The watch trigger already holds the
// viewer's revision row lock. Both increments are transactional, so readers
// only see the net effect.
func (s *State) reviseListingTx(ctx context.Context, tx *sql.Tx, userID int64, old, cur row) error {
	if !playheadOnly(old, cur, s.ResumeAfter()) {
		return nil
	}
	if !old.ws.UpdatedAt.Equal(cur.ws.UpdatedAt) || !old.ws.LastViewedAt.Equal(cur.ws.LastViewedAt) {
		key := int64(cur.ws.Key)
		oldUpdated, oldViewed := old.ws.UpdatedAt.UnixNano(), old.ws.LastViewedAt.UnixNano()
		newest := func(q string, before int64) (bool, error) {
			rows, err := tx.QueryContext(ctx, q, userID)
			if err != nil {
				return false, err
			}
			defer rows.Close()
			ok := true
			for rows.Next() {
				var k, at int64
				if err := rows.Scan(&k, &at); err != nil {
					return false, err
				}
				if k != key && at >= before {
					ok = false
				}
			}
			return ok, rows.Err()
		}
		// The state_watch_updated and state_watch_last_viewed indexes serve both
		// reads: two rows each, whatever the viewer's history size.
		ok, err := newest(`SELECT rating_key, updated_at FROM state_watch WHERE user_id=? ORDER BY updated_at DESC LIMIT 2`, oldUpdated)
		if err == nil && ok {
			ok, err = newest(`SELECT rating_key, last_viewed_at FROM state_watch WHERE user_id=? AND last_viewed_at>0 ORDER BY last_viewed_at DESC LIMIT 2`, oldViewed)
		}
		if err != nil || !ok {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE state_watch_listing SET membership=membership-1 WHERE user_id=?`, userID)
	return err
}
