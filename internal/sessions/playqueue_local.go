package sessions

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

const localPlayQueueWriteTimeout = time.Second

type localPlayQueueWrite struct {
	owner, rev, idSequence, itemSequence int64
	updated, expireBefore                int64
	data                                 string
	drop                                 bool
}

// Standalone SQLite uses the existing local queue operations, seeding their
// identities from durable counters before accepting requests.
func (s *PlayQueues) enableLocalQueues(ctx context.Context, db *sql.DB) error {
	var lastID, lastItem int64
	if err := db.QueryRowContext(ctx, `SELECT
MAX(COALESCE((SELECT MAX(id) FROM plex_playqueues),0),COALESCE((SELECT value FROM plex_counters WHERE name='playqueue_local_id'),0)),
COALESCE((SELECT value FROM plex_counters WHERE name='playqueue_item'),0)`).Scan(&lastID, &lastItem); err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, `SELECT id,user_id,rev,updated_at,data FROM plex_playqueues ORDER BY updated_at DESC LIMIT ?`, MaxPlayQueues)
	if err != nil {
		return err
	}
	defer rows.Close()
	loaded := make(map[int64]*PlayQueue)
	for rows.Next() {
		var id, owner, rev, updated int64
		var data string
		if err := rows.Scan(&id, &owner, &rev, &updated, &data); err != nil {
			return err
		}
		q, err := DecodeQueue(id, owner, rev, updated, data)
		if err == nil {
			loaded[id] = q
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.nextID, s.nextIt, s.queues, s.localDB = lastID+1, lastItem+1, loaded, db
	s.localWrites = store.NewOutbox(store.OutboxOptions[int64, localPlayQueueWrite]{
		SQLiteDB: db,
		Name:     "Plex play queues", Cap: 2 * MaxPlayQueues, Timeout: localPlayQueueWriteTimeout,
		MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
		Apply: s.saveLocalQueue,
	})
	return nil
}

func (s *PlayQueues) localOrCachedQueueLocked(id int64) (*PlayQueue, bool) {
	if q, ok := s.queues[id]; ok || s.localWrites == nil {
		return q, ok
	}
	var owner, rev, updated int64
	var data string
	if pending, ok := s.localWrites.Pending(id); ok {
		if pending.drop {
			return nil, false
		}
		owner, rev, updated, data = pending.owner, pending.rev, pending.updated, pending.data
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), playQueueDBTimeout)
		defer cancel()
		if err := s.localDB.QueryRowContext(ctx, `SELECT user_id,rev,updated_at,data FROM plex_playqueues WHERE id=?`, id).
			Scan(&owner, &rev, &updated, &data); err != nil {
			return nil, false
		}
	}
	q, err := DecodeQueue(id, owner, rev, updated, data)
	if err != nil {
		return nil, false
	}
	if len(s.queues) >= MaxPlayQueues {
		s.evictOldestLocked()
	}
	s.queues[id] = q
	return q, true
}

func (s *PlayQueues) queueLocalSnapshotLocked(q *PlayQueue) {
	if s.localWrites == nil {
		return
	}
	data, err := EncodeQueue(q)
	if err != nil {
		slog.Warn("encode local Plex play queue", "err", err)
		return
	}
	q.Rev++
	s.localWrites.Enqueue(q.ID, localPlayQueueWrite{
		owner: q.UserID, rev: q.Rev, updated: q.UpdatedAt.UnixMilli(), data: data,
		idSequence: s.nextID - 1, itemSequence: s.nextIt - 1,
	})
}

func (s *PlayQueues) expireLocalQueues(cutoff int64) {
	// Check pending snapshots first so a snapshot moving from the outbox to
	// the database during the sweep is covered by at least one check.
	_, pending := s.localWrites.CountPending(func(op localPlayQueueWrite) bool {
		return op.rev > 0 && op.updated < cutoff
	})
	if pending == 0 {
		ctx, cancel := context.WithTimeout(perftrace.WithOrigin(context.Background(), "plex play queue expiry"), localPlayQueueWriteTimeout)
		defer cancel()
		expired, err := hasExpiredPlayQueues(ctx, s.localDB, cutoff)
		if err == nil && !expired {
			return
		}
	}
	// A failed read leaves expiry uncertain. Let the outbox retry the delete
	// if the database is busy or unavailable.
	s.localWrites.Enqueue(0, localPlayQueueWrite{expireBefore: cutoff})
}

func (s *PlayQueues) saveLocalQueue(ctx context.Context, id int64, op localPlayQueueWrite) error {
	if id == 0 {
		_, err := s.localDB.ExecContext(ctx, `DELETE FROM plex_playqueues WHERE updated_at<?`, op.expireBefore)
		return err
	}
	if op.drop {
		_, err := s.localDB.ExecContext(ctx, `DELETE FROM plex_playqueues WHERE id=? AND user_id=?`, id, op.owner)
		return err
	}
	tx, err := s.localDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO plex_playqueues(id,user_id,rev,data,updated_at)
VALUES(?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET rev=excluded.rev,data=excluded.data,updated_at=excluded.updated_at
WHERE plex_playqueues.user_id=excluded.user_id AND plex_playqueues.rev<excluded.rev`, id, op.owner, op.rev, op.data, op.updated); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO plex_counters(name,value) VALUES('playqueue_local_id',?),('playqueue_item',?)
ON CONFLICT(name) DO UPDATE SET value=excluded.value WHERE plex_counters.value<excluded.value`, op.idSequence, op.itemSequence); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PlayQueues) Close(ctx context.Context) error {
	if s.localWrites == nil {
		return nil
	}
	return s.localWrites.Close(ctx)
}
