package dvr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const storageRetryDelay = 5 * time.Minute

func init() {
	store.Register(component, 8, `
ALTER TABLE livetv_dvr_latest ADD COLUMN retry_ms BIGINT NOT NULL DEFAULT 0;
CREATE INDEX livetv_dvr_latest_retry ON livetv_dvr_latest(retry_ms,rule_id);
CREATE INDEX livetv_dvr_recordings_evict ON livetv_dvr_recordings(created_ms,id) WHERE protect=0 AND status IN ('completed','partial');
CREATE TABLE livetv_dvr_removals(id TEXT PRIMARY KEY, path TEXT NOT NULL, size_bytes BIGINT NOT NULL, retry_ms BIGINT NOT NULL);
CREATE INDEX livetv_dvr_removals_retry ON livetv_dvr_removals(retry_ms,id);
`)
}

// DeleteRecordingFile commits the row deletion and its file cleanup together.
// The file remains intact if the transaction fails. If removal fails or the
// process stops after commit, maintenance can finish it from the queue.
func (s *Store) DeleteRecordingFile(ctx context.Context, rec Recording, owner bool, policy *RetentionPolicy, remove func() error) (committed bool, err error) {
	if err := s.commitRecordingRemoval(ctx, rec, owner, policy); err != nil {
		return false, err
	}
	if err := remove(); err != nil {
		return true, err
	}
	return true, s.AckRecordingRemoval(ctx, rec.ID)
}

func (s *Store) commitRecordingRemoval(ctx context.Context, rec Recording, owner bool, policy *RetentionPolicy) error {
	dialect := store.DialectOf(s.db)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if !owner {
		// Lock the rule before the recording on PostgreSQL. On SQLite the
		// store's write transaction serializes the two changes.
		q := `SELECT data FROM livetv_dvr_rules WHERE id=?`
		if dialect == store.Postgres {
			q += ` FOR UPDATE`
		}
		var keep Keep
		var raw string
		err := tx.QueryRowContext(ctx, q, rec.RuleID).Scan(&raw)
		if err == nil {
			var rule Rule
			if err := json.Unmarshal([]byte(raw), &rule); err != nil {
				return err
			}
			keep = rule.Keep
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if keep.Mode == KeepAll || (policy != nil && keep != policy.Keep) {
			return core.ErrNotFound
		}
	}

	q := `DELETE FROM livetv_dvr_recordings WHERE id=? AND path=? AND rule_id=? AND status IN ('completed','partial')`
	args := []any{rec.ID, rec.Path, rec.RuleID}
	if !owner {
		q += ` AND protect=0`
	}
	if policy != nil {
		switch policy.Keep.Mode {
		case KeepDays:
			q += ` AND created_ms<?`
			args = append(args, policy.DayCutoff().UnixMilli())
		case KeepLatest:
			q += ` AND EXISTS (
SELECT 1 FROM livetv_dvr_recordings newer
WHERE newer.rule_id=? AND newer.protect=0 AND newer.status IN ('completed','partial')
AND (newer.created_ms,newer.id)>(?,?)
ORDER BY ` + retentionNewestSQL + ` LIMIT 1 OFFSET ?)`
			args = append(args, rec.RuleID, rec.Created.UnixMilli(), rec.ID, policy.Keep.N-1)
		}
	}
	res, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return core.ErrNotFound
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO livetv_dvr_removals(id,path,size_bytes,retry_ms) VALUES(?,?,?,?)`,
		rec.ID, rec.Path, rec.SizeBytes, s.now().Add(storageRetryDelay).UnixMilli())
	if err != nil {
		return err
	}
	return tx.Commit()
}

// PendingRemovalBytes accounts for files still on disk after their rows go.
func (s *Store) PendingRemovalBytes(ctx context.Context) (int64, error) {
	var size int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(size_bytes),0) FROM livetv_dvr_removals`).Scan(&size)
	return size, err
}

func (s *Store) PendingRecordingRemovals(ctx context.Context) ([]Recording, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,path FROM livetv_dvr_removals WHERE retry_ms<=? ORDER BY retry_ms,id LIMIT ?`, s.now().UnixMilli(), RetentionBatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pending []Recording
	for rows.Next() {
		var rec Recording
		if err := rows.Scan(&rec.ID, &rec.Path); err != nil {
			return nil, err
		}
		pending = append(pending, rec)
	}
	return pending, rows.Err()
}

// DeferRecordingRemoval gives one maintenance worker the retry window.
func (s *Store) DeferRecordingRemoval(ctx context.Context, id string) (bool, error) {
	now := s.now()
	res, err := s.db.ExecContext(ctx, `UPDATE livetv_dvr_removals SET retry_ms=? WHERE id=? AND retry_ms<=?`,
		now.Add(storageRetryDelay).UnixMilli(), id, now.UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n != 0, err
}

func (s *Store) AckRecordingRemoval(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM livetv_dvr_removals WHERE id=?`, id)
	return err
}
