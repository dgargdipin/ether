package newznab

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type sqliteBudgetKey struct {
	indexer, day, kind string
	feed               bool
}

type sqliteBudgetCount struct{ pending, sent int }

// SQLite serves one process. While its writer is busy, that process can
// admit playback from a reader snapshot plus its outstanding local charges.
// Regular admissions and the flush use the same lock, so they see either
// the local counts or the committed counts exactly once.
type sqliteBudgetWrites struct {
	mu     sync.Mutex
	counts map[sqliteBudgetKey]sqliteBudgetCount
	idle   chan struct{}
	stop   context.CancelFunc
	closed bool
}

func (b *sqliteBudgetWrites) addToSnapshot(indexer, day string, snap *budgetSnapshot) {
	for k, n := range b.counts {
		if k.indexer != indexer || k.day != day {
			continue
		}
		if k.kind == "grab" {
			snap.local.grabs += n.sent
			snap.local.pendingGrabs += n.pending
			snap.serviceGrabs += n.sent
		} else {
			snap.local.hits += n.sent
			snap.local.pendingHits += n.pending
			snap.serviceHits += n.sent
			if k.feed {
				snap.local.feedHits += n.sent
				snap.local.pendingFeedHits += n.pending
			}
		}
	}
}

func (b *sqliteBudgetWrites) snapshot(ctx context.Context, db *sql.DB, ep quotaEndpoint, day string, now time.Time) (budgetSnapshot, error) {
	conn, err := sqliteBudgetReader(ctx, db)
	if err != nil {
		return budgetSnapshot{}, err
	}
	defer conn.Close()
	b.mu.Lock()
	defer b.mu.Unlock()
	snap, err := readBudgetSnapshotForDay(ctx, conn, ep, day, now)
	if err == nil {
		b.addToSnapshot(ep.id, day, &snap)
	}
	return snap, err
}

func (b *sqliteBudgetWrites) reserve(ctx context.Context, db *sql.DB, ep quotaEndpoint, day, kind string, feed bool, now time.Time, check func(budgetSnapshot) error) (func(bool) (bool, error), error) {
	conn, err := sqliteBudgetReader(ctx, db)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, core.ErrPreparing
	}
	snap, err := readBudgetSnapshotForDay(ctx, conn, ep, day, now)
	if err != nil {
		return nil, err
	}
	b.addToSnapshot(ep.id, day, &snap)
	if err := check(snap); err != nil {
		return nil, err
	}
	key := sqliteBudgetKey{ep.id, day, kind, feed}
	if b.counts == nil {
		b.counts = make(map[sqliteBudgetKey]sqliteBudgetCount)
	}
	n := b.counts[key]
	n.pending++
	b.counts[key] = n
	return func(sent bool) (bool, error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		n := b.counts[key]
		n.pending--
		if sent {
			n.sent++
		}
		if n == (sqliteBudgetCount{}) {
			delete(b.counts, key)
		} else {
			b.counts[key] = n
		}
		if b.idle == nil && n.sent > 0 && !b.closed {
			b.idle = make(chan struct{})
			ctx, stop := context.WithCancel(context.Background())
			b.stop = stop
			go b.drain(ctx, db)
		}
		return sent, nil
	}, nil
}

// A file-backed SQLite checkout takes its physical connection on first use.
// Attach it before taking the budget lock, in the same order as the writers.
// The snapshot itself must start under the lock so it agrees with the local counts.
func sqliteBudgetReader(ctx context.Context, db *sql.DB) (*sql.Conn, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if err := conn.PingContext(ctx); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func (b *sqliteBudgetWrites) drain(ctx context.Context, db *sql.DB) {
	for {
		err := store.RetryWrite(ctx, time.Second, func(attempt context.Context) error {
			return b.flush(attempt, db)
		})
		b.mu.Lock()
		sent := false
		for _, n := range b.counts {
			sent = sent || n.sent > 0
		}
		if !sent || err != nil {
			if err != nil {
				slog.Warn("indexer budget charges still pending", "err", err)
			}
			close(b.idle)
			b.idle = nil
			b.mu.Unlock()
			return
		}
		b.mu.Unlock()

	}
}

func (b *sqliteBudgetWrites) flush(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, n := range b.counts {
		if n.sent == 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO newznab_budget(indexer_id,day) VALUES(?,?) ON CONFLICT DO NOTHING`, k.indexer, k.day); err != nil {
			return err
		}
		if err := writeBudgetCharge(ctx, tx, k.indexer, k.day, k.kind, k.feed, n.sent, 0); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for k, n := range b.counts {
		if n.pending == 0 {
			delete(b.counts, k)
		} else {
			n.sent = 0
			b.counts[k] = n
		}
	}
	return nil
}

func (b *sqliteBudgetWrites) close() {
	b.mu.Lock()
	b.closed = true
	idle, stop := b.idle, b.stop
	b.mu.Unlock()
	if idle != nil {
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-idle:
		case <-timer.C:
			stop()
			<-idle
		}
		stop()
	}
}
