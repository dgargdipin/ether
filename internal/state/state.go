// Package state implements per-user watch state and playlists over SQLite:
// core.State and core.Playlists.
//
// Semantics follow Plex:
//   - Progress at >= 90% of duration marks the item watched (view count
//     increments once per viewing, the resume offset clears).
//   - Progress below 5% is treated as "not really started": no resume point
//     is kept. Between 5% and 90% the item is in progress.
//   - Scrobble marks watched unconditionally; Unscrobble clears the view
//     count and resume point (the user's rating is kept).
package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/jackc/pgx/v5/pgconn"
)

func init() {
	store.Register("state", 1, `
CREATE TABLE state_watch (
  user_id INTEGER NOT NULL,
  rating_key INTEGER NOT NULL,
  view_offset_ns INTEGER NOT NULL DEFAULT 0,
  duration_ns INTEGER NOT NULL DEFAULT 0,
  view_count INTEGER NOT NULL DEFAULT 0,
  counted INTEGER NOT NULL DEFAULT 0,
  last_viewed_at INTEGER NOT NULL DEFAULT 0,
  user_rating REAL NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (user_id, rating_key)
);
CREATE INDEX state_watch_inprogress ON state_watch(user_id, last_viewed_at DESC) WHERE view_offset_ns > 0;
CREATE TABLE state_history (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  user_id INTEGER NOT NULL,
  rating_key INTEGER NOT NULL,
  viewed_at INTEGER NOT NULL,
  completed INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX state_history_user ON state_history(user_id, viewed_at DESC);
CREATE TABLE state_playlists (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  user_id INTEGER NOT NULL,
  title TEXT NOT NULL,
  smart INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE state_playlist_items (
  playlist_id INTEGER NOT NULL REFERENCES state_playlists(id) ON DELETE CASCADE,
  position INTEGER NOT NULL,
  rating_key INTEGER NOT NULL,
  PRIMARY KEY (playlist_id, position)
);`)
	// version lets update() detect a concurrent writer on another node
	// (optimistic concurrency) instead of relying on an in-process lock.
	// Imported history rows are unique per (user, item, time) so two nodes
	// importing the same history cannot both insert it; live history keeps
	// every event. Rows written before this migration are all imported=0,
	// so no existing data needs deduplicating.
	store.Register("state", 2, `
ALTER TABLE state_watch ADD COLUMN version INTEGER NOT NULL DEFAULT 0;
ALTER TABLE state_history ADD COLUMN imported INTEGER NOT NULL DEFAULT 0;
CREATE UNIQUE INDEX state_history_imported ON state_history(user_id, rating_key, viewed_at) WHERE imported=1;`)
	// Its own component: state/5 must stay unused (prerelease builds recorded
	// it), as state_search/1 does for the search index.
	store.Register("state_lastviewed", 1, `CREATE INDEX state_watch_last_viewed ON state_watch(user_id, last_viewed_at DESC, rating_key) WHERE last_viewed_at>0;`)
	// A viewer's latest watch-state write is one index probe: Plex Home's
	// cached rows are stamped with it (experience.HomeRevision).
	store.Register("state_updated", 1, `CREATE INDEX state_watch_updated ON state_watch(user_id, updated_at);`)
	// Views without a date (imports) for the On Deck window, which keeps
	// them; state_watch_last_viewed serves the dated ones.
	store.Register("state_watch_undated", 1, `CREATE INDEX state_watch_undated ON state_watch(user_id, rating_key) WHERE last_viewed_at<=0;`)
	store.Register("state", 6, `ALTER TABLE state_playlists ADD COLUMN smart_uri TEXT NOT NULL DEFAULT '';`)

}

// WatchedThreshold and StartedThreshold are the fractions of duration at
// which an item counts as watched / meaningfully started.
const (
	WatchedThreshold = core.WatchedThreshold
	StartedThreshold = 0.05
)

// ReachedWatchedThreshold reports whether a playhead completed the item.
func ReachedWatchedThreshold(offset, duration time.Duration) bool {
	return duration > 0 && float64(offset) >= WatchedThreshold*float64(duration)
}

// ContinueFinished also catches imported or legacy resume positions that
// reached the watched threshold without clearing their saved offset.
func ContinueFinished(ws core.WatchStatus) bool {
	return IsWatched(ws) || ReachedWatchedThreshold(ws.ViewOffset, ws.Duration)
}

// NotStarted reports whether a play position is too early to keep as a resume
// point: before resumeAfter when it is set, otherwise before StartedThreshold of
// the duration. Watch state kept outside this package uses the same rule.
func NotStarted(offset, dur, resumeAfter time.Duration) bool {
	return notStartedWith(offset, dur, resumeAfter)
}

// notStartedWith reports whether offset is too early in a title of length dur
// to keep as a resume point. When resumeAfter > 0, it replaces StartedThreshold.
func notStartedWith(offset, dur, resumeAfter time.Duration) bool {
	if resumeAfter > 0 {
		return offset < resumeAfter
	}
	return dur > 0 && float64(offset) < StartedThreshold*float64(dur)
}

// EventKind identifies a state change subscribers may react to.
type EventKind string

const (
	EventProgress   EventKind = "progress"   // a timeline update (incl. start/stop)
	EventCompleted  EventKind = "completed"  // crossed the watched threshold
	EventScrobble   EventKind = "scrobble"   // explicitly marked watched
	EventUnscrobble EventKind = "unscrobble" // explicitly marked unwatched
	EventRated      EventKind = "rated"
	// EventContinueRemoved is journaled (not emitted) for each in-progress
	// title a Continue Watching removal covers; Resume and Duration are its
	// stored position.
	EventContinueRemoved EventKind = "continue_removed"
)

// Event is a watch-state change. Fraction is offset/duration (0 when the
// duration is unknown). Completed is true for EventCompleted/EventScrobble.
type Event struct {
	Kind      EventKind
	UserID    int64
	Key       core.RatingKey
	Offset    time.Duration
	Duration  time.Duration
	Fraction  float64
	Rating    float64 // EventRated only
	State     string  // raw timeline state for EventProgress: playing, paused, stopped
	Completed bool
	At        time.Time
	Imported  bool // reviewed history import; never an active playback timeline
	Offline   bool // playback observed on a downloaded copy
	Origin    Origin
	// Account identifies imported watch state from a connected account.
	// Local clients refresh from it without uploading it to watch services.
	Account bool
	// ResumeSet is true on an EventProgress that changed the stored resume
	// point; Resume is the point now stored (0 when it was cleared). A
	// completion is reported by its own event, not as a cleared resume.
	ResumeSet bool
	Resume    time.Duration
}

// Origin identifies the surface and client that made a watch-state change.
type Origin = frontend.WatchOrigin

func WithOrigin(ctx context.Context, origin Origin) context.Context {
	return frontend.WithWatchOrigin(ctx, origin)
}
func originFrom(ctx context.Context) Origin { return frontend.WatchOriginFrom(ctx) }

// Ancestry identifies an episode's season and the containing show.
type Ancestry struct {
	ShowKey, ParentKey core.RatingKey
}

// Options tune a State. Now is injectable for tests.
type Options struct {
	Logger *slog.Logger
	Now    func() time.Time
	// Availability, when set (a clustered node on a shared PostgreSQL
	// database), makes timeline progress survive a database outage: a
	// Progress the database cannot take is held in memory (the latest per
	// user and title) and written when the database answers again, so
	// players are never blocked or failed by the outage. Nil (standalone)
	// writes progress synchronously as before.
	Availability *store.Availability
	// PendingSQLite keeps watch changes in memory while the SQLite writer is busy.
	PendingSQLite bool
	// SkipResume, when set, reports whether timeline progress for key must not
	// persist a resume offset (for example music tracks). LastViewedAt and
	// completion are still recorded.
	SkipResume func(context.Context, core.RatingKey) bool
	// Ancestry resolves a batch of stored children without loading provider data.
	Ancestry func(context.Context, []core.RatingKey) (map[core.RatingKey]Ancestry, error)
	// ResumeAfterSeconds sets how many seconds into a title a resume point is
	// kept from, for every frontend. 0 keeps the default (StartedThreshold).
	ResumeAfterSeconds int
}

// State implements core.State and core.Playlists.
type State struct {
	db  *sql.DB
	log *slog.Logger
	now func() time.Time

	// wmu serialises this process's read-modify-write updates of watch rows
	// so they do not retry against each other. Correctness across processes
	// comes from the row version check in saveTx.
	// It is a one-slot channel so waiting for it honours the caller's
	// context (a write stuck on an unreachable database must not hold up
	// a bounded progress write beyond its timeout).
	wmu chan struct{}

	mu          sync.RWMutex
	subs        map[int]func(Event)
	next        int
	skipResume  func(context.Context, core.RatingKey) bool
	ancestry    func(context.Context, []core.RatingKey) (map[core.RatingKey]Ancestry, error)
	resumeAfter atomic.Int64

	// progress holds timeline writes through a database outage (nil when
	// Options.Availability is nil).
	progress *store.Outbox[progressKey, progressWrite]
	pending  *pendingWrites
	gen      atomic.Uint64

	// journalGate, when set, decides whether a watch commit also records an
	// account-sync intent. Nil records every viewer. journalFault, when set,
	// fails that write so the watch transaction rolls back. Both are per
	// State, for production wiring and tests.
	journalGate  func(ctx context.Context, tx *sql.Tx, userID int64) (generation int64, ok bool, err error)
	journalFault func() error
}

// SetResumeAfter sets how many seconds into a title a resume point is kept
// from, for every frontend. 0 restores the default of 5% of the title.
func (s *State) SetResumeAfter(seconds int) {
	if s == nil {
		return
	}
	if seconds < 0 {
		seconds = 0
	}
	s.resumeAfter.Store(int64(seconds))
}

// ResumeAfter returns the configured minimum play offset before a resume point
// is kept, or 0 when the default StartedThreshold (5% of duration) applies.
func (s *State) ResumeAfter() time.Duration {
	if s == nil {
		return 0
	}
	n := s.resumeAfter.Load()
	if n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

func (s *State) notStarted(offset, dur time.Duration) bool {
	return notStartedWith(offset, dur, s.ResumeAfter())
}

// Generation changes when watch progress, played state, or a rating is saved.
func (s *State) Generation() uint64 {
	if s == nil {
		return 0
	}
	return s.gen.Load()
}

// State implements core.State; State.Playlists() returns the core.Playlists
// view (the two interfaces' Get methods cannot coexist on one Go type).
var _ core.State = (*State)(nil)

// New builds a State over an already-migrated database (see store.Open).
func New(db *sql.DB, opts Options) *State {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &State{db: db, log: opts.Logger, now: opts.Now, subs: map[int]func(Event){}, wmu: make(chan struct{}, 1), skipResume: opts.SkipResume, ancestry: opts.Ancestry}
	s.SetResumeAfter(opts.ResumeAfterSeconds)
	if opts.PendingSQLite {
		s.pending = newPendingWrites(s)
	}
	if opts.Availability != nil {
		s.progress = store.NewOutbox(store.OutboxOptions[progressKey, progressWrite]{
			Name: "watch progress", Availability: opts.Availability, Logger: opts.Logger,
			Merge: mergeProgress,
			Apply: func(ctx context.Context, k progressKey, w progressWrite) error {
				return s.applyProgressChain(ctx, k, w)
			},
		})
	}
	return s
}

// Close writes progress still held from a database outage (bounded by
// ctx). It is a no-op on a standalone server.
func (s *State) Close(ctx context.Context) error {
	if s.pending != nil {
		if err := s.pending.close(ctx); err != nil {
			return err
		}
	}
	if s.progress == nil {
		return nil
	}
	return s.progress.Close(ctx)
}

// OutboxStatus reports timeline writes held through a database outage;
// ok is false when progress is written synchronously (standalone).
func (s *State) OutboxStatus() (st store.OutboxStatus, ok bool) {
	if s.progress == nil {
		return st, false
	}
	return s.progress.Status(), true
}

// SetSkipResume configures the predicate deciding whether timeline progress for
// a rating key skips persisting a resume offset (while still recording
// last_viewed_at and completions). Safe to call during startup wiring.
func (s *State) SetSkipResume(fn func(context.Context, core.RatingKey) bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.skipResume = fn
	s.mu.Unlock()
}

func (s *State) shouldSkipResume(ctx context.Context, key core.RatingKey) bool {
	if s == nil || !key.IsPluginKey() {
		return false
	}
	s.mu.RLock()
	fn := s.skipResume
	s.mu.RUnlock()
	if fn == nil {
		return false
	}
	return fn(ctx, key)
}

type progressKey struct {
	user int64
	key  core.RatingKey
}

// progressWrite is one held timeline update. before carries an earlier
// held update that crossed the watched threshold when a later one (a
// rewind, a restart from the top) replaced it, so the completion is not
// lost by keeping only the newest position.
type progressWrite struct {
	offset, duration time.Duration
	state            string
	timelineState    string
	at               time.Time
	before           *progressWrite
	origin           Origin
	skipResume       bool
	discAuthored     bool
	offline          *frontend.OfflineProgress
	offlineResult    *frontend.TimelinePersistenceResult
}

func (w progressWrite) keepsEarlyResume(offset, duration, resumeAfter time.Duration) bool {
	return w.discAuthored && (offset == 0 || notStartedWith(offset, duration, resumeAfter))
}

func (w progressWrite) completes() bool {
	if strings.HasPrefix(w.state, "explicit-") {
		return w.state == "explicit-complete"
	}
	return w.state != "progress" && ReachedWatchedThreshold(w.offset, w.duration)
}

func mergeProgress(old, w progressWrite) progressWrite {
	if strings.HasPrefix(w.state, "explicit-") && strings.HasPrefix(old.state, "explicit-") {
		carry := old.before
		if old.completes() {
			copy := old
			carry = &copy
		}
		w.before = carry
		return w
	}
	carry := old.before
	if old.completes() {
		c := old
		c.before = nil
		carry = &c
	}
	if w.completes() {
		carry = nil // the newer update completes the viewing itself
	}
	w.before = carry
	return w
}

// Subscribe registers fn for state events (scrobbles, progress, ratings) so
// Trakt sync, recommendations, prefetch etc. can react. It returns an
// unsubscribe function. Handlers run synchronously after the change is
// committed; a panicking handler is recovered and logged.
func (s *State) Subscribe(fn func(Event)) func() {
	s.mu.Lock()
	id := s.next
	s.next++
	s.subs[id] = fn
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.subs, id)
		s.mu.Unlock()
	}
}

func (s *State) emit(ev Event) {
	s.mu.RLock()
	fns := make([]func(Event), 0, len(s.subs))
	for _, f := range s.subs {
		fns = append(fns, f)
	}
	s.mu.RUnlock()
	for _, f := range fns {
		func() {
			defer func() {
				if r := recover(); r != nil {
					s.log.Warn("state subscriber panicked", "recover", r, "kind", ev.Kind)
				}
			}()
			f(ev)
		}()
	}
}

// IsWatched reports whether a status counts as watched (watched at least once).
func IsWatched(ws core.WatchStatus) bool { return ws.ViewCount > 0 }

// IsInProgress reports whether a status has a video/audio resume point or
// in-progress reading position.
func IsInProgress(ws core.WatchStatus) bool {
	return ws.ViewOffset > 0 || isReadingInProgress(ws.Reading)
}

type row struct {
	ws       core.WatchStatus
	counted  bool
	exists   bool  // a stored row was loaded
	version  int64 // stored version when loaded
	watchAt  time.Time
	ratingAt time.Time
	skipSave bool
}

// errConflict means another writer changed the row since it was loaded.
var errConflict = errors.New("state: concurrent watch update")

// maxUpdateAttempts bounds optimistic retries of one update.
const maxUpdateAttempts = 10

// saveTx writes r only if the stored row is still the one loaded (same
// version, or still absent); otherwise it returns errConflict.
func saveTx(ctx context.Context, tx *sql.Tx, userID int64, r row) error {
	var last int64
	if !r.ws.LastViewedAt.IsZero() {
		last = r.ws.LastViewedAt.UnixNano()
	}
	counted := 0
	if r.counted {
		counted = 1
	}
	watchAt, ratingAt := unixNano(r.watchAt), unixNano(r.ratingAt)
	readLoc, readFrac, readLabel, readObs, readUpd := readingColumns(r.ws.Reading)
	var res sql.Result
	var err error
	if r.exists {
		res, err = tx.ExecContext(ctx, `UPDATE state_watch SET view_offset_ns=?, duration_ns=?, view_count=?, counted=?,
		  last_viewed_at=?, user_rating=?, updated_at=?, watch_at=?, rating_at=?,
		  reading_locator=?, reading_fraction=?, reading_label=?, reading_observed_at=?, reading_updated_at=?,
		  version=version+1
		  WHERE user_id=? AND rating_key=? AND version=?`,
			int64(r.ws.ViewOffset), int64(r.ws.Duration), r.ws.ViewCount, counted, last, r.ws.UserRating, r.ws.UpdatedAt.UnixNano(), watchAt, ratingAt,
			readLoc, readFrac, readLabel, readObs, readUpd,
			userID, int64(r.ws.Key), r.version)
	} else {
		res, err = tx.ExecContext(ctx, `INSERT INTO state_watch(user_id, rating_key, view_offset_ns, duration_ns, view_count, counted, last_viewed_at, user_rating, updated_at, watch_at, rating_at,
		  reading_locator, reading_fraction, reading_label, reading_observed_at, reading_updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(user_id, rating_key) DO NOTHING`,
			userID, int64(r.ws.Key), int64(r.ws.ViewOffset), int64(r.ws.Duration), r.ws.ViewCount, counted, last, r.ws.UserRating, r.ws.UpdatedAt.UnixNano(), watchAt, ratingAt,
			readLoc, readFrac, readLabel, readObs, readUpd)
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errConflict
	}
	return nil
}

func addHistoryTx(ctx context.Context, tx *sql.Tx, userID int64, key core.RatingKey, at time.Time, completed bool) error {
	c := 0
	if completed {
		c = 1
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO state_history(user_id, rating_key, viewed_at, completed, view_type, device_id, snapshot) VALUES(?,?,?,?,?,?,?)`,
		userID, int64(key), at.UnixNano(), c, historyViewType(ctx), originFrom(ctx).DeviceID, historySnapshot(ctx))
	if err != nil {
		return err
	}
	return nil
}

// Get returns the status for one key. A never-touched key returns a zero
// status (with Key set) and no error.
func (s *State) Get(ctx context.Context, userID int64, key core.RatingKey) (core.WatchStatus, error) {
	m, err := s.GetMany(ctx, userID, []core.RatingKey{key})
	if err != nil {
		return core.WatchStatus{Key: key}, err
	}
	return m[key], nil
}

// GetMany returns a status for every requested key (zero when untouched).
func (s *State) GetMany(ctx context.Context, userID int64, keys []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
	var pending map[core.RatingKey]pendingWrite
	if s != nil && s.pending != nil {
		pending = s.pending.snapshot(userID, keys)
	}
	out := make(map[core.RatingKey]core.WatchStatus, len(keys))
	counted := make(map[core.RatingKey]bool)
	watchAt := make(map[core.RatingKey]time.Time)
	for _, k := range keys {
		out[k] = core.WatchStatus{Key: k}
	}
	if len(keys) == 0 {
		return out, nil
	}
	// A single array bind keeps watch reads constant for large episode lists
	// without exceeding either driver's parameter limit.
	{
		q := `SELECT rating_key, view_offset_ns, duration_ns, view_count, last_viewed_at, user_rating, updated_at, counted, watch_at, rating_at,
			reading_locator, reading_fraction, reading_label, reading_observed_at, reading_updated_at
			FROM state_watch WHERE user_id=? AND rating_key IN (`
		args := []any{userID}
		if len(keys) > 256 {
			ints := make([]int64, len(keys))
			for i, k := range keys {
				ints[i] = int64(k)
			}
			encoded, _ := json.Marshal(ints)
			if store.DialectOf(s.db) == store.Postgres {
				q += `SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))`
			} else {
				q += `SELECT value FROM json_each(?)`
			}
			args = append(args, string(encoded))
		} else {
			for i, k := range keys {
				if i > 0 {
					q += ","
				}
				q += "?"
				args = append(args, int64(k))
			}
		}
		q += ")"
		rows, err := s.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var ws core.WatchStatus
			var key, off, dur, last, upd, watch, rated int64
			var wasCounted int
			var readLoc, readLabel string
			var readFrac float64
			var readObs, readUpd int64
			if err := rows.Scan(&key, &off, &dur, &ws.ViewCount, &last, &ws.UserRating, &upd, &wasCounted, &watch, &rated,
				&readLoc, &readFrac, &readLabel, &readObs, &readUpd); err != nil {
				rows.Close()
				return nil, err
			}
			ws.Key = core.RatingKey(key)
			counted[ws.Key] = wasCounted != 0
			watchAt[ws.Key] = unixTime(watch)
			ws.LastRatedAt = unixTime(rated)
			ws.ViewOffset = time.Duration(off)
			ws.Duration = time.Duration(dur)
			ws.Reading = scanReading(readLoc, readFrac, readLabel, readObs, readUpd)
			if last > 0 {
				ws.LastViewedAt = time.Unix(0, last).UTC()
			}
			if upd > 0 {
				ws.UpdatedAt = time.Unix(0, upd).UTC()
			}
			out[ws.Key] = ws
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	for k, w := range pending {
		out[k] = overlayPending(out[k], w, counted[k], watchAt[k], s.ResumeAfter())
	}
	if err := s.fillParentViewed(ctx, userID, out); err != nil {
		return nil, err
	}
	return out, nil
}

// PageUserData reads watch progress and the page's favorite, not-interested
// and watchlist flags in one query. Keys the caller has not authorized must
// not be passed in.
func (s *State) PageUserData(ctx context.Context, userID int64, keys []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
	var pending map[core.RatingKey]pendingWrite
	if s != nil && s.pending != nil {
		pending = s.pending.snapshot(userID, keys)
	}
	out := make(map[core.RatingKey]core.WatchStatus, len(keys))
	counted := make(map[core.RatingKey]bool)
	watchAt := make(map[core.RatingKey]time.Time)
	for _, key := range keys {
		out[key] = core.WatchStatus{Key: key}
	}
	if s == nil || s.db == nil || userID <= 0 || len(keys) == 0 {
		return out, nil
	}
	{
		var b strings.Builder
		args := make([]any, 0, 9)
		numeric := make([]int64, len(keys))
		text := make([]string, len(keys))
		for n, k := range keys {
			numeric[n] = int64(k)
			text[n] = k.String()
		}
		nums, _ := json.Marshal(numeric)
		texts, _ := json.Marshal(text)
		writeIn := func(prefix string, asText bool, extra ...any) {
			b.WriteString(prefix)
			args = append(args, extra...)
			source := "SELECT value FROM json_each(?)"
			data := string(nums)
			if asText {
				data = string(texts)
			}
			if store.DialectOf(s.db) == store.Postgres {
				source = "SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))"
				if asText {
					source = "SELECT value FROM json_array_elements_text(CAST(? AS JSON))"
				}
			}
			b.WriteString(source)
			b.WriteByte(')')
			args = append(args, data)
		}

		writeIn(`SELECT 'w', rating_key, view_offset_ns, duration_ns, view_count, last_viewed_at, user_rating, updated_at, counted, watch_at, rating_at, reading_locator, reading_fraction, reading_label, reading_observed_at, reading_updated_at FROM state_watch WHERE user_id=? AND rating_key IN (`, false, userID)
		// Rating keys are kind*10^15 plus a payload, so they do not fit in
		// PostgreSQL INTEGER (int4). SQLite INTEGER is already 64-bit;
		// BIGINT keeps both engines on that width.
		writeIn(` UNION ALL SELECT 'f', CAST(subject_id AS BIGINT), 0, 0, 0, 0, 0, 0, 0, 0, 0, '', 0.0, '', 0, 0 FROM favorites_items WHERE viewer_id=? AND kind=? AND subject_id IN (`, true, userID, "title")
		writeIn(` UNION ALL SELECT 'n', CAST(title_key AS BIGINT), 0, 0, 0, 0, 0, 0, 0, 0, 0, '', 0.0, '', 0, 0 FROM notinterested_titles WHERE viewer_id=? AND title_key IN (`, true, userID)
		writeIn(` UNION ALL SELECT 'l', item_key, 0, 0, 0, 0, 0, 0, 0, 0, 0, '', 0.0, '', 0, 0 FROM watchlist_items WHERE user_id=? AND item_key IN (`, false, userID)
		rows, err := s.db.QueryContext(ctx, b.String(), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var kind string
			var key, off, dur, last, upd, watch, rated int64
			var views int
			var wasCounted int
			var rating float64
			var readLoc, readLabel string
			var readFrac float64
			var readObs, readUpd int64
			if err := rows.Scan(&kind, &key, &off, &dur, &views, &last, &rating, &upd, &wasCounted, &watch, &rated,
				&readLoc, &readFrac, &readLabel, &readObs, &readUpd); err != nil {
				rows.Close()
				return nil, err
			}
			status := out[core.RatingKey(key)]
			status.Key = core.RatingKey(key)
			switch kind {
			case "w":
				counted[status.Key] = wasCounted != 0
				watchAt[status.Key] = unixTime(watch)
				status.LastRatedAt = unixTime(rated)
				status.ViewOffset = time.Duration(off)
				status.Duration = time.Duration(dur)
				status.ViewCount = views
				status.UserRating = rating
				status.Reading = scanReading(readLoc, readFrac, readLabel, readObs, readUpd)
				if last > 0 {
					status.LastViewedAt = time.Unix(0, last).UTC()
				}
				if upd > 0 {
					status.UpdatedAt = time.Unix(0, upd).UTC()
				}
			case "f":
				status.IsFavorite = true
			case "n":
				status.IsNotInterested = true
			case "l":
				status.InWatchlist = true
			}
			out[status.Key] = status
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	for k, w := range pending {
		out[k] = overlayPending(out[k], w, counted[k], watchAt[k], s.ResumeAfter())
	}
	return out, nil
}

// update runs one read-modify-write of watch rows: fn mutates the loaded
// row and reports whether to log history (and whether that history entry is
// a completion). The rows and history are written in one transaction. When
// another node changes a row or PostgreSQL aborts a conflicting transaction,
// the transaction is re-run from fresh reads, so fn must be safe to call again.
// The caller emits events after the lock is released (subscribers may call
// back into State).
func (s *State) update(ctx context.Context, userID int64, keys []core.RatingKey, fn func(cur *row, now time.Time) (logHistory, completed bool, evs []Event)) error {
	return s.updateAt(ctx, userID, keys, time.Time{}, fn)
}

// updateAt is update at a given time (zero: now); held progress replays
// with the time it was reported.
func (s *State) updateAt(ctx context.Context, userID int64, keys []core.RatingKey, at time.Time, fn func(cur *row, now time.Time) (logHistory, completed bool, evs []Event)) error {
	if err := s.lockWrites(ctx); err != nil {
		return err
	}
	now := at.UTC()
	if at.IsZero() {
		now = s.now().UTC()
	}
	var events []Event
	var err error
	for attempt := 0; attempt < maxUpdateAttempts; attempt++ {
		events, err = s.updateTx(ctx, userID, keys, now, fn)
		if !retryWatchUpdate(err) {
			break
		}
	}
	s.unlockWrites()
	if err != nil {
		return err
	}
	if events != nil {
		s.gen.Add(1)
	}
	for _, ev := range events {
		ev.Origin = originFrom(ctx)
		if deferred, ok := ctx.Value(acceptedEventsKey{}).(*[]Event); ok {
			*deferred = append(*deferred, ev)
		} else {
			s.emit(ev)
		}
	}
	return nil
}

func retryWatchUpdate(err error) bool {
	if errors.Is(err, errConflict) {
		return true
	}
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "40P01" || pgErr.Code == "40001")
}

func (s *State) lockWrites(ctx context.Context) error {
	select {
	case s.wmu <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *State) unlockWrites() { <-s.wmu }

func (s *State) updateTx(ctx context.Context, userID int64, keys []core.RatingKey, now time.Time, fn func(cur *row, now time.Time) (bool, bool, []Event)) ([]Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if receipt, ok := ctx.Value(progressReceiptKey{}).(func(*sql.Tx) error); ok {
		if err := receipt(tx); err != nil {
			return nil, err
		}
	}
	var events []Event
	for _, key := range keys {
		cur, err := loadTx(ctx, tx, userID, key)
		if err != nil {
			return nil, err
		}
		loaded := cur
		logHistory, completed, evs := fn(&cur, now)
		if cur.skipSave {
			continue
		}
		if err := saveTx(ctx, tx, userID, cur); err != nil {
			return nil, err
		}
		if err := s.reviseListingTx(ctx, tx, userID, loaded, cur); err != nil {
			return nil, err
		}
		if events == nil {
			events = make([]Event, 0, len(evs))
		}
		if logHistory {
			if err := addHistoryTx(ctx, tx, userID, key, now, completed); err != nil {
				return nil, err
			}
		}
		events = append(events, evs...)
	}
	if events == nil {
		return nil, nil // every update was rejected by its ordering check
	}
	if err := s.journalEvents(ctx, tx, events, false); err != nil {
		return nil, err
	}
	return events, tx.Commit()
}

func loadTx(ctx context.Context, tx *sql.Tx, userID int64, key core.RatingKey) (row, error) {
	r := row{ws: core.WatchStatus{Key: key}}
	var off, dur, last, upd, watchAt, ratingAt int64
	var counted int
	var readLoc, readLabel string
	var readFrac float64
	var readObs, readUpd int64
	err := tx.QueryRowContext(ctx, `SELECT view_offset_ns, duration_ns, view_count, counted, last_viewed_at, user_rating, updated_at, version, watch_at, rating_at,
		reading_locator, reading_fraction, reading_label, reading_observed_at, reading_updated_at
		FROM state_watch WHERE user_id=? AND rating_key=?`, userID, int64(key)).
		Scan(&off, &dur, &r.ws.ViewCount, &counted, &last, &r.ws.UserRating, &upd, &r.version, &watchAt, &ratingAt,
			&readLoc, &readFrac, &readLabel, &readObs, &readUpd)
	if errors.Is(err, sql.ErrNoRows) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	r.exists = true
	r.ws.ViewOffset = time.Duration(off)
	r.ws.Duration = time.Duration(dur)
	r.counted = counted != 0
	r.ws.Reading = scanReading(readLoc, readFrac, readLabel, readObs, readUpd)
	if last > 0 {
		r.ws.LastViewedAt = time.Unix(0, last).UTC()
	}
	if upd > 0 {
		r.ws.UpdatedAt = time.Unix(0, upd).UTC()
	}
	r.watchAt = unixTime(watchAt)
	r.ratingAt = unixTime(ratingAt)
	r.ws.LastRatedAt = r.ratingAt
	return r, nil
}

func unixNano(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func unixTime(ns int64) time.Time {
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns).UTC()
}

// Progress records a timeline update. state is Plex's timeline state
// ("playing", "paused", "stopped", "buffering"). See the package doc for the
// 5% start and 90% completion rules. A duration of 0 keeps the previously known duration; with no
// known duration the offset is kept as a resume point and nothing is ever
// marked watched by progress alone.
//
// On a clustered node a Progress the database cannot take within a short
// timeout is held and written later (see Options.Availability); it then
// returns nil.
func (s *State) Progress(ctx context.Context, userID int64, key core.RatingKey, offset, duration time.Duration, state string) error {
	if skip := frontend.TimelineStored(ctx); skip {
		return nil
	}
	if offset < 0 {
		offset = 0
	}
	w := progressWrite{offset: offset, duration: duration, state: state, origin: originFrom(ctx), skipResume: s.shouldSkipResume(ctx, key), discAuthored: core.DiscNavigation(ctx)}
	w.timelineState = frontend.TimelineStatus(ctx)
	if s.pending != nil {
		w.at = s.now().UTC()
		return s.pending.put(progressKey{userID, key}, pendingWrite{kind: "progress", progress: w})
	}
	if s.progress == nil {
		return s.progressAt(ctx, userID, key, w)
	}
	w.at = s.now()
	_, err := s.progress.Write(ctx, progressKey{userID, key}, w)
	return err
}

// LegacyProgress stores the position reported by Plex's /:/progress endpoint.
// This endpoint updates a resume point independently of a playback session:
// even a position beyond the media duration must not count a completed view.
func (s *State) LegacyProgress(ctx context.Context, userID int64, key core.RatingKey, offset time.Duration) error {
	return s.Progress(ctx, userID, key, offset, 0, "progress")
}

// progressAt applies one timeline update (at zero: now).
func (s *State) progressAt(ctx context.Context, userID int64, key core.RatingKey, w progressWrite) error {
	ctx = WithOrigin(ctx, w.origin)
	skipResume := w.skipResume || s.shouldSkipResume(ctx, key)
	if strings.HasPrefix(w.state, "explicit-") {
		w.skipResume = skipResume
		return s.explicitProgressAt(ctx, userID, key, w)
	}
	reported, duration, state := w.offset, w.duration, w.state
	return s.updateAt(ctx, userID, []core.RatingKey{key}, w.at, func(cur *row, now time.Time) (bool, bool, []Event) {
		offset := reported // fn may be re-run after a conflict
		if w.offline != nil {
			*w.offlineResult = frontend.TimelinePersistenceResult{
				PlaybackState: "ignore", ViewOffset: cur.ws.ViewOffset, ViewCount: cur.ws.ViewCount,
			}
			if s.staleOfflineProgress(cur, now, userID, key) {
				cur.skipSave = true
				return false, false, nil
			}
		} else if !w.at.IsZero() && now.Before(cur.watchAt) {
			cur.skipSave = true
			return false, false, nil
		}
		before := cur.ws.ViewOffset
		if state == "progress" {
			resumeAfter := s.ResumeAfter()
			if (resumeAfter > 0 && offset < resumeAfter) || (resumeAfter == 0 && offset <= time.Minute) {
				return false, false, nil
			}
			if skipResume {
				cur.ws.ViewOffset = 0
			} else {
				cur.ws.ViewOffset = offset
			}
			cur.ws.LastViewedAt = now
			cur.ws.UpdatedAt = now
			cur.watchAt = now
			return false, false, []Event{{Kind: EventProgress, UserID: userID, Key: cur.ws.Key,
				Offset: offset, Duration: cur.ws.Duration, State: state, At: now,
				ResumeSet: !skipResume && cur.ws.ViewOffset != before, Resume: cur.ws.ViewOffset}}
		}
		if duration > 0 {
			cur.ws.Duration = duration
		}
		if cur.ws.Duration > 0 && offset > cur.ws.Duration {
			offset = cur.ws.Duration
		}
		frac := 0.0
		if cur.ws.Duration > 0 {
			frac = float64(offset) / float64(cur.ws.Duration)
		}
		completed, started := false, false
		switch {
		case (w.offline != nil && w.offline.Played) || ReachedWatchedThreshold(offset, cur.ws.Duration):
			if (w.offline != nil && cur.ws.ViewCount == 0) || (w.offline == nil && !cur.counted) {
				cur.ws.ViewCount++
				completed = true
			}
			cur.counted = true
			cur.ws.ViewOffset = 0
		case w.offline != nil && cur.ws.ViewCount > 0:
			// A delayed partial viewing cannot undo a completed viewing.
		case !skipResume && w.keepsEarlyResume(offset, cur.ws.Duration, s.ResumeAfter()):
			// Disc navigation can move the playhead into an early chapter
			// without the viewer choosing to restart their library playback.
		case s.notStarted(offset, cur.ws.Duration):
			// Not really started (or rewound to the beginning): no resume
			// point. `counted` is left alone so scrubbing back and forth
			// over the end of one viewing cannot inflate the view count.
			cur.ws.ViewOffset = 0
		default:
			if skipResume {
				// Record playback recency (and allow completion at >=90%) but
				// never save a resume offset for non-resumable media (e.g. music tracks).
				cur.counted = false
				cur.ws.ViewOffset = 0
			} else {
				started = cur.ws.ViewOffset == 0 && !cur.counted && state != "stopped"
				cur.counted = false // a (re)viewing in progress
				cur.ws.ViewOffset = offset
			}
		}
		cur.ws.LastViewedAt = now
		if w.offline == nil || now.After(cur.ws.UpdatedAt) {
			cur.ws.UpdatedAt = now
		}
		cur.watchAt = now

		if w.offline != nil {
			mode := "progress"
			if completed {
				mode = "complete"
			}
			*w.offlineResult = frontend.TimelinePersistenceResult{
				PlaybackState: mode, ViewOffset: cur.ws.ViewOffset, ViewCount: cur.ws.ViewCount,
				Changed: true, Completed: completed,
			}
		}
		evFrac := frac
		if completed {
			evFrac = 1
		}
		ev := Event{Kind: EventProgress, UserID: userID, Key: cur.ws.Key, Offset: offset, Duration: cur.ws.Duration,
			Fraction: evFrac, State: state, Completed: completed, At: now, Offline: w.offline != nil}
		ev.ResumeSet, ev.Resume = !completed && cur.ws.ViewOffset != before, cur.ws.ViewOffset
		evs := []Event{ev}
		if completed {
			ev.Kind = EventCompleted
			evs = append(evs, ev)
		}
		// History: a completion logs a completed entry; the first
		// meaningful progress of a viewing logs a "started" entry.
		return completed || started, completed, evs
	})
}

// Scrobble marks an item watched: view count increments, offset clears.
func (s *State) Scrobble(ctx context.Context, userID int64, key core.RatingKey) error {
	if s.pending != nil {
		return s.pending.put(progressKey{userID, key}, pendingWrite{kind: "scrobble", progress: progressWrite{at: s.now().UTC(), origin: originFrom(ctx)}})
	}
	return s.ScrobbleMany(ctx, userID, []core.RatingKey{key})
}

func (s *State) scrobbleAt(ctx context.Context, userID int64, key core.RatingKey, at time.Time) error {
	return s.scrobbleManyAt(ctx, userID, []core.RatingKey{key}, at)
}

// ScrobbleMany marks several items watched in one transaction — the Plex
// front end expands a show or season scrobble into its episode keys and
// calls this. Each key gets a history entry and an EventScrobble.
func (s *State) ScrobbleMany(ctx context.Context, userID int64, keys []core.RatingKey) error {
	return s.scrobbleManyAt(ctx, userID, keys, time.Time{})
}
func (s *State) scrobbleManyAt(ctx context.Context, userID int64, keys []core.RatingKey, at time.Time) error {
	ctx = context.WithValue(ctx, historyScrobbleKey{}, true)
	return s.updateAt(ctx, userID, keys, at, func(cur *row, now time.Time) (bool, bool, []Event) {
		if !at.IsZero() && now.Before(cur.watchAt) {
			cur.skipSave = true
			return false, false, nil
		}
		cur.ws.ViewCount++
		cur.ws.ViewOffset = 0
		cur.counted = true
		cur.ws.LastViewedAt = now
		cur.ws.UpdatedAt = now
		cur.watchAt = now
		return true, true, []Event{{Kind: EventScrobble, UserID: userID, Key: cur.ws.Key, Duration: cur.ws.Duration,
			Fraction: 1, Completed: true, At: now}}
	})
}

// Unscrobble marks an item unwatched: view count and offset clear. The
// user's rating and history log are kept (history is a log, not status).
func (s *State) Unscrobble(ctx context.Context, userID int64, key core.RatingKey) error {
	if s.pending != nil {
		return s.pending.put(progressKey{userID, key}, pendingWrite{kind: "unscrobble", progress: progressWrite{at: s.now().UTC(), origin: originFrom(ctx)}})
	}
	return s.UnscrobbleMany(ctx, userID, []core.RatingKey{key})
}

func (s *State) unscrobbleAt(ctx context.Context, userID int64, key core.RatingKey, at time.Time) error {
	return s.unscrobbleManyAt(ctx, userID, []core.RatingKey{key}, at)
}

// UnscrobbleMany marks several items unwatched in one transaction (show or
// season "mark unwatched").
func (s *State) UnscrobbleMany(ctx context.Context, userID int64, keys []core.RatingKey) error {
	return s.unscrobbleManyAt(ctx, userID, keys, time.Time{})
}
func (s *State) unscrobbleManyAt(ctx context.Context, userID int64, keys []core.RatingKey, at time.Time) error {
	return s.updateAt(ctx, userID, keys, at, func(cur *row, now time.Time) (bool, bool, []Event) {
		if !at.IsZero() && now.Before(cur.watchAt) {
			cur.skipSave = true
			return false, false, nil
		}
		cur.ws.ViewCount = 0
		cur.ws.ViewOffset = 0
		cur.ws.Reading = nil
		cur.counted = false
		cur.ws.UpdatedAt = now
		cur.watchAt = now
		return false, false, []Event{{Kind: EventUnscrobble, UserID: userID, Key: cur.ws.Key, At: now}}
	})
}

// Rate sets the user's rating (0-10; 0 clears it).
func (s *State) Rate(ctx context.Context, userID int64, key core.RatingKey, rating float64) error {
	if rating < 0 || rating > 10 || rating != rating {
		return fmt.Errorf("rating %v out of range 0-10", rating)
	}
	return s.update(ctx, userID, []core.RatingKey{key}, func(cur *row, now time.Time) (bool, bool, []Event) {
		cur.ws.UserRating = rating
		cur.ws.UpdatedAt = now
		cur.ratingAt = now
		return false, false, []Event{{Kind: EventRated, UserID: userID, Key: cur.ws.Key, Rating: rating, At: now}}
	})
}

// WatchSample counts, over at most limit of a viewer's watch-state rows, how
// many are in progress and how many are watched (support diagnostics);
// truncated reports more rows than limit.
func (s *State) WatchSample(ctx context.Context, userID int64, limit int) (sampled, inProgress, watched int, truncated bool, err error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx, `SELECT view_offset_ns, view_count FROM state_watch WHERE user_id=? LIMIT ?`, userID, limit+1)
	if err != nil {
		return 0, 0, 0, false, err
	}
	defer rows.Close()
	for rows.Next() {
		if sampled == limit {
			truncated = true
			break
		}
		var offset int64
		var count int
		if err = rows.Scan(&offset, &count); err != nil {
			return 0, 0, 0, false, err
		}
		sampled++
		if offset > 0 {
			inProgress++
		}
		if count > 0 {
			watched++
		}
	}
	return sampled, inProgress, watched, truncated, rows.Err()
}

// PendingKeys are the keys with a watch write for userID that reads overlay
// but the database does not hold yet. A count read from the database alone
// must judge these keys through GetMany or PageUserData.
func (s *State) PendingKeys(userID int64) []core.RatingKey {
	if s == nil || s.pending == nil {
		return nil
	}
	return s.pending.userKeys(userID)
}

// resumableStatus reports whether a merged watch status may appear in
// Continue Watching under the same eligibility rule InProgress applies to
// saved rows in SQL: at or past the owner's threshold, or (without one)
// past a minute or at the started point (5% of a known length). Reading
// progress is judged by its own fraction. Buffered positions are merged
// after the SQL filter, so they must pass this check before they can join
// (or stay in) the list; otherwise a few-seconds buffered update would
// resurrect a stale saved row the SQL already excluded.
func resumableStatus(ws core.WatchStatus, resumeAfter time.Duration) bool {
	if isReadingInProgress(ws.Reading) {
		return true
	}
	if ws.ViewOffset <= 0 {
		return false
	}
	if resumeAfter > 0 {
		return ws.ViewOffset >= resumeAfter
	}
	return ws.ViewOffset > time.Minute || (ws.Duration > 0 && ws.ViewOffset*20 >= ws.Duration)
}

// InProgress returns items with a resume point, most recently viewed first.
func (s *State) InProgress(ctx context.Context, userID int64, limit int) ([]core.WatchStatus, error) {
	if limit <= 0 {
		limit = 50
	}
	var pendingKeys []core.RatingKey
	var pending map[core.RatingKey]pendingWrite
	if s.pending != nil {
		pendingKeys = s.pending.userKeys(userID)
		pending = s.pending.snapshot(userID, pendingKeys)
	}
	// resumable keeps a stored video position only when today's save rules
	// would keep it: at or past the owner's threshold, or (without one) past
	// a minute or at the started point (5% of a known length). Rows saved
	// before those rules still hold offsets of a few seconds; they are
	// filtered here, before LIMIT, so they never push a real resume point
	// off the page. A row with reading progress is judged by its fraction.
	resumable := `(view_offset_ns>60000000000 OR (duration_ns>0 AND view_offset_ns*20>=duration_ns))`
	args := []any{userID}
	if after := s.ResumeAfter(); after > 0 {
		resumable = `view_offset_ns>=?`
		args = append(args, int64(after))
	}
	args = append(args, limit+len(pending))
	rows, err := s.db.QueryContext(ctx, `SELECT rating_key, view_offset_ns, duration_ns, view_count, last_viewed_at, user_rating, updated_at,
		reading_locator, reading_fraction, reading_label, reading_observed_at, reading_updated_at
		FROM state_watch
		WHERE user_id=? AND ((view_offset_ns>0 AND (`+resumable+` OR (reading_locator<>'' AND reading_fraction>0)))
			OR (reading_locator<>'' AND reading_fraction>0 AND reading_fraction<0.98))
		ORDER BY last_viewed_at DESC, updated_at DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.WatchStatus
	for rows.Next() {
		var ws core.WatchStatus
		var key, off, dur, last, upd int64
		var readLoc, readLabel string
		var readFrac float64
		var readObs, readUpd int64
		if err := rows.Scan(&key, &off, &dur, &ws.ViewCount, &last, &ws.UserRating, &upd,
			&readLoc, &readFrac, &readLabel, &readObs, &readUpd); err != nil {
			return nil, err
		}
		ws.Key = core.RatingKey(key)
		ws.ViewOffset = time.Duration(off)
		ws.Duration = time.Duration(dur)
		ws.Reading = scanReading(readLoc, readFrac, readLabel, readObs, readUpd)
		if last > 0 {
			ws.LastViewedAt = time.Unix(0, last).UTC()
		}
		if upd > 0 {
			ws.UpdatedAt = time.Unix(0, upd).UTC()
		}
		out = append(out, ws)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(pending) == 0 {
		return out, nil
	}
	rows.Close()
	current, err := s.GetMany(ctx, userID, pendingKeys)
	if err != nil {
		return nil, err
	}
	byKey := make(map[core.RatingKey]core.WatchStatus, len(out)+len(pending))
	for _, ws := range out {
		byKey[ws.Key] = ws
	}
	for k, w := range pending {
		ws := overlayPending(current[k], w, false, current[k].UpdatedAt, s.ResumeAfter())
		if resumableStatus(ws, s.ResumeAfter()) {
			byKey[k] = ws
		} else {
			delete(byKey, k)
		}
	}
	out = out[:0]
	for _, ws := range byKey {
		out = append(out, ws)
	}
	sortPendingStatuses(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// History returns all kinds of viewing events, newest first.
func (s *State) History(ctx context.Context, userID int64, since time.Time, limit int) ([]core.HistoryEntry, error) {
	q := core.HistoryQuery{UserID: userID, ViewType: -1, Limit: limit}
	if !since.IsZero() {
		at := since.Unix()
		q.Since = &at
	}
	return s.QueryHistory(ctx, q)
}

// InProgressAny lists distinct keys in progress for any user.
func (s *State) InProgressAny(ctx context.Context) ([]core.RatingKey, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT rating_key FROM state_watch WHERE view_offset_ns>0 OR (reading_locator<>'' AND reading_fraction>0 AND reading_fraction<0.98) ORDER BY rating_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.RatingKey
	for rows.Next() {
		var k int64
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, core.RatingKey(k))
	}
	return out, rows.Err()
}

// WatchedEpisodes lists watched episode keys (view_count > 0) for userID.
func (s *State) WatchedEpisodes(ctx context.Context, userID int64) ([]core.RatingKey, error) {
	const (
		minEp = int64(core.KindEpisode) * 1_000_000_000_000_000
		maxEp = int64(core.KindEpisode+1)*1_000_000_000_000_000 - 1
	)
	rows, err := s.db.QueryContext(ctx, `SELECT rating_key FROM state_watch
		WHERE user_id=? AND rating_key BETWEEN ? AND ? AND view_count>0 ORDER BY rating_key`,
		userID, minEp, maxEp)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.RatingKey
	for rows.Next() {
		var k int64
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, core.RatingKey(k))
	}
	return out, rows.Err()
}

// WatchedEpisodesOf lists userID's watched episode keys (view_count > 0)
// belonging to shows (TMDB ids). Each show's episodes are one key range of
// the (user_id, rating_key) primary key, so a list page reads only its own
// shows' history, however long the viewer's history is.
func (s *State) WatchedEpisodesOf(ctx context.Context, userID int64, shows []int64) ([]core.RatingKey, error) {
	var out []core.RatingKey
	const chunk = 200
	for start := 0; start < len(shows); start += chunk {
		part := shows[start:min(start+chunk, len(shows))]
		ranges := make([]string, 0, len(part))
		args := make([]any, 0, 1+2*len(part))
		args = append(args, userID)
		for _, show := range part {
			if show <= 0 {
				continue
			}
			ranges = append(ranges, "rating_key BETWEEN ? AND ?")
			args = append(args, int64(core.EpisodeKey(show, 0, 0)), int64(core.EpisodeKey(show, 999, 9999)))
		}
		if len(ranges) == 0 {
			continue
		}
		rows, err := s.db.QueryContext(ctx, `SELECT rating_key FROM state_watch WHERE user_id=? AND view_count>0 AND (`+strings.Join(ranges, " OR ")+`) ORDER BY rating_key`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k int64
			if err := rows.Scan(&k); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, core.RatingKey(k))
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
