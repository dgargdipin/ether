package keep

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	hashA = "0123456789abcdef0123456789abcdef01234567"
	hashB = "89abcdef0123456789abcdef0123456789abcdef"
	hashC = "cccccccccccccccccccccccccccccccccccccccc"
	hashD = "dddddddddddddddddddddddddddddddddddddddd"
)

// runningJob keeps title n and claims its job for node "a" with a lease of
// 90 s on the test's database clock.
func runningJob(t *testing.T, s *Store, clock *testClock, n int64) Job {
	t.Helper()
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(n)}, owner))
	return must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Status: JobRunning, OwnerNode: "a", LeaseUntil: clock.db.Add(90 * time.Second)}))
}

func dispatchFor(j Job, account, hash string) Dispatch {
	return Dispatch{JobID: j.ID, KeepID: j.KeepID, TitleKey: j.TitleKey, Node: "a",
		ProviderID: "rd-1", ProviderKind: "realdebrid", AccountFP: account, CredentialFP: "cred-" + account,
		ContentKey: hash, ReleaseID: "rel", ReleaseName: "Film.2160p", ReleaseSize: 9, Purpose: "keep-new", CachedOnly: true,
		ClaimID: "claim-" + account + hash[:4], InstallID: "install-1"}
}

// BeginDispatch writes the row with the database time and its reading due
// 60 s later, and changes nothing on the job: the worker's renewal with the
// job it had before still succeeds.
func TestBeginDispatch(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	j := runningJob(t, s, clock, 1)
	d := dispatchFor(j, "acct", strings.ToUpper(hashA))
	d.Selection, d.Target, d.Private, d.Backup = `{"files":["e1.mkv"]}`, "S01E01", true, true
	got := must(s.BeginDispatch(ctx, d))
	if len(got.ID) != 32 || got.ContentKey != hashA || got.State != DispatchAuthorized || got.Charged || got.SelectCount != 0 || len(got.Selected) != 0 ||
		!got.AuthorizedAt.Equal(clock.db) || !got.ReadAt.Equal(clock.db.Add(DispatchReadAfter)) {
		t.Fatalf("dispatch %+v", got)
	}
	want := d
	want.ID, want.ContentKey, want.State, want.Selected = got.ID, hashA, DispatchAuthorized, []string{}
	want.AuthorizedAt, want.ReadAt, want.UpdatedAt = got.AuthorizedAt, got.ReadAt, got.UpdatedAt
	if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Fatalf("stored %+v\nwant   %+v", got, want)
	}
	after := must(s.Job(ctx, j.ID))
	if after.Revision != j.Revision || after.Adds != 0 {
		t.Fatalf("job changed: %+v", after)
	}
	j.LeaseUntil = clock.db.Add(2 * time.Minute)
	must(s.UpdateJob(ctx, j))
	var n int
	check(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_dispatches`).Scan(&n))
	if n != 1 {
		t.Fatalf("%d rows", n)
	}
}

// Each guard of BeginDispatch refuses on its own: one input changed from a
// dispatch that is accepted.
func TestBeginDispatchGuards(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, s *Store, db *sql.DB, clock *testClock, j Job, d *Dispatch)
		want   error
	}{
		{"accepted", func(*testing.T, *Store, *sql.DB, *testClock, Job, *Dispatch) {}, nil},
		{"another node", func(_ *testing.T, _ *Store, _ *sql.DB, _ *testClock, _ Job, d *Dispatch) { d.Node = "b" }, ErrStale},
		{"lease at its end", func(_ *testing.T, _ *Store, _ *sql.DB, c *testClock, _ Job, _ *Dispatch) {
			c.db = c.db.Add(90 * time.Second)
		}, ErrStale},
		{"lease a millisecond short of its end", func(_ *testing.T, _ *Store, _ *sql.DB, c *testClock, _ Job, _ *Dispatch) {
			c.db = c.db.Add(90*time.Second - time.Millisecond)
		}, nil},
		{"job not running", func(t *testing.T, _ *Store, db *sql.DB, _ *testClock, j Job, _ *Dispatch) {
			must(db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='queued',owner_node='',lease_until=0 WHERE id=?`, j.ID))
		}, ErrStale},
		{"settings changed", func(t *testing.T, s *Store, _ *sql.DB, _ *testClock, j Job, _ *Dispatch) {
			must(s.Update(t.Context(), must(s.Get(t.Context(), j.KeepID))))
		}, ErrStale},
		{"choice changed", func(t *testing.T, s *Store, _ *sql.DB, _ *testClock, j Job, _ *Dispatch) {
			h := must(s.PutHold(t.Context(), Hold{Protocol: "torrent", ContentKey: hashB}))
			b := must(s.Bindings(t.Context(), j.KeepID))[0]
			b.HoldID, b.BoundBy = h.ID, BoundByMatch
			check(t, s.Bind(t.Context(), b))
		}, ErrStale},
		{"another job's title", func(_ *testing.T, _ *Store, _ *sql.DB, _ *testClock, _ Job, d *Dispatch) { d.TitleKey++ }, ErrStale},
		{"unknown job", func(_ *testing.T, _ *Store, _ *sql.DB, _ *testClock, _ Job, d *Dispatch) { d.JobID += 100 }, ErrStale},
		{"unkept", func(t *testing.T, s *Store, _ *sql.DB, _ *testClock, j Job, _ *Dispatch) {
			must(s.RemoveReason(t.Context(), j.KeepID, owner))
		}, ErrStale},
		{"a newer leader", func(t *testing.T, _ *Store, db *sql.DB, _ *testClock, _ Job, d *Dispatch) {
			must(db.ExecContext(t.Context(), `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,2,'a',0)`))
			d.Epoch = 1
		}, ErrNotLeader},
		{"the current leader", func(t *testing.T, _ *Store, db *sql.DB, _ *testClock, _ Job, d *Dispatch) {
			must(db.ExecContext(t.Context(), `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,2,'a',0)`))
			d.Epoch = 2
		}, nil},
		{"short hash", func(_ *testing.T, _ *Store, _ *sql.DB, _ *testClock, _ Job, d *Dispatch) { d.ContentKey = hashA[:39] }, errInvalid},
		{"not hex", func(_ *testing.T, _ *Store, _ *sql.DB, _ *testClock, _ Job, d *Dispatch) {
			d.ContentKey = "z" + hashA[1:]
		}, errInvalid},
		{"no account", func(_ *testing.T, _ *Store, _ *sql.DB, _ *testClock, _ Job, d *Dispatch) { d.AccountFP = "" }, errInvalid},
		{"no claim", func(_ *testing.T, _ *Store, _ *sql.DB, _ *testClock, _ Job, d *Dispatch) { d.ClaimID = "" }, errInvalid},
		{"no installation", func(_ *testing.T, _ *Store, _ *sql.DB, _ *testClock, _ Job, d *Dispatch) { d.InstallID = "" }, errInvalid},
		{"no node", func(_ *testing.T, _ *Store, _ *sql.DB, _ *testClock, _ Job, d *Dispatch) { d.Node = "" }, errInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, clock := newTestStore(t)
			j := runningJob(t, s, clock, 1)
			d := dispatchFor(j, "acct", hashA)
			tc.change(t, s, db, clock, j, &d)
			_, err := s.BeginDispatch(t.Context(), d)
			switch {
			case tc.want == errInvalid:
				if err == nil || errors.Is(err, ErrStale) || errors.Is(err, ErrDispatchOpen) {
					t.Fatalf("got %v, want an invalid dispatch", err)
				}
			case !errors.Is(err, tc.want) || tc.want == nil && err != nil:
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			var n int
			check(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_dispatches`).Scan(&n))
			if (n == 1) != (tc.want == nil) {
				t.Fatalf("%d rows after %v", n, err)
			}
		})
	}
}

var errInvalid = errors.New("invalid dispatch")

// Leadership: an AsLeader view's epoch applies; epoch 0 passes only while
// no node leads; a negative epoch is refused.
func TestBeginDispatchLeadership(t *testing.T) {
	for _, tc := range []struct {
		name   string
		leader string // the cluster_leader node at epoch 2, "" for none
		view   func(*Store) *Store
		epoch  int64
		want   error
	}{
		{"solo, epoch 0", "", nil, 0, nil},
		{"solo, negative epoch", "", nil, -1, errInvalid},
		{"a leader, epoch 0", "a", nil, 0, ErrNotLeader},
		{"another node leads, epoch 0", "b", nil, 0, ErrNotLeader},
		{"a leader, its epoch", "a", nil, 2, nil},
		{"a view of the current epoch", "a", func(s *Store) *Store { return s.AsLeader("a", 2) }, 0, nil},
		{"a view of the current epoch, the same epoch given", "a", func(s *Store) *Store { return s.AsLeader("a", 2) }, 2, nil},
		{"a view of the current epoch, another epoch given", "a", func(s *Store) *Store { return s.AsLeader("a", 2) }, 1, ErrNotLeader},
		{"a view of an old epoch", "a", func(s *Store) *Store { return s.AsLeader("a", 1) }, 0, ErrNotLeader},
		{"a view of another node", "a", func(s *Store) *Store { return s.AsLeader("b", 2) }, 0, ErrNotLeader},
		{"another node leads, its epoch", "b", nil, 2, ErrNotLeader},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, clock := newTestStore(t)
			j := runningJob(t, s, clock, 1)
			if tc.leader != "" {
				must(db.ExecContext(t.Context(), `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,2,?,0)`, tc.leader))
			}
			if tc.view != nil {
				s = tc.view(s)
			}
			d := dispatchFor(j, "acct", hashA)
			d.Epoch = tc.epoch
			got, err := s.BeginDispatch(t.Context(), d)
			switch {
			case tc.want == errInvalid:
				if err == nil || errors.Is(err, ErrNotLeader) {
					t.Fatalf("got %v, want an invalid dispatch", err)
				}
			case !errors.Is(err, tc.want) || tc.want == nil && err != nil:
				t.Fatalf("got %v, want %v", err, tc.want)
			case err == nil && tc.view != nil && got.Epoch != 2:
				t.Fatalf("stored epoch %d", got.Epoch)
			}
		})
	}
}

// An add is checked after its last wait: on another add of the same
// content, or on the leadership row another writer holds. When its lease
// ended meanwhile it is refused and leaves no row; otherwise it carries the
// database time after the wait.
func TestDispatchLeaseEndsWhileBlocked(t *testing.T) {
	for _, tc := range []struct {
		name   string
		leader bool          // wait on the leadership row, not on the insert
		after  time.Duration // database time when the other writer ends
		want   error
	}{
		{"insert, lease ended", false, 90 * time.Second, ErrStale},
		{"insert, lease left", false, 30 * time.Second, nil},
		{"leader row, lease ended", true, 90 * time.Second, ErrStale},
		{"leader row, lease left", true, 30 * time.Second, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			if store.DialectOf(db) != store.Postgres {
				t.Skip("PostgreSQL: SQLite serializes writers before the insert")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			var mu sync.Mutex
			now := testEpoch
			s := NewStore(db, func() time.Time { return testEpoch })
			s.SetDatabaseClock(func(context.Context) (time.Time, error) { mu.Lock(); defer mu.Unlock(); return now, nil })
			clock := &testClock{t: testEpoch, db: testEpoch}
			one, two := runningJob(t, s, clock, 1), runningJob(t, s, clock, 2)
			d := dispatchFor(two, "acct", hashA)
			first := must(db.BeginTx(ctx, nil))
			defer first.Rollback()
			if tc.leader {
				must(db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,2,'a',0)`))
				must(first.ExecContext(ctx, `SELECT 1 FROM cluster_leader WHERE id=1 FOR UPDATE`))
				d.Epoch = 2
			} else {
				must(s.WithTx(first).BeginDispatch(ctx, dispatchFor(one, "acct", hashA)))
			}
			second := must(db.BeginTx(ctx, nil))
			defer second.Rollback()
			var pid int
			check(t, second.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
			type result struct {
				d   Dispatch
				err error
			}
			done := make(chan result, 1)
			go func() {
				d, err := s.WithTx(second).BeginDispatch(ctx, d)
				done <- result{d, err}
			}()
			for waiting := false; !waiting; {
				check(t, first.QueryRowContext(ctx, "SELECT pg_backend_pid() = ANY(pg_blocking_pids(CAST(? AS INTEGER)))", pid).Scan(&waiting))
			}
			mu.Lock()
			now = testEpoch.Add(tc.after)
			mu.Unlock()
			check(t, first.Rollback())
			got := <-done
			if !errors.Is(got.err, tc.want) || tc.want == nil && got.err != nil {
				t.Fatalf("got %v, want %v", got.err, tc.want)
			}
			if got.err == nil {
				check(t, second.Commit())
			} else {
				check(t, second.Rollback())
			}
			var rows int
			check(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_dispatches`).Scan(&rows))
			if rows != map[bool]int{true: 0, false: 1}[tc.want != nil] {
				t.Fatalf("%d rows left", rows)
			}
			if tc.want == nil && (!got.d.AuthorizedAt.Equal(testEpoch.Add(tc.after)) || !got.d.ReadAt.Equal(testEpoch.Add(tc.after+60*time.Second))) {
				t.Fatalf("stamped %v, read at %v", got.d.AuthorizedAt, got.d.ReadAt)
			}
		})
	}
}

// One open add per account and content: another selection of the same
// content is refused too, whatever the case of the hash; another account
// or another content is not (for another title: one title has one open add,
// TestReconcileTitleAddGate).
func TestOneOpenDispatch(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	j := runningJob(t, s, clock, 1)
	other := runningJob(t, s, clock, 2)
	third := runningJob(t, s, clock, 3)
	must(s.BeginDispatch(ctx, dispatchFor(j, "acct", hashA)))
	for _, tc := range []struct {
		name string
		d    Dispatch
		want error
	}{
		{"same content, other selection", func() Dispatch { d := dispatchFor(j, "acct", hashA); d.Selection = `{"files":["e2.mkv"]}`; return d }(), ErrDispatchOpen},
		{"same content, other job", dispatchFor(other, "acct", hashA), ErrDispatchOpen},
		{"same content, upper case", dispatchFor(other, "acct", strings.ToUpper(hashA)), ErrDispatchOpen},
		{"same content, other account", dispatchFor(other, "acct2", hashA), nil},
		{"other content, same account", dispatchFor(third, "acct", hashB), nil},
	} {
		if _, err := s.BeginDispatch(ctx, tc.d); !errors.Is(err, tc.want) || tc.want == nil && err != nil {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
}

// A job's sends are its charged adds plus its open uncharged dispatches:
// with nine counted one more may begin, with ten none. Counted first: below
// the limit, a job with an open add of other content is refused by the
// title's gate instead (ErrTitleAddOpen).
func TestDispatchReservesASend(t *testing.T) {
	for _, tc := range []struct {
		name          string
		adds          int
		open, charged int // the job's open dispatches, and how many of them are charged
		otherJobsOpen int
		staleTitle    bool // the open rows' title copy is stale, as after a title re-key (the keep stays)
		want          error
		afterwards    error // a further dispatch once this one is open
	}{
		{name: "nine adds", adds: 9, want: nil, afterwards: ErrSendsSpent},
		{name: "ten adds", adds: 10, want: ErrSendsSpent},
		{name: "eight adds, one open", adds: 8, open: 1, want: ErrTitleAddOpen},
		{name: "nine adds, one open", adds: 9, open: 1, want: ErrSendsSpent},
		{name: "nine adds, one open and charged", adds: 9, open: 1, charged: 1, want: ErrTitleAddOpen},
		{name: "nine adds, other jobs open", adds: 9, otherJobsOpen: 3, want: nil, afterwards: ErrSendsSpent},
		{name: "nine adds, one open under an old title key", adds: 9, open: 1, staleTitle: true, want: ErrSendsSpent},
		{name: "eight adds, one open under an old title key", adds: 8, open: 1, staleTitle: true, want: ErrTitleAddOpen},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, clock := newTestStore(t)
			ctx := t.Context()
			j := runningJob(t, s, clock, 1)
			must(db.ExecContext(ctx, `UPDATE keep_jobs SET adds=? WHERE id=?`, tc.adds, j.ID))
			hash := func(i int) string { return fmt.Sprintf("%040x", i+1) }
			for i := range tc.open {
				d := must(s.BeginDispatch(ctx, dispatchFor(j, "acct", hash(i))))
				if i < tc.charged {
					must(db.ExecContext(ctx, `UPDATE keep_dispatches SET charged=1 WHERE dispatch_id=?`, d.ID))
				}
			}
			if tc.staleTitle {
				must(db.ExecContext(ctx, `UPDATE keep_dispatches SET title_key=title_key+1 WHERE job_id=?`, j.ID))
			}
			for i := range tc.otherJobsOpen {
				o := runningJob(t, s, clock, int64(10+i))
				must(s.BeginDispatch(ctx, dispatchFor(o, "acct", hash(20+i))))
			}
			if _, err := s.BeginDispatch(ctx, dispatchFor(j, "acct", hash(10))); !errors.Is(err, tc.want) || tc.want == nil && err != nil {
				t.Fatalf("begin: %v, want %v", err, tc.want)
			}
			if tc.want == nil {
				if _, err := s.BeginDispatch(ctx, dispatchFor(j, "acct", hash(11))); !errors.Is(err, tc.afterwards) {
					t.Fatalf("a further dispatch: %v, want %v", err, tc.afterwards)
				}
			}
		})
	}
}

// Two adds of one content to one account, for two jobs at once: exactly
// one is recorded. On PostgreSQL the second waits on the first's
// uncommitted row and is refused when it commits, or wins when it rolls
// back; SQLite serializes them.
func TestConcurrentDispatchOneWins(t *testing.T) {
	for _, commit := range []bool{true, false} {
		t.Run(fmt.Sprintf("first commits %v", commit), func(t *testing.T) {
			s, db, clock := newTestStore(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			one, two := runningJob(t, s, clock, 1), runningJob(t, s, clock, 2)
			first := must(db.BeginTx(ctx, nil))
			defer first.Rollback()
			must(s.WithTx(first).BeginDispatch(ctx, dispatchFor(one, "acct", hashA)))
			var err error
			if store.DialectOf(db) == store.Postgres {
				second := must(db.BeginTx(ctx, nil))
				defer second.Rollback()
				var pid int
				check(t, second.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
				done := make(chan error, 1)
				go func() {
					_, err := s.WithTx(second).BeginDispatch(ctx, dispatchFor(two, "acct", hashA))
					if err == nil {
						err = second.Commit()
					}
					done <- err
				}()
				for waiting := false; !waiting; {
					check(t, first.QueryRowContext(ctx, "SELECT pg_backend_pid() = ANY(pg_blocking_pids(CAST(? AS INTEGER)))", pid).Scan(&waiting))
				}
				if commit {
					check(t, first.Commit())
				} else {
					check(t, first.Rollback())
				}
				err = <-done
			} else {
				if commit {
					check(t, first.Commit())
				} else {
					check(t, first.Rollback())
				}
				_, err = s.BeginDispatch(ctx, dispatchFor(two, "acct", hashA))
			}
			if commit != errors.Is(err, ErrDispatchOpen) || !commit && err != nil {
				t.Fatalf("second: %v", err)
			}
			var jobs []int64
			rows := must(db.QueryContext(ctx, `SELECT job_id FROM keep_dispatches`))
			defer rows.Close()
			for rows.Next() {
				var id int64
				check(t, rows.Scan(&id))
				jobs = append(jobs, id)
			}
			check(t, rows.Err())
			want := []int64{two.ID}
			if commit {
				want = []int64{one.ID}
			}
			if !slices.Equal(jobs, want) {
				t.Fatalf("rows for jobs %v, want %v", jobs, want)
			}
		})
	}
}

// BindSelection records the item and the exact file IDs by dispatch ID,
// also after an Unkeep; the item never changes and at most two selections
// are recorded.
func TestBindSelection(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	j := runningJob(t, s, clock, 1)
	d := must(s.BeginDispatch(ctx, dispatchFor(j, "acct", hashA)))
	must(s.RemoveReason(ctx, j.KeepID, owner))
	clock.db = clock.db.Add(time.Second)
	got := must(s.BindSelection(ctx, d.ID, "ITEM1", []string{"3", "1"}))
	if got.ItemID != "ITEM1" || !slices.Equal(got.Selected, []string{"3", "1"}) || got.SelectCount != 1 || got.State != DispatchSelecting || !got.UpdatedAt.Equal(clock.db) || !got.AuthorizedAt.Equal(d.AuthorizedAt) {
		t.Fatalf("first selection %+v", got)
	}
	if _, err := s.BindSelection(ctx, d.ID, "ITEM2", []string{"1"}); !errors.Is(err, ErrStale) {
		t.Fatalf("another item: %v", err)
	}
	if got = must(s.BindSelection(ctx, d.ID, "ITEM1", []string{"1"})); got.SelectCount != 2 || !slices.Equal(got.Selected, []string{"1"}) {
		t.Fatalf("second selection %+v", got)
	}
	if _, err := s.BindSelection(ctx, d.ID, "ITEM1", []string{"1"}); !errors.Is(err, ErrSelectionsSpent) {
		t.Fatalf("third selection: %v", err)
	}
	q := must(s.BeginDispatch(ctx, dispatchFor(runningJob(t, s, clock, 2), "acct", hashB)))
	must(db.ExecContext(ctx, `UPDATE keep_dispatches SET queue_id='Q1' WHERE dispatch_id=?`, q.ID))
	if _, err := s.BindSelection(ctx, q.ID, "ITEM1", []string{"1"}); !errors.Is(err, ErrStale) {
		t.Fatalf("a queued dispatch: %v", err)
	}
	if _, err := s.BindSelection(ctx, "unknown", "ITEM1", []string{"1"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown dispatch: %v", err)
	}
	for _, bad := range [][]string{nil, {""}, {"1", ""}} {
		if _, err := s.BindSelection(ctx, d.ID, "ITEM1", bad); err == nil {
			t.Fatalf("accepted files %q", bad)
		}
	}
	if _, err := s.BindSelection(ctx, d.ID, "", []string{"1"}); err == nil {
		t.Fatal("accepted an empty item")
	}
}

// ItemProtected matches by account, as Keep read it through any of its
// providers, by the claims credential, or for any account when the
// provider is no longer configured; the caller's own add does not protect
// its item; item and queue IDs are separate.
func TestItemProtected(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	j := runningJob(t, s, clock, 1)
	d := must(s.BeginDispatch(ctx, dispatchFor(j, "acct", hashA)))
	must(s.BindSelection(ctx, d.ID, "DITEM", []string{"1"}))
	q := dispatchFor(runningJob(t, s, clock, 3), "tbacct", hashC)
	q.ProviderID, q.CredentialFP = "tb-1", "cred-tb"
	q = must(s.BeginDispatch(ctx, q))
	must(db.ExecContext(ctx, `UPDATE keep_dispatches SET queue_id='Q7' WHERE dispatch_id=?`, q.ID))
	for _, r := range [][2]string{{"rd-1", "acct"}, {"rd-2", "acct"}, {"ad-1", "adacct"}, {"tb-1", "tbacct"}} {
		must(db.ExecContext(ctx, `INSERT INTO keep_account_reads(provider_id,account_fp,updated_at) VALUES(?,?,0)`, r[0], r[1]))
	}
	bound := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(2)}, owner))
	routed := func(hash, provider, item string, bind bool) {
		h := must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: hash}))
		check(t, s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: provider, AccountFP: "adacct", ItemID: item, Origin: OriginMatched, Status: RoutePresent}))
		if bind {
			b := must(s.Bindings(ctx, bound.ID))[0]
			b.HoldID, b.BoundBy = h.ID, BoundByMatch
			check(t, s.Bind(ctx, b))
		}
	}
	routed(hashB, "ad-old", "RITEM", true) // its provider was removed since
	routed(hashD, "ad-1", "R2", false)
	must(db.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key,hold_id) SELECT ?,?,id FROM keep_holds WHERE content_key=?`, bound.ID, int64(core.MovieKey(9)), hashD))
	routed("ffffffffffffffffffffffffffffffffffffffff", "ad-1", "LOOSE", false)
	configured := []string{"rd-1", "rd-2", "ad-1", "tb-1"}
	on := func(provider, credential string) ItemRef {
		return ItemRef{ProviderID: provider, CredentialFP: credential, OnAccount: []string{provider}, Configured: configured}
	}
	with := func(r ItemRef, f func(*ItemRef)) ItemRef { f(&r); return r }
	for _, tc := range []struct {
		name string
		ref  ItemRef
		want bool
	}{
		{"dispatch item, same provider", with(on("rd-1", "cred-x"), func(r *ItemRef) { r.ItemID = "DITEM" }), true},
		{"dispatch item, another key on the account", with(on("rd-2", "cred-2"), func(r *ItemRef) { r.ItemID = "DITEM" }), true},
		{"dispatch item, by credential alone", with(on("rd-9", "cred-acct"), func(r *ItemRef) { r.ItemID = "DITEM" }), true},
		{"dispatch item, another account", with(on("ad-1", "cred-ad"), func(r *ItemRef) { r.ItemID = "DITEM" }), false},
		{"dispatch item, the caller's own add", with(on("rd-1", "cred-acct"), func(r *ItemRef) { r.ItemID, r.ClaimID = "DITEM", d.ClaimID }), false},
		{"dispatch content, the caller's own add", with(on("rd-1", "cred-acct"), func(r *ItemRef) { r.InfoHash, r.ClaimID = hashA, d.ClaimID }), false},
		{"dispatch item, another add", with(on("rd-1", "cred-acct"), func(r *ItemRef) { r.ItemID, r.ClaimID = "DITEM", "other" }), true},
		{"dispatch content, upper case", with(on("rd-2", "cred-2"), func(r *ItemRef) { r.InfoHash, r.ItemID = strings.ToUpper(hashA), "NEW" }), true},
		{"dispatch content, another account", with(on("ad-1", "cred-ad"), func(r *ItemRef) { r.InfoHash = hashA }), false},
		{"dispatch queue entry", with(on("tb-1", "cred-tb"), func(r *ItemRef) { r.QueueID = "Q7" }), true},
		{"queue entry asked as an item", with(on("tb-1", "cred-tb"), func(r *ItemRef) { r.ItemID = "Q7" }), false},
		{"dispatch item asked as a queue entry", with(on("rd-1", "cred-acct"), func(r *ItemRef) { r.QueueID = "DITEM" }), false},
		{"route of a removed provider, its account", with(on("ad-1", "cred-ad"), func(r *ItemRef) { r.ItemID = "RITEM" }), true},
		{"route of a removed provider, any account", with(on("rd-1", "cred-acct"), func(r *ItemRef) { r.ItemID = "RITEM" }), true},
		{"route of a removed provider, by content", with(on("rd-1", "cred-acct"), func(r *ItemRef) { r.InfoHash = hashB }), true},
		{"route of a removed provider, nothing configured", with(on("rd-1", "cred-acct"), func(r *ItemRef) { r.ItemID, r.Configured = "RITEM", []string{} }), true},
		{"bound route, its provider", with(on("ad-1", "cred-ad"), func(r *ItemRef) { r.ItemID = "R2" }), true},
		{"bound route, by content", with(on("ad-1", "cred-ad"), func(r *ItemRef) { r.InfoHash = hashD }), true},
		{"bound route, another account", with(on("rd-1", "cred-acct"), func(r *ItemRef) { r.ItemID = "R2" }), false},
		{"bound route, another account, configuration unknown", with(on("rd-1", "cred-acct"), func(r *ItemRef) { r.ItemID, r.Configured = "R2", nil }), true},
		{"bound route, another key on its account", with(ItemRef{ProviderID: "rd-1", OnAccount: []string{"rd-1", "ad-1"}, Configured: configured}, func(r *ItemRef) { r.ItemID = "R2" }), true},
		{"unbound route", with(on("ad-1", "cred-ad"), func(r *ItemRef) { r.ItemID, r.InfoHash = "LOOSE", "ffffffffffffffffffffffffffffffffffffffff" }), false},
		{"nothing", with(on("rd-1", "cred-acct"), func(r *ItemRef) {
			r.ItemID, r.QueueID, r.InfoHash = "NONE", "NONE", "1111111111111111111111111111111111111111"
		}), false},
	} {
		if got, err := s.ItemProtected(ctx, tc.ref); err != nil || got != tc.want {
			t.Errorf("%s: %v %v, want %v", tc.name, got, err, tc.want)
		}
	}
	for _, bad := range []ItemRef{{ItemID: "DITEM"}, {ProviderID: "rd-1", OnAccount: []string{""}, ItemID: "DITEM"}, {ProviderID: "rd-1"}} {
		if _, err := s.ItemProtected(ctx, bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	// Every error is the caller's: a cancelled read is not "not protected".
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.ItemProtected(cancelled, with(on("rd-1", "cred-acct"), func(r *ItemRef) { r.ItemID = "NONE" })); err == nil {
		t.Error("a cancelled read answered")
	}
}

// The due reading pages through open dispatches whose reading is due,
// earliest first and by ID on a tie, and stops at the first one ahead.
func TestDueDispatches(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	var want []string
	for i := range 7 {
		j := runningJob(t, s, clock, int64(i+1))
		d := must(s.BeginDispatch(ctx, dispatchFor(j, "acct", fmt.Sprintf("%040x", i+1))))
		// Deadlines: 0, 0, 0, +1 ms, +1 ms, ahead, an hour ahead.
		switch {
		case i == 3 || i == 4:
			must(db.ExecContext(ctx, `UPDATE keep_dispatches SET read_at=read_at+1 WHERE dispatch_id=?`, d.ID))
		case i == 5:
			must(db.ExecContext(ctx, `UPDATE keep_dispatches SET read_at=read_at+10 WHERE dispatch_id=?`, d.ID))
		case i == 6:
			must(db.ExecContext(ctx, `UPDATE keep_dispatches SET read_at=read_at+3600000 WHERE dispatch_id=?`, d.ID))
			// Every open row has a reading due.
			if _, err := db.ExecContext(ctx, `UPDATE keep_dispatches SET read_at=NULL WHERE dispatch_id=?`, d.ID); err == nil {
				t.Fatal("an open dispatch without a reading deadline")
			}
		}
		if i < 5 {
			want = append(want, d.ID)
		}
	}
	clock.db = clock.db.Add(DispatchReadAfter + time.Millisecond)
	for _, size := range []int{1, 2, 3, 64} {
		var got []string
		var after DueCursor
		for range 10 {
			page, next, err := s.DueDispatches(ctx, after, size)
			check(t, err)
			for _, d := range page {
				got = append(got, d.ID)
			}
			if len(page) < size {
				break
			}
			after = next
		}
		if !slices.Equal(got, want) {
			t.Errorf("pages of %d: %v, want %v", size, got, want)
		}
	}
	clock.db = clock.db.Add(-2 * time.Millisecond)
	if page, _, err := s.DueDispatches(ctx, DueCursor{}, 64); err != nil || len(page) != 0 {
		t.Fatalf("before any deadline: %v %v", page, err)
	}
}

// A backup holds the open dispatches: a logical export and import gives the
// same rows on a new database.
func TestDispatchBackupRoundTrip(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	j := runningJob(t, s, clock, 1)
	d := must(s.BeginDispatch(ctx, dispatchFor(j, "acct", hashA)))
	must(s.BindSelection(ctx, d.ID, "ITEM", []string{"2", "1"}))
	var buf bytes.Buffer
	check(t, store.ExportLogical(ctx, db, &buf))
	restored := store.OpenTest(t)
	check(t, store.ImportLogical(ctx, restored, &buf))
	dump := func(db *sql.DB) []Dispatch {
		rows := must(db.QueryContext(ctx, `SELECT `+dispatchColumns+` FROM keep_dispatches ORDER BY id`))
		defer rows.Close()
		var out []Dispatch
		for rows.Next() {
			out = append(out, must(scanDispatch(rows)))
		}
		check(t, rows.Err())
		return out
	}
	before, after := dump(db), dump(restored)
	if len(before) != 1 || fmt.Sprintf("%+v", before) != fmt.Sprintf("%+v", after) {
		t.Fatalf("restored %+v\nwant %+v", after, before)
	}
	// The restored row still holds its key.
	clock2 := &testClock{t: clock.t, db: clock.db}
	r := clock2.store(restored)
	j2 := runningJob(t, r, clock2, 2)
	if _, err := r.BeginDispatch(ctx, dispatchFor(j2, "acct", hashA)); !errors.Is(err, ErrDispatchOpen) {
		t.Fatalf("restored key: %v", err)
	}
}

// ItemProtected, the reservation count and the due reading read their
// indexes on tables of many open dispatches, routes, holds and bindings,
// with hundreds of routes sharing one item ID, on SQLite and PostgreSQL,
// under custom and generic plans. No table or alias is scanned.
func TestDispatchPlans(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	pg := store.DialectOf(db) == store.Postgres
	j := runningJob(t, s, clock, 1)
	d := must(s.BeginDispatch(ctx, dispatchFor(j, "acct", hashA)))
	must(s.BindSelection(ctx, d.ID, "ITEM", []string{"1"}))
	h := must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: hashB}))
	check(t, s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "rd-1", AccountFP: "acct", ItemID: "R0", Origin: OriginMatched, Status: RoutePresent}))
	must(db.ExecContext(ctx, `INSERT INTO keep_account_reads(provider_id,account_fp,updated_at) VALUES('rd-1','acct',0),('rd-2','acct',0)`))
	// Double the tables to about 16,000 rows each, every copy its own
	// content, item, account and job.
	for i := range 14 {
		x, shift := "'-"+fmt.Sprint(i)+"'", fmt.Sprint(1<<i)
		must(db.ExecContext(ctx, `INSERT INTO keep_dispatches(`+dispatchColumns+`)
 SELECT dispatch_id||`+x+`,provider_id,provider_kind,account_fp||`+x+`,credential_fp||`+x+`,content_key||`+x+`,selection,release_id,release_name,release_size,private,target,purpose,cached_only,backup,job_id+`+shift+`,keep_id+`+shift+`,title_key+`+shift+`,claim_id,install_id,node,epoch,state,charged,item_kind,item_id||`+x+`,item_id||`+x+`,selected,select_count,authorized_at,read_at+1,updated_at FROM keep_dispatches`))
		must(db.ExecContext(ctx, `INSERT INTO keep_holds(release_id,protocol,content_key,created_at) SELECT release_id,protocol,content_key||`+x+`,created_at FROM keep_holds`))
		must(db.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,origin,status,updated_at)
 SELECT h.id,r.provider_id,r.account_fp||`+x+`,r.item_id||`+x+`,r.origin,r.status,r.updated_at FROM keep_routes r JOIN keep_holds o ON o.id=r.hold_id JOIN keep_holds h ON h.content_key=o.content_key||`+x+``))
		must(db.ExecContext(ctx, `INSERT INTO keep_account_reads(provider_id,account_fp,updated_at) SELECT provider_id||`+x+`,account_fp||`+x+`,0 FROM keep_account_reads`))
	}
	// Bind every other hold, and give 256 holds a route to one shared item.
	must(db.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key,hold_id) SELECT ?,10000000+id,id FROM keep_holds WHERE id%2=0`, j.KeepID))
	must(db.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,origin,status,updated_at)
 SELECT id,'rd-9','old'||id,'SHARED','matched','gone',0 FROM keep_holds WHERE id%64=1`))
	// A long job history on the one keep (one finished job per binding): the
	// title's open adds are read from the keep's open adds, not its jobs.
	must(db.ExecContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,created_at,updated_at)
 SELECT keep_id,title_key,1,1,'add','done',0,0 FROM keep_bindings WHERE keep_id=? AND title_key<>?`, j.KeepID, j.TitleKey))
	for _, table := range []string{"keep_dispatches", "keep_routes", "keep_holds", "keep_bindings", "keep_account_reads", "keep_jobs"} {
		must(db.ExecContext(ctx, "ANALYZE "+table))
	}
	ref := ItemRef{ClaimID: "other", ProviderID: "rd-2", CredentialFP: "cred-acct", InfoHash: hashA, ItemID: "SHARED", QueueID: "ITEM",
		OnAccount: []string{"rd-2", "rd-1"}, Configured: []string{"rd-1", "rd-2"}}
	refQuery, refArgs := itemProtectedSQL(ref)
	unknown := ref
	unknown.Configured = nil
	unknownQuery, unknownArgs := itemProtectedSQL(unknown)
	noHash := ref
	noHash.InfoHash = ""
	noHashQuery, noHashArgs := itemProtectedSQL(noHash)
	protectedIndexes := "keep_dispatches_item&keep_dispatches_queue&keep_routes_by_item&keep_bindings_hold"
	plans := []planRow{
		{"item protected", protectedIndexes, refQuery, refArgs},
		{"item protected, configuration unknown", protectedIndexes, unknownQuery, unknownArgs},
		{"item protected, no hash", protectedIndexes + "&keep_jobs_adopting", noHashQuery, noHashArgs},
		{"reserved sends", "keep_dispatches_job", reservedSQL, []any{j.ID}},
		{"due, first", "keep_dispatches_read", dispatchDueFirst + limit(64), nil},
		{"title's open adds", "keep_dispatches_keep", titleDispatchesSQL, []any{j.KeepID, j.TitleKey}},
	}
	if pg {
		plans = append(plans, planRow{"due, next", "keep_dispatches_read", dispatchDueNext + limit(64), []any{0, 5}})
	} else {
		plans = append(plans, planRow{"due, same deadline", "keep_dispatches_read", dispatchDueSame + limit(64), []any{0, 5}},
			planRow{"due, later", "keep_dispatches_read", dispatchDueLater + limit(64), []any{0}})
	}
	scanned := regexp.MustCompile(`(?m)(Seq Scan on \w+(?: \w+)?|\bSCAN \w+)`)
	for _, q := range plans {
		modes := map[string]string{"custom": explain(t, db, q.query, q.args)}
		if pg {
			modes["generic"] = genericPlan(t, db, q.query)
		}
		for mode, plan := range modes {
			t.Logf("%s (%s):\n%s", q.name, mode, plan)
			ok := false
			for _, alt := range strings.Split(q.index, "|") {
				all := true
				for _, index := range strings.Split(alt, "&") {
					all = all && strings.Contains(plan, index)
				}
				ok = ok || all
			}
			var scans []string
			for _, m := range scanned.FindAllString(plan, -1) {
				// The first page walks the deadline index from its start,
				// in order; the page size stops the walk.
				walk := q.name == "due, first" && strings.Contains(plan, m+" USING INDEX keep_dispatches_read")
				// Without a hash, EXISTS stops at the first entry in the partial index.
				if q.name == "item protected, no hash" && m == "SCAN keep_jobs" && strings.Contains(plan, m+" USING COVERING INDEX keep_jobs_adopting") {
					continue
				}
				if m != "SCAN CONSTANT" && !walk {
					scans = append(scans, m)
				}
			}
			sorts := strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "Sort")
			if !ok || len(scans) > 0 || sorts {
				t.Errorf("%s (%s) does not read %s alone, in order (scans %v):\n%s", q.name, mode, q.index, scans, plan)
			}
		}
	}
}

// countingClock is the test's database clock, counting its reads.
type countingClock struct {
	c  *testClock
	mu sync.Mutex
	n  int
}

func (k *countingClock) database(ctx context.Context) (time.Time, error) {
	k.mu.Lock()
	k.n++
	k.mu.Unlock()
	return k.c.database(ctx)
}

func (k *countingClock) reset() { k.mu.Lock(); k.n = 0; k.mu.Unlock() }

func (k *countingClock) reads() int { k.mu.Lock(); defer k.mu.Unlock(); return k.n }

// dispatchRow reads a dispatch through q, which may be the caller's open
// transaction.
func dispatchRow(t *testing.T, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) Dispatch {
	t.Helper()
	return must(scanDispatch(q.QueryRowContext(t.Context(), `SELECT `+dispatchColumns+` FROM keep_dispatches WHERE dispatch_id=?`, id)))
}

// The rule for every durable gate written right before Keep sends to a
// provider (BeginDispatch before an add, BindSelection before a file
// selection): the store view's own leadership fences it the same way. An
// AsLeader view passes only while its node holds its epoch; a plain view
// (epoch 0) passes only while no node leads. A step-down leaves the row at
// its epoch with no node: that leads nobody, not a view with no node. A refused gate leaves nothing:
// BeginDispatch's row goes with its transaction (its insert comes before
// the fence, in the lock order), and BindSelection changes nothing even
// inside the refused transaction before it rolls back. BindSelection runs
// after an Unkeep: it does not need the title kept.
func TestDispatchGatesLeaderFence(t *testing.T) {
	gates := []string{"BeginDispatch", "BindSelection"}
	for _, tc := range []struct {
		name   string
		leader string // the cluster_leader node at epoch 2, "" for none
		down   bool   // the row stays at epoch 2 with no node (a step-down)
		view   func(*Store) *Store
		want   error
	}{
		{"no leader, plain view", "", false, nil, nil},
		{"a leader, plain view", "a", false, nil, ErrNotLeader},
		{"another node leads, plain view", "b", false, nil, ErrNotLeader},
		{"the current epoch", "a", false, func(s *Store) *Store { return s.AsLeader("a", 2) }, nil},
		{"an old epoch", "a", false, func(s *Store) *Store { return s.AsLeader("a", 1) }, ErrNotLeader},
		{"a later epoch", "a", false, func(s *Store) *Store { return s.AsLeader("a", 3) }, ErrNotLeader},
		{"another node at the current epoch", "b", false, func(s *Store) *Store { return s.AsLeader("a", 2) }, ErrNotLeader},
		{"no leader, an AsLeader view", "", false, func(s *Store) *Store { return s.AsLeader("a", 2) }, ErrNotLeader},
		{"stepped down, plain view", "", true, nil, ErrNotLeader},
		{"stepped down, a view with no node", "", true, func(s *Store) *Store { return s.AsLeader("", 2) }, ErrNotLeader},
		{"stepped down, the old leader's view", "", true, func(s *Store) *Store { return s.AsLeader("a", 2) }, ErrNotLeader},
		{"a leader, a view with no node", "a", false, func(s *Store) *Store { return s.AsLeader("", 2) }, ErrNotLeader},
	} {
		for _, gate := range gates {
			t.Run(gate+"/"+tc.name, func(t *testing.T) {
				s, db, clock := newTestStore(t)
				ctx := t.Context()
				j := runningJob(t, s, clock, 1)
				var begun Dispatch
				if gate == "BindSelection" {
					begun = must(s.BeginDispatch(ctx, dispatchFor(j, "acct", hashA)))
					must(s.RemoveReason(ctx, j.KeepID, owner))
				}
				if tc.leader != "" || tc.down {
					must(db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,2,?,0)`, tc.leader))
				}
				v := s
				if tc.view != nil {
					v = tc.view(s)
				}
				clock.db = clock.db.Add(time.Second)
				if gate == "BeginDispatch" {
					_, err := v.BeginDispatch(ctx, dispatchFor(j, "acct", hashA))
					if !errors.Is(err, tc.want) || tc.want == nil && err != nil {
						t.Fatalf("got %v, want %v", err, tc.want)
					}
					var rows int
					check(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_dispatches`).Scan(&rows))
					if rows != map[bool]int{true: 1, false: 0}[tc.want == nil] {
						t.Fatalf("%d rows after %v", rows, err)
					}
					return
				}
				tx := must(db.BeginTx(ctx, nil))
				defer tx.Rollback()
				_, err := v.WithTx(tx).BindSelection(ctx, begun.ID, "ITEM1", []string{"1"})
				if !errors.Is(err, tc.want) || tc.want == nil && err != nil {
					t.Fatalf("got %v, want %v", err, tc.want)
				}
				got := dispatchRow(t, tx, begun.ID)
				if tc.want == nil && (got.SelectCount != 1 || got.ItemID != "ITEM1" || got.State != DispatchSelecting || !got.UpdatedAt.Equal(clock.db)) ||
					tc.want != nil && fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", begun) {
					t.Fatalf("row %+v after %v\nbegun %+v", got, err, begun)
				}
			})
		}
	}
}

// A leader deposed after BeginDispatch records no selection: through the
// view of the epoch the add began under, BindSelection is refused before
// it reads the database time, and the row is unchanged inside the refused
// transaction itself. The successor's view records it, whatever epoch the
// row was begun under, on the same node or another.
func TestBindSelectionDeposedLeader(t *testing.T) {
	for _, next := range []string{"a", "b"} {
		t.Run("successor "+next, func(t *testing.T) {
			s, db, clock := newTestStore(t)
			ctx := t.Context()
			reads := &countingClock{c: clock}
			s.SetDatabaseClock(reads.database)
			j := runningJob(t, s, clock, 1)
			must(db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,1,'a',0)`))
			old := s.AsLeader("a", 1)
			d := must(old.BeginDispatch(ctx, dispatchFor(j, "acct", hashA)))
			if d.Epoch != 1 {
				t.Fatalf("begun under epoch %d", d.Epoch)
			}
			must(db.ExecContext(ctx, `UPDATE cluster_leader SET epoch=2,node_id=? WHERE id=1`, next))
			clock.db = clock.db.Add(time.Second)
			tx := must(db.BeginTx(ctx, nil))
			defer tx.Rollback()
			reads.reset()
			if _, err := old.WithTx(tx).BindSelection(ctx, d.ID, "ITEM1", []string{"3", "1"}); !errors.Is(err, ErrNotLeader) {
				t.Fatalf("deposed leader: %v", err)
			}
			if n := reads.reads(); n != 0 {
				t.Fatalf("database time read %d times by a refused selection", n)
			}
			if got := dispatchRow(t, tx, d.ID); fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", d) {
				t.Fatalf("row changed by a deposed leader:\n%+v\nwas %+v", got, d)
			}
			check(t, tx.Rollback())
			got, err := s.AsLeader(next, 2).BindSelection(ctx, d.ID, "ITEM1", []string{"3", "1"})
			if err != nil {
				t.Fatalf("successor: %v", err)
			}
			if got.SelectCount != 1 || got.ItemID != "ITEM1" || !slices.Equal(got.Selected, []string{"3", "1"}) || got.State != DispatchSelecting ||
				!got.UpdatedAt.Equal(clock.db) || got.Epoch != 1 || got.Node != "a" {
				t.Fatalf("successor's selection %+v", got)
			}
		})
	}
}

// BindSelection reads the time that stamps the row after the leadership
// lock: while another writer holds the leadership row it waits, and the
// row carries the database time after the wait.
func TestBindSelectionTimeAfterLeaderWait(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("PostgreSQL: SQLite serializes writers before the selection")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var mu sync.Mutex
	now := testEpoch
	s := NewStore(db, func() time.Time { return testEpoch })
	s.SetDatabaseClock(func(context.Context) (time.Time, error) { mu.Lock(); defer mu.Unlock(); return now, nil })
	clock := &testClock{t: testEpoch, db: testEpoch}
	j := runningJob(t, s, clock, 1)
	must(db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,2,'a',0)`))
	leader := s.AsLeader("a", 2)
	d := must(leader.BeginDispatch(ctx, dispatchFor(j, "acct", hashA)))
	first := must(db.BeginTx(ctx, nil))
	defer first.Rollback()
	must(first.ExecContext(ctx, `SELECT 1 FROM cluster_leader WHERE id=1 FOR UPDATE`))
	second := must(db.BeginTx(ctx, nil))
	defer second.Rollback()
	var pid int
	check(t, second.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	type result struct {
		d   Dispatch
		err error
	}
	done := make(chan result, 1)
	go func() {
		d, err := leader.WithTx(second).BindSelection(ctx, d.ID, "ITEM1", []string{"1"})
		done <- result{d, err}
	}()
	for waiting := false; !waiting; {
		select {
		case got := <-done:
			t.Fatalf("the selection did not wait on the leadership row: %+v, %v", got.d, got.err)
		default:
			check(t, first.QueryRowContext(ctx, "SELECT pg_backend_pid() = ANY(pg_blocking_pids(CAST(? AS INTEGER)))", pid).Scan(&waiting))
		}
	}
	mu.Lock()
	now = testEpoch.Add(30 * time.Second)
	mu.Unlock()
	check(t, first.Rollback())
	got := <-done
	if got.err != nil {
		t.Fatalf("selection: %v", got.err)
	}
	check(t, second.Commit())
	if got.d.SelectCount != 1 || !got.d.UpdatedAt.Equal(testEpoch.Add(30*time.Second)) {
		t.Fatalf("stamped %v, count %d", got.d.UpdatedAt, got.d.SelectCount)
	}
}

// BeginDispatch refuses a dispatch whose job belongs to another title
// (another title key, or another kept title) as soon as it has read the
// job: before it locks that job's binding or reads the database time, and
// with no row written. On PostgreSQL it does not wait on the binding
// another writer holds.
func TestBeginDispatchIdentityFirst(t *testing.T) {
	for _, half := range []string{"title key", "keep id"} {
		t.Run(half, func(t *testing.T) { beginDispatchIdentityFirst(t, half) })
	}
}

func beginDispatchIdentityFirst(t *testing.T, half string) {
	s, db, clock := newTestStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	reads := &countingClock{c: clock}
	s.SetDatabaseClock(reads.database)
	j := runningJob(t, s, clock, 1)
	d := dispatchFor(j, "acct", hashA)
	if half == "title key" {
		d.TitleKey++
	} else {
		d.KeepID = must(s.Add(ctx, Keep{TitleKey: core.MovieKey(2)}, owner)).ID
	}
	var err error
	reads.reset()
	if store.DialectOf(db) == store.Postgres {
		first := must(db.BeginTx(ctx, nil))
		defer first.Rollback()
		must(first.ExecContext(ctx, `SELECT 1 FROM keep_bindings WHERE keep_id=? AND title_key=? FOR UPDATE`, j.KeepID, j.TitleKey))
		second := must(db.BeginTx(ctx, nil))
		defer second.Rollback()
		var pid int
		check(t, second.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
		done := make(chan error, 1)
		go func() {
			_, err := s.WithTx(second).BeginDispatch(ctx, d)
			done <- err
		}()
		for waiting, finished := false, false; !finished; {
			select {
			case err = <-done:
				finished = true
			default:
				check(t, first.QueryRowContext(ctx, "SELECT pg_backend_pid() = ANY(pg_blocking_pids(CAST(? AS INTEGER)))", pid).Scan(&waiting))
				if waiting {
					check(t, first.Rollback())
					<-done
					t.Fatal("waited on the binding of another title's job")
				}
			}
		}
		check(t, second.Rollback())
	} else {
		_, err = s.BeginDispatch(ctx, d)
	}
	if !errors.Is(err, ErrStale) {
		t.Fatalf("got %v, want %v", err, ErrStale)
	}
	if n := reads.reads(); n != 0 {
		t.Fatalf("database time read %d times before the refusal", n)
	}
	var rows int
	check(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_dispatches`).Scan(&rows))
	if rows != 0 {
		t.Fatalf("%d rows", rows)
	}
}

func TestRouteIndexAfterListening(t *testing.T) {
	checkIndexAfterListening(t, 5, "keep_routes_by_item")
}

func checkIndexAfterListening(t *testing.T, version int, index string) {
	t.Helper()
	for _, m := range store.MigrationScripts(map[string]int{"keep": 3}) {
		if m.Component != "keep" || m.Version != version {
			continue
		}
		for _, tc := range []struct {
			name       string
			statements []string
			deferred   bool
		}{
			{"sqlite", m.Statements, m.IndexOnly},
			{"postgres", m.Postgres, m.PostgresDeferred},
		} {
			if !tc.deferred || len(tc.statements) != 1 || !strings.Contains(tc.statements[0], "CREATE INDEX "+index+" ") {
				t.Errorf("%s: want only the deferred %s index, got %v (deferred %t)", tc.name, index, tc.statements, tc.deferred)
			}
		}
		return
	}
	t.Fatalf("missing keep/%d index %s", version, index)
}
