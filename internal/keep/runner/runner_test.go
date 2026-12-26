package runner

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type stepFunc func(context.Context, keep.Job) Result

func (f stepFunc) Run(ctx context.Context, j keep.Job) Result { return f(ctx, j) }

var reason = keep.Reason{Reason: "owner", Source: "1"}

// endWaits ends every timed wait as if its deadline passed, keeping the
// stored deadline (due_at) in step with the job's wait.
func endWaits(t *testing.T, db *sql.DB, where string) {
	t.Helper()
	must(db.ExecContext(t.Context(), `UPDATE keep_jobs SET park='',wait_until=0,due_at=retry_at WHERE status='waiting'`+where))
}

// testStore opens a store whose database clock stands at epoch: no test
// depends on the database's real clock.
func testStore(db *sql.DB) *keep.Store {
	s := keep.NewStore(db, nil)
	s.SetDatabaseClock((&fakeClock{at: epoch}).database)
	return s
}

func seed(t *testing.T, s *keep.Store) keep.Job {
	ctx := t.Context()
	k := must(s.Add(ctx, keep.Keep{TitleKey: core.MovieKey(1)}, reason))
	return must(s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))
}

func TestTwoWorkers(t *testing.T) {
	ctx := t.Context()
	var a, b *sql.DB
	if os.Getenv(store.TestPostgresEnv) == "" {
		dir := t.TempDir()
		a = must(store.Open(ctx, dir))
		defer a.Close()
		b = must(store.Open(ctx, dir))
		defer b.Close()
	} else {
		a = store.OpenTest(t)
		b = a
	}
	s := testStore(a)
	j := seed(t, s)
	type response struct {
		w   worker
		j   keep.Job
		err error
	}
	start := make(chan struct{})
	results := make(chan response, 2)
	for _, w := range []worker{{store: s, node: "a"}, {store: testStore(b), node: "b"}} {
		// Pin two PostgreSQL sessions before either worker starts. SQLite
		// serializes writers at BEGIN, so use separate file-backed pools.
		var tx *sql.Tx
		if a == b {
			tx = must(a.BeginTx(ctx, nil))
		}
		go func() {
			<-start
			claimant := w
			if tx != nil {
				claimant.store = w.store.WithTx(tx)
			}
			got, err := claimant.advance(ctx, j, claim, Result{})
			if tx != nil {
				if err == nil {
					err = tx.Commit()
				} else {
					tx.Rollback()
				}
			}
			results <- response{w, got, err}
		}()
	}
	close(start)
	win, lose := <-results, <-results
	if win.err != nil {
		win, lose = lose, win
	}
	check(t, win.err)
	if !errors.Is(lose.err, keep.ErrStale) || win.j.OwnerNode != win.w.node || len(must(s.Jobs(ctx, j.KeepID))) != 1 {
		t.Fatal(win, lose)
	}
	if must(s.RequeueExpired(ctx)) != 0 || must(s.Requeue(ctx, lose.w.node)) != 0 {
		t.Fatal("stole live lease")
	}
	if _, err := lose.w.advance(ctx, win.j, renew, Result{}); !errors.Is(err, keep.ErrStale) {
		t.Fatal(err)
	}
	renewed := must(win.w.advance(ctx, win.j, renew, Result{}))
	if renewed.Revision != win.j.Revision+1 {
		t.Fatal(renewed)
	}
	must(a.ExecContext(ctx, `UPDATE keep_jobs SET lease_until=1 WHERE id=?`, j.ID))
	if _, err := win.w.advance(ctx, renewed, finish, Result{Verdict: Matched}); !errors.Is(err, keep.ErrStale) {
		t.Fatal(err)
	}
	if must(lose.w.store.RequeueExpired(ctx)) != 1 {
		t.Fatal("expired lease not recovered")
	}
	next := must(lose.w.advance(ctx, must(s.Job(ctx, j.ID)), claim, Result{}))
	if next.OwnerNode != lose.w.node {
		t.Fatal(next)
	}
	if _, err := win.w.advance(ctx, renewed, renew, Result{}); !errors.Is(err, keep.ErrStale) {
		t.Fatal(err)
	}
}

func TestLeaderRestart(t *testing.T) {
	s := testStore(store.OpenTest(t))
	w := worker{store: s, node: "a"}
	j := must(w.advance(t.Context(), seed(t, s), claim, Result{}))
	c := cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "a"}}, nil)
	ctx, lose := context.WithCancel(t.Context())
	defer lose()
	started := make(chan keep.Job, 1)
	stopped := make(chan struct{})
	step := stepFunc(func(ctx context.Context, j keep.Job) Result {
		started <- j
		<-ctx.Done()
		close(stopped)
		return Result{Verdict: Matched}
	})
	r := Runner{Store: s, Cluster: c, NewPass: func(*keep.Store) Step { return step }}
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	select {
	case got := <-started:
		if got.ID != j.ID || got.Revision <= j.Revision {
			t.Fatal(got)
		}
	case <-done:
		t.Fatal("leader exited")
	}
	lose()
	<-done
	select {
	case <-stopped:
	default:
		t.Fatal("step not joined")
	}
	if got := must(s.Job(t.Context(), j.ID)); got.Status != keep.JobRunning {
		t.Fatal(got)
	}
}

func TestCancelStep(t *testing.T) {
	for _, action := range []string{"unkeep", "supersede", "settings", "binding"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			s := testStore(store.OpenTest(t))
			w := worker{store: s, node: "a"}
			j := must(w.advance(ctx, seed(t, s), claim, Result{}))
			wake, heartbeat, checked := newSignal(), make(chan time.Time), make(chan struct{}, 8)
			w.wake = wake
			w.seams = &seams{read: func(name string) {
				if name == "lease-check" {
					checked <- struct{}{}
				}
			}}
			started := make(chan struct{})
			step := stepFunc(func(ctx context.Context, _ keep.Job) Result {
				close(started)
				<-ctx.Done()
				return Result{Verdict: Matched}
			})
			done := make(chan error, 1)
			go func() { done <- w.run(ctx, j, step, wake.next(), heartbeat) }()
			<-started
			select {
			case heartbeat <- time.Time{}:
			case err := <-done:
				t.Fatal(err)
			}
			// A wake before the edit only checks the lease; it is still
			// valid. The loop takes it after the renewal has committed.
			wake.poke()
			<-checked
			renewed := must(s.Job(ctx, j.ID))
			if renewed.Revision <= j.Revision {
				t.Fatal("no renewal")
			}
			switch action {
			case "unkeep":
				must(s.RemoveReason(ctx, j.KeepID, reason))
			case "supersede":
				must(s.SupersedeJob(ctx, renewed, keep.JobRetry))
			case "binding":
				check(t, s.Unbind(ctx, must(s.Bindings(ctx, j.KeepID))[0]))
			case "settings":
				must(s.Update(ctx, must(s.Get(ctx, j.KeepID))))
			}
			// The edit's own commit does not wake this store (no hook is
			// set); the runner's wake does.
			wake.poke()
			err := <-done
			if !errors.Is(err, keep.ErrStale) {
				t.Fatal(err)
			}
			if action != "unkeep" {
				got := must(s.Job(ctx, j.ID))
				if got.Status != keep.JobCancelled || got.OwnerNode != "" || !got.LeaseUntil.IsZero() {
					t.Fatalf("%s left %s lease on %q", action, got.Status, got.OwnerNode)
				}
			}
		})
	}
}

func TestPublishFence(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	s := testStore(db)
	must(db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,2,'a',1)`))
	w := worker{store: s, node: "a", epoch: 2}
	j := must(w.advance(ctx, seed(t, s), claim, Result{}))
	publish := func(ctx context.Context, tx *keep.Store, j keep.Job) error {
		return tx.Publish(ctx, j, keep.Hold{ContentKey: "nzb:abc", VaultKey: "key"}, keep.Route{ProviderID: "p", AccountFP: "f", Origin: keep.OriginMatched, Status: keep.RoutePending, ItemID: "i"}, keep.Binding{BoundBy: keep.BoundByMatch, FilePath: "file"})
	}
	r := Result{Verdict: Downloading, Publish: publish}
	old := w
	old.epoch = 1
	if _, err := old.advance(ctx, j, finish, r); !errors.Is(err, keep.ErrStale) {
		t.Fatal(err)
	}
	if must(s.Bindings(ctx, j.KeepID))[0].HoldID != 0 || must(s.Job(ctx, j.ID)).Revision != j.Revision {
		t.Fatal("partial commit")
	}
	j = must(w.advance(ctx, j, finish, r))
	b := must(s.Bindings(ctx, j.KeepID))[0]
	if b.HoldID == 0 || j.BindingRevision != b.Revision || j.Status != keep.JobParked || j.Outcome != keep.JobDownloading {
		t.Fatal(b, j)
	}
	endWaits(t, db, "")
	j = must(w.advance(ctx, j, claim, Result{}))
	check(t, s.Unbind(ctx, b))
	j = must(w.advance(ctx, j, finish, r))
	if j.Status != keep.JobCancelled || must(s.Bindings(ctx, j.KeepID))[0].HoldID != 0 {
		t.Fatal(j)
	}
}

func TestParkAndResume(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	s := testStore(db)
	w := worker{store: s, node: "a"}
	j := seed(t, s)
	const pick = `{"v":1,"source":"index","release":"wanted"}`
	for _, v := range []Verdict{Picked, AccountUnreadable, AwaitingAdd, Matched} {
		endWaits(t, db, "")
		_, _, _, err := w.pass(ctx, time.Now, func() Step {
			return stepFunc(func(_ context.Context, in keep.Job) Result {
				choice := "substitute"
				if v == Picked {
					choice = pick
				}
				return Result{Verdict: v, ResumeRelease: choice, Attempts: []keep.Attempt{{ReleaseID: "wanted", Outcome: "seen"}}}
			})
		})
		check(t, err)
		got := must(s.Job(ctx, j.ID))
		if got.Adds != 0 || got.Tried != 1 || len(got.Attempts) != 1 || got.ResumeRelease != pick {
			t.Fatal(got)
		}
		if v != Matched {
			if got.Reason != keep.ReasonPicked || got.Status != keep.JobParked || got.Outcome != keep.JobWaiting {
				t.Fatal(got)
			}
		} else if got.Status != keep.JobDone {
			t.Fatal(got)
		}
		j = got
	}
}

// Exercise the two set-based recovery statements against the pure rules
// and carry the surviving job through supersession, without sleeping.
func TestRecoverySweep(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	s := testStore(db)
	for _, a := range []action{recoverExpired, restart} {
		for _, node := range []string{"a", "b"} {
			for _, expired := range []bool{false, true} {
				j := seed(t, s)
				w := worker{node: node, store: s}
				j = must(w.advance(ctx, j, claim, Result{}))
				if expired {
					must(db.ExecContext(ctx, `UPDATE keep_jobs SET lease_until=1 WHERE id=?`, j.ID))
					j = must(s.Job(ctx, j.ID))
				}
				want, changed := transition(j, event{action: a, node: "a", now: must(s.DatabaseTime(ctx)), current: true})
				var n int
				if a == restart {
					n = must(s.Requeue(ctx, "a"))
				} else {
					n = must(s.RequeueExpired(ctx))
				}
				got := must(s.Job(ctx, j.ID))
				if (n == 1) != changed || got.Status != want.Status || got.OwnerNode != want.OwnerNode || !got.LeaseUntil.Equal(want.LeaseUntil) {
					t.Fatal(a, node, expired, got, want)
				}
				successor := must(s.SupersedeJob(ctx, got, keep.JobRetry))
				if _, err := w.advance(ctx, j, finish, Result{Verdict: Matched}); !errors.Is(err, keep.ErrStale) {
					t.Fatal(err)
				}
				active := 0
				for _, saved := range must(s.Jobs(ctx, j.KeepID)) {
					switch saved.Status {
					case keep.JobRunning, keep.JobQueued, keep.JobParked:
						active++
						if saved.ID != successor.ID {
							t.Fatal("wrong survivor")
						}
					case keep.JobCancelled:
					default:
						t.Fatal(saved)
					}
				}
				if active != 1 {
					t.Fatal("active jobs", active)
				}
				must(s.RemoveReason(ctx, j.KeepID, reason))
			}
		}
	}
}

func backlog(t *testing.T, s *keep.Store, n int) keep.Job {
	ctx := t.Context()
	k := must(s.Add(ctx, keep.Keep{TitleKey: core.ShowKey(1), Scope: keep.ScopeShow}, reason))
	for i := 1; i <= n; i++ {
		must(s.AddJob(ctx, keep.Job{KeepID: k.ID, TitleKey: core.EpisodeKey(1, 1, i), Kind: keep.JobAdd, Status: keep.JobParked, Outcome: keep.JobDownloading}))
	}
	return seed(t, s)
}

func TestPassRechecksCannotStarveWish(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	s := testStore(db)
	w := worker{store: s, node: "a"}
	wish := backlog(t, s, 128)
	seen := map[int64]int{}
	var later keep.Job
	step := stepFunc(func(ctx context.Context, j keep.Job) Result {
		seen[j.ID]++
		if j.ID == wish.ID {
			return Result{Verdict: Matched}
		}
		// Simulate previous downloads becoming due again during the pass.
		if len(seen)%64 == 0 {
			endWaits(t, db, "")
		}
		if later.ID == 0 {
			k := must(s.Add(ctx, keep.Keep{TitleKey: core.MovieKey(2)}, reason))
			later = must(s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))
		}
		return Result{Verdict: Downloading}
	})
	_, _, _, err := w.pass(ctx, time.Now, func() Step { return step })
	check(t, err)
	if seen[wish.ID] != 1 || len(seen) != 129 || seen[later.ID] != 0 {
		t.Fatalf("visited %d jobs, wish %d times, later arrival %d", len(seen), seen[wish.ID], seen[later.ID])
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("job %d revisited", id)
		}
	}
}

func TestPassSharesAcrossPages(t *testing.T) {
	ctx := t.Context()
	s := testStore(store.OpenTest(t))
	w := worker{store: s, node: "a"}
	wish := backlog(t, s, 65)
	now := time.Unix(1000, 0)
	var reused, refreshed bool
	visited := 0
	_, _, _, err := w.pass(ctx, func() time.Time { return now }, func() Step {
		var loaded bool
		return stepFunc(func(_ context.Context, j keep.Job) Result {
			visited++
			switch visited {
			case 64:
				now = now.Add(5*time.Minute - time.Nanosecond)
			case 65:
				reused = loaded
				now = now.Add(time.Nanosecond)
			}
			if j.ID == wish.ID {
				refreshed = !loaded
			}
			loaded = true
			return Result{Verdict: Matched}
		})
	})
	check(t, err)
	if !reused || !refreshed {
		t.Fatalf("shared across pages %v, refreshed at five minutes %v", reused, refreshed)
	}
}

func TestReloadDuringPublish(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	s := testStore(db)
	w := worker{store: s, node: "local"}
	j := must(w.advance(ctx, seed(t, s), claim, Result{}))
	step := stepFunc(func(context.Context, keep.Job) Result {
		return Result{Verdict: Matched, Publish: func(context.Context, *keep.Store, keep.Job) error { return keep.ErrStale }}
	})
	err := w.run(ctx, j, step, nil, nil)
	if err != nil && !errors.Is(err, keep.ErrStale) {
		t.Fatal(err)
	}
	next := must(s.Job(ctx, j.ID))
	if next.OwnerNode != "" || !next.LeaseUntil.IsZero() || next.Status != keep.JobParked || next.Outcome != keep.JobWaiting {
		t.Fatal("stale lease", next)
	}
	endWaits(t, db, "")
	next = must(w.advance(ctx, next, claim, Result{}))
	check(t, w.run(ctx, next, stepFunc(func(context.Context, keep.Job) Result { return Result{Verdict: Matched} }), nil, nil))
	if got := must(s.Job(ctx, j.ID)); got.Status != keep.JobDone {
		t.Fatal(got)
	}
}

// A settings change releases a permanent park with the current revisions.
// A second change before the claim then leaves it exactly as a queued job:
// the claim cancels it, and no successor starts until an owner action, as
// for a queued job behind a settings change.
func TestReleasedParkThenSettingsChange(t *testing.T) {
	for _, parked := range []bool{false, true} {
		ctx := t.Context()
		db := store.OpenTest(t)
		s := testStore(db)
		w := worker{store: s, node: "a"}
		k := must(s.Add(ctx, keep.Keep{TitleKey: core.MovieKey(1)}, reason))
		j := keep.Job{KeepID: k.ID, Kind: keep.JobAdd}
		if parked {
			j.Status, j.WaitUntil, j.Park = keep.JobParked, keep.Passive, keep.ParkPermanent
		}
		j = must(s.AddJob(ctx, j))
		for range 2 {
			k = must(s.Update(ctx, must(s.Get(ctx, k.ID))))
		}
		j = must(s.Job(ctx, j.ID))
		// A released park waits on no deadline: it is due like a queued job.
		if j.Park != "" || j.Status == keep.JobParked && !j.WaitUntil.IsZero() || j.Status != keep.JobQueued && j.Status != keep.JobParked {
			t.Fatalf("parked %v: after two settings changes %+v, want a job due now", parked, j)
		}
		got := must(w.advance(ctx, j, claim, Result{}))
		var active int
		check(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_jobs WHERE keep_id=? AND status IN ('queued','running','waiting')`, k.ID).Scan(&active))
		if got.Status != keep.JobCancelled || active != 0 {
			t.Fatalf("parked %v: claim gave %v with %d active jobs, want cancelled and none", parked, got.Status, active)
		}
	}
}
