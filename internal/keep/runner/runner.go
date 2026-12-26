// Package runner drives Keep jobs under cluster leadership.
package runner

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

type Publication func(context.Context, *keep.Store, keep.Job) error

// Step must honor cancellation. Return publication or settlement so
// the runner can commit them with the decision using the latest lease.
type Step interface {
	Run(context.Context, keep.Job) Result
}

type Runner struct {
	Store   *keep.Store
	Cluster cluster.Cluster
	// NewPass creates a step with the leader store and shared inventory.
	// Long passes refresh it independently of SQL page boundaries.
	NewPass func(*keep.Store) Step
	// Reconcile, when set, settles what interrupted Keep requests left at
	// the start of each leader turn (see Reconcile); its deadlines join the
	// runner's. Nil: none.
	Reconcile *Reconcile

	seams *seams // tests only
}

// Topic wakes the leader's runner after a committed Keep change on any node.
const Topic = "keep:wake"

const (
	pageSize = 64
	// Refresh before starting a job once a download recheck interval has elapsed.
	readLifetime = keep.DownloadRecheck
	// A failed turn is retried after 30 s, doubling to 30 min, seven times
	// in all; then only a wake or the last deadline read runs it again.
	retryFirst = 30 * time.Second
	retryLast  = 30 * time.Minute
	retryTries = 7
)

// seams lets tests observe the loop without the wall clock.
type seams struct {
	// arm starts the one timer the loop sleeps on: until deadline (database
	// clock) after wait, or a local retry delay when deadline is zero.
	arm func(deadline time.Time, wait time.Duration) (<-chan time.Time, func() bool)
	// read names each store call the loop or a running job makes.
	read func(string)
	// asleep is called just before the loop blocks; pending reports a wake
	// that has already arrived, so the loop will run again at once.
	asleep func(pending func() bool)
	// now is the local clock that measures how long ago the deadlines
	// were read.
	now func() time.Time
	// ready is called once Run has subscribed to wakes and change hooks.
	ready func()
}

func (s *seams) clock() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (r Runner) arm(deadline time.Time, wait time.Duration) (<-chan time.Time, func() bool) {
	if r.seams != nil && r.seams.arm != nil {
		return r.seams.arm(deadline, wait)
	}
	t := time.NewTimer(wait)
	return t.C, t.Stop
}

func (s *seams) note(name string) {
	if s != nil && s.read != nil {
		s.read(name)
	}
}

// Run keeps the Keep runner on this node: it reports this node's committed
// changes to the leader, and while this node leads it runs due work and
// then sleeps until the earliest stored deadline, a wake or cancellation.
// With nothing due it arms no timer and makes no query.
func (r Runner) Run(ctx context.Context) {
	wake := newSignal()
	poke := func([]byte) { wake.poke() }
	var removalGen atomic.Uint64
	pokeRemoval := func() {
		removalGen.Add(1)
		wake.poke()
	}
	// Subscribe before the first read: a change committed meanwhile still
	// wakes the loop. A resync means this node's listener reconnected and
	// may have missed notifications.
	defer r.Cluster.Subscribe(Topic, poke)()
	defer r.Cluster.Subscribe(cluster.TopicResync, func([]byte) { pokeRemoval() })()
	if r.Reconcile != nil && r.Reconcile.Removals != nil {
		defer r.Cluster.Subscribe(debrid.TopicKeepRemoval, func([]byte) { pokeRemoval() })()
		if subscribe := r.Reconcile.SubscribeRemovals; subscribe != nil {
			defer subscribe(pokeRemoval)()
		}
	}
	if tp, ok := r.Cluster.(cluster.TxPublisher); ok {
		// Other nodes hear of a change through its own transaction: the
		// notification commits with the change, and one that cannot be
		// queued fails the write. This node is poked after the commit.
		defer r.Store.OnChangeTx(func(ctx context.Context, tx *sql.Tx) error {
			return tp.PublishTx(ctx, tx, Topic, nil)
		})()
		defer r.Store.OnChange(func(context.Context) { wake.poke() })()
	} else {
		// A single node's bus is in-process: publication cannot be lost.
		defer r.Store.OnChange(r.publish)()
	}
	if r.seams != nil && r.seams.ready != nil {
		r.seams.ready()
	}
	r.Cluster.RunAsLeader(ctx, "keep", func(ctx context.Context) { r.lead(ctx, wake, removalGen.Load) })
}

// publish tells this node's runner about a change on a single node.
func (r Runner) publish(ctx context.Context) {
	if err := r.Cluster.Publish(context.WithoutCancel(ctx), Topic, nil); err != nil {
		slog.Debug("keep runner wake not sent", "error", err)
	}
}

// errLeft is a turn that completed but left work it met: a due job the walk
// visited and that its claim refused, or a lease that had expired when the
// recovery ran and is still there.
var errLeft = errors.New("keep runner: a due job or an expired lease was left")

// verdict is how a turn ended.
type verdict struct {
	d     keep.Deadlines
	read  bool  // the deadlines were read
	again bool  // run another turn at once
	left  bool  // the turn completed and left work it met (err is errLeft)
	err   error // a store or recovery error, or errLeft
}

// lead runs this node's term. Each turn recovers expired leases, runs
// everything due from the start of the due index, then reads the deadlines
// afresh and sleeps until the earliest one ahead or a wake.
//
// A failed turn is retried retryTries times, never past the earliest
// deadline last read. The retries are counted apart for the two ways a turn
// fails. A turn that completed (recovery, walk and deadline read) but left
// work it met uses up row retries: it ran everything it could, and work
// written while it ran comes with a wake. A turn on which the store or a
// recovery failed uses up store retries. A store failure never uses up or
// ends the row count; any completed turn, also one that leaves work, ends
// the store count. Every wake advances the signal's generation, and a turn
// that starts after the generation moved, whatever started it, starts both
// counts afresh. So the loop sleeps with no timer while work is due only
// once the scheduled row retries or store retries are used up.
func (r Runner) lead(ctx context.Context, wake *signal, removalGeneration func() uint64) {
	w := worker{store: r.Store, node: r.Cluster.Self().ID, wake: wake, seams: r.seams, rec: r.Reconcile, rs: &reconState{}}
	if r.Cluster.Mode() == cluster.ModePostgres {
		w.epoch = r.Cluster.Epoch()
		if w.epoch == 0 {
			return
		}
	}
	// Recoveries commit only under this term's epoch, like job progress.
	w.store = r.Store.AsLeader(w.node, w.epoch)
	// known is the earliest deadline ahead at the last successful read
	// (database clock), how far ahead it was, and the local time of that
	// read. It is forgotten once reached, or when a read finds no deadline
	// ahead and nothing that fell due during the turn.
	var known struct {
		at   time.Time
		left time.Duration
		read time.Time
	}
	started, rows, stored := false, 0, 0
	_, seen := wake.take()
	seenRemovals := removalGeneration()
	for ctx.Err() == nil {
		// The one place a turn starts, whether a wake, a timer or a repeat
		// led here: a wake since the last turn started ends both counts.
		woken, gen := wake.take()
		if gen != seen {
			rows, stored, seen = 0, 0, gen
		}
		if gen := removalGeneration(); gen != seenRemovals {
			w.rs.after, w.rs.walking = "", time.Time{}
			seenRemovals = gen
		}
		v := w.turn(ctx, &started, func() Step { return r.NewPass(w.store) })
		d, err := v.d, v.err
		failed := err != nil && !v.left // the store or a recovery failed
		if !failed {
			stored = 0
		}
		if err == nil {
			rows = 0
		}
		// A remembered deadline that passed while a turn the store failed
		// ran is run at once, by the database's reading or the local one:
		// that turn may not have reached it. Checked before the read may
		// replace or forget it.
		passed := failed && !known.at.IsZero() &&
			(known.left <= r.seams.clock().Sub(known.read) || v.read && !known.at.After(d.Now))
		if passed {
			known.at = time.Time{}
		}
		switch {
		case v.read && !d.Next.IsZero():
			known.at, known.left, known.read = d.Next, d.Next.Sub(d.Now), r.seams.clock()
		case v.read && (!d.Fell || !known.at.After(d.Now)):
			known.at = time.Time{}
		}
		switch {
		case ctx.Err() != nil:
			return
		case errors.Is(err, keep.ErrNotLeader):
			// Another node has led since this term began: end it.
			report(ctx, err)
			return
		case v.again || passed:
			// Work fell due during the turn, there is still work the walk
			// did not meet, or a remembered deadline passed: run it now. A
			// failure in this turn is reported and uses up no retry.
			report(ctx, err)
			continue
		}
		// Measured now, so a slow turn never sleeps past the deadline.
		var left time.Duration
		if !known.at.IsZero() {
			left = max(known.left-r.seams.clock().Sub(known.read), 0)
		}
		wait, armed, deadline := time.Duration(0), false, false
		if err != nil {
			report(ctx, err)
			tries := &rows
			if failed {
				tries = &stored
			}
			if *tries < retryTries {
				wait, armed = min(retryFirst<<*tries, retryLast), true
				*tries++
			}
		}
		if !known.at.IsZero() && (!armed || left <= wait) {
			wait, armed, deadline = left, true, true
		}
		var fired <-chan time.Time
		stop := func() bool { return false }
		if armed {
			at := time.Time{}
			if deadline {
				at = known.at
			}
			fired, stop = r.arm(at, wait)
		}
		if r.seams != nil && r.seams.asleep != nil {
			r.seams.asleep(func() bool {
				select {
				case <-woken:
					return true
				default:
					return false
				}
			})
		}
		select {
		case <-ctx.Done():
		case <-woken:
		case <-fired:
			if deadline {
				known.at = time.Time{}
			}
		}
		stop()
	}
}

// turn is one pass of the loop. It reports the deadlines it read after the
// pass, whether it read them, and whether to run again at once. The turn
// fails on a store or recovery error, or when it completed and left work it
// met (errLeft); work that fell due after the walk's or the recovery's time
// is not a failure, and is run at once.
func (w worker) turn(ctx context.Context, started *bool, newPass func() Step) verdict {
	changed := 0
	var recovered time.Time
	if !*started {
		// RunAsLeader has joined the last term, including its step.
		// Release this node's old leases and expired ones, and give work
		// parked by a permanent error one new attempt.
		w.seams.note("requeue")
		n, at, err := w.store.RequeueAt(ctx, w.node)
		if err != nil {
			return verdict{err: err}
		}
		w.seams.note("requeue-parked")
		m, err := w.store.RequeueParked(ctx)
		if err != nil {
			return verdict{err: err}
		}
		*started, changed, recovered = true, n+m, at
	} else {
		// A lease ran out: its worker stopped renewing it.
		w.seams.note("requeue-expired")
		n, at, err := w.store.RequeueExpiredAt(ctx)
		if err != nil {
			return verdict{err: err}
		}
		changed, recovered = n, at
	}
	// Reconciliation runs before the walk, which then meets a job it made
	// due (an adoption, a closed add) in the same turn. Its store errors
	// fail the turn, after the walk.
	var reconErr error
	more := false
	if w.rec != nil {
		r, err := w.reconcile(ctx)
		if errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil {
			return verdict{err: err}
		}
		changed, more, reconErr = changed+r.progress, r.more, err
	}
	w.seams.note("walk")
	walked, handled, failed, err := w.pass(ctx, time.Now, newPass)
	if errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil {
		return verdict{err: err}
	}
	changed += handled
	left := err == nil && reconErr == nil && failed > 0
	err = errors.Join(err, reconErr)
	if left {
		err = errLeft
	}
	// Read even after a failed pass: the retries then know the deadlines.
	w.seams.note("deadlines")
	d, readErr := w.store.NextDeadlines(ctx, walked, recovered)
	// Reconciliation's deadlines: the removal walk's next page or its
	// earliest record, and the earliest open add a pass may settle. Ahead
	// of d.Now they are wake times; at or before it they are due work.
	// Every row a pass settles or defers reads again after the pass, and
	// a row it skips belongs to a running job, which the read leaves out.
	// A failed read of the open adds' deadline fails the turn like a store
	// error and keeps the deadlines read: the runner still wakes for them.
	dueRecon := false
	if w.rec != nil && readErr == nil {
		dueRecon = more || due(&d, w.rs.next)
		if w.rec.Evidence != nil {
			w.seams.note("dispatch-deadline")
			if at, err2 := w.store.EarliestDispatchRead(ctx); err2 != nil {
				if left {
					err = nil // errLeft: the store failure decides
				}
				left, err = false, errors.Join(err, err2)
			} else {
				dueRecon = due(&d, at) || dueRecon
			}
		}
	}
	switch {
	case readErr != nil:
		return verdict{err: errors.Join(err, readErr)}
	case d.Fell:
		// A deadline the walk or the recovery could not yet see is due.
		return verdict{d: d, read: true, again: true, left: left, err: err}
	case err != nil && !left:
		return verdict{d: d, read: true, err: err}
	case (d.Due || d.Expired || dueRecon) && changed > 0:
		// A turn that made progress and still finds work runs again: work
		// that ran may stand in front of work added meanwhile.
		return verdict{d: d, read: true, again: true, left: left, err: err}
	case err != nil:
		return verdict{d: d, read: true, left: true, err: err}
	case d.Survived:
		// A lease that had expired when the recovery ran is still there.
		return verdict{d: d, read: true, left: true, err: errLeft}
	case d.Due || d.Expired || dueRecon:
		// Due work the walk did not meet: added after it read the highest
		// id, or moved behind its cursor while it ran. Each needs a write,
		// and so a wake, that the next walk sees; an expired lease here has
		// Fell or Survived. Reconciliation's work here fell due after its
		// pass read it, or is the removal walk's next page.
		return verdict{d: d, read: true, again: true}
	}
	return verdict{d: d, read: true}
}

func report(ctx context.Context, err error) {
	if err != nil && ctx.Err() == nil && (!errors.Is(err, keep.ErrStale) || errors.Is(err, keep.ErrNotLeader)) {
		slog.Warn("keep runner", "error", err)
	}
}

type worker struct {
	store *keep.Store
	node  string
	epoch int64
	wake  *signal
	seams *seams
	rec   *Reconcile  // nil: no reconciliation
	rs    *reconState // the term's, with rec
}

// pass visits the jobs due at the database time it returns, from the start
// of the due index, and returns how many it handled (claimed, or taken out
// of the index) and how many its claim refused and it could not take out.
// Those stay due. A job that had already left the index (Unblock's Gone) is
// neither. A claim or a repair the store fails on does not stop the
// walk; its error is returned with the walk's own.
func (w worker) pass(ctx context.Context, now func() time.Time, newPass func() Step) (time.Time, int, int, error) {
	var step Step
	var refresh time.Time
	var storeErr error
	handled, failed := 0, 0
	walked, err := w.store.WalkDueJobs(ctx, pageSize, func(j keep.Job) error {
		// Watch for invalidation from before the claim, so a change that
		// lands between the claim and the step is still seen.
		var invalid <-chan struct{}
		if w.wake != nil {
			invalid = w.wake.next()
		}
		w.seams.note("claim")
		leased, err := w.advance(ctx, j, claim, Result{})
		if errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		if err != nil {
			// The claim refused the job or failed: take it out of what is
			// due unless it changed since the page was read.
			refused := errors.Is(err, keep.ErrStale) || errors.Is(err, keep.ErrInvalidJob)
			if errors.Is(err, keep.ErrInvalidJob) {
				slog.Warn("keep runner: closing a job that cannot be claimed", "job", j.ID, "error", err)
			} else if !refused {
				storeErr = errors.Join(storeErr, err)
			}
			w.seams.note("unblock")
			found, err := w.store.Unblock(ctx, j.ID, j.Revision)
			if errors.Is(err, keep.ErrNotLeader) {
				return err
			}
			// A job that left the due index since the page was read
			// (Unkeep, supersession) is neither: its writer woke us.
			switch {
			case err != nil:
				storeErr = errors.Join(storeErr, err)
			case found == keep.Moved:
				handled++
			case found == keep.StillDue && refused:
				failed++
			}
			return nil
		}
		handled++
		if leased.Status != keep.JobRunning {
			return nil
		}
		// This monotonic clock measures local cache age only. All job and
		// lease deadlines use database time.
		if at := now(); step == nil || !at.Before(refresh) {
			step = newPass()
			refresh = at.Add(readLifetime)
		}
		heartbeat := time.NewTicker(renewEvery)
		defer heartbeat.Stop()
		err = w.run(ctx, leased, step, invalid, heartbeat.C)
		if errors.Is(err, keep.ErrNotLeader) {
			return err
		}
		report(ctx, err)
		return ctx.Err()
	})
	return walked, handled, failed, errors.Join(err, storeErr)
}

// signal is a coalescing broadcast: next returns a channel closed by the
// first poke after it was taken, so a poke during work is never lost, and
// its generation counts the pokes, so one is seen even when the channel it
// closed was not the one waited on.
type signal struct {
	mu  sync.Mutex
	ch  chan struct{}
	gen uint64 // pokes so far
}

func newSignal() *signal { return &signal{ch: make(chan struct{})} }

func (s *signal) poke() {
	s.mu.Lock()
	close(s.ch)
	s.ch = make(chan struct{})
	s.gen++
	s.mu.Unlock()
}

func (s *signal) next() <-chan struct{} {
	ch, _ := s.take()
	return ch
}

// take returns, together, the channel the next poke closes and the number
// of pokes so far.
func (s *signal) take() (<-chan struct{}, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ch, s.gen
}

func (w worker) advance(ctx context.Context, j keep.Job, a action, r Result) (keep.Job, error) {
	return w.store.Advance(ctx, j, w.node, w.epoch, func(tx *keep.Store, current keep.Job, now time.Time, valid bool) (keep.Job, error) {
		next, ok := transition(current, event{action: a, node: w.node, now: now, current: valid, result: r, jitter: rand.Float64()})
		if !ok {
			return keep.Job{}, keep.ErrStale
		}
		if valid && a == finish && r.Publish != nil {
			if err := r.Publish(ctx, tx, current); err != nil {
				return keep.Job{}, err
			}
		}
		return next, nil
	})
}

// Only this goroutine writes job progress. Always drain the step before
// handing control back to the leadership loop. A wake (Unkeep, a new job,
// settings, a binding or rekey) checks this job's lease and revisions once;
// leadership loss cancels ctx.
func (w worker) run(ctx context.Context, j keep.Job, step Step, invalid <-chan struct{}, heartbeat <-chan time.Time) error {
	child, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan Result, 1)
	input := j
	input.Attempts = slices.Clone(j.Attempts)
	go func() { done <- step.Run(child, input) }()
	var err error
	var stalePoll bool
	for err == nil {
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-invalid:
			if w.wake != nil {
				invalid = w.wake.next()
			}
			w.seams.note("lease-check")
			err = w.store.CheckLease(ctx, j)
			stalePoll = errors.Is(err, keep.ErrStale)
		case <-heartbeat:
			j, err = w.advance(ctx, j, renew, Result{})
			if err == nil && j.Status != keep.JobRunning {
				err = keep.ErrStale
			}
		case r := <-done:
			if r.Release != nil {
				defer r.Release()
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if r.Settle != nil {
				in := *r.Settle
				in.Jitter = rand.Float64()
				_, err = w.store.SettleDispatch(ctx, keep.Settler{Node: w.node, Epoch: w.epoch, Owner: j}, in, Continuation(r))
			} else {
				_, err = w.advance(ctx, j, finish, r)
			}
			if r.Publish != nil && r.Settle == nil && errors.Is(err, keep.ErrStale) || r.Settle != nil && (errors.Is(err, keep.ErrStale) || errors.Is(err, keep.ErrNotFound)) {
				// Publication or settlement rolled back (a settlement's row is
				// left for a later one). Retry only under the original lease and
				// epoch so a successor can never be parked by the old worker.
				_, err = w.advance(ctx, j, finish, Result{Verdict: Retry})
			}
			return err
		}
	}
	stop()
	if r := <-done; r.Release != nil {
		r.Release()
	}
	if stalePoll && ctx.Err() == nil {
		// Only a changed setting or binding can still have our live lease.
		// Advance fences deletion, supersession, expiry and a new leader.
		if _, closeErr := w.advance(ctx, j, cancel, Result{}); closeErr != nil && !errors.Is(closeErr, keep.ErrStale) {
			return closeErr
		}
	}
	return err
}
