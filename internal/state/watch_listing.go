package state

import (
	"context"
	"database/sql"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// Component state_watch_listing records which latest watch write was only a
// playhead move. A playing client persists progress about once a second, so
// MAX(state_watch.updated_at) changes every second while the viewer's lists
// (Continue Watching membership and order, watched marks, ratings) do not.
//
// The listing clock of a viewer is MAX(updated_at), unless that maximum equals
// absorbed: then it is base, the listing clock before that playhead write.
// Only the central writer marks a write absorbed, after proving it changed no
// list input. Every other writer (imports, re-keys, repairs) moves
// MAX(updated_at) past absorbed and therefore moves the listing clock too.
// See experience.ReadHomeRevision for the readers.
func init() {
	store.Register("state_watch_listing", 1, `
CREATE TABLE state_watch_listing (
  user_id INTEGER PRIMARY KEY,
  base INTEGER NOT NULL DEFAULT 0,
  absorbed INTEGER NOT NULL DEFAULT 0
);`)
	// The row is derived from the viewer's own watch rows: a purged viewer
	// loses it, and a merge drops both so the clock follows MAX(updated_at)
	// of the merged rows.
	store.RegisterViewerPurge("state_watch_listing", []string{"state_watch_listing"}, func(ctx context.Context, tx *sql.Tx, uid int64) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM state_watch_listing WHERE user_id=?`, uid)
		return err
	})
	store.RegisterViewerMerge("state_watch_listing", []string{"state_watch_listing"}, func(ctx context.Context, tx *sql.Tx, from, into int64) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM state_watch_listing WHERE user_id IN (?,?)`, from, into)
		return err
	})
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

// reviseListingTx runs after saveTx in the same transaction. A playhead-only
// write to the viewer's strictly newest row (by updated_at and by
// last_viewed_at) keeps every recency order, so it is absorbed: the listing
// clock stays where it was. Any other write clears the absorbed mark, so the
// listing clock follows MAX(updated_at) again.
func (s *State) reviseListingTx(ctx context.Context, tx *sql.Tx, userID int64, old, cur row) error {
	if !playheadOnly(old, cur, s.ResumeAfter()) {
		return clearListingTx(ctx, tx, userID)
	}
	// Lock the viewer's listing row before proving the write is the newest.
	// clearListingTx writes the same row, so on PostgreSQL a concurrent list
	// change on another node either commits before these reads (and is seen
	// by them) or waits and clears the mark after this commit.
	if _, err := tx.ExecContext(ctx, `INSERT INTO state_watch_listing(user_id) VALUES(?) ON CONFLICT(user_id) DO NOTHING`, userID); err != nil {
		return err
	}
	var base, absorbed int64
	if err := tx.QueryRowContext(ctx, `SELECT base, absorbed FROM state_watch_listing WHERE user_id=?`+store.ForUpdate(store.DialectOf(s.db)), userID).Scan(&base, &absorbed); err != nil {
		return err
	}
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
	if err != nil {
		return err
	}
	if !ok {
		return clearListingTx(ctx, tx, userID)
	}
	// The row was the strict maximum, so the listing clock before this write
	// was oldUpdated, or base when oldUpdated was itself absorbed.
	if absorbed != oldUpdated {
		base = oldUpdated
	}
	_, err = tx.ExecContext(ctx, `UPDATE state_watch_listing SET base=?, absorbed=? WHERE user_id=?`, base, cur.ws.UpdatedAt.UnixNano(), userID)
	return err
}

// clearListingTx makes the viewer's listing clock follow MAX(updated_at)
// again. It always writes the row, creating it when missing, so it takes the
// same row lock as reviseListingTx and serializes with a playhead write on
// another node. Writers that save a watch row outside updateTx call it so
// their change is never hidden behind an earlier playhead write.
func clearListingTx(ctx context.Context, tx *sql.Tx, userID int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO state_watch_listing(user_id, base, absorbed) VALUES(?,0,0) ON CONFLICT(user_id) DO UPDATE SET absorbed=0`, userID)
	return err
}
