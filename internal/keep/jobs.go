package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Attempt records a candidate verdict in encounter order. A resumed
// release may have more than one entry, for example waiting then added.
type Attempt struct {
	ReleaseID string `json:"release_id"`
	Outcome   string `json:"outcome"`
}

// MaxAdds applies to one job for one title, including after a restart.
const MaxAdds = 10

const (
	ReasonAwaitingAdd       = "awaiting-add"
	ReasonAccountUnreadable = "account-unreadable"
	ReasonPicked            = "picked"
	ReasonUnverified        = "health-unverified"
	// ReasonInvalidJob marks a job closed because no claim could accept
	// its stored record.
	ReasonInvalidJob = "invalid-job"
)

// ReasonWaitingForSlot accompanies JobWaiting on a local capacity refusal.
const ReasonWaitingForSlot = "waiting for a free slot"

// Passive is the wait of a job that only a change or an owner action ends.
// A passive job has no deadline; its Park says what ends the wait.
var Passive = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// Why a passive wait waits. The column is separate from Reason, which
// carries the pick identity and what the owner sees.
const (
	// ParkEvidence waits for new health or selection evidence:
	// fresh evidence or a successor job ends it, never a release.
	ParkEvidence = "evidence"
	// ParkPermanent follows an error no timer can fix. A settings change
	// on its keep, a rekey of its hold or the runner's next start releases
	// it with the current revisions; a bind or unbind of its title cancels
	// it, and the caller starts any successor.
	ParkPermanent = "permanent"
)

// dueAt is when the runner may next claim j, in database milliseconds, or
// nil when only a change can make it runnable. It is the column due_at and
// matches the claim rule: both the retry and the wait deadline must pass.
// Bulk statements that change a status keep the same rule.
func dueAt(j Job) any {
	switch {
	case j.Status == JobQueued:
		return ms(j.RetryAt)
	case j.Status == JobParked && j.Park == "":
		return max(ms(j.RetryAt), ms(j.WaitUntil))
	}
	return nil
}

func encodeAttempts(attempts []Attempt) ([]byte, error) {
	if attempts == nil {
		return []byte("[]"), nil
	}
	return json.Marshal(attempts)
}

func (j Job) active() bool {
	return j.Status == JobQueued || j.Status == JobRunning || j.Status == JobParked
}

const jobColumns = `id,keep_id,title_key,keep_revision,binding_revision,batch,kind,status,outcome,reason,adds,tried,attempts,retry_at,owner_node,lease_until,resume_release,wait_until,waiting_since,park,coverage,revision,created_at,updated_at`

func scanJob(row interface{ Scan(...any) error }) (Job, error) {
	var j Job
	var until, since, created, updated, retry, lease int64
	var attempts string
	err := row.Scan(&j.ID, &j.KeepID, &j.TitleKey, &j.KeepRevision, &j.BindingRevision, &j.Batch, &j.Kind, &j.Status, &j.Outcome, &j.Reason, &j.Adds, &j.Tried, &attempts, &retry, &j.OwnerNode, &lease, &j.ResumeRelease, &until, &since, &j.Park, &j.Coverage, &j.Revision, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, err
	}
	j.RetryAt, j.LeaseUntil = fromMS(retry), fromMS(lease)
	j.WaitUntil, j.WaitingSince, j.CreatedAt, j.UpdatedAt = fromMS(until), fromMS(since), fromMS(created), fromMS(updated)
	if err = json.Unmarshal([]byte(attempts), &j.Attempts); err != nil {
		// The rest of the row is returned: a list can still show it.
		j.Attempts = nil
		return j, fmt.Errorf("%w: job %d attempts: %v", ErrInvalidJob, j.ID, err)
	}
	return j, nil
}

// AddJob returns the active job for this title, creating one if necessary.
// SupersedeJob is the explicit way to replace active work.
func (s *Store) AddJob(ctx context.Context, j Job) (Job, error) {
	if j.Status == "" {
		j.Status = JobQueued
	}
	var out Job
	var created bool
	err := s.tx(ctx, func(tx *sql.Tx) error {
		k, err := lockKeep(ctx, tx, j.KeepID)
		if err != nil {
			return err
		}
		at, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if err := validateJob(j, at, 0); err != nil {
			return err
		}
		now := ms(at)
		if j.TitleKey == 0 && k.Scope == ScopeTitle {
			j.TitleKey = k.TitleKey
		}
		if !k.covers(j.TitleKey) {
			return fmt.Errorf("keep: invalid job title")
		}
		out, err = scanJob(tx.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE keep_id=? AND title_key=? AND status IN ('queued','running','waiting')`, k.ID, j.TitleKey))
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		var revision int64
		err = tx.QueryRowContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key) VALUES(?,?) ON CONFLICT(keep_id,title_key) DO UPDATE SET title_key=excluded.title_key RETURNING revision`, j.KeepID, j.TitleKey).Scan(&revision)
		if err != nil {
			return err
		}
		data, err := encodeAttempts(j.Attempts)
		if err != nil {
			return err
		}
		out, err = scanJob(tx.QueryRowContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,batch,kind,status,outcome,reason,adds,tried,attempts,retry_at,owner_node,lease_until,resume_release,wait_until,waiting_since,park,coverage,due_at,revision,created_at,updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,1,?,?) RETURNING `+jobColumns,
			j.KeepID, j.TitleKey, k.Revision, revision, j.Batch, j.Kind, j.Status, j.Outcome, j.Reason, j.Adds, j.Tried, string(data), ms(j.RetryAt), j.OwnerNode, ms(j.LeaseUntil), j.ResumeRelease, ms(j.WaitUntil), ms(j.WaitingSince), j.Park, j.Coverage, dueAt(j), now, now))
		if err != nil {
			return err
		}
		created = true
		return s.notify(ctx, tx)
	})
	if created && err == nil {
		s.wake(ctx)
	}
	return out, err
}

// SupersedeJob cancels exactly the version the caller observed and
// captures current settings and binding revisions for the replacement.
func (s *Store) SupersedeJob(ctx context.Context, old Job, kind JobKind) (Job, error) {
	var out Job
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := lockKeep(ctx, tx, old.KeepID); err != nil {
			return err
		}
		st := s.WithTx(tx)
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if err := changed(tx.ExecContext(ctx, `UPDATE keep_jobs SET status='cancelled',park='',due_at=NULL,revision=revision+1,owner_node='',lease_until=0,updated_at=?
 WHERE id=? AND keep_id=? AND title_key=? AND revision=? AND status IN ('queued','running','waiting')`, ms(at), old.ID, old.KeepID, old.TitleKey, old.Revision)); err != nil {
			return err
		}
		out, err = st.AddJob(ctx, Job{KeepID: old.KeepID, TitleKey: old.TitleKey, Kind: kind, Batch: old.Batch})
		return err
	})
	if err == nil {
		s.wake(ctx)
	}
	return out, err
}

func validateJob(j Job, now time.Time, recordedAdds int) error {
	if j.Status == JobRunning && (j.OwnerNode == "" || ms(j.LeaseUntil) <= ms(now)) {
		return fmt.Errorf("keep: missing owner or valid lease")
	}
	if !j.active() && j.Status != JobDone && j.Status != JobFailed && j.Status != JobCancelled {
		return fmt.Errorf("%w status", ErrInvalidJob)
	}
	// A late publication can take a job over the dispatch cap. Allow
	// closing it with the exact count already recorded.
	if j.Tried < 0 || j.Adds < 0 || j.Adds > MaxAdds && (j.active() || j.Adds != recordedAdds) {
		return fmt.Errorf("%w add count", ErrInvalidJob)
	}
	for _, a := range j.Attempts {
		if a.ReleaseID == "" || a.Outcome == "" {
			return fmt.Errorf("%w attempt", ErrInvalidJob)
		}
	}
	if !core.ValidKeepCoverage(j.Coverage) {
		return fmt.Errorf("%w coverage", ErrInvalidJob)
	}
	// Deadlines are stored in milliseconds from 1970 up to Passive.
	for _, t := range []time.Time{j.RetryAt, j.LeaseUntil, j.WaitUntil, j.WaitingSince} {
		if !t.IsZero() && (ms(t) < 0 || ms(t) > ms(Passive)) {
			return fmt.Errorf("%w time", ErrInvalidJob)
		}
	}
	passive := j.Status == JobParked && ms(j.WaitUntil) >= ms(Passive)
	if passive != (j.Park == ParkEvidence || j.Park == ParkPermanent) || !passive && j.Park != "" {
		return fmt.Errorf("%w park", ErrInvalidJob)
	}
	known := j.Reason == ReasonUnverified || j.Reason == ReasonAwaitingAdd || j.Reason == ReasonAccountUnreadable || j.Reason == ReasonPicked || j.Reason == ReasonInvalidJob
	slotWait := j.Reason == ReasonWaitingForSlot && j.Outcome == JobWaiting
	if !slices.Contains([]JobKind{JobAdd, JobRetry, JobPutBack}, j.Kind) || !slices.Contains(jobOutcomes, j.Outcome) || j.Reason != "" && !known && !slotWait && !slices.Contains(needNames[1:], j.Reason) {
		return fmt.Errorf("%w kind, outcome or reason", ErrInvalidJob)
	}
	return nil
}

// Job returns the progress saved for id.
func (s *Store) Job(ctx context.Context, id int64) (Job, error) {
	return scanJob(s.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE id=?`, id))
}

// UpdateJob writes j's progress if j.Revision is still current and returns
// j with its new revision; an older revision gets ErrStale.
func (s *Store) UpdateJob(ctx context.Context, j Job) (Job, error) {
	var out Job
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var err error
		if out, err = s.WithTx(tx).updateJob(ctx, j); err != nil {
			return err
		}
		return s.notify(ctx, tx)
	})
	if err != nil {
		return Job{}, err
	}
	s.wake(ctx)
	return out, nil
}

func (s *Store) updateJob(ctx context.Context, j Job) (Job, error) {
	// The revision predicate below fences this prefix check against both
	// other workers and a spent add published after a lease change.
	current, err := s.Job(ctx, j.ID)
	if errors.Is(err, ErrNotFound) {
		return Job{}, ErrStale
	}
	if err != nil {
		return Job{}, err
	}
	if current.Revision != j.Revision || len(j.Attempts) < len(current.Attempts) || !slices.Equal(current.Attempts, j.Attempts[:len(current.Attempts)]) {
		return Job{}, ErrStale
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return Job{}, err
	}
	if j.Status == JobRunning && j.OwnerNode != "" && !j.LeaseUntil.IsZero() && ms(j.LeaseUntil) <= ms(at) {
		return Job{}, fmt.Errorf("keep: job lease expired: %w", ErrStale)
	}
	if !s.stepAt.IsZero() && (j.Status == JobQueued || j.Status == JobParked && j.Park == "") {
		j.RetryAt, j.WaitUntil = s.afterWrite(j.RetryAt, at), s.afterWrite(j.WaitUntil, at)
	}
	if err := validateJob(j, at, current.Adds); err != nil {
		return Job{}, err
	}
	now := ms(at)
	data, err := encodeAttempts(j.Attempts)
	if err != nil {
		return Job{}, err
	}
	owner := j.OwnerNode
	if j.Status != JobRunning {
		j.OwnerNode = ""
		j.LeaseUntil = time.Time{}
	}
	out, err := scanJob(s.db.QueryRowContext(ctx, `UPDATE keep_jobs SET adopting_hash=CASE WHEN status='running' THEN adopting_hash ELSE '' END,
 status=?,outcome=?,reason=?,adds=?,tried=?,attempts=?,retry_at=?,owner_node=?,lease_until=?,resume_release=?,wait_until=?,waiting_since=?,park=?,coverage=?,due_at=?,revision=revision+1,updated_at=?
WHERE id=? AND revision=? AND adds<=? AND tried<=? AND status IN ('queued','running','waiting') AND (status<>'running' OR (owner_node=? AND lease_until>?)) RETURNING `+jobColumns,
		j.Status, j.Outcome, j.Reason, j.Adds, j.Tried, string(data), ms(j.RetryAt), j.OwnerNode, ms(j.LeaseUntil), j.ResumeRelease, ms(j.WaitUntil), ms(j.WaitingSince), j.Park, j.Coverage, dueAt(j), now, j.ID, j.Revision, j.Adds, j.Tried, owner, now))
	if errors.Is(err, ErrNotFound) {
		return Job{}, ErrStale
	}
	return out, err
}

// afterWrite moves a deadline the step set in its future but the write
// clock at has reached to just after the write.
func (s *Store) afterWrite(t, at time.Time) time.Time {
	if ms(t) > ms(s.stepAt) && ms(t) <= ms(at) {
		return time.UnixMilli(ms(at) + 1)
	}
	return t
}

// Jobs returns a keep's jobs, oldest first.
func (s *Store) Jobs(ctx context.Context, keepID int64) ([]Job, error) {
	return s.jobs(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE keep_id=? ORDER BY id`, keepID)
}

// The due queries read only the partial index keep_jobs_due_at: rows with
// a deadline. Finished jobs, running leases and passive waits are absent.
const dueJobsSQL = `SELECT ` + jobColumns + ` FROM keep_jobs
WHERE due_at IS NOT NULL
ORDER BY due_at,id`

// limit ends a due query. The page size is written into the statement so a
// generic PostgreSQL plan reads the index in order instead of sorting.
func limit(n int) string { return ` LIMIT ` + strconv.Itoa(n) }

// A pass reads each page's job identities only; Advance reads and checks
// the whole row under lock when it claims one. The first page starts at
// the earliest deadline; later pages continue after the last (due_at,id),
// each one ordered read of the index keep_jobs_due_at. The pass stops at
// the first deadline after its own, in Go, so no statement bounds due_at
// from above: a generic PostgreSQL plan then reads the index in order
// instead of sorting a range.
const (
	dueFirstSQL = `SELECT id,keep_id,revision,due_at FROM keep_jobs
WHERE due_at IS NOT NULL AND id<=?
ORDER BY due_at,id`
	// PostgreSQL seeks the row-value comparison on the index.
	dueNextSQL = `SELECT id,keep_id,revision,due_at FROM keep_jobs
WHERE due_at IS NOT NULL AND (due_at,id)>(?,?) AND id<=?
ORDER BY due_at,id`
	// SQLite cannot seek a row-value comparison past its first column, so
	// it continues in two reads: the rest of the last deadline by id, then
	// later deadlines. When many jobs share one deadline its statistics
	// favour the table's id range, which walks finished history, so the
	// first names the index.
	dueSameSQL = `SELECT id,keep_id,revision,due_at FROM keep_jobs INDEXED BY keep_jobs_due_at
WHERE due_at IS NOT NULL AND due_at=? AND id>? AND id<=?
ORDER BY id`
	dueLaterSQL = `SELECT id,keep_id,revision,due_at FROM keep_jobs
WHERE due_at IS NOT NULL AND due_at>? AND id<=?
ORDER BY due_at,id`
)

// DueJobs returns runnable jobs, earliest deadline first, using the same
// database clock as lease recovery. Both the retry and wait deadlines must
// pass.
func (s *Store) DueJobs(ctx context.Context, n int) ([]Job, error) {
	if n <= 0 {
		return nil, nil
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	jobs, err := s.jobs(ctx, dueJobsSQL+limit(n))
	if err != nil {
		return nil, err
	}
	// The read has no upper bound so it follows the index in order; it
	// stops at the first deadline still ahead.
	for i, j := range jobs {
		if d, ok := dueAt(j).(int64); ok && d > ms(now) {
			return jobs[:i], nil
		}
	}
	return jobs, nil
}

// WalkDueJobs fixes the deadline and upper ID for a finite pass and returns
// that deadline. Jobs are visited earliest deadline first, each as its ID,
// KeepID and Revision only: claim it with Advance, which reads the rest
// under lock. The cursor advances even on a failed claim, so neither a
// failing job nor work that becomes due during the pass can monopolize it.
// Each page closes its rows before visit runs.
func (s *Store) WalkDueJobs(ctx context.Context, pageSize int, visit func(Job) error) (time.Time, error) {
	if pageSize <= 0 {
		return time.Time{}, nil
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return time.Time{}, err
	}
	var last int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM keep_jobs`).Scan(&last); err != nil {
		return now, err
	}
	after, afterID, started := int64(0), int64(0), false
	for {
		var jobs []Job
		var due []int64
		read := func(query string, args ...any) error {
			rows, err := s.db.QueryContext(ctx, query, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var j Job
				var d int64
				if err := rows.Scan(&j.ID, &j.KeepID, &j.Revision, &d); err != nil {
					return err
				}
				jobs, due = append(jobs, j), append(due, d)
			}
			return rows.Err()
		}
		switch {
		case !started:
			err = read(dueFirstSQL+limit(pageSize), last)
		case store.DialectOf(s.pool) == store.Postgres:
			err = read(dueNextSQL+limit(pageSize), after, afterID, last)
		default:
			err = read(dueSameSQL+limit(pageSize), after, afterID, last)
			if err == nil && len(jobs) < pageSize {
				err = read(dueLaterSQL+limit(pageSize-len(jobs)), after, last)
			}
		}
		if err != nil {
			return now, err
		}
		for i, j := range jobs {
			if due[i] > ms(now) {
				return now, nil
			}
			if ctx.Err() != nil {
				return now, ctx.Err()
			}
			if err := visit(j); err != nil {
				return now, err
			}
			after, afterID, started = due[i], j.ID, true
		}
		if len(jobs) < pageSize {
			return now, nil
		}
	}
}

// Deadlines is what the runner reads after a pass: whether a job is due or
// a running lease has run out at the database time Now, and the earliest
// job deadline or lease after Now (zero for none), which it sleeps until.
type Deadlines struct {
	Now time.Time
	// Next is the earliest job deadline or lease after Now.
	Next time.Time
	// Due: a job deadline is at or before Now. Expired: a running lease is.
	Due, Expired bool
	// Survived: a lease is at or before the time the recovery compared
	// leases with. Fell: a job deadline after the walk's time, or a lease
	// after the recovery's, is at or before Now: it fell due during the
	// turn.
	Survived, Fell bool
}

// The deadline reads, each one seek on its partial index (keep_jobs_due_at,
// keep_jobs_lease). The later ones continue after a database time, given as
// an SQL expression; the row value keeps a generic PostgreSQL plan on the
// index in order.
const (
	earliestDueSQL   = `SELECT due_at FROM keep_jobs WHERE due_at IS NOT NULL ORDER BY due_at,id LIMIT 1`
	earliestLeaseSQL = `SELECT lease_until FROM keep_jobs WHERE status='running' ORDER BY lease_until,id LIMIT 1`
	maxID            = `9223372036854775807`
)

func nextDueSQL(after string) string {
	return `SELECT due_at FROM keep_jobs WHERE due_at IS NOT NULL AND (due_at,id)>(` + after + `,` + maxID + `) ORDER BY due_at,id LIMIT 1`
}

func nextLeaseSQL(after string) string {
	return `SELECT lease_until FROM keep_jobs WHERE status='running' AND (lease_until,id)>(` + after + `,` + maxID + `) ORDER BY lease_until,id LIMIT 1`
}

// deadlinesSQL is NextDeadlines' one statement: the database time, then
// the earliest job deadline and lease, the earliest of each after the
// walk's and the recovery's times (c.w, c.r), and after the database time.
// clock is the database time's SQL expression.
func deadlinesSQL(clock string) string {
	return `WITH c(now,w,r) AS (SELECT ` + clock + `,CAST(? AS BIGINT),CAST(? AS BIGINT))
SELECT c.now,(` + earliestDueSQL + `),(` + earliestLeaseSQL + `),(` + nextDueSQL("COALESCE(c.w,c.now)") + `),(` + nextLeaseSQL("COALESCE(c.r,c.now)") + `),(` + nextDueSQL("c.now") + `),(` + nextLeaseSQL("c.now") + `) FROM c`
}

// NextDeadlines reads the database time once and, in the same statement,
// the deadlines a runner's turn decides on (see Deadlines). walked is the
// time the walk compared job deadlines with and recovered the time the
// recovery compared leases with; zero means the read's own time.
func (s *Store) NextDeadlines(ctx context.Context, walked, recovered time.Time) (Deadlines, error) {
	clock, args, err := s.clockSQL(ctx)
	if err != nil {
		return Deadlines{}, err
	}
	anchor := func(t time.Time) any {
		if t.IsZero() {
			return nil
		}
		return ms(t)
	}
	args = append(args, anchor(walked), anchor(recovered))
	var now int64
	var due, lease, fellDue, fellLease, nextDue, nextLease sql.NullInt64
	err = s.db.QueryRowContext(ctx, deadlinesSQL(clock), args...).Scan(&now, &due, &lease, &fellDue, &fellLease, &nextDue, &nextLease)
	if err != nil {
		return Deadlines{}, err
	}
	r := now
	if !recovered.IsZero() {
		r = ms(recovered)
	}
	d := Deadlines{Now: time.UnixMilli(now),
		Due: due.Valid && due.Int64 <= now, Expired: lease.Valid && lease.Int64 <= now,
		Survived: lease.Valid && lease.Int64 <= r,
		Fell:     fellDue.Valid && fellDue.Int64 <= now || fellLease.Valid && fellLease.Int64 <= now}
	for _, n := range []sql.NullInt64{nextDue, nextLease} {
		if n.Valid && (d.Next.IsZero() || n.Int64 < d.Next.UnixMilli()) {
			d.Next = time.UnixMilli(n.Int64)
		}
	}
	return d, nil
}

// AsLeader returns a view of s whose recoveries (Requeue, RequeueExpired,
// RequeueParked, CloseInvalid and Unblock) commit only while node still holds the
// cluster leadership epoch, as Advance does, and return ErrNotLeader
// otherwise. Epoch zero (a single node) has no fence there. The dispatch
// gates (BeginDispatch, BindSelection, SettleDispatch) take the view's
// node and epoch in place of the caller's, and with epoch zero pass only
// while no node leads (no cluster_leader row).
func (s *Store) AsLeader(node string, epoch int64) *Store {
	v := *s
	v.leader, v.epoch = node, epoch
	return &v
}

// fenced runs fn in a transaction that commits only while the leadership
// epoch of an AsLeader view is current. The rows fn wrote are locked before
// the leadership row, the order Advance uses.
func (s *Store) fenced(ctx context.Context, fn func(*Store) (int64, error)) (int, error) {
	var n int64
	err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		var err error
		n, err = fn(s.WithTx(tx))
		return err
	})
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// WithLeaderTx commits fn only while this store's leader view is current.
func (s *Store) WithLeaderTx(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		return checkLeader(ctx, tx, s.pool, s.leader, s.epoch)
	})
}

// checkLeader passes while node holds epoch. A step-down keeps the row at
// its epoch with no node, which leads nobody: a view with no node never
// passes.
func checkLeader(ctx context.Context, tx *sql.Tx, pool *sql.DB, node string, epoch int64) error {
	if epoch == 0 {
		return nil
	}
	if node == "" {
		return ErrNotLeader
	}
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM cluster_leader WHERE id=1 AND epoch=? AND node_id=?`+store.ForUpdate(store.DialectOf(pool)), epoch, node).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotLeader
	}
	return err
}

// Requeue recovers this node after restart and any expired foreign leases.
// Only call it once this node's earlier workers have stopped.
func (s *Store) Requeue(ctx context.Context, node string) (int, error) {
	n, _, err := s.RequeueAt(ctx, node)
	return n, err
}

// RequeueAt is Requeue, and returns the database time it compared leases
// with.
func (s *Store) RequeueAt(ctx context.Context, node string) (int, time.Time, error) {
	if node == "" {
		return 0, time.Time{}, fmt.Errorf("keep: missing node")
	}
	var at time.Time
	n, err := s.fenced(ctx, func(st *Store) (int64, error) {
		n, t, err := st.requeue(ctx, node)
		at = t
		return n, err
	})
	return n, at, err
}

// RequeueExpired recovers jobs whose lease has expired, including while
// local workers run.
func (s *Store) RequeueExpired(ctx context.Context) (int, error) {
	n, _, err := s.RequeueExpiredAt(ctx)
	return n, err
}

// RequeueExpiredAt is RequeueExpired, and returns the database time it
// compared leases with.
func (s *Store) RequeueExpiredAt(ctx context.Context) (int, time.Time, error) {
	var at time.Time
	n, err := s.fenced(ctx, func(st *Store) (int64, error) {
		n, t, err := st.requeue(ctx, "")
		at = t
		return n, err
	})
	return n, at, err
}

// A change treats a parked job as the runner treats a job in a timed wait
// whose revisions it changed:
//
//   - a leadership start, a settings change or a rekey keeps the job's own
//     intent and nothing else replaces it: the change releases its
//     permanent park, due now, with the current settings revision (and,
//     for a rekey, the binding revisions the rekey wrote), so the claim
//     runs it again instead of cancelling it;
//   - a binding or an unbinding of its title makes it obsolete, and the
//     caller owns what follows: the change cancels the permanent park in
//     its own transaction (cancelParked).
//
// Only a waiting job is ever released or cancelled: a superseded or
// finished one never comes back. Evidence waits are left as they are:
// only evidence or a successor ends them.
// The release* predicates pick the jobs; parkedSQL locks them first, in
// the lock order of locks.go, and both read the partial index
// keep_jobs_parked. The updates then change only the locked IDs (byIDs).
const (
	parkedSQL      = `SELECT id FROM keep_jobs WHERE status='waiting' AND park='permanent'`
	releaseSet     = `UPDATE keep_jobs SET park='',wait_until=0,due_at=retry_at,keep_revision=(SELECT revision FROM keep_titles WHERE id=keep_jobs.keep_id),`
	releaseBinding = `binding_revision=(SELECT revision FROM keep_bindings b WHERE b.keep_id=keep_jobs.keep_id AND b.title_key=keep_jobs.title_key),`
	releaseWhere   = `revision=revision+1,updated_at=? WHERE status='waiting' AND park='permanent' AND id`
	releaseSQL     = releaseSet + releaseWhere
	releaseRekey   = releaseSet + releaseBinding + releaseWhere
	releaseKeep    = `keep_id=?`
	releaseHold    = `(keep_id,title_key) IN (SELECT keep_id,title_key FROM keep_bindings WHERE hold_id=?)`
	titleParkSQL   = parkedSQL + ` AND keep_id=? AND title_key=?`
	cancelSQL      = `UPDATE keep_jobs SET status='cancelled',park='',due_at=NULL,revision=revision+1,updated_at=? WHERE status='waiting' AND id`
)

// RequeueParked releases every permanent park when the runner starts
// leading: each gets one new attempt per start.
func (s *Store) RequeueParked(ctx context.Context) (int, error) {
	return s.fenced(ctx, func(st *Store) (int64, error) {
		ids, err := st.lockParked(ctx, "")
		if err != nil {
			return 0, err
		}
		return st.byIDs(ctx, releaseSQL, ids)
	})
}

// lockParked locks the permanent parks matching where (all of them when
// where is empty) and returns their IDs for the change's update.
func (s *Store) lockParked(ctx context.Context, where string, args ...any) ([]int64, error) {
	if where != "" {
		where = " AND " + where
	}
	return s.lockIDs(ctx, parkedSQL+where, args...)
}

// lockTitlePark locks the title's permanent park, if any, for cancelParked.
func (s *Store) lockTitlePark(ctx context.Context, keepID int64, title core.RatingKey) ([]int64, error) {
	return s.lockIDs(ctx, titleParkSQL, keepID, title)
}

// lockIDs is the one way to lock several jobs: query selects their IDs,
// and they are locked in ascending ID order (locks.go).
func (s *Store) lockIDs(ctx context.Context, query string, args ...any) ([]int64, error) {
	q := query + ` ORDER BY id` + store.ForUpdate(store.DialectOf(s.pool))
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// releaseParked releases the parks a rekey's lockParked returned, with the
// binding revisions the rekey wrote.
func (s *Store) releaseParked(ctx context.Context, ids []int64) error {
	_, err := s.byIDs(ctx, releaseRekey, ids)
	return err
}

// cancelParked cancels the parked jobs lockTitlePark returned.
func (s *Store) cancelParked(ctx context.Context, ids []int64) error {
	_, err := s.byIDs(ctx, cancelSQL, ids)
	return err
}

// byIDs runs update, which ends in "id" and takes the time first, on the
// jobs lockIDs returned, a bounded list of IDs per statement, and returns
// how many rows it changed.
func (s *Store) byIDs(ctx context.Context, update string, ids []int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return 0, err
	}
	var n int64
	for part := range slices.Chunk(ids, 256) {
		args := []any{ms(at)}
		for _, id := range part {
			args = append(args, id)
		}
		res, err := s.db.ExecContext(ctx, update+` IN (?`+strings.Repeat(`,?`, len(part)-1)+`)`, args...)
		if err != nil {
			return 0, err
		}
		m, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		n += m
	}
	return n, nil
}

// CloseInvalid ends a due job that no claim can accept (ErrInvalidJob) as
// failed, with ReasonInvalidJob and the exhausted outcome. Its title shows
// as needing the owner, unless a playable binding shows it ready, and the
// owner's Retry starts a successor. Its other stored progress stays as it
// is for diagnosis. It changes only the revision the caller read and
// reports whether it did.
func (s *Store) CloseInvalid(ctx context.Context, id, revision int64) (bool, error) {
	n, err := s.fenced(ctx, func(st *Store) (int64, error) {
		return st.closeInvalid(ctx, id, revision)
	})
	return n > 0, err
}

func (s *Store) closeInvalid(ctx context.Context, id, revision int64) (int64, error) {
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE keep_jobs SET status='failed',outcome=?,reason=?,park='',due_at=NULL,owner_node='',lease_until=0,revision=revision+1,updated_at=?
 WHERE id=? AND revision=? AND status IN ('queued','waiting')`, JobExhausted, ReasonInvalidJob, ms(at), id, revision)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Unblocked is what Unblock found for a due job its claim refused.
type Unblocked uint8

const (
	// StillDue: nothing here explains the refusal, or the job changed
	// since the walk read it and is still due (its writer woke the runner).
	StillDue Unblocked = iota
	// Moved: Unblock closed the job or changed its deadline.
	Moved
	// Gone: the job holds no deadline any more. An Unkeep removed it, or a
	// writer finished, cancelled or parked it since the walk read it; that
	// writer woke the runner, and nothing is left to retry.
	Gone
)

// Unblock is the runner's answer to a due job its claim refused or failed
// on: it takes the job out of what is due now, so the runner does not meet
// it again without a change. A queued or waiting job that no write could
// store (ErrInvalidJob) is closed as CloseInvalid does; a job that is not
// queued or timed-waiting loses its deadline; any other job is given the
// deadline its own retry and wait times state, when that is still ahead.
// It changes only the revision the caller read.
func (s *Store) Unblock(ctx context.Context, id, revision int64) (Unblocked, error) {
	var found Unblocked
	_, err := s.fenced(ctx, func(st *Store) (int64, error) {
		found = StillDue
		var current int64
		var due sql.NullInt64
		err := st.db.QueryRowContext(ctx, `SELECT revision,due_at FROM keep_jobs WHERE id=?`+store.ForUpdate(store.DialectOf(st.pool)), id).Scan(&current, &due)
		switch {
		case errors.Is(err, sql.ErrNoRows) || err == nil && !due.Valid:
			found = Gone
			return 0, nil
		case err != nil || current != revision:
			return 0, err
		}
		j, err := scanJob(st.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE id=?`, id))
		if err != nil && !errors.Is(err, ErrInvalidJob) {
			return 0, err
		}
		at, clockErr := st.DatabaseTime(ctx)
		if clockErr != nil {
			return 0, clockErr
		}
		var n int64
		if (j.Status == JobQueued || j.Status == JobParked) && (err != nil || errors.Is(validateJob(j, at, j.Adds), ErrInvalidJob)) {
			n, err = st.closeInvalid(ctx, id, revision)
		} else if d, ok := dueAt(j).(int64); !ok || d > ms(at) {
			n, err = changedRows(st.db.ExecContext(ctx, `UPDATE keep_jobs SET due_at=? WHERE id=? AND revision=?`, dueAt(j), id, revision))
		}
		if n > 0 {
			found = Moved
		}
		return n, err
	})
	if err != nil {
		return StillDue, err
	}
	return found, nil
}

func changedRows(res sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// The lease recoveries lock the running jobs they return to the queue in
// ascending ID order (lockIDs): a node's own jobs at its restart together
// with every expired lease, or the expired leases alone, read from the
// partial indexes of running jobs (keep_jobs_owner, keep_jobs_lease). The
// update then changes the locked IDs only. A queued job is due at its retry
// deadline, as dueAt says.
const (
	runningSQL     = `SELECT id FROM keep_jobs WHERE status='running' AND `
	requeueStart   = `(owner_node=? OR lease_until<=?)`
	requeueExpired = `lease_until<=?`
	requeueSQL     = `UPDATE keep_jobs SET status='queued',due_at=retry_at,owner_node='',lease_until=0,revision=revision+1,updated_at=? WHERE status='running' AND id`
)

// requeue returns node's own running jobs and every expired lease to the
// queue, or the expired leases alone when node is empty, and the database
// time it compared leases with.
func (s *Store) requeue(ctx context.Context, node string) (int64, time.Time, error) {
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return 0, at, err
	}
	var ids []int64
	if node != "" {
		ids, err = s.lockIDs(ctx, runningSQL+requeueStart, node, ms(at))
	} else {
		ids, err = s.lockIDs(ctx, runningSQL+requeueExpired, ms(at))
	}
	if err != nil {
		return 0, at, err
	}
	n, err := s.byIDs(ctx, requeueSQL, ids)
	return n, at, err
}

func (s *Store) jobs(ctx context.Context, query string, args ...any) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scanJob(rows)
		// One unreadable attempt list does not hide the other jobs; the
		// runner closes the job, with a warning, when it is due.
		if err != nil && !errors.Is(err, ErrInvalidJob) {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// BatchProgress is a batch's counts: jobs, jobs finished (done, failed or
// cancelled) and adds sent.
func (s *Store) BatchProgress(ctx context.Context, batch string) (Progress, error) {
	var p Progress
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*),
 COALESCE(SUM(CASE WHEN status IN ('done','failed','cancelled') THEN 1 ELSE 0 END),0),
 COALESCE(SUM(adds),0) FROM keep_jobs WHERE batch=?`, batch).Scan(&p.Total, &p.Finished, &p.Adds)
	return p, err
}

// recordAdd is called with the job locked. Even a superseded worker may
// have spent an add. Charge the original job without reviving it.
func recordAdd(ctx context.Context, tx *sql.Tx, j Job, h Hold, at time.Time) error {
	id := h.ReleaseID
	if id == "" {
		id = h.ContentKey
	}
	j = addAttempt(j, id, "added")
	data, err := encodeAttempts(j.Attempts)
	if err != nil {
		return err
	}
	return changed(tx.ExecContext(ctx, `UPDATE keep_jobs SET adds=adds+1,tried=?,attempts=?,revision=revision+1,updated_at=? WHERE id=?`, j.Tried, string(data), ms(at), j.ID))
}

// addAttempt appends an attempt on release id to j's history, counting the
// release as tried the first time it appears there.
func addAttempt(j Job, id, outcome string) Job {
	if !slices.ContainsFunc(j.Attempts, func(a Attempt) bool { return a.ReleaseID == id }) {
		j.Tried++
	}
	j.Attempts = append(slices.Clone(j.Attempts), Attempt{ReleaseID: id, Outcome: outcome})
	return j
}
