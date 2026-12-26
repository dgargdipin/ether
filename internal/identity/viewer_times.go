package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("identity_viewer_times", "auth")
	store.Register("identity_viewer_times", 1, `CREATE TABLE identity_viewer_times (
 viewer_id INTEGER PRIMARY KEY REFERENCES auth_users(id) ON DELETE CASCADE,
 last_login INTEGER NOT NULL DEFAULT 0,
 last_activity INTEGER NOT NULL DEFAULT 0
 );`)
}

const activityInterval = 5 * time.Minute

// ViewerTimes stores observed events, rather than inferring them from grants.
// Its activity throttle is local; the database update is monotonic across nodes.
type ViewerTimes struct {
	db         *sql.DB
	now        func() time.Time
	mu         sync.Mutex
	activity   *viewerActivity
	background *backgroundWrites
}

func NewViewerTimes(db *sql.DB, now func() time.Time) (*ViewerTimes, error) {
	if db == nil {
		return nil, errors.New("identity: viewer times requires database")
	}
	if now == nil {
		now = time.Now
	}
	return &ViewerTimes{db: db, now: now, background: backgroundFor(db)}, nil
}

func recordLogin(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, viewerID, at int64) error {
	_, err := db.ExecContext(ctx, `INSERT INTO identity_viewer_times(viewer_id,last_login,last_activity) VALUES(?,?,?)
 ON CONFLICT(viewer_id) DO UPDATE SET
 last_login=CASE WHEN excluded.last_login>identity_viewer_times.last_login THEN excluded.last_login ELSE identity_viewer_times.last_login END,
 last_activity=CASE WHEN excluded.last_activity>identity_viewer_times.last_activity THEN excluded.last_activity ELSE identity_viewer_times.last_activity END`, viewerID, at, at)
	return err
}

// RecordOwnerLogin records a completed external owner sign-in after the
// external provider has authenticated it. Active owner status is rechecked.
func (s *ViewerTimes) RecordOwnerLogin(ctx context.Context, viewerID int64) error {
	if viewerID <= 0 {
		return core.ErrUnauthorized
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var owner int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM auth_users WHERE id=? AND active=1 AND is_owner=1`, viewerID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return core.ErrUnauthorized
	}
	if err != nil {
		return err
	}
	if err = recordLogin(ctx, tx, viewerID, s.now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordSignIn notes a completed password or Quick Connect sign-in. Callers
// that must answer the client first invoke it after the response is written.
func (s *ViewerTimes) RecordSignIn(ctx context.Context, viewerID int64) error {
	if viewerID <= 0 {
		return core.ErrUnauthorized
	}
	// A single upsert is atomic. ExecContext releases the connection before
	// returning, while a cancelled sql.Tx can roll back asynchronously.
	return recordLogin(ctx, s.db, viewerID, s.now().UnixMilli())
}

// Observe queues authenticated activity at most once per viewer per node
// per interval. The write applies the same interval across nodes.
func (s *ViewerTimes) Observe(_ context.Context, viewerID int64) error {
	if viewerID <= 0 {
		return errors.New("identity: invalid viewer")
	}
	at := s.now().UnixMilli()
	if at <= 0 {
		return errors.New("identity: invalid observation time")
	}
	activity := s.activityQueue()
	if activity == nil {
		return nil
	}
	activity.mu.Lock()
	stored := activity.stored[viewerID]
	activity.mu.Unlock()
	if stored == 0 || at-stored >= activityInterval.Milliseconds() {
		if activity.touches != nil {
			activity.touches.Enqueue(viewerID, at)
		} else {
			var stored int64
			store.QueueBookkeeping(s.db, viewerActivityKey(viewerID), store.BookkeepingWrite{
				Value: at, ObservedAt: at,
				Apply: func(ctx context.Context, tx *sql.Tx) error {
					var err error
					stored, err = writeViewerActivity(ctx, tx, viewerID, at)
					return err
				},
				Committed: func() { activity.noteStored(viewerID, stored) },
			})
		}
	}
	return nil
}

type viewerActivity struct {
	mu      sync.Mutex
	stored  map[int64]int64
	touches *store.Outbox[int64, int64]
}

func newViewerActivity(db *sql.DB) *viewerActivity {
	a := &viewerActivity{stored: make(map[int64]int64)}
	if !store.HasBookkeeping(db) {
		a.touches = newIdentityTouches(db, "viewer activity", func(ctx context.Context, viewerID, at int64) error {
			stored, err := writeViewerActivity(ctx, db, viewerID, at)
			if err == nil {
				a.noteStored(viewerID, stored)
			}
			return err
		})
	}
	return a
}

func viewerActivityKey(viewerID int64) store.BookkeepingKey {
	return store.BookkeepingKey{Kind: "viewer activity", ID: strconv.FormatInt(viewerID, 10)}
}

func writeViewerActivity(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, viewerID, at int64) (int64, error) {
	var stored int64
	err := db.QueryRowContext(ctx, `INSERT INTO identity_viewer_times(viewer_id,last_activity)
 SELECT id,? FROM auth_users WHERE id=?
 ON CONFLICT(viewer_id) DO UPDATE SET last_activity=excluded.last_activity
 WHERE excluded.last_activity>=identity_viewer_times.last_activity+?
 RETURNING last_activity`, at, viewerID, activityInterval.Milliseconds()).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		// A login or another node may already have set a timestamp
		// inside the throttle interval. Remember the actual timestamp,
		// so that a suppressed touch cannot extend that interval.
		err = db.QueryRowContext(ctx, `SELECT last_activity FROM identity_viewer_times WHERE viewer_id=?`, viewerID).Scan(&stored)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil // The viewer was removed while the touch was queued.
	}
	if err != nil {
		return 0, err
	}
	return stored, nil
}

func (a *viewerActivity) noteStored(viewerID, at int64) {
	if at <= 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.stored) >= 4096 {
		clear(a.stored)
	}
	a.stored[viewerID] = max(a.stored[viewerID], at)
}

func (s *ViewerTimes) activityQueue() *viewerActivity {
	if s.background != nil {
		return s.background.activityTouches(s.db)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activity == nil {
		s.activity = newViewerActivity(s.db)
	}
	return s.activity
}

// Close drains observations before an independently owned database is closed.
func (s *ViewerTimes) Close(ctx context.Context) error {
	if s.background != nil {
		return nil // The database owner drains the shared activity queue.
	}
	s.mu.Lock()
	a := s.activity
	s.mu.Unlock()
	if a != nil && a.touches != nil {
		return a.touches.Close(ctx)
	}
	return nil
}

// Get authorizes the active actor and active target using shared database
// state, so a stale node cannot assert owner access. Plex's durable last_seen
// records real authenticated events and can contribute to the activity time.
func (s *ViewerTimes) Get(ctx context.Context, actorID, viewerID int64) (frontend.ViewerTimes, error) {
	observations := s.activityQueue()
	pending := s.queuedActivity(observations, viewerID)
	var login, activity, sourceSeen int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(t.last_login,0),COALESCE(t.last_activity,0),u.last_seen_at
 FROM auth_users u LEFT JOIN identity_viewer_times t ON t.viewer_id=u.id
 WHERE u.id=? AND u.active=1 AND EXISTS (SELECT 1 FROM auth_users a WHERE a.id=? AND a.active=1 AND (a.id=u.id OR a.is_owner=1))`, viewerID, actorID).Scan(&login, &activity, &sourceSeen)
	if errors.Is(err, sql.ErrNoRows) {
		return frontend.ViewerTimes{}, core.ErrUnauthorized
	}
	if err != nil {
		return frontend.ViewerTimes{}, err
	}
	return viewerTimes(observations, viewerID, login, activity, sourceSeen, pending), nil
}

// GetMany applies the same durable actor and target checks as Get in one read.
func (s *ViewerTimes) GetMany(ctx context.Context, actorID int64, viewerIDs []int64) (map[int64]frontend.ViewerTimes, error) {
	out := make(map[int64]frontend.ViewerTimes, len(viewerIDs))
	if len(viewerIDs) == 0 {
		return out, nil
	}
	ids, err := json.Marshal(viewerIDs)
	if err != nil {
		return nil, err
	}
	observations := s.activityQueue()
	pending := make(map[int64]int64)
	for _, id := range viewerIDs {
		if at := s.queuedActivity(observations, id); at > 0 {
			pending[id] = at
		}
	}
	wanted := `SELECT value FROM json_each(?)`
	if store.DialectOf(s.db) == store.Postgres {
		wanted = `SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))`
	}
	// The requested ids drive the join, so the read follows the page and
	// never scans every viewer.
	rows, err := s.db.QueryContext(ctx, `WITH wanted(id) AS (`+wanted+`)
SELECT u.id,COALESCE(t.last_login,0),COALESCE(t.last_activity,0),u.last_seen_at
 FROM wanted w CROSS JOIN auth_users u LEFT JOIN identity_viewer_times t ON t.viewer_id=u.id
 WHERE u.id=w.id AND u.active=1
 AND EXISTS (SELECT 1 FROM auth_users a WHERE a.id=? AND a.active=1 AND (a.id=u.id OR a.is_owner=1))`, string(ids), actorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, login, activity, sourceSeen int64
		if err := rows.Scan(&id, &login, &activity, &sourceSeen); err != nil {
			return nil, err
		}
		out[id] = viewerTimes(observations, id, login, activity, sourceSeen, pending[id])
	}
	return out, rows.Err()
}

// queuedActivity is a viewer's observation that has yet to be written, or 0.
// Callers read it before the viewer's row: an observation leaves the queue
// only after its write commits, so one missing from the queue is in the row.
func (s *ViewerTimes) queuedActivity(observations *viewerActivity, viewerID int64) int64 {
	if observations != nil && observations.touches != nil {
		pending, _ := observations.touches.Pending(viewerID)
		return pending
	}
	if value, ok := store.PendingBookkeeping(s.db, viewerActivityKey(viewerID)); ok {
		return value.(int64)
	}
	return 0
}

// viewerTimes reports a viewer's row together with the observation that was
// queued before the row was read.
func viewerTimes(observations *viewerActivity, viewerID, login, activity, sourceSeen, pending int64) frontend.ViewerTimes {
	if observations != nil {
		observations.noteStored(viewerID, activity)
	}
	if pending > 0 && (activity == 0 || pending >= activity+activityInterval.Milliseconds()) {
		activity = pending
	}
	if sourceSeen > 0 && sourceSeen <= (1<<63-1)/1000 && sourceSeen*1000 > activity {
		activity = sourceSeen * 1000
	}
	var result frontend.ViewerTimes
	if login > 0 {
		result.LastLogin = time.UnixMilli(login).UTC()
	}
	if activity > 0 {
		result.LastActivity = time.UnixMilli(activity).UTC()
	}
	return result
}
