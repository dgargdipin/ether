package keep

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// The rule under test: the earliest reading time of an open dispatch that
// reconciliation can settle, at or before the database time included. A
// row of a running job is left out (its owner settles it inline, and the
// leader's settlement refuses it); a row whose job is gone is not. A
// stored value that does not convert never fails the read.
func TestEarliestDispatchRead(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	read := func() time.Time { return must(s.EarliestDispatchRead(ctx)) }
	if got := read(); !got.IsZero() {
		t.Fatalf("no dispatch: %v", got)
	}
	clock.db = testEpoch
	_, d1 := openAdd(t, s, clock, 1901)
	j2, d2 := openAdd(t, s, clock, 1902)
	j3, d3 := openAdd(t, s, clock, 1903)
	setRead := func(d Dispatch, at time.Time) {
		_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET read_at=? WHERE dispatch_id=?`, ms(at), d.ID))
	}
	// d1 earliest but its job runs; d2 due; d3 later.
	setRead(d1, testEpoch.Add(-time.Hour))
	setRead(d2, testEpoch.Add(-time.Minute))
	setRead(d3, testEpoch.Add(time.Hour))
	if got := read(); !got.IsZero() {
		t.Fatalf("rows of running jobs counted: %v", got)
	}
	park := func(j Job) { asJob(t, s, must(s.Job(ctx, j.ID)), JobParked, testEpoch.Add(time.Minute)) }
	park(j2)
	park(j3)
	if got := read(); !got.Equal(testEpoch.Add(-time.Minute)) {
		t.Fatalf("%v, want the parked job's due row", got)
	}
	// A row whose job is gone counts; the running job's row still not.
	_ = must(db.ExecContext(ctx, `DELETE FROM keep_jobs WHERE id=?`, j2.ID))
	setRead(d3, testEpoch.Add(-2*time.Minute))
	_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET job_id=0 WHERE dispatch_id=?`, d3.ID))
	if got := read(); !got.Equal(testEpoch.Add(-2 * time.Minute)) {
		t.Fatalf("orphaned row: %v", got)
	}
	if store.DialectOf(db) != store.SQLite {
		return
	}
	// A reading time SQLite holds as text (written outside Keep) orders after
	// every number and counts as none.
	_ = must(db.ExecContext(ctx, `DELETE FROM keep_dispatches WHERE dispatch_id<>?`, d2.ID))
	_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET read_at='soon' WHERE dispatch_id=?`, d2.ID))
	if got := read(); !got.IsZero() {
		t.Fatalf("text reading time: %v", got)
	}
	// A fraction rounds up to the next millisecond, as the due walk orders it.
	_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET read_at=? WHERE dispatch_id=?`, float64(ms(testEpoch))+0.5, d2.ID))
	if got := read(); !got.Equal(testEpoch.Add(time.Millisecond)) {
		t.Fatalf("fractional reading time: %v", got)
	}
}
