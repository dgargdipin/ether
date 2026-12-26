package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The rule under test: applying a settlement decision to an open dispatch
// is one transaction that commits everything (the row's change, at most one
// charge, the publication when authorized and the job's continuation) or
// nothing; it is the only place a dispatch is charged; it decides from the
// rows it locked; and an interrupted settlement leaves the row for
// reconciliation. The job's owner (inline) and the leader (reconciliation)
// call the same operation.
//
// Invariants, stated apart from the code:
//   - one open dispatch per account and content (the unique key; B2a);
//   - a dispatch charges its job at most once;
//   - while a dispatch is open, no reading earlier than its read_at, and no
//     reading earlier than 60 s after the send, concludes absence;
//   - no publication for a job that no longer wants the title;
//   - an open row always has a reading deadline after the settlement's time.

// park is the tests' continuation: a bind ends the job, an open row parks
// it until the row's reading, a closed one makes it due at once, and a job
// whose keep or binding changed is cancelled.
func park(j Job, out Settled, now time.Time) (Job, error) {
	j.OwnerNode, j.LeaseUntil = "", time.Time{}
	switch {
	case !out.Current:
		j.Status = JobCancelled
	case out.Decision.Action == DispatchBind:
		j.Status, j.Outcome = JobDone, JobNone
	case !out.ReadAt.IsZero():
		j.Status, j.Outcome, j.WaitUntil = JobParked, JobWaiting, out.ReadAt
	default:
		j.Status, j.Outcome, j.WaitUntil = JobParked, JobWaiting, now
	}
	return j, nil
}

// openAdd is a running job of title n on node "a" with an open dispatch on
// its own account, authorized at the test's database time.
func openAdd(t *testing.T, s *Store, clock *testClock, n int64) (Job, Dispatch) {
	t.Helper()
	j := runningJob(t, s, clock, n)
	d := must(s.BeginDispatch(t.Context(), dispatchFor(j, fmt.Sprintf("acct-%d", n), hashA)))
	return must(s.Job(t.Context(), j.ID)), d
}

// renew extends the job's lease to 90 s after the database time, as the
// worker's heartbeat would have kept it (no new revision, so the test can
// move the clock past the previous lease).
func renew(t *testing.T, s *Store, clock *testClock, j Job) Job {
	t.Helper()
	_ = must(s.db.ExecContext(t.Context(), `UPDATE keep_jobs SET lease_until=? WHERE id=?`, ms(clock.db.Add(90*time.Second)), j.ID))
	return must(s.Job(t.Context(), j.ID))
}

func inline(j Job) Settler { return Settler{Node: "a", Owner: j} }

var leader = Settler{Node: "a"}

func strongClaim(d Dispatch, item string) Claim {
	return Claim{State: ClaimAcked, Origin: ClaimOriginCreated, Proof: ClaimProofStrong, KeepLane: true, ClaimID: d.ClaimID, InstallID: d.InstallID, ItemID: item}
}

func complete(at time.Time, item ItemState, id string) Reading {
	return Reading{State: ReadComplete, At: at, Item: item, ItemID: id}
}

func pubFor(d Dispatch, item string) *Publication {
	return &Publication{Hold: Hold{Protocol: core.ProtocolTorrent, ContentKey: d.ContentKey, ReleaseID: d.ReleaseID},
		Route: Route{ProviderID: d.ProviderID, AccountFP: d.AccountFP, ItemID: item, Status: RoutePresent}, Binding: Binding{BoundBy: BoundByAdd}}
}

func openRow(t *testing.T, db *sql.DB, id string) (Dispatch, bool) {
	t.Helper()
	d, err := scanDispatch(db.QueryRowContext(t.Context(), `SELECT `+dispatchColumns+` FROM keep_dispatches WHERE dispatch_id=?`, id))
	if errors.Is(err, ErrNotFound) {
		return Dispatch{}, false
	}
	check(t, err)
	return d, true
}

// snapshot is every Keep row, in key order, as text.
func snapshot(t *testing.T, db *sql.DB) string {
	t.Helper()
	var b strings.Builder
	for _, table := range []string{"keep_titles", "keep_jobs", "keep_bindings", "keep_holds", "keep_routes", "keep_dispatches"} {
		rows := must(db.QueryContext(t.Context(), `SELECT * FROM `+table+` ORDER BY 1,2`))
		cols := must(rows.Columns())
		for rows.Next() {
			v := make([]any, len(cols))
			p := make([]any, len(cols))
			for i := range v {
				p[i] = &v[i]
			}
			check(t, rows.Scan(p...))
			fmt.Fprintf(&b, "%s %v\n", table, v)
		}
		check(t, rows.Err())
		rows.Close()
	}
	return b.String()
}

// Every combination of row, receipt, claim, reading and publication,
// settled inline 61 s after authorization, keeps the invariants.
func TestSettleGenerated(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	n := int64(0)
	for _, charged := range []bool{false, true} {
		for _, rcpt := range []ReceiptOutcome{ReceiptNone, ReceiptUnsent, ReceiptRejected, ReceiptReady, ReceiptPending, ReceiptUncertain} {
			for _, claimed := range []bool{false, true} {
				for _, read := range []ReadState{ReadNone, ReadFailed, ReadComplete} {
					for _, item := range []ItemState{ItemAbsent, ItemUsable, ItemTransfer, ItemSelect, ItemFailed} {
						for _, published := range []bool{false, true} {
							if read != ReadComplete && item != ItemAbsent {
								continue
							}
							n++
							name := fmt.Sprintf("charged=%v/receipt=%q/claim=%v/read=%d/item=%d/pub=%v", charged, rcpt, claimed, read, item, published)
							clock.db = testEpoch
							j, d := openAdd(t, s, clock, n)
							if charged {
								j = renew(t, s, clock, j)
								must(s.SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptPending, ItemID: "T1"}}, park))
								d, _ = openRow(t, db, d.ID)
								j = must(s.Job(ctx, j.ID))
								j.Status, j.OwnerNode = JobRunning, "a"
								j.LeaseUntil = clock.db.Add(time.Hour)
								j = must(s.UpdateJob(ctx, j))
							}
							clock.db = testEpoch.Add(61 * time.Second)
							j = renew(t, s, clock, j)
							in := Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: rcpt}, Reading: Reading{State: read, At: clock.db}}
							if rcpt == ReceiptReady || rcpt == ReceiptPending {
								in.Receipt.ItemID = "T1"
							}
							if read == ReadComplete {
								in.Reading = complete(clock.db, item, "T1")
								if item == ItemAbsent {
									in.Reading.ItemID = ""
								}
							}
							if claimed {
								in.Claim = strongClaim(d, "T1")
							}
							if published {
								in.Publication = pubFor(d, "T1")
							}
							out, err := s.SettleDispatch(ctx, inline(j), in, park)
							if err != nil {
								t.Fatalf("%s: %v", name, err)
							}
							row, open := openRow(t, db, d.ID)
							job := must(s.Job(ctx, j.ID))
							b := must(s.Bindings(ctx, j.KeepID))[0]
							switch {
							case open && !row.ReadAt.After(clock.db):
								t.Errorf("%s: open row due %v, not after %v", name, row.ReadAt, clock.db)
							case open && row.ReadAt.Before(d.ReadAt):
								t.Errorf("%s: deadline moved earlier: %v < %v", name, row.ReadAt, d.ReadAt)
							case open && job.Adds != map[bool]int{false: 0, true: 1}[row.Charged]:
								t.Errorf("%s: open row charged=%v, job adds %d", name, row.Charged, job.Adds)
							case job.Adds > 1:
								t.Errorf("%s: charged %d times", name, job.Adds)
							case !open && job.Adds == 0 && !(fresh(d) && (rcpt == ReceiptUnsent)):
								t.Errorf("%s: closed uncharged although a send may have left (%+v)", name, out.Decision)
							case b.HoldID != 0 && !published:
								t.Errorf("%s: bound without a verified publication", name)
							case b.HoldID != 0 && open:
								t.Errorf("%s: bound with the row still open", name)
							case slices.ContainsFunc(job.Attempts, func(a Attempt) bool { return a.Outcome == "added" }):
								t.Errorf("%s: a charge recorded as added", name)
							case open && row.State == DispatchSelecting && out.Decision.Action != DispatchResume:
								t.Errorf("%s: selecting without a Resume", name)
							}
						}
					}
				}
			}
		}
	}
	t.Logf("%d cases", n)
}

// Each durable write of a settlement fails in turn (a trigger aborts it):
// nothing of the settlement is then committed. Without a failure every one
// of these writes happens, in one commit.
func TestSettleCrashAtEveryWrite(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	pg := store.DialectOf(db) == store.Postgres
	if pg {
		_ = must(db.ExecContext(ctx, `CREATE FUNCTION keep_fail() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'injected'; END $$ LANGUAGE plpgsql`))
	}
	install := func(table, op string) func() {
		name := "fail_" + table + "_" + strings.ReplaceAll(strings.ToLower(op), " ", "_")
		if pg {
			_ = must(db.ExecContext(ctx, `CREATE TRIGGER `+name+` BEFORE `+op+` ON `+table+` FOR EACH ROW EXECUTE FUNCTION keep_fail()`))
			return func() { _ = must(db.ExecContext(ctx, `DROP TRIGGER `+name+` ON `+table)) }
		}
		_ = must(db.ExecContext(ctx, `CREATE TRIGGER `+name+` BEFORE `+op+` ON `+table+` BEGIN SELECT RAISE(ABORT,'injected'); END`))
		return func() { _ = must(db.ExecContext(ctx, `DROP TRIGGER `+name)) }
	}
	n := int64(100)
	scenarios := []struct {
		name  string
		setup func() (Settler, Settlement)
		// writes are the (table, statement) pairs the settlement makes.
		writes []string
	}{
		{"bind with charge, replacing the former choice", func() (Settler, Settlement) {
			former := must(s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: fmt.Sprintf("%040x", n)}))
			k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(n)}, owner))
			b := must(s.Bindings(ctx, k.ID))[0]
			b.HoldID, b.BoundBy = former.ID, BoundByMatch
			check(t, s.Bind(ctx, b))
			j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Status: JobRunning, OwnerNode: "a", LeaseUntil: clock.db.Add(90 * time.Second)}))
			d := must(s.BeginDispatch(ctx, dispatchFor(j, fmt.Sprintf("acct-%d", n), hashA)))
			return inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1", ClaimID: d.ClaimID, Origin: ClaimOriginCreated, Proof: ClaimProofStrong}, Publication: pubFor(d, "T1")}
		}, []string{"keep_titles UPDATE", "keep_dispatches UPDATE", "keep_holds INSERT", "keep_holds UPDATE", "keep_routes INSERT", "keep_bindings UPDATE", "keep_holds DELETE", "keep_dispatches DELETE", "keep_jobs UPDATE"}},
		{"follow with charge", func() (Settler, Settlement) {
			j, d := openAdd(t, s, clock, n)
			return inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptPending, ItemID: "T1"}}
		}, []string{"keep_titles UPDATE", "keep_dispatches UPDATE", "keep_dispatches UPDATE OF read_at", "keep_jobs UPDATE"}},
		{"close with charge on a superseded job, by reconciliation", func() (Settler, Settlement) {
			j, d := openAdd(t, s, clock, n)
			must(s.SupersedeJob(ctx, j, JobRetry))
			return leader, Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptRejected}}
		}, []string{"keep_titles UPDATE", "keep_dispatches UPDATE", "keep_dispatches DELETE", "keep_jobs UPDATE"}},
		{"adoption by reconciliation", func() (Settler, Settlement) {
			j, d := openAdd(t, s, clock, n)
			asJob(t, s, j, JobParked, testEpoch.Add(time.Minute))
			clock.db = testEpoch.Add(2 * time.Minute)
			return leader, Settlement{DispatchID: d.ID, Reading: complete(clock.db, ItemUsable, "T1")}
		}, []string{"keep_titles UPDATE", "keep_dispatches UPDATE", "keep_dispatches UPDATE OF read_at", "keep_jobs UPDATE"}},
		{"park without evidence, by reconciliation", func() (Settler, Settlement) {
			j, d := openAdd(t, s, clock, n)
			asJob(t, s, j, JobParked, testEpoch.Add(time.Minute))
			clock.db = testEpoch.Add(time.Hour)
			return leader, Settlement{DispatchID: d.ID}
		}, []string{"keep_titles UPDATE", "keep_dispatches UPDATE", "keep_dispatches UPDATE OF read_at", "keep_jobs UPDATE"}},
		{"spent selections followed", func() (Settler, Settlement) {
			j, d := openAdd(t, s, clock, n)
			must(s.BindSelection(ctx, d.ID, "T1", []string{"1"}))
			must(s.BindSelection(ctx, d.ID, "T1", []string{"1"}))
			return inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptInterrupted, ItemID: "T1"}}
		}, []string{"keep_titles UPDATE", "keep_dispatches UPDATE", "keep_dispatches UPDATE OF read_at", "keep_jobs UPDATE"}},
	}
	for _, sc := range scenarios {
		var hit []string
		for _, table := range []string{"keep_titles", "keep_jobs", "keep_bindings", "keep_holds", "keep_routes", "keep_dispatches"} {
			ops := []string{"INSERT", "UPDATE", "DELETE"}
			if table == "keep_dispatches" {
				// The move after the charge: the one UPDATE that sets read_at.
				ops = append(ops, "UPDATE OF read_at")
			}
			for _, op := range ops {
				n++
				clock.db = testEpoch
				by, in := sc.setup()
				before := snapshot(t, db)
				drop := install(table, op)
				_, err := s.SettleDispatch(ctx, by, in, park)
				drop()
				if err == nil {
					continue
				}
				if !strings.Contains(err.Error(), "injected") {
					t.Fatalf("%s, %s %s: %v", sc.name, table, op, err)
				}
				hit = append(hit, table+" "+op)
				if after := snapshot(t, db); after != before {
					t.Errorf("%s: failing %s %s committed part of it:\n%s\nwant\n%s", sc.name, table, op, after, before)
				}
				// Replayed, the same settlement goes through whole.
				if _, err := s.SettleDispatch(ctx, by, in, park); err != nil {
					t.Errorf("%s: replay after failing %s %s: %v", sc.name, table, op, err)
				} else if _, open := openRow(t, db, in.DispatchID); open == slices.Contains(sc.writes, "keep_dispatches DELETE") {
					t.Errorf("%s: replay after failing %s %s: row open=%v", sc.name, table, op, open)
				}
			}
		}
		slices.Sort(hit)
		want := slices.Clone(sc.writes)
		slices.Sort(want)
		if !slices.Equal(hit, want) {
			t.Errorf("%s: writes %v, want %v", sc.name, hit, want)
		}
		n++
		by, in := sc.setup()
		must(s.SettleDispatch(ctx, by, in, park))
		if _, open := openRow(t, db, in.DispatchID); open == slices.Contains(sc.writes, "keep_dispatches DELETE") {
			t.Errorf("%s: row open=%v after the whole settlement", sc.name, open)
		}
	}
}

// An inline settlement without authority returns an error and changes
// nothing: no charge, no row change, no job change.
func TestSettleInterruptedLeavesEverything(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	closeIt := func(d Dispatch) Settlement {
		return Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptRejected}}
	}
	for i, tc := range []struct {
		name string
		// break the authority of job j; return the context to settle in.
		brk  func(j *Job) context.Context
		want error
	}{
		{"lease ended", func(j *Job) context.Context { clock.db = j.LeaseUntil; return ctx }, ErrStale},
		{"renewed since (older revision)", func(j *Job) context.Context { must(s.UpdateJob(ctx, *j)); return ctx }, ErrStale},
		{"other node", func(j *Job) context.Context { j.OwnerNode = "b"; return ctx }, ErrStale}, // the settler is node b
		{"settings changed", func(j *Job) context.Context {
			k := must(s.Get(ctx, j.KeepID))
			must(s.Update(ctx, k))
			return ctx
		}, ErrStale},
		{"cancelled context", func(j *Job) context.Context {
			c, cancel := context.WithCancel(ctx)
			cancel()
			return c
		}, context.Canceled},
		{"leadership lost", func(j *Job) context.Context {
			_ = must(db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,3,'b',0)`))
			return ctx
		}, ErrNotLeader},
	} {
		clock.db = testEpoch
		j, d := openAdd(t, s, clock, int64(200+i))
		owner := j
		c := tc.brk(&owner)
		before := snapshot(t, db)
		if _, err := s.SettleDispatch(c, Settler{Node: owner.OwnerNode, Owner: owner}, closeIt(d), park); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
		if snapshot(t, db) != before {
			t.Errorf("%s: changed rows", tc.name)
		}
		_, _ = db.ExecContext(ctx, `DELETE FROM cluster_leader`)
	}
}

// Reconciliation settles through the same operation: a job that is gone
// is not touched, a superseded one is charged without a new revision and
// gets no publication, a waiting one adopts the item (reconciliation never
// publishes), and a running job, live or not, is left to its owner or to
// lease recovery.
func TestSettleByReconciliation(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	usable := func(d Dispatch) Settlement {
		return Settlement{DispatchID: d.ID, Reading: complete(testEpoch.Add(time.Minute), ItemUsable, "T1")}
	}
	t.Run("job gone", func(t *testing.T) {
		clock.db = testEpoch
		j, d := openAdd(t, s, clock, 301)
		must(s.RemoveReason(ctx, j.KeepID, owner))
		clock.db = testEpoch.Add(time.Minute)
		out := must(s.SettleDispatch(ctx, leader, usable(d), park))
		if _, open := openRow(t, db, d.ID); open || out.Bound || out.Charged {
			t.Fatalf("open=%v %+v", open, out)
		}
		var routes int
		check(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_routes`).Scan(&routes))
		if routes != 0 {
			t.Fatal("published for a job that is gone")
		}
	})
	t.Run("job gone, item downloading", func(t *testing.T) {
		clock.db = testEpoch
		j, d := openAdd(t, s, clock, 304)
		must(s.RemoveReason(ctx, j.KeepID, owner))
		clock.db = testEpoch.Add(time.Minute)
		in := Settlement{DispatchID: d.ID, Reading: complete(clock.db, ItemTransfer, "T1"), Claim: strongClaim(d, "T1")}
		if out := must(s.SettleDispatch(ctx, leader, in, park)); out.Decision.Action != DispatchClose || out.Charged {
			t.Fatalf("%+v", out)
		}
		if _, open := openRow(t, db, d.ID); open {
			t.Fatal("row kept open for a job that is gone")
		}
	})
	t.Run("superseded", func(t *testing.T) {
		clock.db = testEpoch
		j, d := openAdd(t, s, clock, 302)
		next := must(s.SupersedeJob(ctx, j, JobRetry))
		old := must(s.Job(ctx, j.ID))
		clock.db = testEpoch.Add(time.Minute)
		out := must(s.SettleDispatch(ctx, leader, usable(d), park))
		got := must(s.Job(ctx, j.ID))
		if _, open := openRow(t, db, d.ID); open || out.Bound || got.Adds != 1 || got.Revision != old.Revision || got.Status != JobCancelled {
			t.Fatalf("open=%v %+v job %+v", open, out, got)
		}
		if b := must(s.Bindings(ctx, j.KeepID))[0]; b.HoldID != 0 || must(s.Job(ctx, next.ID)).Status != JobQueued {
			t.Fatal("published for a superseded job", b)
		}
	})
	t.Run("waiting job", func(t *testing.T) {
		clock.db = testEpoch
		j, d := openAdd(t, s, clock, 303)
		must(s.SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptPending, ItemID: "T1"}}, park))
		parked := must(s.Job(ctx, j.ID))
		clock.db = testEpoch.Add(6 * time.Minute)
		// Read after the row's deadline (the follow's recheck): reconciliation
		// decides from no earlier reading.
		in := usable(d)
		in.Reading.At = clock.db
		out := must(s.SettleDispatch(ctx, leader, in, park))
		got := must(s.Job(ctx, j.ID))
		row, open := openRow(t, db, d.ID)
		due, ok := jobDue(t, s, j.ID)
		if !out.Adopt || out.Bound || !open || row.ItemID != "T1" || !row.Charged || got.Adds != 1 || got.Revision != parked.Revision+1 || !ok || due > ms(clock.db) || must(s.Bindings(ctx, j.KeepID))[0].HoldID != 0 {
			t.Fatalf("%+v job %+v", out, got)
		}
	})
	for i, tc := range []struct {
		name  string
		owner string
		lease time.Duration
	}{{"running here, live", "a", time.Minute}, {"running elsewhere, live", "b", time.Minute}, {"running, expired", "b", -time.Second}} {
		t.Run(tc.name, func(t *testing.T) {
			clock.db = testEpoch
			j, d := openAdd(t, s, clock, int64(310+i))
			clock.db = testEpoch.Add(time.Minute)
			_ = must(db.ExecContext(ctx, `UPDATE keep_jobs SET owner_node=?,lease_until=? WHERE id=?`, tc.owner, ms(clock.db.Add(tc.lease)), j.ID))
			before := snapshot(t, db)
			if _, err := s.SettleDispatch(ctx, leader, usable(d), park); !errors.Is(err, ErrStale) {
				t.Fatal(err)
			}
			if snapshot(t, db) != before {
				t.Fatal("changed rows")
			}
		})
	}
}

// A charge happens once over all the settlements of one dispatch, and the
// second settlement of a closed row finds nothing.
func TestSettleChargesOnceAcrossRounds(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	j, d := openAdd(t, s, clock, 401)
	first := must(s.SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptPending, ItemID: "T1"}}, park))
	clock.db = testEpoch.Add(6 * time.Minute)
	// The owner binds it (reconciliation never publishes).
	in := Settlement{DispatchID: d.ID, Reading: complete(clock.db, ItemUsable, "T1"), Publication: pubFor(d, "T1")}
	second := must(s.SettleDispatch(ctx, inline(rerun(t, s, clock, j.ID)), in, park))
	if !first.Charged || second.Charged || !second.Bound || must(s.Job(ctx, j.ID)).Adds != 1 {
		t.Fatalf("%+v %+v", first, second)
	}
	in.Publication = nil
	if _, err := s.SettleDispatch(ctx, leader, in, park); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, open := openRow(t, db, d.ID); open {
		t.Fatal("row open")
	}
}

// An item of the content with no link to the add, seen after an uncertain
// send, is followed: the row stays open and pending with the item
// recorded, charged once. The next reading of the same item awaiting its
// file selection is still followed read-only, never resumed or marked
// created, and a later complete reading without it closes the row with no
// second charge.
func TestSettleFollowsUnlinkedItem(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	j, d := openAdd(t, s, clock, 402)
	clock.db = testEpoch.Add(61 * time.Second)
	j = renew(t, s, clock, j)
	in := Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptUncertain}, Reading: complete(clock.db, ItemTransfer, "T1")}
	first := must(s.SettleDispatch(ctx, inline(j), in, park))
	row, open := openRow(t, db, d.ID)
	if dec := first.Decision; dec.Action != DispatchFollow || dec.Ours || dec.Created || !first.Charged {
		t.Fatalf("first reading: %+v", first)
	}
	if !open || row.State != DispatchPending || row.ItemID != "T1" || row.SelectCount != 0 || !row.Charged || must(s.Job(ctx, j.ID)).Adds != 1 {
		t.Fatalf("after the first reading: open=%v %+v", open, row)
	}

	clock.db = row.ReadAt.Add(time.Second)
	second := must(s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Reading: complete(clock.db, ItemSelect, "T1")}, park))
	row, open = openRow(t, db, d.ID)
	if dec := second.Decision; dec.Action != DispatchFollow || dec.Created || second.Charged {
		t.Fatalf("second reading: %+v", second)
	}
	if !open || row.State != DispatchPending || row.ItemID != "T1" || row.SelectCount != 0 || must(s.Job(ctx, j.ID)).Adds != 1 {
		t.Fatalf("after the second reading: open=%v %+v", open, row)
	}

	clock.db = row.ReadAt.Add(time.Second)
	third := must(s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Reading: complete(clock.db, ItemAbsent, "")}, park))
	if third.Decision.Action != DispatchClose || third.Charged || must(s.Job(ctx, j.ID)).Adds != 1 {
		t.Fatalf("third reading: %+v", third)
	}
	if _, open := openRow(t, db, d.ID); open {
		t.Fatal("row open after a complete reading without the item")
	}
}

// Reading deadlines. A wait never moves the row's deadline earlier, never
// falls at or before the settlement's time, never before authorization +
// 60 s, the provider's retry time or the send bound + 60 s; otherwise it
// is the settlement time plus the backoff measured from authorization. A
// reading begun before the row's deadline, or before the send bound + 60 s,
// never concludes absence; positive evidence is not delayed by it.
func TestSettleReadTimes(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	sec := time.Second
	n := int64(500)
	settle := func(after time.Duration, in func(Dispatch) Settlement, push time.Duration) (Settled, Dispatch) {
		t.Helper()
		n++
		clock.db = testEpoch
		j, d := openAdd(t, s, clock, n)
		if push > 0 {
			_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET read_at=? WHERE dispatch_id=?`, ms(testEpoch.Add(push)), d.ID))
		}
		clock.db = testEpoch.Add(after)
		j = renew(t, s, clock, j)
		out := must(s.SettleDispatch(ctx, inline(j), in(d), park))
		row, _ := openRow(t, db, d.ID)
		return out, row
	}
	failed := func(jitter float64, retry time.Time) func(Dispatch) Settlement {
		return func(d Dispatch) Settlement {
			return Settlement{DispatchID: d.ID, Reading: Reading{State: ReadFailed, At: clock.db}, Jitter: jitter, RetryAt: retry}
		}
	}
	for _, tc := range []struct {
		after  time.Duration
		jitter float64
		want   time.Duration // after authorization
	}{
		{61 * sec, 0, 61*sec + 45*sec}, {61 * sec, 1, 61*sec + 75*sec},
		{2 * time.Minute, 0, 2*time.Minute + 90*sec}, {2 * time.Minute, 1, 2*time.Minute + 150*sec},
		{31 * time.Minute, 0, 31*time.Minute + 720*sec}, {31 * time.Minute, 1, 31*time.Minute + 1200*sec},
		{32 * time.Minute, 0, 32*time.Minute + 1440*sec}, {32 * time.Minute, 1, 32*time.Minute + 1800*sec},
		{10 * sec, 0, 60 * sec},
	} {
		out, row := settle(tc.after, failed(tc.jitter, time.Time{}), 0)
		if out.Decision.Action != DispatchWait || !row.ReadAt.Equal(testEpoch.Add(tc.want)) || !out.ReadAt.Equal(row.ReadAt) {
			t.Errorf("failed reading at +%v jitter %v: read at +%v, want +%v", tc.after, tc.jitter, row.ReadAt.Sub(testEpoch), tc.want)
		}
	}
	n++
	clock.db = testEpoch
	j, d := openAdd(t, s, clock, n)
	_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET authorized_at=0 WHERE dispatch_id=?`, d.ID))
	clock.db = testEpoch.Add(2 * time.Minute)
	j = renew(t, s, clock, j)
	// Without an authorization time the backoff grows from the row's
	// updated_at, which such a wait leaves as it is: 90 s at 2 min, the
	// 30 min cap at 3 h.
	if out := must(s.SettleDispatch(ctx, inline(j), failed(0, time.Time{})(d), park)); !out.ReadAt.Equal(clock.db.Add(90 * sec)) {
		t.Errorf("no authorization time, 2 min: read at +%v", out.ReadAt.Sub(clock.db))
	}
	clock.db = testEpoch.Add(3 * time.Hour)
	if out := must(s.SettleDispatch(ctx, leader, failed(1, time.Time{})(d), park)); !out.ReadAt.Equal(clock.db.Add(30 * time.Minute)) {
		t.Errorf("no authorization time, 3 h: read at +%v", out.ReadAt.Sub(clock.db))
	}
	if row, _ := openRow(t, db, d.ID); !row.UpdatedAt.Equal(testEpoch) {
		t.Errorf("a wait without an authorization time moved updated_at to +%v", row.UpdatedAt.Sub(testEpoch))
	}
	// A reading begun before the 60 s point, settled exactly at it: the next
	// reading is after the settlement, never at it.
	early := func(d Dispatch) Settlement {
		return Settlement{DispatchID: d.ID, Reading: complete(testEpoch.Add(30*sec), ItemAbsent, "")}
	}
	if out, row := settle(60*sec, early, 0); out.Decision.Action != DispatchWait || !row.ReadAt.Equal(testEpoch.Add(60*sec+time.Millisecond)) {
		t.Errorf("early reading settled at the 60 s point: %+v, read at +%v", out.Decision, row.ReadAt.Sub(testEpoch))
	}
	if _, row := settle(2*time.Minute, failed(0, testEpoch.Add(time.Hour)), 0); !row.ReadAt.Equal(testEpoch.Add(time.Hour)) {
		t.Errorf("provider retry time ignored: +%v", row.ReadAt.Sub(testEpoch))
	}
	if _, row := settle(2*time.Minute, failed(0, time.Time{}), 20*time.Minute); !row.ReadAt.Equal(testEpoch.Add(20 * time.Minute)) {
		t.Errorf("pushed deadline moved earlier: +%v", row.ReadAt.Sub(testEpoch))
	}
	// The gate on absence, at its literal boundaries.
	absent := func(sent time.Duration) func(Dispatch) Settlement {
		return func(d Dispatch) Settlement {
			in := Settlement{DispatchID: d.ID, Reading: complete(clock.db, ItemAbsent, "")}
			if sent > 0 {
				in.SentBy = testEpoch.Add(sent)
			}
			return in
		}
	}
	ms1 := time.Millisecond
	for _, tc := range []struct {
		name        string
		after, push time.Duration
		sent        time.Duration
		closes      bool
		waitTil     time.Duration
	}{
		{"at authorization + 60 s", 60 * sec, 0, 0, true, 0},
		{"before a pushed deadline", 90*sec - ms1, 90 * sec, 0, false, 90 * sec},
		{"at a pushed deadline", 90 * sec, 90 * sec, 0, true, 0},
		{"before send bound + 60 s", 80*sec - ms1, 0, 20 * sec, false, 80 * sec},
		{"at send bound + 60 s", 80 * sec, 0, 20 * sec, true, 0},
	} {
		out, row := settle(tc.after, absent(tc.sent), tc.push)
		if tc.closes != (out.Decision.Action == DispatchClose) || !tc.closes && !row.ReadAt.Equal(testEpoch.Add(tc.waitTil)) {
			t.Errorf("%s: %+v, read at +%v", tc.name, out.Decision, row.ReadAt.Sub(testEpoch))
		}
	}
	usable := func(d Dispatch) Settlement {
		return Settlement{DispatchID: d.ID, Reading: complete(clock.db, ItemUsable, "T1"), SentBy: testEpoch.Add(20 * sec), Publication: pubFor(d, "T1")}
	}
	if out, _ := settle(61*sec, usable, 90*sec); out.Decision.Action != DispatchBind || !out.Bound {
		t.Errorf("positive evidence delayed: %+v", out)
	}
	// A usable item with no verified publication waits one download recheck.
	noPub := func(d Dispatch) Settlement {
		return Settlement{DispatchID: d.ID, Reading: complete(clock.db, ItemUsable, "T1")}
	}
	if out, row := settle(61*sec, noPub, 0); out.Decision.Action != DispatchWait || !row.ReadAt.Equal(testEpoch.Add(61*sec+DownloadRecheck)) {
		t.Errorf("no publication: %+v, read at +%v", out, row.ReadAt.Sub(testEpoch))
	}
	follow := func(d Dispatch) Settlement {
		return Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptPending, ItemID: "T1"}}
	}
	if out, row := settle(sec, follow, 0); out.Decision.Action != DispatchFollow || row.State != DispatchPending || row.ItemID != "T1" || !row.ReadAt.Equal(testEpoch.Add(sec+DownloadRecheck)) {
		t.Errorf("follow: %+v, row %+v", out, row)
	}
}

// The route of a bind is recorded as added exactly when this add is
// proved, strongly, to have created the item; every other bind is a match.
func TestSettleOrigin(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	for i, tc := range []struct {
		name     string
		in       func(Dispatch) Settlement
		want     Origin
		selected bool
	}{
		{"recorded selection without strong proof", func(d Dispatch) Settlement {
			return Settlement{Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1"}}
		}, OriginMatched, true},
		{"strong created claim", func(d Dispatch) Settlement {
			return Settlement{Reading: complete(testEpoch.Add(time.Minute), ItemUsable, "T1"), Claim: strongClaim(d, "T1")}
		}, OriginAdded, false},
		{"strong created receipt", func(d Dispatch) Settlement {
			return Settlement{Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1", ClaimID: d.ClaimID, Origin: ClaimOriginCreated, Proof: ClaimProofStrong}}
		}, OriginAdded, false},
		{"partial-proof created receipt", func(d Dispatch) Settlement {
			return Settlement{Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1", ClaimID: d.ClaimID, Origin: ClaimOriginCreated, Proof: ClaimProofPartial}}
		}, OriginMatched, false},
		{"unknown-origin claim", func(d Dispatch) Settlement {
			c := strongClaim(d, "T1")
			c.Origin = ClaimOriginUnknown
			return Settlement{Reading: complete(testEpoch.Add(time.Minute), ItemUsable, "T1"), Claim: c}
		}, OriginMatched, false},
		{"receipt naming only", func(d Dispatch) Settlement {
			return Settlement{Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1"}}
		}, OriginMatched, false},
	} {
		clock.db = testEpoch
		j, d := openAdd(t, s, clock, int64(600+i))
		if tc.selected {
			d = must(s.BindSelection(ctx, d.ID, "T1", []string{"1"}))
		}
		in := tc.in(d)
		in.DispatchID, in.Publication = d.ID, pubFor(d, "T1")
		clock.db = testEpoch.Add(time.Minute)
		j = renew(t, s, clock, j)
		must(s.SettleDispatch(ctx, inline(j), in, park))
		var origin Origin
		check(t, db.QueryRowContext(ctx, `SELECT r.origin FROM keep_routes r JOIN keep_bindings b ON b.hold_id=r.hold_id WHERE b.keep_id=? AND r.account_fp=?`, j.KeepID, d.AccountFP).Scan(&origin))
		if origin != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, origin, tc.want)
		}
	}
}

// The attempt entry says what happened to the send, and Release (nothing
// was sent) and a wait record none.
func TestSettleAttempts(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	for i, tc := range []struct {
		name string
		in   func(Dispatch) Settlement
		want string
	}{
		{"unsent", func(d Dispatch) Settlement { return Settlement{Receipt: Receipt{Outcome: ReceiptUnsent}} }, ""},
		{"wait", func(d Dispatch) Settlement { return Settlement{} }, ""},
		{"refused", func(d Dispatch) Settlement { return Settlement{Receipt: Receipt{Outcome: ReceiptRejected}} }, "refused"},
		{"failed", func(d Dispatch) Settlement { return Settlement{Receipt: Receipt{Outcome: ReceiptFailed}} }, "failed"},
		{"failed on the account", func(d Dispatch) Settlement {
			return Settlement{Reading: complete(testEpoch.Add(time.Minute), ItemFailed, "T1"), Claim: strongClaim(d, "T1")}
		}, "failed"},
		{"sent", func(d Dispatch) Settlement {
			return Settlement{Receipt: Receipt{Outcome: ReceiptPending, ItemID: "T1"}}
		}, "sent"},
		{"arrived", func(d Dispatch) Settlement {
			return Settlement{Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1"}, Publication: pubFor(d, "T1")}
		}, "arrived"},
		{"never arrived", func(d Dispatch) Settlement {
			return Settlement{Reading: complete(testEpoch.Add(time.Minute), ItemAbsent, "")}
		}, "not-arrived"},
	} {
		clock.db = testEpoch
		j, d := openAdd(t, s, clock, int64(700+i))
		in := tc.in(d)
		in.DispatchID = d.ID
		clock.db = testEpoch.Add(time.Minute)
		j = renew(t, s, clock, j)
		must(s.SettleDispatch(ctx, inline(j), in, park))
		got := must(s.Job(ctx, j.ID)).Attempts
		switch {
		case tc.want == "" && len(got) != 0, tc.want != "" && (len(got) != 1 || got[0] != Attempt{ReleaseID: d.ReleaseID, Outcome: tc.want}):
			t.Errorf("%s: %+v", tc.name, got)
		}
	}
}

// A release (nothing sent) is refused at the write for a row that shows a
// sign of a send, even if a decision ever said otherwise.
func TestSettleReleaseOnlyFresh(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	for i, sign := range []string{`item_id='T1'`, `queue_id='Q1'`, `select_count=1`, `charged=1`, `state='pending'`} {
		_, d := openAdd(t, s, clock, int64(801+i))
		_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET `+sign+` WHERE dispatch_id=?`, d.ID))
		if err := s.releaseRow(ctx, d.ID); !errors.Is(err, ErrStale) {
			t.Fatal(sign, err)
		}
		if _, open := openRow(t, db, d.ID); !open {
			t.Fatal("released a row with", sign)
		}
	}
	_, d := openAdd(t, s, clock, 810)
	check(t, s.releaseRow(ctx, d.ID))
}

// Lock order on PostgreSQL: held at the dispatch row, a settlement owns
// the title, job, binding and hold rows before it, and not the leadership
// row after it.
func TestSettleLockOrder(t *testing.T) {
	// Without a route the hold is locked by itself; with an existing route
	// and a live vault descriptor, those are locked too.
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing route %v", existing), func(t *testing.T) {
			s, db, clock := newTestStore(t)
			if store.DialectOf(db) != store.Postgres {
				t.Skip("row lock probe")
			}
			ctx := t.Context()
			j, d := openAdd(t, s, clock, 901)
			pub := pubFor(d, "T1")
			if existing {
				pub.Hold.VaultKey = "vk-order"
				vaultRow(t, db, "vk-order")
			}
			hold := must(s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hashA, VaultKey: pub.Hold.VaultKey}))
			if existing {
				check(t, s.PutRoute(ctx, Route{HoldID: hold.ID, ProviderID: d.ProviderID, AccountFP: d.AccountFP, ItemID: "T1", Origin: OriginMatched, Status: RoutePresent}))
			}
			_ = must(db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,3,'a',0)`))
			in := Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1"}, Publication: pub}
			var row int64
			check(t, db.QueryRowContext(ctx, `SELECT id FROM keep_dispatches WHERE dispatch_id=?`, d.ID).Scan(&row))
			blocker, done := blockedWriter(t, db, "SELECT id FROM keep_dispatches WHERE id=? FOR UPDATE", row, func(ctx context.Context, tx *sql.Tx) error {
				_, err := s.WithTx(tx).SettleDispatch(ctx, Settler{Node: "a", Epoch: 3, Owner: j}, in, park)
				return err
			})
			for _, probe := range []struct {
				name, q string
				id      int64
				held    bool
			}{
				{"title", `SELECT id FROM keep_titles WHERE id=? FOR UPDATE SKIP LOCKED`, j.KeepID, true},
				{"job", `SELECT id FROM keep_jobs WHERE id=? FOR UPDATE SKIP LOCKED`, j.ID, true},
				{"binding", `SELECT keep_id FROM keep_bindings WHERE keep_id=? FOR UPDATE SKIP LOCKED`, j.KeepID, true},
				{"vault descriptor", `SELECT 1 FROM vault_releases WHERE key='vk-order' AND 0<>? FOR UPDATE SKIP LOCKED`, 1, true},
				{"hold", `SELECT id FROM keep_holds WHERE id=? FOR UPDATE SKIP LOCKED`, hold.ID, true},
				{"route", `SELECT hold_id FROM keep_routes WHERE hold_id=? AND item_id='T1' FOR UPDATE SKIP LOCKED`, hold.ID, true},
				{"leadership", `SELECT id FROM cluster_leader WHERE id=? FOR UPDATE SKIP LOCKED`, 1, false},
			} {
				if (probe.name == "vault descriptor" || probe.name == "route") && !existing {
					continue // no such row: it would read as held
				}
				var got int64
				err := blocker.QueryRowContext(ctx, probe.q, probe.id).Scan(&got)
				if held := errors.Is(err, sql.ErrNoRows); held != probe.held || err != nil && !held {
					t.Errorf("%s: held=%v want %v (%v)", probe.name, held, probe.held, err)
				}
			}
			check(t, blocker.Rollback())
			check(t, <-done)
		})
	}
}

// The live descriptor is locked before the hold's content: held at the
// hold row, the settlement already owns the descriptor, and not yet the
// dispatch row.
func TestSettleDescriptorBeforeContent(t *testing.T) {
	s, db, clock := newTestStore(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("row lock probe")
	}
	ctx := t.Context()
	j, d := openAdd(t, s, clock, 911)
	vaultRow(t, db, "vk-first")
	hold := must(s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hashA, VaultKey: "vk-first"}))
	pub := pubFor(d, "T1")
	pub.Hold.VaultKey = "vk-first"
	in := Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1"}, Publication: pub}
	blocker, done := blockedWriter(t, db, "SELECT id FROM keep_holds WHERE id=? FOR UPDATE", hold.ID, func(ctx context.Context, tx *sql.Tx) error {
		_, err := s.WithTx(tx).SettleDispatch(ctx, inline(j), in, park)
		return err
	})
	var row int64
	check(t, db.QueryRowContext(ctx, `SELECT id FROM keep_dispatches WHERE dispatch_id=?`, d.ID).Scan(&row))
	for _, probe := range []struct {
		name, q string
		id      any
		held    bool
	}{
		{"vault descriptor", `SELECT 1 FROM vault_releases WHERE key=? FOR UPDATE SKIP LOCKED`, "vk-first", true},
		{"dispatch", `SELECT id FROM keep_dispatches WHERE id=? FOR UPDATE SKIP LOCKED`, row, false},
	} {
		var got any
		err := blocker.QueryRowContext(ctx, probe.q, probe.id).Scan(&got)
		if held := errors.Is(err, sql.ErrNoRows); held != probe.held || err != nil && !held {
			t.Errorf("%s: held=%v want %v (%v)", probe.name, held, probe.held, err)
		}
	}
	check(t, blocker.Rollback())
	check(t, <-done)
}

// Every statement of a settlement reads one row through a unique or
// primary key, on tables of about 16,000 open dispatches, holds and routes,
// on SQLite and PostgreSQL, under custom and generic plans: no table scan,
// no sort.
func TestSettlePlans(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	pg := store.DialectOf(db) == store.Postgres
	j, d := openAdd(t, s, clock, 1)
	h := must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: hashA}))
	check(t, s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "rd-1", AccountFP: "acct-1", ItemID: "T1", Origin: OriginMatched, Status: RoutePresent}))
	for i := range 14 {
		x, shift := "'-"+fmt.Sprint(i)+"'", fmt.Sprint(1<<i)
		_ = must(db.ExecContext(ctx, `INSERT INTO keep_dispatches(`+dispatchColumns+`)
 SELECT dispatch_id||`+x+`,provider_id,provider_kind,account_fp||`+x+`,credential_fp,content_key||`+x+`,selection,release_id,release_name,release_size,private,target,purpose,cached_only,backup,job_id+`+shift+`,keep_id+`+shift+`,title_key+`+shift+`,claim_id,install_id,node,epoch,state,charged,item_kind,item_id,queue_id,selected,select_count,authorized_at,read_at,updated_at FROM keep_dispatches`))
		_ = must(db.ExecContext(ctx, `INSERT INTO keep_holds(release_id,protocol,content_key,created_at) SELECT release_id,protocol,content_key||`+x+`,created_at FROM keep_holds`))
		_ = must(db.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,origin,status,updated_at)
 SELECT h.id,r.provider_id,r.account_fp,r.item_id,r.origin,r.status,r.updated_at FROM keep_routes r JOIN keep_holds o ON o.id=r.hold_id JOIN keep_holds h ON h.content_key=o.content_key||`+x))
	}
	// A binding and a finished job for every hold.
	_ = must(db.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key,hold_id) SELECT ?,10000000+id,id FROM keep_holds`, j.KeepID))
	_ = must(db.ExecContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,created_at,updated_at)
 SELECT keep_id,title_key,1,1,'add','done',0,0 FROM keep_bindings WHERE title_key>=10000000`))
	for _, table := range []string{"keep_dispatches", "keep_routes", "keep_holds", "keep_bindings", "keep_jobs"} {
		_ = must(db.ExecContext(ctx, "ANALYZE "+table))
	}
	byID := "autoindex_keep_dispatches|keep_dispatches_dispatch_id_key"
	plans := []planRow{
		{"row", byID, settleRowSQL, []any{d.ID}},
		{"binding", "autoindex_keep_bindings|keep_bindings_pkey|keep_bindings_title", settleBindingSQL, []any{j.KeepID, j.TitleKey}},
		{"route", "autoindex_keep_holds&autoindex_keep_routes|keep_holds_protocol_content_key_key&keep_routes_pkey|keep_holds_protocol_content_key_key&keep_routes_by_item", settleRouteSQL, []any{"torrent", hashA, "rd-1", "acct-1", "T1"}},
		{"charge", byID, settleChargeSQL, []any{d.ID}},
		{"delete", byID, settleDeleteSQL, []any{d.ID}},
		{"release", byID, settleReleaseSQL, []any{d.ID, DispatchAuthorized}},
		{"move", byID, settleMoveSQL, []any{"pending", "T1", "", 1, 1, d.ID}},
		{"ended job", "INTEGER PRIMARY KEY|keep_jobs_pkey", settleJobSQL, []any{1, 1, "[]", 1, j.ID}},
		{"ended job, unreadable attempts", "INTEGER PRIMARY KEY|keep_jobs_pkey", settleChargeOnly, []any{1, j.ID}},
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
			scans := scanned.FindAllString(plan, -1)
			if !ok || len(scans) > 0 || strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "Sort") {
				t.Errorf("%s (%s) does not read %s alone (scans %v):\n%s", q.name, mode, q.index, scans, plan)
			}
		}
	}
}

// The decision comes from the dispatch as locked, not as first read: a
// deadline pushed by a transaction that held the row while the settlement
// waited for it is kept.
func TestSettleDecidesFromLockedRow(t *testing.T) {
	s, db, clock := newTestStore(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("row lock probe")
	}
	ctx := t.Context()
	clock.db = testEpoch
	j, d := openAdd(t, s, clock, 951)
	clock.db = testEpoch.Add(2 * time.Minute)
	j = renew(t, s, clock, j)
	var row int64
	check(t, db.QueryRowContext(ctx, `SELECT id FROM keep_dispatches WHERE dispatch_id=?`, d.ID).Scan(&row))
	in := Settlement{DispatchID: d.ID, Reading: Reading{State: ReadFailed, At: clock.db}}
	blocker, done := blockedWriter(t, db, "UPDATE keep_dispatches SET read_at=read_at+1200000 WHERE id=?", row, func(ctx context.Context, tx *sql.Tx) error {
		_, err := s.WithTx(tx).SettleDispatch(ctx, inline(j), in, park)
		return err
	})
	check(t, blocker.Commit())
	check(t, <-done)
	if got, _ := openRow(t, db, d.ID); !got.ReadAt.Equal(d.ReadAt.Add(20 * time.Minute)) {
		t.Fatalf("read at +%v, want the pushed +%v", got.ReadAt.Sub(testEpoch), d.ReadAt.Add(20*time.Minute).Sub(testEpoch))
	}
}

// A publication must be the decision's item on the dispatch's content; its
// route always lands on the dispatch's own provider and account. A match
// needs its live vault descriptor; an item the add created does not.
func TestSettlePublicationShape(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	ready := func(d Dispatch, pub *Publication) Settlement {
		r := Receipt{Outcome: ReceiptReady, ItemID: "T1"}
		if pub.Binding.FilePath == "created" {
			r.ClaimID, r.Origin, r.Proof = d.ClaimID, ClaimOriginCreated, ClaimProofStrong
		}
		return Settlement{DispatchID: d.ID, Receipt: r, Publication: pub}
	}
	gone := func(created bool) func(Dispatch) *Publication {
		return func(d Dispatch) *Publication {
			p := pubFor(d, "T1")
			p.Hold.VaultKey = "vk-gone"
			if created {
				p.Binding.FilePath = "created"
			}
			return p
		}
	}
	for i, tc := range []struct {
		name string
		pub  func(Dispatch) *Publication
		ok   bool
	}{
		{"another item", func(d Dispatch) *Publication { return pubFor(d, "T2") }, false},
		{"other content", func(d Dispatch) *Publication {
			p := pubFor(d, "T1")
			p.Hold.ContentKey = hashB
			return p
		}, false},
		{"route names another account", func(d Dispatch) *Publication {
			p := pubFor(d, "T1")
			p.Route.ProviderID, p.Route.AccountFP = "other-provider", "other-account"
			return p
		}, true},
		{"match without its live descriptor", gone(false), false},
		{"created item without a live descriptor", gone(true), true},
	} {
		clock.db = testEpoch
		j, d := openAdd(t, s, clock, int64(961+i))
		before := snapshot(t, db)
		_, err := s.SettleDispatch(ctx, inline(j), ready(d, tc.pub(d)), park)
		if !tc.ok {
			if err == nil {
				t.Errorf("%s: settled", tc.name)
			} else if snapshot(t, db) != before {
				t.Errorf("%s: refused settlement wrote", tc.name)
			}
			continue
		}
		check(t, err)
		var own, other int
		check(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_routes r JOIN keep_bindings b ON b.hold_id=r.hold_id WHERE b.keep_id=? AND r.item_id='T1' AND r.provider_id=? AND r.account_fp=?`, j.KeepID, d.ProviderID, d.AccountFP).Scan(&own))
		check(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_routes WHERE account_fp='other-account'`).Scan(&other))
		if own != 1 || other != 0 {
			t.Errorf("%s: %d routes on the dispatch's account, %d on another", tc.name, own, other)
		}
	}
}

// vaultRow is a live vault descriptor with key.
func vaultRow(t *testing.T, db *sql.DB, key string) {
	t.Helper()
	_ = must(db.ExecContext(t.Context(), `INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info)
 VALUES(?,'torrent','n','t',0,0,0,0,0,0,'',0,0,0,'','',0,0,0,'','{}')`, key))
}

// The database time is read after the last lock a settlement can wait for:
// a lease that ends while the settlement waits for the leadership row
// refuses it, and nothing is written.
func TestSettleLeaderWait(t *testing.T) {
	s, db, clock := newTestStore(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("row lock probe")
	}
	ctx := t.Context()
	j, d := openAdd(t, s, clock, 921)
	_ = must(db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,3,'a',0)`))
	before := snapshot(t, db)
	in := Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptRejected}}
	blocker, done := blockedWriter(t, db, "SELECT id FROM cluster_leader WHERE id=? FOR UPDATE", 1, func(ctx context.Context, tx *sql.Tx) error {
		_, err := s.WithTx(tx).SettleDispatch(ctx, Settler{Node: "a", Epoch: 3, Owner: j}, in, park)
		return err
	})
	clock.db = j.LeaseUntil
	check(t, blocker.Rollback())
	if err := <-done; !errors.Is(err, ErrStale) {
		t.Fatalf("settled after the lease ended while waiting: %v", err)
	}
	if snapshot(t, db) != before {
		t.Fatal("a refused settlement wrote")
	}
	// Reconciliation for an ended job: an hour passes while it waits, and
	// the row's next reading is still after the settlement.
	must(s.SupersedeJob(ctx, must(s.Job(ctx, j.ID)), JobRetry))
	failed := Settlement{DispatchID: d.ID, Reading: Reading{State: ReadFailed, At: clock.db}}
	blocker, done = blockedWriter(t, db, "SELECT id FROM cluster_leader WHERE id=? FOR UPDATE", 1, func(ctx context.Context, tx *sql.Tx) error {
		_, err := s.WithTx(tx).SettleDispatch(ctx, Settler{Node: "a", Epoch: 3}, failed, park)
		return err
	})
	clock.db = clock.db.Add(time.Hour)
	check(t, blocker.Rollback())
	check(t, <-done)
	if row, open := openRow(t, db, d.ID); !open || !row.ReadAt.After(clock.db) {
		t.Fatalf("open=%v, next reading +%v is not after the settlement +%v", open, row.ReadAt.Sub(testEpoch), clock.db.Sub(testEpoch))
	}
}

// Every transition that leaves the row open (wait, follow, resume) is due
// exactly at the latest of its own deadline, the row's read_at, the
// provider's retry time and 60 s after the latest send.
func TestSettleDeadlineFloors(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	sec := time.Second
	at := testEpoch.Add(61 * sec)
	n := int64(1000)
	for _, ev := range []struct {
		name     string
		action   DispatchAction
		own      time.Time
		in       Settlement
		selected bool
	}{
		{"failed reading", DispatchWait, at.Add(45 * sec), Settlement{Reading: Reading{State: ReadFailed, At: at}}, false},
		{"early absence", DispatchWait, at.Add(time.Millisecond), Settlement{Reading: complete(testEpoch.Add(30*sec), ItemAbsent, "")}, false},
		{"usable, no publication", DispatchWait, at.Add(DownloadRecheck), Settlement{Reading: complete(at, ItemUsable, "T1")}, false},
		{"follow", DispatchFollow, at.Add(DownloadRecheck), Settlement{Receipt: Receipt{Outcome: ReceiptPending, ItemID: "T1"}}, false},
		{"resume", DispatchResume, at.Add(DownloadRecheck), Settlement{Receipt: Receipt{Outcome: ReceiptInterrupted, ItemID: "T1"}}, true},
	} {
		for _, push := range []time.Duration{0, 20 * time.Minute} {
			for _, retry := range []time.Duration{0, time.Hour} {
				for _, sent := range []time.Duration{0, 10 * time.Minute} {
					n++
					clock.db = testEpoch
					j, d := openAdd(t, s, clock, n)
					if ev.selected {
						d = must(s.BindSelection(ctx, d.ID, "T1", []string{"1"}))
					}
					if push > 0 {
						_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET read_at=? WHERE dispatch_id=?`, ms(testEpoch.Add(push)), d.ID))
					}
					old, _ := openRow(t, db, d.ID)
					clock.db = at
					j = renew(t, s, clock, j)
					in := ev.in
					in.DispatchID = d.ID
					want := max(ms(ev.own), ms(old.ReadAt))
					if retry > 0 {
						in.RetryAt = testEpoch.Add(retry)
						want = max(want, ms(in.RetryAt))
					}
					if sent > 0 {
						in.SentBy = testEpoch.Add(sent)
						want = max(want, ms(in.SentBy.Add(DispatchReadAfter)))
					}
					out := must(s.SettleDispatch(ctx, inline(j), in, park))
					row, open := openRow(t, db, d.ID)
					if out.Decision.Action != ev.action || !open || ms(row.ReadAt) != want || ms(out.ReadAt) != want {
						t.Errorf("%s, pushed %v, retry %v, sent %v: %v open=%v read at +%v, want +%v", ev.name, push, retry, sent,
							out.Decision.Action, open, row.ReadAt.Sub(testEpoch), fromMS(want).Sub(testEpoch))
					}
				}
			}
		}
	}
}

// One add has one item. The items the row, the receipt and the reading
// name must agree wherever they are named, and so must their queue
// entries; evidence naming two is refused with nothing written (the row
// stays for reconciliation), and an open row's recorded item, with its
// selection, never changes.
func TestSettleItemIdentity(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	at := testEpoch.Add(61 * time.Second)
	n := int64(1100)
	distinct := func(ids ...string) (string, int) {
		var first string
		seen := map[string]bool{}
		for _, id := range ids {
			if id != "" {
				if first == "" {
					first = id
				}
				seen[id] = true
			}
		}
		return first, len(seen)
	}
	settle := func(name string, row func(Dispatch), in Settlement, ids []string, queue bool) {
		t.Helper()
		n++
		clock.db = testEpoch
		j, d := openAdd(t, s, clock, n)
		row(d)
		old, _ := openRow(t, db, d.ID)
		clock.db = at
		j = renew(t, s, clock, j)
		before := snapshot(t, db)
		in.DispatchID = d.ID
		_, err := s.SettleDispatch(ctx, inline(j), in, park)
		agreed, count := distinct(ids...)
		got, open := openRow(t, db, d.ID)
		switch {
		case count > 1 && !errors.Is(err, ErrStale):
			t.Errorf("%s: two identities settled (%v)", name, err)
		case count > 1 && snapshot(t, db) != before:
			t.Errorf("%s: refused settlement wrote", name)
		case count <= 1 && err != nil:
			t.Errorf("%s: %v", name, err)
		case count <= 1 && open && !queue && got.ItemID != agreed:
			t.Errorf("%s: row item %q, want %q", name, got.ItemID, agreed)
		case count <= 1 && open && queue && got.QueueID != "" && got.QueueID != agreed:
			t.Errorf("%s: row queue %q, want %q", name, got.QueueID, agreed)
		case open && got.SelectCount != old.SelectCount:
			t.Errorf("%s: selection changed", name)
		}
	}
	for _, rowItem := range []string{"", "A"} {
		for _, selected := range []bool{false, true} {
			if selected && rowItem == "" {
				continue
			}
			for _, rc := range []string{"", "A", "B"} {
				for _, rd := range []string{"", "A", "B"} {
					row := func(d Dispatch) {
						switch {
						case selected:
							must(s.BindSelection(ctx, d.ID, rowItem, []string{"1"}))
						case rowItem != "":
							_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET item_id=?,state='pending' WHERE dispatch_id=?`, rowItem, d.ID))
						}
					}
					var in Settlement
					if rc != "" {
						in.Receipt = Receipt{Outcome: ReceiptPending, ItemID: rc}
					}
					if rd != "" {
						in.Reading = complete(at, ItemTransfer, rd)
					}
					settle(fmt.Sprintf("row %q selected=%v receipt %q reading %q", rowItem, selected, rc, rd), row, in, []string{rowItem, rc, rd}, false)
				}
			}
		}
	}
	for _, rowQueue := range []string{"", "Q"} {
		for _, rc := range []string{"", "Q", "R"} {
			for _, rd := range []string{"", "Q", "R"} {
				row := func(d Dispatch) {
					if rowQueue != "" {
						_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET queue_id=?,state='pending' WHERE dispatch_id=?`, rowQueue, d.ID))
					}
				}
				var in Settlement
				if rc != "" {
					in.Receipt = Receipt{Outcome: ReceiptPending, QueueID: rc}
				}
				if rd != "" {
					in.Reading = Reading{State: ReadComplete, At: at, Item: ItemTransfer, QueueID: rd}
				}
				settle(fmt.Sprintf("row queue %q receipt queue %q reading queue %q", rowQueue, rc, rd), row, in, []string{rowQueue, rc, rd}, true)
			}
		}
	}
}

// The attempt record says what happened, from the decision before any
// rewrite: a follow closed because its job ended was sent, never
// not-arrived; and an already charged row adds an entry only for new
// information.
func TestSettleAttemptsTruthful(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	pending := Receipt{Outcome: ReceiptPending, ItemID: "T1"}
	attempts := func(j Job) []string {
		var out []string
		for _, a := range must(s.Job(ctx, j.ID)).Attempts {
			out = append(out, a.Outcome)
		}
		return out
	}
	// A follow for a job that ended closes the row and records the send.
	clock.db = testEpoch
	j, d := openAdd(t, s, clock, 1201)
	must(s.SupersedeJob(ctx, j, JobRetry))
	must(s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Receipt: pending}, park))
	if got := attempts(j); !slices.Equal(got, []string{"sent"}) || must(s.Job(ctx, j.ID)).Adds != 1 {
		t.Errorf("ended job's follow: %v", got)
	}
	// Charged and recorded as sent; closed later for the ended job: nothing new.
	clock.db = testEpoch
	j, d = openAdd(t, s, clock, 1202)
	must(s.SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: pending}, park))
	must(s.SupersedeJob(ctx, must(s.Job(ctx, j.ID)), JobRetry))
	must(s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Receipt: pending}, park))
	if got := attempts(j); !slices.Equal(got, []string{"sent"}) || must(s.Job(ctx, j.ID)).Adds != 1 {
		t.Errorf("already charged, nothing new: %v", got)
	}
	// Charged and recorded as sent; the item failed later: new information.
	clock.db = testEpoch
	j, d = openAdd(t, s, clock, 1203)
	must(s.SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: pending}, park))
	clock.db = testEpoch.Add(6 * time.Minute)
	must(s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Reading: complete(clock.db, ItemFailed, "T1")}, park))
	if got := attempts(j); !slices.Equal(got, []string{"sent", "failed"}) || must(s.Job(ctx, j.ID)).Adds != 1 {
		t.Errorf("already charged, then failed: %v", got)
	}
}

// A job that ended with an unreadable attempt list does not hold its
// dispatch: the row is settled, the list stays as it is, and adds grow only
// when this settlement charges the row. An active job with one (queued,
// waiting or running) is refused with ErrInvalidJob before any authority
// check, and its continuation is never computed.
func TestSettleInvalidJob(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	n := int64(1300)
	corrupt := func(j Job, status string) {
		_ = must(db.ExecContext(ctx, `UPDATE keep_jobs SET status=?,owner_node=CASE WHEN ?='running' THEN owner_node ELSE '' END,lease_until=CASE WHEN ?='running' THEN lease_until ELSE 0 END,attempts='{' WHERE id=?`, status, status, status, j.ID))
	}
	stored := func(j Job) (int, string) {
		var adds int
		var list string
		check(t, db.QueryRowContext(ctx, `SELECT adds,attempts FROM keep_jobs WHERE id=?`, j.ID).Scan(&adds, &list))
		return adds, list
	}
	for _, tc := range []struct {
		name    string
		charged bool // charged by an earlier settlement, before the job ended
		in      func(Dispatch) Settlement
		open    bool
		adds    int
	}{
		{"close, charged now", false, func(d Dispatch) Settlement { return Settlement{Receipt: Receipt{Outcome: ReceiptRejected}} }, false, 1},
		{"wait", false, func(d Dispatch) Settlement { return Settlement{Reading: Reading{State: ReadFailed, At: clock.db}} }, true, 0},
		{"release", false, func(d Dispatch) Settlement { return Settlement{Receipt: Receipt{Outcome: ReceiptUnsent}} }, false, 0},
		{"close, charged before", true, func(d Dispatch) Settlement { return Settlement{Receipt: Receipt{Outcome: ReceiptRejected}} }, false, 1},
	} {
		n++
		clock.db = testEpoch
		j, d := openAdd(t, s, clock, n)
		if tc.charged {
			must(s.SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptPending, ItemID: "T1"}}, park))
		}
		corrupt(j, "failed")
		in := tc.in(d)
		in.DispatchID = d.ID
		clock.db = testEpoch.Add(6 * time.Minute)
		if _, err := s.SettleDispatch(ctx, leader, in, park); err != nil {
			t.Fatalf("ended job, %s: %v", tc.name, err)
		}
		adds, list := stored(j)
		if _, open := openRow(t, db, d.ID); open != tc.open || adds != tc.adds || list != "{" {
			t.Errorf("ended job, %s: open=%v adds=%d attempts %q", tc.name, open, adds, list)
		}
	}
	for _, status := range []string{"queued", "waiting", "running"} {
		n++
		clock.db = testEpoch
		j, d := openAdd(t, s, clock, n)
		corrupt(j, status)
		before := snapshot(t, db)
		called := false
		next := func(j Job, out Settled, now time.Time) (Job, error) { called = true; return park(j, out, now) }
		if _, err := s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptRejected}}, next); !errors.Is(err, ErrInvalidJob) || called || snapshot(t, db) != before {
			t.Errorf("active %s job: %v, continuation called %v", status, err, called)
		}
	}
}

// A row without an authorization time is malformed: whatever its reading
// saw, it waits, uncharged, and never less than a well-formed row of
// unknown age. Its backoff runs from updated_at, which such a wait keeps;
// with no stamp at all its age is unknown and every wait is the longest
// backoff step.
func TestSettleZeroAuthorization(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	at := testEpoch.Add(2 * time.Minute)
	n := int64(1600)
	for _, stamp := range []bool{true, false} {
		for _, reading := range []struct {
			name string
			in   func(Dispatch) Settlement
		}{
			{"failed", func(d Dispatch) Settlement { return Settlement{Reading: Reading{State: ReadFailed, At: at}} }},
			{"absent", func(d Dispatch) Settlement { return Settlement{Reading: complete(at, ItemAbsent, "")} }},
			{"usable", func(d Dispatch) Settlement {
				return Settlement{Reading: complete(at, ItemUsable, "T1"), Publication: pubFor(d, "T1")}
			}},
		} {
			for _, jitter := range []float64{0, 1} {
				n++
				clock.db = testEpoch
				j, d := openAdd(t, s, clock, n)
				updated := int64(0)
				if stamp {
					updated = ms(testEpoch)
				}
				_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET authorized_at=0,read_at=0,updated_at=? WHERE dispatch_id=?`, updated, d.ID))
				clock.db = at
				j = renew(t, s, clock, j)
				in := reading.in(d)
				in.DispatchID, in.Jitter = d.ID, jitter
				want := at.Add(Backoff(2*time.Minute, jitter))
				if !stamp {
					want = at.Add(map[float64]time.Duration{0: 24 * time.Minute, 1: 30 * time.Minute}[jitter])
				}
				out := must(s.SettleDispatch(ctx, inline(j), in, park))
				row, open := openRow(t, db, d.ID)
				if out.Decision.Action != DispatchWait || out.Charged || !open || !row.ReadAt.Equal(want) || ms(row.UpdatedAt) != updated {
					t.Errorf("stamp %v, %s reading, jitter %v: %v charged=%v open=%v read at +%v, want +%v; updated_at %d", stamp, reading.name, jitter,
						out.Decision.Action, out.Charged, open, row.ReadAt.Sub(at), want.Sub(at), ms(row.UpdatedAt))
				}
			}
		}
	}
}

// Evidence naming two items is refused whatever the decision would have
// been (bind, release, wait, resume, close); the same evidence naming one
// item reaches that decision. A queue entry becoming an item is no
// conflict: item and queue IDs are separate, and the queue ID is cleared.
func TestSettleIdentityEveryDecision(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	at := testEpoch.Add(61 * time.Second)
	n := int64(1700)
	pending := func(item string) func(Dispatch) {
		return func(d Dispatch) {
			_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET item_id=?,state='pending' WHERE dispatch_id=?`, item, d.ID))
		}
	}
	for _, tc := range []struct {
		name          string
		row           func(Dispatch)
		agree, differ func(Dispatch) Settlement
		action        DispatchAction
	}{
		{"bind", pending("A"),
			func(d Dispatch) Settlement {
				return Settlement{Receipt: Receipt{Outcome: ReceiptReady, ItemID: "A"}, Publication: pubFor(d, "A")}
			},
			func(d Dispatch) Settlement {
				return Settlement{Receipt: Receipt{Outcome: ReceiptReady, ItemID: "B"}, Publication: pubFor(d, "B")}
			}, DispatchBind},
		{"release", func(Dispatch) {},
			func(Dispatch) Settlement { return Settlement{Receipt: Receipt{Outcome: ReceiptUnsent}} },
			func(Dispatch) Settlement {
				return Settlement{Receipt: Receipt{Outcome: ReceiptUnsent, ItemID: "A"}, Reading: complete(at, ItemTransfer, "B")}
			}, DispatchRelease},
		{"wait", pending("A"),
			func(Dispatch) Settlement { return Settlement{Reading: Reading{State: ReadFailed, At: at, ItemID: "A"}} },
			func(Dispatch) Settlement { return Settlement{Reading: Reading{State: ReadFailed, At: at, ItemID: "B"}} }, DispatchWait},
		{"resume", func(d Dispatch) { must(s.BindSelection(ctx, d.ID, "A", []string{"1"})) },
			func(Dispatch) Settlement {
				return Settlement{Receipt: Receipt{Outcome: ReceiptInterrupted, ItemID: "A"}}
			},
			func(Dispatch) Settlement {
				return Settlement{Receipt: Receipt{Outcome: ReceiptInterrupted, ItemID: "A"}, Reading: complete(at, ItemTransfer, "B")}
			}, DispatchResume},
		{"close", pending("A"),
			func(Dispatch) Settlement { return Settlement{Receipt: Receipt{Outcome: ReceiptRejected}} },
			func(Dispatch) Settlement { return Settlement{Receipt: Receipt{Outcome: ReceiptRejected, ItemID: "B"}} }, DispatchClose},
	} {
		for _, conflict := range []bool{false, true} {
			n++
			clock.db = testEpoch
			j, d := openAdd(t, s, clock, n)
			tc.row(d)
			clock.db = at
			j = renew(t, s, clock, j)
			in := tc.agree(d)
			if conflict {
				in = tc.differ(d)
			}
			in.DispatchID = d.ID
			before := snapshot(t, db)
			out, err := s.SettleDispatch(ctx, inline(j), in, park)
			switch {
			case conflict && (!errors.Is(err, ErrStale) || snapshot(t, db) != before):
				t.Errorf("%s with two items: %v", tc.name, err)
			case !conflict && (err != nil || out.Decision.Action != tc.action):
				t.Errorf("%s with one item: %v %v", tc.name, out.Decision.Action, err)
			}
		}
	}
	// A queue entry becomes an item.
	clock.db = testEpoch
	j, d := openAdd(t, s, clock, n+1)
	_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET queue_id='Q',state='pending' WHERE dispatch_id=?`, d.ID))
	clock.db = at
	j = renew(t, s, clock, j)
	in := Settlement{DispatchID: d.ID, Reading: Reading{State: ReadComplete, At: at, Item: ItemTransfer, ItemID: "T1", QueueID: "Q"}}
	if out, err := s.SettleDispatch(ctx, inline(j), in, park); err != nil || out.Decision.Action != DispatchFollow {
		t.Fatalf("promotion: %+v %v", out, err)
	}
	if row, open := openRow(t, db, d.ID); !open || row.ItemID != "T1" || row.QueueID != "" {
		t.Errorf("promotion: open=%v item %q queue %q", open, row.ItemID, row.QueueID)
	}
}

// A title re-keyed after the add: the settlement publishes to the job's
// binding under the job's current title key, not the row's.
func TestSettleAfterRekey(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	clock.db = testEpoch
	j, d := openAdd(t, s, clock, 1401)
	key := core.MovieKey(91401)
	_ = must(db.ExecContext(ctx, `UPDATE keep_titles SET title_key=? WHERE id=?`, key, j.KeepID))
	_ = must(db.ExecContext(ctx, `UPDATE keep_bindings SET title_key=? WHERE keep_id=?`, key, j.KeepID))
	if j = must(s.Job(ctx, j.ID)); j.TitleKey != key || d.TitleKey == key {
		t.Fatalf("fixture: job title %v, row title %v", j.TitleKey, d.TitleKey)
	}
	clock.db = testEpoch.Add(time.Minute)
	j = renew(t, s, clock, j)
	in := Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1"}, Publication: pubFor(d, "T1")}
	if out := must(s.SettleDispatch(ctx, inline(j), in, park)); !out.Bound {
		t.Fatalf("%+v", out)
	}
	if b := must(s.Bindings(ctx, j.KeepID))[0]; b.TitleKey != key || b.HoldID == 0 {
		t.Errorf("binding %+v", b)
	}
}

// The owner's inline settlement is the runner's own progress and announces
// no change; a reconciliation settlement is a change: it notifies in its
// transaction and wakes after commit.
func TestSettleChanges(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	var inTx, after int
	defer s.OnChangeTx(func(context.Context, *sql.Tx) error { inTx++; return nil })()
	defer s.OnChange(func(context.Context) { after++ })()
	clock.db = testEpoch
	j, d := openAdd(t, s, clock, 1501)
	inTx, after = 0, 0
	must(s.SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptPending, ItemID: "T1"}}, park))
	if inTx != 0 || after != 0 {
		t.Errorf("inline: %d in the transaction, %d after", inTx, after)
	}
	clock.db = testEpoch.Add(6 * time.Minute)
	inTx, after = 0, 0
	must(s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptRejected}}, park))
	if inTx != 1 || after != 1 {
		t.Errorf("reconciliation: %d in the transaction, %d after", inTx, after)
	}
}
