package state

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/textclip"
)

// SyncAspect is an independent part of a title's account sync: watched
// state, a rating, or the resume position. A newer rating must not erase a
// pending watch, and the reverse. A watch change does supersede a pending
// resume position: a finished or unwatched title has none.
type SyncAspect string

const (
	SyncWatch  SyncAspect = "watch"
	SyncRating SyncAspect = "rating"
	SyncOffset SyncAspect = "offset"
)

// SyncKind is what a journal row asks a subscriber to deliver. Watch kinds
// are the Plex viewState values "complete" and "unplayed". "rating" carries
// the raw local rating; the subscriber decides which values it can send.
// "offset" carries a resume position (Offset, 0 clears it) and the
// duration Ether knew for the title. "continue_removed", in the same
// aspect, removes the title from Continue Watching and carries the position
// Ether holds, so a position still queued is not lost when a removal
// replaces it; a later position replaces the removal in turn, as playback
// brings a title back.
const (
	SyncComplete        = "complete"
	SyncUnplayed        = "unplayed"
	SyncRatingKind      = "rating"
	SyncOffsetKind      = "offset"
	SyncContinueRemoved = "continue_removed"
)

// OffsetHold is how long a resume position reported during playback waits
// before it is sent. Later positions of the same title replace it in place,
// so a long playback sends at most one position per hold, never one per
// heartbeat. A position reported on pause or stop is sent at once.
const OffsetHold = 5 * time.Minute

// SyncRow is one durable intent. Seq orders intents. Bulk is set when the
// watch change was one of several keys in the same transaction (a season
// or show mark).
type SyncRow struct {
	Seq        int64
	UserID     int64
	Key        core.RatingKey
	Aspect     SyncAspect
	Kind       string
	Rating     float64
	Offset     time.Duration // SyncOffsetKind: the resume point, 0 clears it
	Duration   time.Duration // SyncOffsetKind: the title's known duration
	At         time.Time
	Bulk       bool
	Attempts   int
	ConsentGen int64
}

// ErrLocalNewer means a remote import is older than the stored row.
var ErrLocalNewer = errors.New("state: local watch state is newer than the remote record")

// SetJournalGate installs the per-viewer decision for durable account-sync
// intents. The generation is the consent fence observed by that decision.
// The watch transaction still commits when the gate returns false.
func (s *State) SetJournalGate(fn func(ctx context.Context, tx *sql.Tx, userID int64) (generation int64, ok bool, err error)) {
	s.mu.Lock()
	s.journalGate = fn
	s.mu.Unlock()
}

// SetJournalFault installs a test hook that fails the journal write inside
// the watch transaction. Production leaves it unset.
func (s *State) SetJournalFault(fn func() error) {
	s.mu.Lock()
	s.journalFault = fn
	s.mu.Unlock()
}

func (s *State) journalEvents(ctx context.Context, tx *sql.Tx, events []Event, force bool) error {
	s.mu.RLock()
	fault, gate := s.journalFault, s.journalGate
	s.mu.RUnlock()
	if fault != nil {
		if err := fault(); err != nil {
			return err
		}
	}
	allowed := map[int64]int64{}
	admitted := map[int64]bool{}
	if !force && gate != nil {
		for _, ev := range events {
			if _, _, relevant := journalKind(ev); !relevant || ev.Account {
				continue
			}
			if _, seen := admitted[ev.UserID]; seen {
				continue
			}
			gen, ok, err := gate(ctx, tx, ev.UserID)
			if err != nil {
				return err
			}
			admitted[ev.UserID] = ok
			allowed[ev.UserID] = gen
		}
	}
	watchN := 0
	for _, ev := range events {
		if ev.Kind == EventCompleted || ev.Kind == EventScrobble || ev.Kind == EventUnscrobble {
			watchN++
		}
	}
	bulk := watchN > 1
	for _, ev := range events {
		aspect, kind, ok := journalKind(ev)
		if !ok || ev.Account {
			continue
		}
		if !force && gate != nil && !admitted[ev.UserID] {
			continue
		}
		at := ev.At.UTC()
		if at.IsZero() {
			at = time.Now().UTC()
		}
		// Keep the generation the gate observed. Reading the fence again here
		// would stamp a disable that committed after that observation.
		gen := allowed[ev.UserID]
		if force {
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT generation FROM plexwatch_fence WHERE user_id=?), 0)`, ev.UserID).Scan(&gen); err != nil {
				return err
			}
		}
		var offsetMS, durationMS, next int64
		if aspect == SyncOffset {
			offsetMS, durationMS = max(ev.Resume.Milliseconds(), 0), max(ev.Duration.Milliseconds(), 0)
			if kind == SyncOffsetKind && offsetMS > 0 && durationMS == 0 {
				// Plex requires the duration, which Ether has not learned
				// for this title yet; the next position with one is sent.
				continue
			}
			if offsetHeld(ev.State) {
				next = at.Add(OffsetHold).UnixNano()
			}
			// Coalesce: a queued position nobody has picked up yet takes the
			// newer one in place. It keeps its send time unless this one is
			// final (pause or stop), so steady playback still sends once per
			// hold. A row that may already have reached Plex is not reused:
			// its read-back must compare against what it sent.
			res, err := tx.ExecContext(ctx, `UPDATE state_sync_journal SET kind=?, offset_ms=?, duration_ms=?, occurred_at=?, consent_generation=?,
				next_attempt=CASE WHEN ?=1 THEN 0 ELSE next_attempt END
				WHERE user_id=? AND rating_key=? AND aspect=? AND delivered_at=0 AND superseded=0 AND dead=0 AND claimed_by='' AND never_sent=1`,
				kind, offsetMS, durationMS, at.UnixNano(), gen, store.BoolInt(next == 0), ev.UserID, int64(ev.Key), string(SyncOffset))
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n > 0 {
				continue
			}
		}
		// A watch change also supersedes a queued resume position, so a
		// stale position never reaches Plex after the title was finished
		// or marked unwatched.
		supersede := `UPDATE state_sync_journal SET superseded=1, claimed_by='', claimed_at=0
			WHERE user_id=? AND rating_key=? AND aspect=? AND delivered_at=0 AND superseded=0`
		args := []any{ev.UserID, int64(ev.Key), string(aspect)}
		if aspect == SyncWatch {
			supersede = `UPDATE state_sync_journal SET superseded=1, claimed_by='', claimed_at=0
				WHERE user_id=? AND rating_key=? AND aspect IN (?,?) AND delivered_at=0 AND superseded=0`
			args = append(args, string(SyncOffset))
		}
		if _, err := tx.ExecContext(ctx, supersede, args...); err != nil {
			return err
		}
		b := 0
		if bulk && aspect == SyncWatch {
			b = 1
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO state_sync_journal(user_id,rating_key,aspect,kind,rating,occurred_at,bulk,consent_generation,never_sent,offset_ms,duration_ms,next_attempt)
			VALUES(?,?,?,?,?,?,?,?,1,?,?,?)`, ev.UserID, int64(ev.Key), string(aspect), kind, ev.Rating, at.UnixNano(), b, gen, offsetMS, durationMS, next); err != nil {
			return err
		}
	}
	return nil
}

// offsetHeld reports a position reported while playback continues. Pause,
// stop and an explicit resume point ("progress") are final for now.
func offsetHeld(state string) bool {
	return state == "playing" || state == "buffering"
}

func journalKind(ev Event) (SyncAspect, string, bool) {
	switch ev.Kind {
	case EventCompleted, EventScrobble:
		return SyncWatch, SyncComplete, true
	case EventUnscrobble:
		return SyncWatch, SyncUnplayed, true
	case EventRated:
		return SyncRating, SyncRatingKind, true
	case EventProgress:
		// Only a changed resume point of a movie or episode; a completion
		// travels as a watch change.
		if ev.ResumeSet && !ev.Completed && (ev.Key.Kind() == core.KindMovie || ev.Key.Kind() == core.KindEpisode) {
			return SyncOffset, SyncOffsetKind, true
		}
		return "", "", false
	case EventContinueRemoved:
		if ev.Key.Kind() == core.KindMovie || ev.Key.Kind() == core.KindEpisode {
			return SyncOffset, SyncContinueRemoved, true
		}
		return "", "", false
	default:
		return "", "", false
	}
}

// NoteSyncIntents appends explicit intents (an owner-chosen export) in one
// transaction, superseding older undelivered rows of the same aspect.
func (s *State) NoteSyncIntents(ctx context.Context, rows []SyncRow) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	evs := make([]Event, 0, len(rows))
	for _, row := range rows {
		ev := Event{Kind: EventScrobble, UserID: row.UserID, Key: row.Key, Rating: row.Rating, At: row.At}
		switch row.Kind {
		case SyncUnplayed:
			ev.Kind = EventUnscrobble
		case SyncRatingKind:
			ev.Kind = EventRated
		case SyncOffsetKind:
			ev.Kind, ev.State = EventProgress, "stopped"
			ev.ResumeSet, ev.Resume, ev.Duration = true, row.Offset, row.Duration
		}
		evs = append(evs, ev)
	}
	// A multi-row export is not a season batch. Write each row as its own
	// non-bulk intent so isBulk is reserved for one user action.
	for _, ev := range evs {
		if err := s.journalEvents(ctx, tx, []Event{ev}, true); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ClaimSync takes the oldest live intent for holder. A row already claimed
// by a live holder is left alone until stale.
func (s *State) ClaimSync(ctx context.Context, holder string, now time.Time, stale time.Duration) (SyncRow, bool, error) {
	nowNano := now.UnixNano()
	staleNano := now.Add(-stale).UnixNano()
	var probe int64
	err := s.db.QueryRowContext(ctx, `SELECT seq FROM state_sync_journal
		WHERE delivered_at=0 AND superseded=0 AND dead=0 AND next_attempt<=?
		  AND (claimed_by='' OR claimed_at<?)
		ORDER BY seq LIMIT 1`, nowNano, staleNano).Scan(&probe)
	if errors.Is(err, sql.ErrNoRows) {
		return SyncRow{}, false, nil
	}
	if err != nil {
		return SyncRow{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SyncRow{}, false, err
	}
	defer tx.Rollback()
	var row SyncRow
	var key, at, bulk, offsetMS, durationMS int64
	var aspect, kind string
	err = tx.QueryRowContext(ctx, `SELECT seq, user_id, rating_key, aspect, kind, rating, occurred_at, bulk, attempts, consent_generation, offset_ms, duration_ms
		FROM state_sync_journal
		WHERE delivered_at=0 AND superseded=0 AND dead=0 AND next_attempt<=?
		  AND (claimed_by='' OR claimed_at<?)
		ORDER BY seq LIMIT 1`, nowNano, staleNano).
		Scan(&row.Seq, &row.UserID, &key, &aspect, &kind, &row.Rating, &at, &bulk, &row.Attempts, &row.ConsentGen, &offsetMS, &durationMS)
	if errors.Is(err, sql.ErrNoRows) {
		return SyncRow{}, false, nil
	}
	if err != nil {
		return SyncRow{}, false, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE state_sync_journal SET claimed_by=?, claimed_at=?
		WHERE seq=? AND delivered_at=0 AND superseded=0 AND dead=0 AND (claimed_by='' OR claimed_at<?)`,
		holder, nowNano, row.Seq, staleNano)
	if err != nil {
		return SyncRow{}, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return SyncRow{}, false, err
	}
	if n != 1 {
		return SyncRow{}, false, tx.Commit()
	}
	row.Key = core.RatingKey(key)
	row.Aspect = SyncAspect(aspect)
	row.Kind = kind
	row.Offset = time.Duration(offsetMS) * time.Millisecond
	row.Duration = time.Duration(durationMS) * time.Millisecond
	row.At = time.Unix(0, at).UTC()
	row.Bulk = bulk != 0
	return row, true, tx.Commit()
}

// SyncCurrent reports whether seq is still the holder's live intent.
func (s *State) SyncCurrent(ctx context.Context, seq int64, holder string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM state_sync_journal
		WHERE seq=? AND claimed_by=? AND superseded=0 AND dead=0 AND delivered_at=0`, seq, holder).Scan(&n)
	return n == 1, err
}

// AckSync marks a send done only while the row is still the live intent.
// ok is false when a newer intent superseded it during the send.
func (s *State) AckSync(ctx context.Context, seq int64, holder string, at time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE state_sync_journal
		SET delivered_at=?, claimed_by='', claimed_at=0
		WHERE seq=? AND claimed_by=? AND superseded=0 AND dead=0 AND delivered_at=0`,
		at.UnixNano(), seq, holder)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// PauseSync puts a claimed row back without counting an attempt. Delivery
// uses it when another node still holds the title lock, so this node can
// move on to a different row instead of claiming the same one again.
func (s *State) PauseSync(ctx context.Context, seq int64, holder string, until time.Time, reason string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE state_sync_journal
		SET claimed_by='', claimed_at=0, next_attempt=?, last_error=?
		WHERE seq=? AND claimed_by=? AND delivered_at=0 AND dead=0`,
		until.UnixNano(), trimErr(reason), seq, holder)
	return err
}

// DeferSync puts a claimed row back, later, with an error note.
func (s *State) DeferSync(ctx context.Context, seq int64, holder string, until time.Time, reason string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE state_sync_journal
		SET claimed_by='', claimed_at=0, attempts=attempts+1, next_attempt=?, last_error=?
		WHERE seq=? AND claimed_by=? AND delivered_at=0 AND dead=0`,
		until.UnixNano(), trimErr(reason), seq, holder)
	return err
}

// DeadSync stops delivery of one row without changing local watch state.
func (s *State) DeadSync(ctx context.Context, seq int64, holder string, reason string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE state_sync_journal
		SET dead=1, claimed_by='', claimed_at=0, last_error=?
		WHERE seq=? AND (claimed_by=? OR claimed_by='') AND delivered_at=0`,
		trimErr(reason), seq, holder)
	return err
}

// ReleaseSync drops a claim so another worker can take the row.
func (s *State) ReleaseSync(ctx context.Context, seq int64, holder string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE state_sync_journal SET claimed_by='', claimed_at=0
		WHERE seq=? AND claimed_by=? AND delivered_at=0`, seq, holder)
	return err
}

// DropPendingSync cancels every undelivered intent for a viewer.
func (s *State) DropPendingSync(ctx context.Context, userID int64, reason string) error {
	return dropPending(ctx, s.db, userID, reason)
}

// DropPendingSyncTx is DropPendingSync on an open transaction, so a consent
// change and the cancellation commit together.
func (s *State) DropPendingSyncTx(ctx context.Context, tx *sql.Tx, userID int64, reason string) error {
	return dropPending(ctx, tx, userID, reason)
}

func dropPending(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, userID int64, reason string) error {
	_, err := db.ExecContext(ctx, `UPDATE state_sync_journal
		SET dead=1, claimed_by='', claimed_at=0, last_error=?
		WHERE user_id=? AND delivered_at=0 AND superseded=0 AND dead=0`,
		trimErr(reason), userID)
	return err
}

// ParkSync holds every unclaimed live intent of a viewer until until, with
// reason, without counting an attempt. Account sync parks a viewer's queue
// while their Plex account does not allow syncing; WakeSync releases it.
func (s *State) ParkSync(ctx context.Context, userID int64, until time.Time, reason string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE state_sync_journal SET next_attempt=?, last_error=?
		WHERE delivered_at=0 AND superseded=0 AND dead=0 AND user_id=? AND claimed_by=''`,
		until.UnixNano(), trimErr(reason), userID)
	return err
}

// WakeSync makes a viewer's intents parked with reason claimable now.
func (s *State) WakeSync(ctx context.Context, userID int64, reason string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE state_sync_journal SET next_attempt=0, last_error=''
		WHERE delivered_at=0 AND superseded=0 AND dead=0 AND user_id=? AND last_error=?`,
		userID, trimErr(reason))
	return err
}

// RetryDeadSync makes matching dead or deferred rows claimable again. Rejected
// and unsupported rows stay dead.
func (s *State) RetryDeadSync(ctx context.Context, userID int64, reasons []string) error {
	if len(reasons) == 0 {
		return nil
	}
	q := `UPDATE state_sync_journal AS old SET dead=0, attempts=0, next_attempt=0, claimed_by='', claimed_at=0
		WHERE old.user_id=? AND old.delivered_at=0 AND old.superseded=0 AND old.last_error IN (`
	args := []any{userID}
	for i, reason := range reasons {
		if i > 0 {
			q += ","
		}
		q += "?"
		args = append(args, reason)
	}
	// Older servers left dead intents unsuperseded. A retry must not send
	// one after the newer intent that replaced it, even if it was delivered.
	q += `) AND NOT EXISTS (SELECT 1 FROM state_sync_journal AS newer
		WHERE newer.user_id=old.user_id AND newer.rating_key=old.rating_key AND newer.seq>old.seq
		  AND (newer.aspect=old.aspect OR (old.aspect='offset' AND newer.aspect='watch')))`
	_, err := s.db.ExecContext(ctx, q, args...)
	return err
}

// LockSync holds one user/title/aspect so two nodes cannot deliver it at once.
func (s *State) LockSync(ctx context.Context, userID int64, key core.RatingKey, aspect SyncAspect, holder string, now time.Time, ttl time.Duration) (bool, error) {
	until := now.Add(ttl).UnixNano()
	res, err := s.db.ExecContext(ctx, `UPDATE state_sync_lock SET holder=?, until_at=?
		WHERE user_id=? AND rating_key=? AND aspect=? AND (holder='' OR holder=? OR until_at<?)`,
		holder, until, userID, int64(key), string(aspect), holder, now.UnixNano())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 1 {
		return true, nil
	}
	res, err = s.db.ExecContext(ctx, `INSERT INTO state_sync_lock(user_id, rating_key, aspect, holder, until_at)
		VALUES(?,?,?,?,?) ON CONFLICT(user_id, rating_key, aspect) DO NOTHING`,
		userID, int64(key), string(aspect), holder, until)
	if err != nil {
		return false, err
	}
	n, err = res.RowsAffected()
	return n == 1, err
}

// UnlockSync releases a lock this holder owns.
func (s *State) UnlockSync(ctx context.Context, userID int64, key core.RatingKey, aspect SyncAspect, holder string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE state_sync_lock SET holder='', until_at=0
		WHERE user_id=? AND rating_key=? AND aspect=? AND holder=?`,
		userID, int64(key), string(aspect), holder)
	return err
}

// PendingSyncCount is undelivered, not superseded, not dead.
func (s *State) PendingSyncCount(ctx context.Context, userID int64) (pending, dead int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN dead=0 AND superseded=0 AND delivered_at=0 THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN dead=1 THEN 1 ELSE 0 END),0)
		FROM state_sync_journal WHERE user_id=?`, userID).Scan(&pending, &dead)
	return pending, dead, err
}

// WithRemoteWatchGuard fences a remote write against the account link that
// authorized it. The guard runs in the watch transaction before it changes state.
func WithRemoteWatchGuard(ctx context.Context, check func(context.Context, *sql.Tx) error) context.Context {
	return context.WithValue(ctx, remoteWatchGuardKey{}, check)
}

type remoteWatchGuardKey struct{}

func guardRemoteWatch(ctx context.Context, tx *sql.Tx) error {
	if check, ok := ctx.Value(remoteWatchGuardKey{}).(func(context.Context, *sql.Tx) error); ok {
		return check(ctx, tx)
	}
	return nil
}

// ApplyRemote writes a remote watched flag and/or rating without journaling
// an upload. Each aspect is compared with its own clock: a newer local
// rating does not block an older watch mark, and a newer watch mark does
// not block an older rating. ErrLocalNewer means every requested aspect was
// older than the local clock.
func (s *State) ApplyRemote(ctx context.Context, userID int64, key core.RatingKey, watched *bool, watchAt time.Time, rating *float64, ratingAt time.Time) error {
	return s.applyRemote(ctx, userID, key, watched, watchAt, rating, ratingAt, time.Time{}, 0)
}

// ApplyRemoteRewatch imports a watched flag and the position of an ongoing
// viewing together, using one comparison against the local watch clock.
func (s *State) ApplyRemoteRewatch(ctx context.Context, userID int64, key core.RatingKey, at time.Time, offset time.Duration) error {
	if at.IsZero() || offset <= 0 {
		return errors.New("state: invalid remote rewatch")
	}
	watched := true
	return s.applyRemote(ctx, userID, key, &watched, at, nil, time.Time{}, time.Time{}, offset)
}

// RemoveRemoteWatch applies an account unwatch when Ether hasn't played the
// title since the previous remote observation. A removal cannot create a row
// or erase a resume point on a title that is already unwatched.
func (s *State) RemoveRemoteWatch(ctx context.Context, userID int64, key core.RatingKey, at, observed time.Time) error {
	watched := false
	return s.applyRemote(ctx, userID, key, &watched, at, nil, time.Time{}, observed, 0)
}

func (s *State) applyRemote(ctx context.Context, userID int64, key core.RatingKey, watched *bool, watchAt time.Time, rating *float64, ratingAt, observed time.Time, resume time.Duration) error {
	if userID <= 0 || !key.Valid() || (watched == nil && rating == nil) {
		return errors.New("state: invalid remote watch update")
	}
	if rating != nil && (*rating < 0 || *rating > 10) {
		return errors.New("state: remote rating out of range")
	}
	if err := s.lockWrites(ctx); err != nil {
		return err
	}
	var events []Event
	defer func() {
		s.unlockWrites()
		s.publishWatchEvents(ctx, events, false)
	}()
	if watched != nil {
		var err error
		events, _, err = s.foldPendingWatchLocked(ctx, userID, []core.RatingKey{key})
		if err != nil {
			return err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := guardRemoteWatch(ctx, tx); err != nil {
		return err
	}
	cur, err := loadTx(ctx, tx, userID, key)
	if err != nil {
		return err
	}
	localWatch, localRating := observedClocks(cur)
	applyWatch := watched != nil && !remoteOlder(localWatch, watchAt) &&
		(observed.IsZero() || cur.ws.ViewCount > 0 && !localWatch.After(observed))
	applyRating := rating != nil && !remoteOlder(localRating, ratingAt)
	if !applyWatch && !applyRating {
		return ErrLocalNewer
	}
	now := s.now().UTC()
	var watchEv *bool
	var rateEv *float64
	if applyWatch {
		watchEv = watched
		if *watched {
			if cur.ws.ViewCount == 0 {
				cur.ws.ViewCount = 1
			}
			cur.ws.ViewOffset = resume
			cur.counted = resume == 0
			if !watchAt.IsZero() {
				cur.ws.LastViewedAt = watchAt.UTC()
			}
		} else {
			cur.ws.ViewCount = 0
			cur.ws.ViewOffset = 0
			cur.counted = false
		}
		if watchAt.IsZero() {
			cur.watchAt = now
		} else {
			cur.watchAt = watchAt.UTC()
		}
	}
	if applyRating {
		rateEv = rating
		cur.ws.UserRating = *rating
		if ratingAt.IsZero() {
			cur.ratingAt = now
		} else {
			cur.ratingAt = ratingAt.UTC()
		}
	}
	cur.ws.UpdatedAt = now
	if err := saveTx(ctx, tx, userID, cur); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.gen.Add(1)
	if watchEv != nil {
		events = append(events, remoteEvents(userID, key, watchEv, nil, watchAt, now)...)
		if resume > 0 {
			events = append(events, Event{Kind: EventProgress, UserID: userID, Key: key, Offset: resume, Duration: cur.ws.Duration,
				ResumeSet: true, Resume: resume, At: cur.watchAt, Imported: true, Account: true})
		}
	}
	if rateEv != nil {
		events = append(events, remoteEvents(userID, key, nil, rateEv, ratingAt, now)...)
	}
	return nil
}

// ApplyRemoteResume writes a resume position read from a viewer's account
// without journaling an upload. at is when the account recorded it (zero:
// now). The watch clock decides: a local progress, completion or watch
// mark at or after at wins, so a stale position never resurrects a title
// the viewer finished. Ether's own rules apply to the position: at or past
// WatchedThreshold of a known duration it is a completed viewing, at or
// under a minute (or below StartedThreshold) it clears the resume point.
// A title the viewer removed from Continue Watching stays removed; only
// local playback brings it back. ErrLocalNewer means nothing was applied.
func (s *State) ApplyRemoteResume(ctx context.Context, userID int64, key core.RatingKey, offset time.Duration, at time.Time) error {
	return s.applyRemotePlayback(ctx, userID, key, offset, 0, at, time.Time{}, false)
}

// ApplyRemotePlayback applies an account position using its resolved runtime.
// A removal is only applied if the watch clock has not moved since observed.
// New playback restores a title hidden before the remote play.
func (s *State) ApplyRemotePlayback(ctx context.Context, userID int64, key core.RatingKey, offset, runtime time.Duration, at, observed time.Time) error {
	return s.applyRemotePlayback(ctx, userID, key, offset, runtime, at, observed, true)
}

func (s *State) applyRemotePlayback(ctx context.Context, userID int64, key core.RatingKey, offset, runtime time.Duration, at, observed time.Time, restore bool) error {
	if userID <= 0 || !key.Valid() || offset < 0 {
		return errors.New("state: invalid remote resume update")
	}
	if err := s.lockWrites(ctx); err != nil {
		return err
	}
	var events []Event
	defer func() {
		s.unlockWrites()
		s.publishWatchEvents(ctx, events, false)
	}()
	events, _, err := s.foldPendingWatchLocked(ctx, userID, []core.RatingKey{key})
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := guardRemoteWatch(ctx, tx); err != nil {
		return err
	}
	cur, err := loadTx(ctx, tx, userID, key)
	if err != nil {
		return err
	}
	local := cur.watchAt
	if remoteOlder(local, at) || !observed.IsZero() && local.After(observed) {
		return ErrLocalNewer
	}
	now := s.now().UTC()
	when := at.UTC()
	if when.IsZero() {
		when = now
	}
	cur.mergeDuration(runtime)
	dur := cur.ws.Duration
	complete := offset > 0 && dur > 0 && float64(offset) >= WatchedThreshold*float64(dur)
	if !core.ResumeEligible(offset, dur, s.ResumeAfter(), true) || s.notStarted(offset, dur) {
		offset = 0
	}
	if complete {
		if !cur.counted {
			cur.ws.ViewCount++
		}
		cur.counted = true
		cur.ws.ViewOffset = 0
		cur.ws.LastViewedAt = when
	} else {
		if offset == cur.ws.ViewOffset && (!restore || offset == 0) {
			if restore {
				return ErrLocalNewer
			}
			return nil
		}
		cur.ws.ViewOffset = offset
		if offset > 0 {
			cur.counted = false // a (re)viewing in progress
			cur.ws.LastViewedAt = when
		}
	}
	cur.watchAt = when
	cur.ws.UpdatedAt = now
	if err := saveTx(ctx, tx, userID, cur); err != nil {
		return err
	}
	if restore && offset > 0 && !complete {
		identity, err := continueIdentity(ctx, tx, key)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM state_continue_hidden WHERE user_id=? AND item_key=? AND hidden_at>0 AND hidden_at<?`,
			userID, identity, when.UnixNano()); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.gen.Add(1)
	// No timeline state: this is not a local playback, so play tracking and
	// scrobblers that follow timelines leave it alone.
	ev := Event{Kind: EventProgress, UserID: userID, Key: key, Offset: offset, Duration: dur,
		At: when, Imported: true, Account: true}
	if complete {
		// Reported like an account watch mark (ApplyRemote).
		ev.Kind, ev.Completed, ev.Fraction = EventScrobble, true, 1
	} else {
		ev.ResumeSet, ev.Resume = true, offset
		if dur > 0 {
			ev.Fraction = float64(offset) / float64(dur)
		}
	}
	events = append(events, ev)
	return nil
}

// observedClocks reads independent clocks repaired by the startup migration.
func observedClocks(r row) (watch, rating time.Time) { return r.watchAt, r.ratingAt }

// remoteOlder reports that remote must not replace local. A known local
// clock wins ties and wins against a remote record with no time.
func remoteOlder(local, remote time.Time) bool {
	if remote.IsZero() {
		return !local.IsZero()
	}
	if local.IsZero() {
		return false
	}
	return !local.Before(remote)
}

func remoteEvents(userID int64, key core.RatingKey, watched *bool, rating *float64, at, now time.Time) []Event {
	when := at.UTC()
	if when.IsZero() {
		when = now
	}
	var evs []Event
	if watched != nil {
		kind := EventUnscrobble
		if *watched {
			kind = EventScrobble
		}
		evs = append(evs, Event{
			Kind: kind, UserID: userID, Key: key, Completed: *watched, At: when,
			Imported: true, Account: true,
		})
	}
	if rating != nil {
		evs = append(evs, Event{
			Kind: EventRated, UserID: userID, Key: key, Rating: *rating, At: when,
			Imported: true, Account: true,
		})
	}
	return evs
}

const (
	journalTerminalAge = 14 * 24 * time.Hour
	journalPerUserCap  = 500
	journalGlobalCap   = 20000
)

// CompactSync deletes terminal journal rows and idle locks. A live intent,
// the newest undelivered row for a viewer and title, is kept. Each delete
// runs only when it has rows to remove, as a background writer turn.
func (s *State) CompactSync(ctx context.Context, now time.Time) error {
	cutoff := now.Add(-journalTerminalAge).UnixNano()
	if _, err := store.ExecIfAny(ctx, s.db, `SELECT 1 FROM state_sync_journal
		WHERE (delivered_at<>0 OR superseded<>0 OR dead<>0) AND occurred_at<?`, []any{cutoff}, `DELETE FROM state_sync_journal
		WHERE (delivered_at<>0 OR superseded<>0 OR dead<>0) AND occurred_at<?`, cutoff); err != nil {
		return err
	}
	ctx = store.MaintenanceWrite(ctx)
	rows, err := s.db.QueryContext(ctx, `SELECT user_id FROM state_sync_journal
		WHERE delivered_at<>0 OR superseded<>0 OR dead<>0
		GROUP BY user_id HAVING COUNT(*)>?`, journalPerUserCap)
	if err != nil {
		return err
	}
	var users []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		users = append(users, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, id := range users {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM state_sync_journal
			WHERE user_id=? AND (delivered_at<>0 OR superseded<>0 OR dead<>0)
			AND seq NOT IN (
				SELECT seq FROM state_sync_journal
				WHERE user_id=? AND (delivered_at<>0 OR superseded<>0 OR dead<>0)
				ORDER BY seq DESC LIMIT ?)`, id, id, journalPerUserCap); err != nil {
			return err
		}
	}
	var terminal int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM state_sync_journal
		WHERE delivered_at<>0 OR superseded<>0 OR dead<>0`).Scan(&terminal); err != nil {
		return err
	}
	if terminal > journalGlobalCap {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM state_sync_journal WHERE seq IN (
			SELECT seq FROM state_sync_journal
			WHERE delivered_at<>0 OR superseded<>0 OR dead<>0
			ORDER BY seq LIMIT ?)`, terminal-journalGlobalCap); err != nil {
			return err
		}
	}
	_, err = store.ExecIfAny(ctx, s.db, `SELECT 1 FROM state_sync_lock WHERE holder='' OR (until_at>0 AND until_at<?)`, []any{now.UnixNano()},
		`DELETE FROM state_sync_lock WHERE holder='' OR (until_at>0 AND until_at<?)`, now.UnixNano())
	return err
}

func trimErr(s string) string {
	if len(s) > 200 {
		return textclip.Bytes(s, 200)
	}
	return s
}
