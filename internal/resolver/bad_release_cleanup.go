package resolver

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("resolver", 18, `
CREATE TABLE resolver_bad_release_cleanup (
	node_id TEXT NOT NULL,
	release_id TEXT NOT NULL REFERENCES resolver_bad(release_id) ON DELETE CASCADE,
	generation TEXT NOT NULL,
	due_at BIGINT NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(node_id,release_id)
);
CREATE INDEX resolver_bad_release_cleanup_due ON resolver_bad_release_cleanup(node_id,due_at,release_id);
CREATE INDEX resolver_bad_release_cleanup_release ON resolver_bad_release_cleanup(release_id);
`)
	store.Register("resolver", 20, `ALTER TABLE resolver_bad_release_cleanup ADD COLUMN switch_attempted BOOLEAN NOT NULL DEFAULT FALSE;`)
}

func (s *Service) persistBlockWithCleanup(ctx context.Context, entry BlockEntry, nodes []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now()
	if err := writeBad(ctx, tx, entry, now.Unix()); err != nil {
		return err
	}
	generation := rand.Text()
	for _, node := range nodes {
		if _, err := tx.ExecContext(ctx, `INSERT INTO resolver_bad_release_cleanup(node_id,release_id,generation,due_at)
			VALUES(?,?,?,?) ON CONFLICT(node_id,release_id) DO UPDATE SET
			generation=excluded.generation,due_at=excluded.due_at,attempts=0,switch_attempted=FALSE`,
			node, entry.ReleaseID, generation, now.UnixMilli()); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notify("bad:" + entry.ReleaseID)
	return nil
}

// BadReleaseCleanup is one node's pending cache cleanup.
type BadReleaseCleanup struct {
	ReleaseID       string
	generation      string
	Attempts        int
	SwitchAttempted bool
}

func (s *Service) DueBadReleaseCleanups(ctx context.Context, node string, now time.Time, limit int) ([]BadReleaseCleanup, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT release_id,generation,attempts,switch_attempted FROM resolver_bad_release_cleanup
		WHERE node_id=? AND due_at<=? ORDER BY due_at,release_id LIMIT ?`, node, now.UnixMilli(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []BadReleaseCleanup
	for rows.Next() {
		var job BadReleaseCleanup
		if err := rows.Scan(&job.ReleaseID, &job.generation, &job.Attempts, &job.SwitchAttempted); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func (s *Service) NextBadReleaseCleanup(ctx context.Context, node string) (time.Time, error) {
	var due int64
	err := s.db.QueryRowContext(ctx, `SELECT due_at FROM resolver_bad_release_cleanup WHERE node_id=? ORDER BY due_at,release_id LIMIT 1`, node).Scan(&due)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	return time.UnixMilli(due), err
}

// BeginBadReleaseSwitch records the one switch attempt before dispatch.
// A canceled or superseded generation cannot claim an attempt.
func (s *Service) BeginBadReleaseSwitch(ctx context.Context, node string, job BadReleaseCleanup) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE resolver_bad_release_cleanup SET switch_attempted=TRUE
		WHERE node_id=? AND release_id=? AND generation=? AND switch_attempted=FALSE`, node, job.ReleaseID, job.generation)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// FinishBadReleaseCleanup removes a finished job or gives it a new due time.
// A newer block of the same release keeps its own pending job.
func (s *Service) FinishBadReleaseCleanup(ctx context.Context, node string, job BadReleaseCleanup, retryAt time.Time) error {
	if retryAt.IsZero() {
		_, err := s.db.ExecContext(ctx, `DELETE FROM resolver_bad_release_cleanup WHERE node_id=? AND release_id=? AND generation=?`, node, job.ReleaseID, job.generation)
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE resolver_bad_release_cleanup SET due_at=?, attempts=? WHERE node_id=? AND release_id=? AND generation=?`,
		retryAt.UnixMilli(), min(job.Attempts+1, 4), node, job.ReleaseID, job.generation)
	return err
}
