package keep

import (
	"context"
	"database/sql"
	"maps"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// runningFixture is one show keep with three running episode jobs, in
// ascending ID: the first held by the restarting node b with a live lease,
// the other two by nodes c and a, whose leases expired. Every order a
// statement could read them in runs against the ID order: the lease order
// (the last job's lease ran out first), the owner order and the rows on
// disk.
type runningFixture struct {
	show Keep
	jobs []Job
}

func newRunningFixture(t *testing.T, s *Store, db *sql.DB, clock *testClock) runningFixture {
	t.Helper()
	ctx := t.Context()
	f := runningFixture{show: must(s.Add(ctx, Keep{TitleKey: core.ShowKey(1), Scope: ScopeShow}, owner))}
	for i := range 3 {
		node := []string{"b", "c", "a"}[i]
		f.jobs = append(f.jobs, must(s.AddJob(ctx, Job{KeepID: f.show.ID, TitleKey: core.EpisodeKey(1, 1, i+1), Kind: JobAdd, Status: JobRunning, OwnerNode: node, LeaseUntil: clock.db.Add(time.Minute)})))
		if i > 0 {
			must(db.ExecContext(ctx, `UPDATE keep_jobs SET lease_until=? WHERE id=?`, clock.db.Add(-time.Duration(i)*time.Minute).UnixMilli(), f.jobs[i].ID))
		}
	}
	// Rewrite the lower expired job last, so the heap order runs against
	// the ID order as the lease order does.
	must(db.ExecContext(ctx, `UPDATE keep_jobs SET updated_at=updated_at+1 WHERE id=?`, f.jobs[1].ID))
	return f
}

// Both lease recoveries lock the jobs they requeue in ascending ID order:
// stopped at the lowest, they hold none of the others yet. A restart takes
// its own jobs and every expired lease in one lock; the periodic recovery
// takes the expired leases alone. What each requeues is unchanged.
func TestLeaseRecoveriesLockAscend(t *testing.T) {
	for _, tc := range []struct {
		name   string
		locked []int // indexes into the fixture's jobs
		run    func(context.Context, *Store) (int, error)
	}{
		{"restart", []int{0, 1, 2}, func(ctx context.Context, s *Store) (int, error) { return s.Requeue(ctx, "b") }},
		{"restart of another node", []int{1, 2}, func(ctx context.Context, s *Store) (int, error) { return s.Requeue(ctx, "d") }},
		{"expired leases", []int{1, 2}, func(ctx context.Context, s *Store) (int, error) { return s.RequeueExpired(ctx) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, clock := newTestStore(t)
			ctx := t.Context()
			f := newRunningFixture(t, s, db, clock)
			var n int
			run := func(ctx context.Context, tx *sql.Tx) (err error) {
				n, err = tc.run(ctx, s.WithTx(tx))
				return err
			}
			if store.DialectOf(db) == store.Postgres {
				first := f.jobs[tc.locked[0]].ID
				blocker, done := blockedWriter(t, db, `SELECT id FROM keep_jobs WHERE id=? FOR UPDATE`, first, run)
				for _, i := range tc.locked[1:] {
					if !free(t, blocker, f.jobs[i].ID) {
						t.Errorf("job %d was locked before job %d", f.jobs[i].ID, first)
					}
				}
				check(t, blocker.Rollback())
				check(t, <-done)
			} else {
				tx := must(db.BeginTx(ctx, nil))
				check(t, run(ctx, tx))
				check(t, tx.Commit())
			}
			if n != len(tc.locked) {
				t.Errorf("requeued %d jobs, want %d", n, len(tc.locked))
			}
			want := map[int64]JobStatus{}
			for _, j := range f.jobs {
				want[j.ID] = JobRunning
			}
			for _, i := range tc.locked {
				want[f.jobs[i].ID] = JobQueued
			}
			got := map[int64]JobStatus{}
			for _, j := range f.jobs {
				got[j.ID] = must(s.Job(ctx, j.ID)).Status
			}
			if !maps.Equal(got, want) {
				t.Errorf("jobs after: %v, want %v", got, want)
			}
		})
	}
}

// The maintainer's case: after a failover the new leader's recovery of
// the expired leases races an Unkeep of the show. The Unkeep waits first
// at the lowest job, then the recovery; once that job is free both finish.
// Locked in lease order, the recovery held the later job while waiting
// and the two deadlocked.
func TestLeaseRecoveryRacesUnkeep(t *testing.T) {
	s, db, clock := newTestStore(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("row lock probe")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f := newRunningFixture(t, s, db, clock)
	expired := f.jobs[1:]
	blocker, unkeep := blockedWriter(t, db, `SELECT id FROM keep_jobs WHERE id=? FOR UPDATE`, expired[0].ID, func(ctx context.Context, tx *sql.Tx) error {
		_, err := s.WithTx(tx).RemoveReason(ctx, f.show.ID, owner)
		return err
	})
	tx := must(db.BeginTx(ctx, nil))
	defer tx.Rollback()
	var pid int
	check(t, tx.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	recovery := make(chan error, 1)
	go func() {
		_, err := s.WithTx(tx).RequeueExpired(ctx)
		if err == nil {
			err = tx.Commit()
		}
		recovery <- err
	}()
	for {
		var waiting bool
		check(t, blocker.QueryRowContext(ctx, "SELECT cardinality(pg_blocking_pids(CAST(? AS INTEGER)))>0", pid).Scan(&waiting))
		if waiting {
			break
		}
	}
	if !free(t, blocker, expired[1].ID) {
		t.Errorf("job %d held while both wait", expired[1].ID)
	}
	check(t, blocker.Rollback())
	check(t, <-unkeep)
	check(t, <-recovery)
	var left int
	check(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_jobs`).Scan(&left))
	if left != 0 {
		t.Errorf("%d jobs left after the Unkeep", left)
	}
}
