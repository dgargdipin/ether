package keep

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Reconciliation never publishes: a settlement by the leader (Owner zero)
// that carries a publication is refused with nothing written, whatever the
// job and the evidence. Only the job's owner, inline, publishes.
func TestReconcileNeverPublishes(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	for i, status := range []JobStatus{JobParked, JobQueued, JobCancelled} {
		j, d := openAdd(t, s, clock, int64(6100+i))
		asJob(t, s, j, status, testEpoch.Add(time.Minute))
		clock.db = testEpoch.Add(10 * time.Minute)
		for _, in := range []Settlement{
			{DispatchID: d.ID, Reading: complete(clock.db, ItemUsable, "T1"), Publication: pubFor(d, "T1")},
			{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1"}, Publication: pubFor(d, "T1")},
		} {
			before := snapshot(t, db)
			if _, err := s.SettleDispatch(ctx, leader, in, park); err == nil || snapshot(t, db) != before {
				t.Errorf("%s: %v, rows changed %v", status, err, snapshot(t, db) != before)
			}
		}
		clock.db = testEpoch
	}
	// The owner, inline, still publishes.
	j, d := openAdd(t, s, clock, 6110)
	out := must(s.SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptReady, ItemID: "T1"}, Publication: pubFor(d, "T1")}, park))
	if !out.Bound {
		t.Fatalf("inline: %+v", out)
	}
}

// A wait keeps a deadline still ahead of the settlement; a deadline already
// passed is kept only for a complete reading with a time (merely early: it
// waits exactly until a fresh reading can decide). Any other passed
// deadline, or a wait with no evidence at all, backs off: never a retry
// 1 ms after the settlement.
func TestReconcileWaitTable(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	const (
		exact   = "exact"
		backoff = "backoff"
	)
	type evidence struct {
		name string
		in   func(at time.Time) Settlement
	}
	evidences := []evidence{
		{"no evidence", func(time.Time) Settlement { return Settlement{} }},
		{"uncertain receipt", func(time.Time) Settlement { return Settlement{Receipt: Receipt{Outcome: ReceiptUncertain}} }},
		{"claim without a reading", func(time.Time) Settlement {
			return Settlement{Claim: Claim{State: ClaimAcked, Origin: ClaimOriginUnknown, KeepLane: true, ClaimID: "x", InstallID: "y", ItemID: "T1"}}
		}},
		{"failed reading", func(at time.Time) Settlement { return Settlement{Reading: Reading{State: ReadFailed, At: at}} }},
		{"failed reading, no time", func(time.Time) Settlement { return Settlement{Reading: Reading{State: ReadFailed}} }},
		{"partial reading", func(at time.Time) Settlement { return Settlement{Reading: Reading{State: ReadPartial, At: at}} }},
		{"partial reading, no time", func(time.Time) Settlement { return Settlement{Reading: Reading{State: ReadPartial}} }},
		{"complete reading, early", func(time.Time) Settlement {
			return Settlement{Reading: complete(testEpoch.Add(30*time.Second), ItemAbsent, "")}
		}},
		{"complete reading, no time", func(time.Time) Settlement { return Settlement{Reading: complete(time.Time{}, ItemAbsent, "")} }},
	}
	// want[evidence][deadline ahead?]
	want := map[string][2]string{ // [ahead, passed]
		"no evidence":               {backoff, backoff},
		"uncertain receipt":         {exact, backoff},
		"claim without a reading":   {exact, backoff},
		"failed reading":            {exact, backoff},
		"failed reading, no time":   {exact, backoff},
		"partial reading":           {exact, backoff},
		"partial reading, no time":  {exact, backoff},
		"complete reading, early":   {exact, exact},
		"complete reading, no time": {exact, backoff},
	}
	n := int64(6200)
	for _, ev := range evidences {
		for p, at := range []time.Time{testEpoch.Add(30 * time.Second), testEpoch.Add(10 * time.Minute)} {
			for _, inlineCaller := range []bool{true, false} {
				if ev.name == "uncertain receipt" && !inlineCaller {
					continue // receipts are the owner's
				}
				n++
				clock.db = testEpoch
				j, d := openAdd(t, s, clock, n)
				if !inlineCaller {
					asJob(t, s, j, JobParked, testEpoch.Add(time.Minute))
				}
				clock.db = at
				by := leader
				if inlineCaller {
					by = inline(rerun(t, s, clock, j.ID))
				}
				in := ev.in(at)
				in.DispatchID, in.SentBy = d.ID, sentBy(testEpoch)
				out, err := s.SettleDispatch(ctx, by, in, park)
				name := fmt.Sprintf("%s, at +%v, inline %v", ev.name, at.Sub(testEpoch), inlineCaller)
				if err != nil || out.Decision.Action != DispatchWait {
					t.Errorf("%s: %v %+v", name, err, out.Decision)
					continue
				}
				// The row's point: read_at (authorization + 60 s) and SentBy + 60 s.
				gate := testEpoch.Add(DispatchSendBound + DispatchReadAfter)
				floor := later(gate, at.Add(time.Millisecond))
				got := out.ReadAt
				switch want[ev.name][p] {
				case exact:
					if !got.Equal(floor) {
						t.Errorf("%s: reads at +%v, want +%v", name, got.Sub(testEpoch), floor.Sub(testEpoch))
					}
				case backoff:
					if got.Before(later(gate, at.Add(30*time.Second))) || got.After(later(gate, at.Add(30*time.Minute))) {
						t.Errorf("%s: reads at +%v, want a backoff after +%v", name, got.Sub(testEpoch), at.Sub(testEpoch))
					}
				}
			}
		}
	}
}

// No evidence at all backs off even before the row's deadline: without a
// send bound the deadline is the row's own (authorization + 60 s), and the
// wait is still at least 30 s.
func TestReconcileNoEvidenceBacksOff(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	for i, inlineCaller := range []bool{true, false} {
		clock.db = testEpoch
		j, d := openAdd(t, s, clock, int64(6500+i))
		by := inline(j)
		if !inlineCaller {
			asJob(t, s, j, JobParked, testEpoch.Add(time.Minute))
			by = leader
		}
		clock.db = testEpoch.Add(40 * time.Second)
		if inlineCaller {
			by = inline(renew(t, s, clock, j))
		}
		out := must(s.SettleDispatch(ctx, by, Settlement{DispatchID: d.ID}, park))
		if out.ReadAt.Before(clock.db.Add(30 * time.Second)) {
			t.Errorf("inline %v: reads at +%v", inlineCaller, out.ReadAt.Sub(testEpoch))
		}
	}
}

// A row the leader cannot read or settle never stops a walk: pages return
// it marked and go on, and DeferDispatch moves it later by its key without
// decoding it or reading its job. It is not due again before its new time,
// also for a new store over the same database (a restart); then it is due
// again, still marked.
func TestReconcileUnreadableRows(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	var ids []string
	for i := range 5 {
		_, d := openAdd(t, s, clock, int64(6300+i))
		ids = append(ids, d.ID)
	}
	_ = must(db.ExecContext(ctx, `UPDATE keep_jobs SET status='queued',owner_node='',lease_until=0`))
	_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET selected='{not json' WHERE dispatch_id=?`, ids[2]))
	clock.db = testEpoch.Add(10 * time.Minute)
	marked := func(rows []Dispatch) (seen []string, bad []string) {
		for _, d := range rows {
			seen = append(seen, d.ID)
			if d.Unreadable {
				bad = append(bad, d.ID)
			}
		}
		return seen, bad
	}
	due, _, err := s.DueDispatches(ctx, DueCursor{}, 10)
	check(t, err)
	if seen, bad := marked(due); len(seen) != 5 || len(bad) != 1 || bad[0] != ids[2] {
		t.Fatalf("due: %v, unreadable %v", seen, bad)
	}
	if _, err := s.SettleDispatch(ctx, leader, Settlement{DispatchID: ids[2]}, park); err == nil {
		t.Fatal("an unreadable row settled")
	}
	// An active job whose attempt list cannot be read refuses settlement.
	_ = must(db.ExecContext(ctx, `UPDATE keep_jobs SET status='queued',owner_node='',lease_until=0,attempts='{bad' WHERE id=(SELECT job_id FROM keep_dispatches WHERE dispatch_id=?)`, ids[3]))
	if _, err := s.SettleDispatch(ctx, leader, Settlement{DispatchID: ids[3]}, park); !errors.Is(err, ErrInvalidJob) {
		t.Fatalf("invalid job: %v", err)
	}
	before := snapshot(t, db)
	if at := must(s.DeferDispatch(ctx, leader, ids[2], 0)); !at.After(clock.db.Add(29*time.Second)) || snapshot(t, db) == before {
		t.Fatalf("deferred to +%v", at.Sub(clock.db))
	}
	// A reading already later than the backoff stays where it is.
	ahead := clock.db.Add(2 * time.Hour)
	_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET read_at=? WHERE dispatch_id=?`, ms(ahead), ids[3]))
	if at := must(s.DeferDispatch(ctx, leader, ids[3], 0)); !at.Equal(ahead) {
		t.Fatalf("deferred a later reading to +%v", at.Sub(clock.db))
	}
	// A running job's row waits for its owner or lease recovery; another
	// node or an unknown row is refused.
	_ = must(db.ExecContext(ctx, `UPDATE keep_jobs SET status='running',owner_node='a',lease_until=? WHERE id=(SELECT job_id FROM keep_dispatches WHERE dispatch_id=?)`, ms(clock.db.Add(time.Minute)), ids[4]))
	if _, err := s.DeferDispatch(ctx, leader, ids[4], 0); !errors.Is(err, ErrStale) {
		t.Fatalf("running job: %v", err)
	}
	if _, err := s.DeferDispatch(ctx, inline(must(s.Job(ctx, 1))), ids[0], 0); err == nil {
		t.Fatal("deferred by an owner")
	}
	if _, err := s.DeferDispatch(ctx, leader, "nope", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown row: %v", err)
	}
	_ = must(db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,2,'b',0)`))
	if _, err := s.AsLeader("a", 1).DeferDispatch(ctx, leader, ids[0], 0); err == nil {
		t.Fatal("deferred by a former leader")
	}
	_ = must(db.ExecContext(ctx, `DELETE FROM cluster_leader`))
	notDue := func(st *Store) {
		t.Helper()
		due, _, err := st.DueDispatches(ctx, DueCursor{}, 10)
		check(t, err)
		if seen, _ := marked(due); len(seen) != 3 {
			t.Fatalf("due after the deferral: %v", seen)
		}
	}
	notDue(s)
	restarted := NewStore(db, clock.now)
	restarted.SetDatabaseClock(clock.database)
	notDue(restarted)
	clock.db = ahead
	due, _, err = restarted.DueDispatches(ctx, DueCursor{}, 10)
	check(t, err)
	if seen, bad := marked(due); len(seen) != 5 || len(bad) != 1 {
		t.Fatalf("due once its time came: %v, unreadable %v", seen, bad)
	}
}

// Adoption makes the job due at the settlement whatever it waited for:
// a retry time the provider named is cleared too, queued or parked.
func TestReconcileAdoptionClearsRetry(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	// queue is a continuation that queues the job behind a retry time.
	queue := func(j Job, out Settled, now time.Time) (Job, error) {
		j.OwnerNode, j.LeaseUntil = "", time.Time{}
		j.Status, j.Outcome, j.RetryAt = JobQueued, JobNone, now.Add(time.Hour)
		return j, nil
	}
	conts := map[string]func(Job, Settled, time.Time) (Job, error){"park": park, "queue": queue}
	n := int64(6400)
	for _, status := range []JobStatus{JobParked, JobQueued} {
		for _, name := range []string{"park", "queue"} {
			j, d := openAdd(t, s, clock, n)
			n++
			asJob(t, s, j, status, testEpoch.Add(time.Minute))
			retry := testEpoch.Add(time.Hour)
			_ = must(db.ExecContext(ctx, `UPDATE keep_jobs SET retry_at=?,due_at=? WHERE id=?`, ms(retry), ms(retry), j.ID))
			clock.db = testEpoch.Add(2 * time.Minute)
			out := must(s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Reading: complete(clock.db, ItemUsable, "T1"), SentBy: sentBy(testEpoch)}, conts[name]))
			var storedRetry int64
			var storedDue sql.NullInt64
			check(t, db.QueryRowContext(ctx, `SELECT retry_at,due_at FROM keep_jobs WHERE id=?`, j.ID).Scan(&storedRetry, &storedDue))
			if !out.Adopt || storedRetry != 0 || !storedDue.Valid || storedDue.Int64 > ms(clock.db) {
				t.Errorf("%s job, %s continuation: adopt %v, stored retry %d, due %v", status, name, out.Adopt, storedRetry, storedDue)
			}
			clock.db = testEpoch
		}
	}
}

// One title, one open add, across every job of the title: an ended
// predecessor's open add blocks its successor; a show keep's episodes are
// titles of their own.
func TestReconcileTitleGateEndedAndEpisodes(t *testing.T) {
	ctx := t.Context()
	for _, status := range []JobStatus{JobDone, JobFailed, JobCancelled} {
		s, db, clock := newTestStore(t)
		j := runningJob(t, s, clock, 1)
		must(s.BeginDispatch(ctx, dispatchFor(j, "acct", hashA)))
		_ = must(db.ExecContext(ctx, `UPDATE keep_jobs SET status=?,owner_node='',lease_until=0,due_at=NULL WHERE id=?`, status, j.ID))
		next := must(s.AddJob(ctx, Job{KeepID: j.KeepID, Kind: JobAdd, Status: JobRunning, OwnerNode: "a", LeaseUntil: clock.db.Add(90 * time.Second)}))
		if _, err := s.BeginDispatch(ctx, dispatchFor(next, "acct", hashB)); !errors.Is(err, ErrTitleAddOpen) {
			t.Errorf("after a %s predecessor: %v", status, err)
		}
	}
	s, _, clock := newTestStore(t)
	show := must(s.Add(ctx, Keep{TitleKey: core.ShowKey(7), Scope: ScopeShow}, owner))
	var jobs []Job
	for e := 1; e <= 2; e++ {
		jobs = append(jobs, must(s.AddJob(ctx, Job{KeepID: show.ID, TitleKey: core.EpisodeKey(7, 1, e), Kind: JobAdd, Status: JobRunning, OwnerNode: "a", LeaseUntil: clock.db.Add(90 * time.Second)})))
	}
	must(s.BeginDispatch(ctx, dispatchFor(jobs[0], "acct", hashA)))
	if _, err := s.BeginDispatch(ctx, dispatchFor(jobs[1], "acct", hashB)); err != nil {
		t.Fatalf("another episode: %v", err)
	}
	if _, err := s.BeginDispatch(ctx, dispatchFor(jobs[1], "acct2", hashA)); !errors.Is(err, ErrTitleAddOpen) {
		t.Fatalf("the same episode again: %v", err)
	}
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// rawRow is a table row as stored, column by column.
func rawRow(t *testing.T, db *sql.DB, table, key string, v any) map[string]string {
	t.Helper()
	rows := must(db.QueryContext(t.Context(), `SELECT * FROM `+table+` WHERE `+key+`=?`, v))
	defer rows.Close()
	cols := must(rows.Columns())
	if !rows.Next() {
		t.Fatalf("%s %v: no row", table, v)
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	check(t, rows.Scan(ptrs...))
	out := map[string]string{}
	for i, c := range cols {
		if b, ok := vals[i].([]byte); ok {
			vals[i] = string(b)
		}
		out[c] = fmt.Sprint(vals[i])
	}
	return out
}

// A deferral changes the row's read_at and nothing else, of the row or of
// its job, for a readable and an unreadable row, from the store that wrote
// the row and from a new one over the same database.
func TestReconcileDeferOnlyMovesReading(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	for i, selected := range []string{"", "{not json"} {
		clock.db = testEpoch
		j, d := openAdd(t, s, clock, int64(7900+i))
		must(s.BindSelection(ctx, d.ID, "T1", []string{"1"}))
		_ = must(db.ExecContext(ctx, `UPDATE keep_jobs SET status='queued',owner_node='',lease_until=0 WHERE id=?`, j.ID))
		if selected != "" {
			_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET selected=? WHERE dispatch_id=?`, selected, d.ID))
		}
		for k, by := range []*Store{s, clock.store(db)} {
			row, job := rawRow(t, db, "keep_dispatches", "dispatch_id", d.ID), rawRow(t, db, "keep_jobs", "id", j.ID)
			if row["charged"] != "0" || row["select_count"] != "1" {
				t.Fatalf("fixture: %v", row)
			}
			clock.db = clock.db.Add(time.Hour)
			must(by.DeferDispatch(ctx, leader, d.ID, 0.5))
			row2, job2 := rawRow(t, db, "keep_dispatches", "dispatch_id", d.ID), rawRow(t, db, "keep_jobs", "id", j.ID)
			if a, b := must(strconv.ParseInt(row["read_at"], 10, 64)), must(strconv.ParseInt(row2["read_at"], 10, 64)); b <= a {
				t.Errorf("row %d store %d: read_at %s -> %s", i, k, row["read_at"], row2["read_at"])
			}
			delete(row, "read_at")
			delete(row2, "read_at")
			if !maps.Equal(row, row2) || !maps.Equal(job, job2) {
				t.Errorf("row %d store %d: deferral changed\n  row %v\n   -> %v\n  job %v\n   -> %v", i, k, row, row2, job, job2)
			}
		}
	}
}

// No stored value of one row can stop a page read. Every dispatch column
// is set, in the middle row of three, to each wrong-typed or out-of-range
// value the engine lets it hold; the row is marked Unreadable exactly when
// a plain scan of that column into its field fails (or the selection is
// not a JSON list), the due walk and the title read reach the other rows,
// a settlement refuses it, and a deferral moves it.
func TestReconcileUnreadableColumns(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	flags := map[string]bool{"private": true, "cached_only": true, "backup": true, "charged": true}
	ints := map[string]bool{"release_size": true, "job_id": true, "keep_id": true, "title_key": true, "epoch": true,
		"select_count": true, "authorized_at": true, "read_at": true, "updated_at": true}
	values := func(col string) []any {
		switch {
		case col == "selected":
			return []any{"{", "[1]", "{}"}
		case flags[col] || ints[col]:
			return []any{int64(2), int64(-1), "x", 1.5, []byte{1, 2}}
		}
		return []any{[]byte{1, 2}, int64(2)}
	}
	// plain is the scan the row read used before: does it fail?
	plain := func(col, id string) bool {
		q := db.QueryRowContext(ctx, `SELECT `+col+` FROM keep_dispatches WHERE dispatch_id=?`, id)
		switch {
		case flags[col]:
			var b bool
			return q.Scan(&b) != nil
		case ints[col]:
			var i int64
			return q.Scan(&i) != nil
		}
		var v string
		if err := q.Scan(&v); err != nil {
			return true
		}
		var l []string
		return col == "selected" && json.Unmarshal([]byte(v), &l) != nil
	}
	walkDue := func() map[string]bool {
		out := map[string]bool{}
		var cur DueCursor
		for range 10 {
			page, next, err := s.DueDispatches(ctx, cur, 1)
			check(t, err)
			if len(page) == 0 {
				break
			}
			for _, d := range page {
				if out[d.ID] {
					t.Fatalf("due walk read %s twice", d.ID)
				}
				out[d.ID] = d.Unreadable
			}
			cur = next
		}
		return out
	}
	n, stored, marked := int64(7000), 0, 0
	for _, col := range strings.Split(dispatchColumns, ",") {
		if col == "dispatch_id" {
			continue // the row's key: every call names the row by it
		}
		for _, v := range values(col) {
			name := fmt.Sprintf("%s=%#v", col, v)
			clock.db = testEpoch
			var ids []string
			var mid Job
			for i := range 3 {
				j, d := openAdd(t, s, clock, n)
				n++
				if ids = append(ids, d.ID); i == 1 {
					mid = j
				}
			}
			_ = must(db.ExecContext(ctx, `UPDATE keep_jobs SET status='queued',owner_node='',lease_until=0`))
			if _, err := db.ExecContext(ctx, `UPDATE keep_dispatches SET `+col+`=? WHERE dispatch_id=?`, v, ids[1]); err != nil {
				_ = must(db.ExecContext(ctx, `DELETE FROM keep_dispatches`))
				continue // the engine does not store it
			}
			if _, frac := v.(float64); frac && col == "read_at" {
				// A tie at the millisecond the fraction rounds up to, on a
				// lower key: the due walk still reaches it.
				_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET read_at=2 WHERE dispatch_id=?`, ids[0]))
			}
			stored++
			bad := plain(col, ids[1])
			if bad {
				marked++
			}
			clock.db = testEpoch.Add(10 * time.Minute)
			// A read_at that is no number orders after every number: due never.
			_, isNum := v.(int64)
			_, isFrac := v.(float64)
			want := map[string]bool{ids[0]: false, ids[2]: false}
			if col != "read_at" || isNum || isFrac {
				want[ids[1]] = bad
			}
			if due := walkDue(); !maps.Equal(due, want) {
				t.Errorf("%s: due walk %v, want %v", name, due, want)
			}
			title, err := s.TitleDispatches(ctx, mid.KeepID, mid.TitleKey)
			check(t, err)
			if col != "job_id" && col != "keep_id" && (len(title) != 1 || title[0].Unreadable != bad) {
				t.Errorf("%s: title read %+v", name, title)
			}
			if bad {
				if _, err := s.SettleDispatch(ctx, leader, Settlement{DispatchID: ids[1], SentBy: sentBy(testEpoch)}, park); !errors.Is(err, errUnreadable) {
					t.Errorf("%s: settled: %v", name, err)
				}
			}
			if _, err := s.DeferDispatch(ctx, leader, ids[1], 0.5); err != nil {
				t.Errorf("%s: deferral: %v", name, err)
			}
			if due := walkDue(); !maps.Equal(due, map[string]bool{ids[0]: false, ids[2]: false}) {
				t.Errorf("%s: due after the deferral %v", name, due)
			}
			_ = must(db.ExecContext(ctx, `DELETE FROM keep_dispatches`))
		}
	}
	floor := map[bool]int{false: 50, true: 11}[store.DialectOf(db) == store.Postgres]
	t.Logf("engine %v: %d values stored, %d unreadable", store.DialectOf(db), stored, marked)
	if marked < floor {
		t.Errorf("only %d unreadable values stored, want at least %d", marked, floor)
	}
}

func TestFollowStreak(t *testing.T) {
	for _, item := range []ItemState{ItemTransfer, ItemSelect, ItemUsable} {
		s, _, clock := newTestStore(t)
		j, d := openAdd(t, s, clock, 1)
		must(s.BindSelection(t.Context(), d.ID, "T1", []string{"1"}))
		asJob(t, s, j, JobParked, d.ReadAt)
		clock.db = testEpoch.Add(time.Hour)
		got := must(s.SettleDispatch(t.Context(), leader, Settlement{DispatchID: d.ID, Reading: complete(clock.db, item, "T1")}, park))
		if !got.ReadAt.Equal(clock.db.Add(Backoff(time.Hour, 0))) {
			t.Fatal(item, got)
		}
	}
}

func TestReconcileSelectionDue(t *testing.T) {
	for _, created := range []bool{false, true} {
		s, _, clock := newTestStore(t)
		ctx := t.Context()
		j, d := openAdd(t, s, clock, 1)
		d = must(s.BindSelection(ctx, d.ID, "T1", []string{"1"}))
		asJob(t, s, j, JobParked, d.ReadAt)
		clock.db = d.ReadAt
		in := Settlement{CanResume: true, DispatchID: d.ID, Reading: complete(clock.db, ItemSelect, "T1")}
		if created {
			in.Claim = Claim{ClaimID: d.ClaimID, InstallID: d.InstallID, KeepLane: true, State: ClaimAcked, Origin: ClaimOriginCreated, Proof: ClaimProofStrong, ItemID: "T1"}
		}
		out := must(s.SettleDispatch(ctx, leader, in, park))
		got := must(s.Job(ctx, j.ID))
		want, action := Passive, DispatchFollow
		if created {
			action = DispatchResume
			want = clock.db
		}
		if out.Decision.Action != action || out.Decision.Created != created || !out.ReadAt.After(clock.db) || !got.WaitUntil.Equal(want) {
			t.Errorf("created %v: decision %+v, wait %v, now %v", created, out.Decision, got.WaitUntil, clock.db)
		}
	}
}

func TestSelectionHandoff(t *testing.T) {
	for _, name := range []string{"blocked", "spent", "parked", "retry", "permanent", "ready", "closed", "enabled"} {
		t.Run(name, func(t *testing.T) {
			s, _, clock := newTestStore(t)
			ctx := t.Context()
			j, d := openAdd(t, s, clock, 1)
			d = must(s.BindSelection(ctx, d.ID, "T1", []string{"1"}))
			if name == "spent" {
				d = must(s.BindSelection(ctx, d.ID, "T1", []string{"2"}))
			}
			j = asJob(t, s, j, JobParked, d.ReadAt)
			clock.db = d.ReadAt
			in := Settlement{DispatchID: d.ID, CanResume: name != "blocked" && name != "enabled", Reading: complete(clock.db, ItemSelect, "T1"), Claim: Claim{ClaimID: d.ClaimID, InstallID: d.InstallID, KeepLane: true, State: ClaimAcked, Origin: ClaimOriginCreated, Proof: ClaimProofStrong, ItemID: "T1"}}
			first := must(s.SettleDispatch(ctx, leader, in, park))
			j = must(s.Job(ctx, j.ID))
			if name == "blocked" || name == "spent" || name == "enabled" {
				if j.Park != ParkEvidence || first.SelectionStopped == "" {
					t.Fatalf("missing passive wait or reason: %+v %+v", j, first)
				}
			} else {
				j.WaitUntil, j.Park = Passive, ParkEvidence
				if name == "permanent" {
					j.Park = ParkPermanent
				}
				if name == "retry" {
					j.Park = ""
					j.WaitingSince = clock.db
					j.RetryAt = clock.db.Add(time.Hour)
					j.WaitUntil = j.RetryAt
				}
				j = must(s.UpdateJob(ctx, j))
			}
			clock.db = first.ReadAt
			in.Reading.At = clock.db
			switch name {
			case "ready":
				in.Reading.Item = ItemUsable
			case "closed":
				in.Reading.Item = ItemAbsent
				in.Reading.ItemID = ""
			case "enabled":
				in.CanResume = true
			}
			second := must(s.SettleDispatch(ctx, leader, in, func(j Job, out Settled, now time.Time) (Job, error) {
				j.Park = ""
				j.RetryAt = time.Time{}
				return park(j, out, now)
			}))
			got := must(s.Job(ctx, j.ID))
			if name == "ready" || name == "closed" || name == "enabled" {
				if got.Park != "" || got.WaitUntil.After(clock.db) {
					t.Fatalf("new evidence did not wake job: %+v", got)
				}
			} else if got.Revision != j.Revision || got.WaitUntil != j.WaitUntil || got.Park != j.Park || !got.RetryAt.Equal(j.RetryAt) || second.SelectionStopped != "" {
				t.Fatalf("changed park or repeated reason: %+v %+v", got, second)
			}
		})
	}
}
