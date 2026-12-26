package keep

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// CheckLease lets a long step notice Unkeep, replacement or changed settings
// between renewals. Advance rechecks under lock before committing any result.
func (s *Store) CheckLease(ctx context.Context, j Job) error {
	clock, args, err := s.clockSQL(ctx)
	if err != nil {
		return err
	}
	var one int
	err = s.db.QueryRowContext(ctx, `SELECT 1 FROM keep_jobs j JOIN keep_titles k ON k.id=j.keep_id
 JOIN keep_bindings b ON b.keep_id=j.keep_id AND b.title_key=j.title_key
 WHERE j.id=? AND j.revision=? AND j.status='running' AND j.owner_node=?
 AND j.keep_revision=k.revision AND j.binding_revision=b.revision AND j.lease_until>`+clock, append([]any{j.ID, j.Revision, j.OwnerNode}, args...)...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrStale
	}
	return err
}

// Advance serializes a worker update with settings, supersession, and
// publication. The callback runs under lock, so only do local writes there.
// A nonzero cluster epoch fences the transaction on a PostgreSQL cluster
// (ErrNotLeader). The runner's own writes here announce no change.
func (s *Store) Advance(ctx context.Context, expected Job, node string, epoch int64, change func(*Store, Job, time.Time, bool) (Job, error)) (Job, error) {
	var out Job
	err := s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		st.quiet = true
		lock := store.ForUpdate(store.DialectOf(s.pool))
		var settings, binding int64
		if err := tx.QueryRowContext(ctx, `SELECT revision FROM keep_titles WHERE id=?`+lock, expected.KeepID).Scan(&settings); err != nil {
			return err
		}
		j, err := scanJob(tx.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE id=?`+lock, expected.ID))
		if err != nil {
			return err
		}
		if j.KeepID != expected.KeepID || j.Revision != expected.Revision || !j.active() {
			return ErrStale
		}
		if j.Status == JobRunning && j.OwnerNode != node {
			return ErrStale
		}
		choice := `SELECT revision FROM keep_bindings WHERE keep_id=? AND title_key=?`
		if err := tx.QueryRowContext(ctx, choice+lock, j.KeepID, j.TitleKey).Scan(&binding); err != nil {
			return err
		}
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		st.stepAt = now
		current := settings == j.KeepRevision && binding == j.BindingRevision
		next, err := change(st, j, now, current)
		if err != nil {
			return err
		}
		if !current && next.Status != JobCancelled {
			return ErrStale
		}
		if next.Status != JobRunning {
			next.OwnerNode = j.OwnerNode
		}
		if err := checkLeader(ctx, tx, s.pool, node, epoch); err != nil {
			return err
		}
		out, err = st.UpdateJob(ctx, next)
		if err != nil {
			return err
		}
		// Publishing a pending download can advance the choice while parking.
		if out.Status == JobParked {
			err = tx.QueryRowContext(ctx, `UPDATE keep_jobs SET binding_revision=(`+choice+`) WHERE id=? RETURNING binding_revision`, j.KeepID, j.TitleKey, j.ID).Scan(&out.BindingRevision)
			if err != nil {
				return err
			}
		}
		return ctx.Err()
	})
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrNotFound) {
		return Job{}, ErrStale
	}
	if err != nil {
		return Job{}, err
	}
	return out, nil
}
