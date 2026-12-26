package keep

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// The rule under test: reconciliation's lookup evidence (ReadLookup) says
// whether the add's own content is on the account, by the item's id or by
// its hash in a reading of any coverage. The decision table treats it
// exactly as a complete reading (TestSettleDecisionTable): the 60 s rule, a
// usable item binds (for reconciliation: is adopted), a transfer or an item
// awaiting its selection is followed whether or not it is linked to the add,
// a selection resumes only with the add's own selection authority, a failed
// item or a clean miss closes this add attempt. What differs is outside the
// table: only the leader may pass it, and it may name another item than the
// row's (TestSettleLookup, TestSettleLookupLeaderOnly).

// Every row of the enumeration with no receipt and a complete reading
// decides the same as a lookup.
func TestLookupDecidesAsComplete(t *testing.T) {
	n := 0
	for c := range settleCases {
		// Reconciliation passes no receipt.
		if c.r.Outcome != ReceiptNone || c.r.ItemID != "" || c.r.QueueID != "" || c.read.State != ReadComplete {
			continue
		}
		n++
		complete := SettleDecision(c.d, c.r, c.c, c.read)
		c.read.State = ReadLookup
		if got := SettleDecision(c.d, c.r, c.c, c.read); got != complete {
			t.Fatalf("%v: lookup %+v, complete %+v", c, got, complete)
		}
	}
	if n == 0 {
		t.Fatal("no cases")
	}
	t.Logf("%d cases", n)
}

// Through the real wrapper, as the leader.
func TestSettleLookup(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	n := int64(1700)
	lookup := func(at time.Time, item ItemState, id, queue string) Reading {
		return Reading{State: ReadLookup, At: at, Item: item, ItemID: id, QueueID: queue}
	}
	// open is a parked job with an open dispatch, its row prepared by row.
	open := func(t *testing.T, row func(Job, Dispatch)) (Job, Dispatch) {
		t.Helper()
		n++
		clock.db = testEpoch
		j, d := openAdd(t, s, clock, n)
		if row != nil {
			row(j, d)
		}
		return asJob(t, s, must(s.Job(ctx, j.ID)), JobParked, testEpoch.Add(time.Minute)), d
	}
	recorded := func(id string) func(Job, Dispatch) {
		return func(_ Job, d Dispatch) {
			_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET item_id=?,state='pending',charged=1 WHERE dispatch_id=?`, id, d.ID))
		}
	}
	selected := func(id string) func(Job, Dispatch) {
		return func(_ Job, d Dispatch) { must(s.BindSelection(ctx, d.ID, id, []string{"1"})) }
	}
	for _, tc := range []struct {
		name   string
		row    func(Job, Dispatch)
		read   func(at time.Time) Reading
		action DispatchAction
		adopt  bool
		item   string // the open row's item afterwards
		queue  string
		spent  bool // the row's selections are spent afterwards
	}{
		{"unlinked transfer: followed", nil, func(at time.Time) Reading { return lookup(at, ItemTransfer, "T9", "") }, DispatchFollow, false, "T9", "", false},
		{"unlinked selection: followed, no resume", nil, func(at time.Time) Reading { return lookup(at, ItemSelect, "T9", "") }, DispatchFollow, false, "T9", "", false},
		{"unlinked queue entry: followed", nil, func(at time.Time) Reading { return lookup(at, ItemTransfer, "", "Q9") }, DispatchFollow, false, "", "Q9", false},
		{"unlinked usable: adopted", nil, func(at time.Time) Reading { return lookup(at, ItemUsable, "T9", "") }, DispatchFollow, true, "T9", "", false},
		{"recorded item, same hash under another id, usable: adopted", recorded("T1"), func(at time.Time) Reading { return lookup(at, ItemUsable, "T2", "") }, DispatchFollow, true, "T2", "", false},
		{"recorded item, same hash under another id, transfer: followed", recorded("T1"), func(at time.Time) Reading { return lookup(at, ItemTransfer, "T2", "") }, DispatchFollow, false, "T2", "", false},
		{"selected item, same hash under another id awaiting selection: followed, selections spent", selected("T1"), func(at time.Time) Reading { return lookup(at, ItemSelect, "T2", "") }, DispatchFollow, false, "T2", "", true},
		{"selected item, same hash under another id, usable: adopted, selections spent", selected("T1"), func(at time.Time) Reading { return lookup(at, ItemUsable, "T2", "") }, DispatchFollow, true, "T2", "", true},
		{"recorded selection without creation proof: followed", selected("T1"), func(at time.Time) Reading { return lookup(at, ItemSelect, "T1", "") }, DispatchFollow, false, "T1", "", false},
		{"recorded item replaced by a queue entry: the row follows the entry", recorded("T1"), func(at time.Time) Reading { return lookup(at, ItemTransfer, "", "Q9") }, DispatchFollow, false, "", "Q9", false},
		{"clean miss: closed", nil, func(at time.Time) Reading { return lookup(at, ItemAbsent, "", "") }, DispatchClose, false, "", "", false},
		{"recorded item gone: closed", recorded("T1"), func(at time.Time) Reading { return lookup(at, ItemAbsent, "", "") }, DispatchClose, false, "", "", false},
		{"failed item: closed", nil, func(at time.Time) Reading { return lookup(at, ItemFailed, "T9", "") }, DispatchClose, false, "", "", false},
		{"no account at deadline", nil, func(time.Time) Reading { return lookup(testEpoch.Add(DispatchReadAfter), ItemNoAccount, "", "") }, DispatchClose, false, "", "", false},
		{"no account before selection deadline", selected("T1"), func(time.Time) Reading { return lookup(testEpoch.Add(DispatchReadAfter), ItemNoAccount, "", "") }, DispatchWait, false, "", "", false},
		{"early lookup: waits", nil, func(time.Time) Reading { return lookup(testEpoch.Add(justBefore), ItemAbsent, "", "") }, DispatchWait, false, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, d := open(t, tc.row)
			clock.db = testEpoch.Add(2 * time.Minute)
			before, _ := openRow(t, db, d.ID)
			out, err := s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Reading: tc.read(clock.db)}, park)
			if err != nil {
				t.Fatal(err)
			}
			row, isOpen := openRow(t, db, d.ID)
			if out.Decision.Action != tc.action || out.Adopt != tc.adopt {
				t.Fatalf("%+v", out)
			}
			closes := tc.action == DispatchClose
			if isOpen == closes || isOpen && tc.action != DispatchWait && (row.ItemID != tc.item || row.QueueID != tc.queue) {
				t.Fatalf("open=%v row %+v", isOpen, row)
			}
			if isOpen && (row.SelectCount >= MaxSelections) != tc.spent {
				t.Fatalf("select count %d, spent %v", row.SelectCount, tc.spent)
			}
			if got := must(s.Job(ctx, j.ID)); tc.action != DispatchWait && !before.Charged && (got.Adds != 1 || !out.Charged) {
				t.Fatalf("not charged once: %+v job %+v", out, got)
			}
			if tc.action == DispatchFollow && !out.Adopt && !out.ReadAt.Equal(clock.db.Add(DownloadRecheck)) {
				t.Fatalf("recheck %v", out.ReadAt)
			}
			if !tc.spent || !isOpen {
				return
			}
			// The old item's selection authority did not move to the new one:
			// the new item awaiting its selection is followed, never resumed.
			clock.db = clock.db.Add(10 * time.Minute)
			again := must(s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Reading: lookup(clock.db, ItemSelect, tc.item, "")}, park))
			if again.Decision.Action != DispatchFollow {
				t.Fatalf("second settlement %+v", again)
			}
			if _, err := s.BindSelection(ctx, d.ID, tc.item, []string{"1"}); !errors.Is(err, ErrSelectionsSpent) {
				t.Fatalf("selection on the other id: %v", err)
			}
		})
	}
}

// A row whose recorded item was replaced by a queue entry records the entry
// and no longer the item, across two passes: the second settles on the
// entry (a queue lookup), and nothing of the old item is left to close on.
func TestSettleLookupFollowsReplacement(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	clock.db = testEpoch
	j, d := openAdd(t, s, clock, 1870)
	_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET item_id='T1',state='pending',charged=1 WHERE dispatch_id=?`, d.ID))
	asJob(t, s, must(s.Job(ctx, j.ID)), JobParked, testEpoch.Add(time.Minute))
	queued := func(at time.Time) Settlement {
		return Settlement{DispatchID: d.ID, Reading: Reading{State: ReadLookup, At: at, Item: ItemTransfer, QueueID: "Q9"}}
	}
	for pass := range 2 {
		clock.db = testEpoch.Add(time.Duration(2+10*pass) * time.Minute)
		out, err := s.SettleDispatch(ctx, leader, queued(clock.db), park)
		if err != nil || out.Decision.Action != DispatchFollow {
			t.Fatalf("pass %d: %+v %v", pass, out, err)
		}
		if row, open := openRow(t, db, d.ID); !open || row.ItemID != "" || row.QueueID != "Q9" || row.State != DispatchPending {
			t.Fatalf("pass %d: open=%v row %+v", pass, open, row)
		}
	}
}

// Only the leader passes lookup evidence; the owner inline is refused with
// nothing written, and the existing reading states keep refusing a reading
// that names another item than the row.
func TestSettleLookupLeaderOnly(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	for i, state := range []ReadState{ReadLookup, ReadComplete, ReadPartial} {
		t.Run(fmt.Sprint(state), func(t *testing.T) {
			clock.db = testEpoch
			j, d := openAdd(t, s, clock, int64(1800+i))
			_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET item_id='T1',state='pending',charged=1 WHERE dispatch_id=?`, d.ID))
			clock.db = testEpoch.Add(2 * time.Minute)
			j = renew(t, s, clock, j)
			before := snapshot(t, db)
			in := Settlement{DispatchID: d.ID, Reading: Reading{State: state, At: clock.db, Item: ItemUsable, ItemID: "T1"}}
			_, err := s.SettleDispatch(ctx, inline(j), in, park)
			if state == ReadLookup && err == nil || state != ReadLookup && err != nil {
				t.Fatalf("inline: %v", err)
			}
			if state == ReadLookup && snapshot(t, db) != before {
				t.Fatal("refused settlement wrote")
			}
			if state == ReadLookup {
				return
			}
			// Another item than the row's, from an ordinary reading: refused.
			clock.db = testEpoch
			_, d2 := openAdd(t, s, clock, int64(1810+i))
			_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET item_id='T1',state='pending',charged=1 WHERE dispatch_id=?`, d2.ID))
			asJob(t, s, must(s.Job(ctx, d2.JobID)), JobParked, testEpoch.Add(time.Minute))
			clock.db = testEpoch.Add(2 * time.Minute)
			in = Settlement{DispatchID: d2.ID, Reading: Reading{State: state, At: clock.db, Item: ItemTransfer, ItemID: "T2"}}
			if _, err := s.SettleDispatch(ctx, leader, in, park); !errors.Is(err, ErrStale) {
				t.Fatalf("two items: %v", err)
			}
		})
	}
}

// An inline settlement that records an item on a row whose selection went
// to no item keeps its selections as before: only a lookup spends them.
func TestSettleInlineSelectionKept(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	clock.db = testEpoch
	j, d := openAdd(t, s, clock, 1850)
	_ = must(db.ExecContext(ctx, `UPDATE keep_dispatches SET select_count=1 WHERE dispatch_id=?`, d.ID))
	clock.db = testEpoch.Add(2 * time.Minute)
	j = renew(t, s, clock, j)
	must(s.SettleDispatch(ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptPending, ItemID: "T1"}}, park))
	if row, open := openRow(t, db, d.ID); !open || row.ItemID != "T1" || row.SelectCount != 1 {
		t.Fatalf("open=%v row %+v", open, row)
	}
}

// Lookup evidence read before the row's next reading time is stale: the row
// moved after it (here a selection to T1), so a lookup from before that
// naming another item, or missing, waits; nothing of the row changes.
func TestSettleLookupStale(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	for i, read := range []Reading{
		{State: ReadLookup, Item: ItemUsable, ItemID: "T2"},
		{State: ReadLookup, Item: ItemTransfer, ItemID: "T2"},
		{State: ReadLookup, Item: ItemAbsent},
	} {
		clock.db = testEpoch
		j, d := openAdd(t, s, clock, int64(1860+i))
		asJob(t, s, must(s.Job(ctx, j.ID)), JobParked, testEpoch.Add(time.Minute))
		read.At = testEpoch.Add(2 * time.Minute) // the lookup was read here
		clock.db = testEpoch.Add(3 * time.Minute)
		moved := must(s.BindSelection(ctx, d.ID, "T1", []string{"1"}))
		if !moved.ReadAt.After(read.At) {
			t.Fatalf("the row's reading %v is not after the evidence", moved.ReadAt)
		}
		clock.db = testEpoch.Add(4 * time.Minute)
		out := must(s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Reading: read}, park))
		row, open := openRow(t, db, d.ID)
		if out.Decision.Action != DispatchWait || out.Charged || !open || row.ItemID != "T1" || row.SelectCount != 1 || row.ReadAt.Before(moved.ReadAt) {
			t.Fatalf("%+v: %+v row %+v", read, out, row)
		}
	}
}
