package identity

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// Resolve only records the observation. The application database's shared
// bookkeeping writer batches grant, API-key and viewer activity on its timer
// and before shutdown. Pending grant refreshes preserve sliding expiry locally.
type grantTouchKey struct {
	hash    string
	surface string
}

type grantTouch struct {
	viewerID int64
	now      int64
	expires  int64
}

func (key grantTouchKey) bookkeepingKey() store.BookkeepingKey {
	return store.BookkeepingKey{Kind: "grant activity " + key.surface, ID: key.hash}
}

func (g *Grants) enqueueTouch(key grantTouchKey, touch grantTouch) {
	if store.HasBookkeeping(g.db) {
		store.QueueBookkeeping(g.db, key.bookkeepingKey(), store.BookkeepingWrite{
			Value: touch, ObservedAt: touch.now,
			Apply: func(ctx context.Context, tx *sql.Tx) error { return writeGrantTouch(ctx, tx, key, touch) },
		})
		return
	}
	g.touchMu.Lock()
	if g.touchPending == nil {
		g.touchPending = map[grantTouchKey]grantTouch{}
	}
	if current, ok := g.touchPending[key]; ok && current.now > touch.now {
		g.touchMu.Unlock()
		return
	}
	const touchCap = 4096
	if _, exists := g.touchPending[key]; !exists && len(g.touchPending) >= touchCap {
		var oldest grantTouchKey
		oldestAt := int64(1<<63 - 1)
		for k, v := range g.touchPending {
			if v.now < oldestAt {
				oldest, oldestAt = k, v.now
			}
		}
		delete(g.touchPending, oldest)
		slog.Warn("identity: grant activity queue full", "capacity", touchCap)
	}
	g.touchPending[key] = touch
	g.touchGen++
	g.touchMu.Unlock()
	if g.touchRunning.CompareAndSwap(false, true) && !g.background.start(g.drainTouches) {
		g.touchRunning.Store(false)
	}
}

func (g *Grants) drainTouches() {
	parent := context.Background()
	if g.background != nil {
		parent = g.background.ctx
	}
	delay := 100 * time.Millisecond
	for parent.Err() == nil {
		batch, gen := g.snapshotTouches()
		if len(batch) == 0 {
			g.touchRunning.Store(false)
			g.touchMu.Lock()
			changed := g.touchGen != gen
			g.touchMu.Unlock()
			if changed && g.touchRunning.CompareAndSwap(false, true) {
				continue
			}
			return
		}
		ctx, cancel := context.WithTimeout(parent, time.Second)
		retry, closed := g.applyTouches(ctx, batch)
		cancel()
		if closed {
			break
		}
		if !retry {
			delay = 100 * time.Millisecond
			continue
		}
		timer := time.NewTimer(delay)
		select {
		case <-parent.Done():
			timer.Stop()
		case <-timer.C:
		}
		delay = min(2*delay, 500*time.Millisecond)
	}
	g.touchRunning.Store(false)
	if pending, _ := g.snapshotTouches(); len(pending) > 0 {
		slog.Warn("identity: grant touches still pending at shutdown", "count", len(pending))
	}
}

// snapshotTouches copies the queued touches. They stay in the queue while
// being written, so a Resolve racing the drainer still sees them through
// pendingTouch; applyTouches removes each one only after its write lands.
func (g *Grants) snapshotTouches() (map[grantTouchKey]grantTouch, uint64) {
	g.touchMu.Lock()
	defer g.touchMu.Unlock()
	batch := make(map[grantTouchKey]grantTouch, len(g.touchPending))
	for key, touch := range g.touchPending {
		batch[key] = touch
	}
	return batch, g.touchGen
}

// applyTouches writes one snapshot and reports whether any write failed.
// Successful touches leave the queue (unless a newer touch for the same
// grant replaced them meanwhile); failed ones remain queued.
func (g *Grants) applyTouches(ctx context.Context, batch map[grantTouchKey]grantTouch) (retry, closed bool) {
	for key, touch := range batch {
		err := writeGrantTouch(ctx, g.db, key, touch)
		if err != nil {
			// Keep last-used visible until the write succeeds. A trigger or
			// statement failure can clear independently of the connection.
			if err.Error() == "sql: database is closed" {
				return true, true
			}
			if ctx.Err() != nil {
				return true, false
			}
			slog.Debug("identity: grant touch still pending", "err", err)
			retry = true
			continue
		}
		g.touchMu.Lock()
		if current, ok := g.touchPending[key]; ok && current == touch {
			delete(g.touchPending, key)
		}
		g.touchMu.Unlock()
	}
	return retry, false
}

func writeGrantTouch(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, key grantTouchKey, touch grantTouch) error {
	// No expires>now guard: Resolve already validated the grant's
	// effective expiry when it queued this touch, and a chained
	// touch may legitimately land after the stored expiry passed.
	// The monotonic guard keeps a stale touch from shortening a
	// grant a newer touch already extended.
	var err error
	if key.surface == SurfaceOwnerAPI {
		// Owner API tokens have no idle expiry: the touch moves
		// last_used alone, and only while the row's own viewer is
		// still an active owner.
		_, err = db.ExecContext(ctx, `UPDATE identity_grants SET last_used=? WHERE hash=? AND surface=? AND revoked=0 AND last_used<? AND EXISTS (SELECT 1 FROM auth_users WHERE id=identity_grants.viewer_id AND active=1 AND is_owner=1 AND origin<>'dlna_guest')`,
			touch.now, key.hash, key.surface, touch.now)
	} else {
		_, err = db.ExecContext(ctx, `UPDATE identity_grants SET last_used=?,expires=? WHERE hash=? AND surface=? AND revoked=0 AND expires<? AND EXISTS (SELECT 1 FROM auth_users WHERE id=? AND active=1 AND (origin<>'dlna_guest' OR ?='dlna'))`,
			touch.now, touch.expires, key.hash, key.surface, touch.expires, touch.viewerID, key.surface)
	}
	return err
}

// flushTouches applies every queued touch synchronously; tests use it to
// observe the sliding-expiry write deterministically.
func (g *Grants) flushTouches(ctx context.Context) {
	batch, _ := g.snapshotTouches()
	g.applyTouches(ctx, batch)
}

// queuedExpiry is the expiry of a queued-but-unwritten touch, or 0, so
// sliding expiration holds from the caller's side the moment Resolve
// queues the refresh, not whenever the writer gets to it. Callers read it
// before the grant row: the drainer drops a touch only after its write
// commits, so a touch missing from the queue is already in the row.
func (g *Grants) queuedExpiry(hash, surface string) int64 {
	if touch, ok := g.pendingTouch(grantTouchKey{hash: hash, surface: surface}); ok {
		return touch.expires
	}
	return 0
}

func (g *Grants) pendingTouch(key grantTouchKey) (grantTouch, bool) {
	if store.HasBookkeeping(g.db) {
		value, _ := store.PendingBookkeeping(g.db, key.bookkeepingKey())
		touch, ok := value.(grantTouch)
		return touch, ok
	}
	g.touchMu.Lock()
	defer g.touchMu.Unlock()
	touch, ok := g.touchPending[key]
	return touch, ok
}
