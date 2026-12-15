package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ImportRecord uses native time units; source-specific parsing belongs to the
// importer. RatingsOnly preserves existing progress and completion counts.
type ImportRecord struct {
	UserID           int64
	Key              core.RatingKey
	Views            int
	Offset, Duration time.Duration
	Rating           float64
	ViewedAt         time.Time
	RatingsOnly      bool
	HasRating        bool
	RatedAt          time.Time
}
type ImportBatch struct{ Records, History []ImportRecord }

// ImportTransaction commits a reviewed import with the caller's own bookkeeping
// and list writes. State owns every watch/history write and emits ordinary state
// events only after the complete transaction succeeds. Repeated history is inert.
func (s *State) ImportTransaction(ctx context.Context, prepare func(*sql.Tx) (ImportBatch, error)) error {
	_, err := s.ImportTransactionWithCount(ctx, prepare)
	return err
}

// ImportTransactionWithCount also reports how many viewer/title groups changed watch
// state, rating, or synthesized history through Records.
func (s *State) ImportTransactionWithCount(ctx context.Context, prepare func(*sql.Tx) (ImportBatch, error)) (int, error) {
	var result importResult
	err := func() error {
		if err := s.lockWrites(ctx); err != nil {
			return err
		}
		defer s.unlockWrites()
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		batch, err := prepare(tx)
		if err != nil {
			return err
		}
		result, err = s.importTx(ctx, tx, batch)
		if err != nil {
			return err
		}
		return tx.Commit()
	}()
	if err != nil {
		return 0, err
	}
	s.gen.Add(1)
	for _, ev := range result.events {
		ev.Imported = true
		s.emit(ev)
	}
	return result.changedRecords, nil
}

type importResult struct {
	events         []Event
	changedRecords int
}

type titleImport struct {
	userID    int64
	key       core.RatingKey
	summary   *ImportRecord
	rating    *ImportRecord
	views     int
	plays     []time.Time
	seenPlays map[int64]bool
}

func (b *titleImport) addPlay(at time.Time) {
	if b.seenPlays == nil {
		b.seenPlays = make(map[int64]bool)
	}
	stamp := at.UnixNano()
	if !b.seenPlays[stamp] {
		b.seenPlays[stamp] = true
		b.plays = append(b.plays, at)
	}
}

func (s *State) importTx(ctx context.Context, tx *sql.Tx, b ImportBatch) (importResult, error) {
	now := s.now().UTC()
	var result importResult
	var titles []*titleImport
	byTitle := map[[2]int64]*titleImport{}
	title := func(r ImportRecord) *titleImport {
		id := [2]int64{r.UserID, int64(r.Key)}
		if byTitle[id] == nil {
			entry := &titleImport{userID: r.UserID, key: r.Key}
			byTitle[id] = entry
			titles = append(titles, entry)
		}
		return byTitle[id]
	}
	for _, r := range b.Records {
		if !r.Key.Valid() || r.UserID <= 0 || r.Views < 0 || r.Offset < 0 || r.Duration < 0 || math.IsNaN(r.Rating) || r.Rating < 0 || r.Rating > 10 {
			return importResult{}, errors.New("invalid imported watch state")
		}
		entry := title(r)
		if !r.RatingsOnly {
			entry.views = max(entry.views, r.Views)
			if entry.summary == nil || !r.ViewedAt.Before(entry.summary.ViewedAt) {
				summary := r
				entry.summary = &summary
			}
		}
		if r.HasRating || r.RatingsOnly || r.Rating > 0 {
			if r.RatedAt.IsZero() {
				r.RatedAt = r.ViewedAt
			}
			old := entry.rating
			// Prefer dated ratings. For equal dates (including missing dates),
			// keep the higher rating regardless of source row order.
			if old == nil || r.RatedAt.After(old.RatedAt) || (r.RatedAt.Equal(old.RatedAt) && r.Rating > old.Rating) {
				entry.rating = &r
			}
		}
	}
	for _, r := range b.History {
		if !r.Key.Valid() || r.UserID <= 0 || r.ViewedAt.IsZero() {
			return importResult{}, errors.New("invalid imported history event")
		}
		title(r).addPlay(r.ViewedAt)
	}
	for _, entry := range titles {
		summary := entry.summary
		synthesized := len(entry.plays) == 0 && summary != nil && summary.Views > 0 && summary.Offset == 0 && !summary.ViewedAt.IsZero()
		if synthesized {
			entry.addPlay(summary.ViewedAt)
		}
		var latest time.Time
		var synthesizedChange bool
		for _, at := range entry.plays {
			stamp := at.UnixNano()
			res, err := tx.ExecContext(ctx, `INSERT INTO state_history(user_id,rating_key,viewed_at,completed,imported)
SELECT CAST(? AS BIGINT),CAST(? AS BIGINT),CAST(? AS BIGINT),1,1
WHERE NOT EXISTS(SELECT 1 FROM state_history WHERE user_id=? AND rating_key=? AND viewed_at=? AND completed=1)
ON CONFLICT DO NOTHING`, entry.userID, entry.key, stamp, entry.userID, entry.key, stamp)
			if err != nil {
				return importResult{}, err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return importResult{}, err
			}
			if n > 0 {
				synthesizedChange = synthesized
				result.events = append(result.events, Event{Kind: EventScrobble, UserID: entry.userID, Key: entry.key, Completed: true, At: at})
			}
			if at.After(latest) {
				latest = at
			}
		}
		cur, err := loadTx(ctx, tx, entry.userID, entry.key)
		if err != nil {
			return importResult{}, err
		}
		before := cur
		if summary != nil {
			stored := cur.watchAt
			if stored.IsZero() {
				stored = cur.ws.LastViewedAt
			}
			local := s.remoteWatchClock(entry.userID, entry.key, stored)
			at := summary.ViewedAt.UTC()
			if at.IsZero() || !at.Before(local) {
				cur.ws.ViewOffset = summary.Offset
				cur.mergeDuration(summary.Duration)
				cur.ws.ViewCount = max(cur.ws.ViewCount, entry.views)
				cur.counted = entry.views > 0 && summary.Offset == 0
				if at.IsZero() {
					at = now
				}
				if at.After(cur.watchAt) {
					cur.watchAt = at
				}
				if summary.ViewedAt.After(cur.ws.LastViewedAt) {
					cur.ws.LastViewedAt = summary.ViewedAt.UTC()
				}
			}
		}
		summaryChanged := cur.ws.ViewOffset != before.ws.ViewOffset ||
			cur.ws.Duration != before.ws.Duration || cur.ws.ViewCount != before.ws.ViewCount ||
			cur.counted != before.counted || !cur.ws.LastViewedAt.Equal(before.ws.LastViewedAt) ||
			!cur.watchAt.Equal(before.watchAt)
		if len(entry.plays) > 0 {
			cur.ws.ViewCount = max(cur.ws.ViewCount, len(entry.plays))
			if cur.ws.ViewOffset == 0 {
				cur.counted = true
			}
			if latest.After(cur.ws.LastViewedAt) {
				cur.ws.LastViewedAt = latest.UTC()
			}
		}
		if r := entry.rating; r != nil {
			rated := r.RatedAt.UTC()
			if rated.IsZero() {
				rated = now
			}
			if rated.After(cur.ratingAt) || (rated.Equal(cur.ratingAt) && r.Rating > cur.ws.UserRating) {
				cur.ws.UserRating, cur.ratingAt = r.Rating, rated
			}
		}
		ratingChanged := cur.ws.UserRating != before.ws.UserRating
		if summaryChanged || ratingChanged || !cur.ratingAt.Equal(before.ratingAt) ||
			cur.ws.ViewCount != before.ws.ViewCount || cur.counted != before.counted ||
			!cur.ws.LastViewedAt.Equal(before.ws.LastViewedAt) {
			cur.ws.UpdatedAt = now
			if err := saveTx(ctx, tx, entry.userID, cur); err != nil {
				return importResult{}, err
			}
		}
		if summaryChanged {
			result.events = append(result.events, Event{Kind: EventProgress, UserID: entry.userID, Key: entry.key, Offset: cur.ws.ViewOffset, Duration: cur.ws.Duration, State: "stopped", At: now})
		}
		if ratingChanged {
			result.events = append(result.events, Event{Kind: EventRated, UserID: entry.userID, Key: entry.key, Rating: cur.ws.UserRating, At: cur.ratingAt})
		}
		if synthesizedChange || summaryChanged || ratingChanged {
			result.changedRecords++
		}
	}
	return result, nil
}

// ImportPlaylistTx preserves imported playlist IDs while enforcing ownership.
func ImportPlaylistTx(ctx context.Context, tx *sql.Tx, id, userID int64, title string, keys []core.RatingKey, at time.Time) (int64, error) {
	if userID <= 0 || title == "" {
		return 0, errors.New("invalid imported playlist")
	}
	now := at.UnixNano() // state_playlists stamps are unix nanoseconds
	if id != 0 {
		res, err := tx.ExecContext(ctx, `UPDATE state_playlists SET title=?,updated_at=? WHERE id=? AND user_id=?`, title, now, id, userID)
		if err != nil {
			return 0, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		if n == 0 {
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM state_playlists WHERE id=?)`, id).Scan(&exists); err != nil {
				return 0, err
			}
			if exists {
				return 0, core.ErrNotFound
			}
			id = 0
		}
	}
	if id == 0 {
		if err := tx.QueryRowContext(ctx, `INSERT INTO state_playlists(user_id,title,updated_at) VALUES(?,?,?) RETURNING id`, userID, title, now).Scan(&id); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM state_playlist_items WHERE playlist_id=?`, id); err != nil {
		return 0, err
	}
	for i, k := range keys {
		if !k.Valid() {
			return 0, fmt.Errorf("invalid playlist item %d", k)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO state_playlist_items(playlist_id,position,rating_key) VALUES(?,?,?)`, id, i, k); err != nil {
			return 0, err
		}
	}
	return id, nil
}

// ExportEntry is the state-owned, source-neutral view used by CSV exports.
type ExportEntry struct {
	Key     core.RatingKey
	Rating  float64
	At      time.Time
	RatedAt time.Time
}

func (s *State) ExportEntries(ctx context.Context, userID int64, ratings bool) ([]ExportEntry, error) {
	query := `SELECT h.rating_key,COALESCE(w.user_rating,0),h.viewed_at,COALESCE(w.rating_at,0) FROM state_history h LEFT JOIN state_watch w ON w.user_id=h.user_id AND w.rating_key=h.rating_key WHERE h.user_id=? AND h.completed=1 ORDER BY h.viewed_at`
	if ratings {
		query = `SELECT rating_key,user_rating,rating_at,rating_at FROM state_watch WHERE user_id=? AND user_rating>0`
	}
	rows, err := s.db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ExportEntry{}
	for rows.Next() {
		var e ExportEntry
		var at, ratedAt int64
		if err := rows.Scan(&e.Key, &e.Rating, &at, &ratedAt); err != nil {
			return nil, err
		}
		if at != 0 {
			e.At = time.Unix(0, at)
		}
		if ratedAt != 0 {
			e.RatedAt = time.Unix(0, ratedAt)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// remoteWatchClock is the local watch clock an import must beat: the stored
// clock, or a newer watch action still waiting to be written. Imports run
// under the write lock without folding pending actions first.
func (s *State) remoteWatchClock(userID int64, key core.RatingKey, stored time.Time) time.Time {
	if s.pending != nil {
		if w, ok := s.pending.snapshot(userID, []core.RatingKey{key})[key]; ok && w.progress.at.After(stored) {
			return w.progress.at
		}
	}
	return stored
}
