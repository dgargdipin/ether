package keep

import (
	"fmt"
	"testing"
	"time"
)

// The boundary of the owner's ruling, written out rather than taken from
// DispatchReadAfter, so a change of the constant fails these tests.
const (
	justBefore = 59999 * time.Millisecond
	atSixty    = 60 * time.Second
)

var (
	settleAuthorized = testEpoch
	receiptOutcomes  = []ReceiptOutcome{ReceiptNone, ReceiptUnsent, ReceiptReused, ReceiptReady, ReceiptPending, ReceiptRejected, ReceiptFailed, ReceiptInterrupted, ReceiptUncertain}
	readStates       = []ReadState{ReadNone, ReadFailed, ReadPartial, ReadComplete}
	itemStates       = []ItemState{ItemAbsent, ItemUsable, ItemTransfer, ItemSelect, ItemFailed}
	readAges         = []time.Duration{-time.Millisecond, 0, justBefore, atSixty, 2 * time.Hour}
)

// Rows in every state a dispatch can be settled from.
var settleRows = map[string]Dispatch{
	"fresh":          {State: DispatchAuthorized},
	"no claim id":    {State: DispatchAuthorized, ClaimID: "-"},
	"no install":     {State: DispatchAuthorized, InstallID: "-"},
	"charged":        {State: DispatchAuthorized, Charged: true},
	"selected":       {State: DispatchSelecting, ItemID: "I1", SelectCount: 1, Charged: true},
	"item recorded":  {State: DispatchPending, ItemID: "I1", Charged: true},
	"queued":         {State: DispatchPending, QueueID: "Q1", Charged: true},
	"selection only": {State: DispatchAuthorized, SelectCount: 1},
	// A malformed row with no authorization time (settleRow leaves it zero).
	"no authorization time": {State: DispatchAuthorized},
}

func settleRow(name string) Dispatch {
	d := settleRows[name]
	if name != "no authorization time" {
		d.AuthorizedAt = settleAuthorized
	}
	if d.ClaimID == "-" {
		d.ClaimID = ""
	} else {
		d.ClaimID = "c1"
	}
	if d.InstallID == "-" {
		d.InstallID = ""
	} else {
		d.InstallID = "inst"
	}
	return d
}

var settleClaims = []Claim{
	{},
	{State: ClaimAcked, Origin: ClaimOriginCreated, Proof: ClaimProofStrong, KeepLane: true, ClaimID: "c1", InstallID: "inst", ItemID: "I1"},
	{State: ClaimAcked, Origin: ClaimOriginCreated, Proof: ClaimProofPartial, KeepLane: true, ClaimID: "c1", InstallID: "inst", ItemID: "I1"},
	{State: ClaimAcked, Origin: ClaimOriginCreated, Proof: ClaimProofStrong, KeepLane: false, ClaimID: "c1", InstallID: "inst", ItemID: "I1"},
	{State: ClaimAcked, Origin: ClaimOriginUnknown, KeepLane: true, ClaimID: "c1", InstallID: "inst", ItemID: "I1"},
	{State: ClaimAcked, Origin: ClaimOriginUnknown, KeepLane: true, ClaimID: "c1", InstallID: "inst", QueueID: "Q1"},
	{State: ClaimAcked, Origin: ClaimOriginCreated, Proof: ClaimProofStrong, KeepLane: true, ClaimID: "c2", InstallID: "inst", ItemID: "I1"},
	{State: ClaimAcked, Origin: ClaimOriginCreated, Proof: ClaimProofStrong, KeepLane: true, ClaimID: "c1", InstallID: "other", ItemID: "I1"},
	{State: ClaimSent, Origin: ClaimOriginCreated, Proof: ClaimProofStrong, KeepLane: true, ClaimID: "c1", InstallID: "inst", ItemID: "I1"},
	{State: ClaimAcked, Origin: ClaimOriginCreated, Proof: ClaimProofStrong, KeepLane: true, ItemID: "I1"}, // no claim or install ID
}

type settleCase struct {
	row  string
	d    Dispatch
	r    Receipt
	c    Claim
	read Reading
}

func (c settleCase) String() string {
	return fmt.Sprintf("row %s, receipt %q %q/%q, claim %+v, read %d at +%v item %d %q/%q",
		c.row, c.r.Outcome, c.r.ItemID, c.r.QueueID, c.c, c.read.State, c.read.At.Sub(settleAuthorized), c.read.Item, c.read.ItemID, c.read.QueueID)
}

// The receipts' ids, and the claim, origin and proof they report: none,
// this add's creation with strong, partial and no proof, this add's
// answer of another origin, another claim's creation.
var settleReceipts = []Receipt{
	{},
	{ItemID: "I1"},
	{ItemID: "I1", ClaimID: "c1", Origin: ClaimOriginCreated, Proof: ClaimProofStrong},
	{ItemID: "I1", ClaimID: "c1", Origin: ClaimOriginCreated, Proof: ClaimProofPartial},
	{ItemID: "I1", ClaimID: "c1", Origin: ClaimOriginCreated},
	{ItemID: "I1", ClaimID: "c1", Origin: ClaimOriginReused, Proof: ClaimProofStrong},
	{ItemID: "I1", ClaimID: "c2", Origin: ClaimOriginCreated, Proof: ClaimProofStrong},
	{QueueID: "Q1"},
	{QueueID: "Q1", ClaimID: "c1", Origin: ClaimOriginUnknown},
}

func settleCases(yield func(settleCase) bool) {
	readIDs := [][2]string{{"", ""}, {"I1", ""}, {"I9", ""}, {"", "Q1"}, {"", "Q9"}}
	for row := range settleRows {
		d := settleRow(row)
		for _, outcome := range receiptOutcomes {
			for _, r := range settleReceipts {
				r.Outcome = outcome
				for _, c := range settleClaims {
					for _, state := range readStates {
						for _, item := range itemStates {
							for _, id := range readIDs {
								for _, age := range readAges {
									read := Reading{State: state, At: settleAuthorized.Add(age), Item: item, ItemID: id[0], QueueID: id[1]}
									if !yield(settleCase{row, d, r, c, read}) {
										return
									}
								}
							}
						}
					}
				}
			}
		}
	}
}

// The link levels, restated from the rules: a claim links only when
// answered, for this add (non-empty claim ID) on this installation
// (non-empty install ID); creation needs a Keep-lane claim that created
// the item or a live receipt saying this add created it, either with
// strong proof; selection needs creation or a recorded selection; with
// partial proof the receipt links for following only. A receipt that only
// names an item links nothing.
func wantLink(d Dispatch, r Receipt, c Claim, item, queue string) Link {
	claim := d.ClaimID != "" && d.InstallID != "" && c.State == ClaimAcked && c.ClaimID == d.ClaimID && c.InstallID == d.InstallID
	created := d.ClaimID != "" && r.ClaimID == d.ClaimID && r.Origin == ClaimOriginCreated && r.ItemID == item
	switch {
	case item != "" && (claim && c.ItemID == item && c.Origin == ClaimOriginCreated && c.Proof == ClaimProofStrong && c.KeepLane || created && r.Proof == ClaimProofStrong):
		return LinkCreated
	case item != "" && item == d.ItemID && d.SelectCount > 0:
		return LinkSelect
	case item != "" && (item == d.ItemID || claim && c.ItemID == item || created && r.Proof == ClaimProofPartial), queue != "" && (queue == d.QueueID || claim && c.QueueID == queue):
		return LinkFollow
	}
	return LinkNone
}

func TestSettleDecisionTable(t *testing.T) {
	n := 0
	for c := range settleCases {
		n++
		got := SettleDecision(c.d, c.r, c.c, c.read)
		age := c.read.At.Sub(settleAuthorized)
		fail := func(why string) { t.Helper(); t.Fatalf("%v: %+v: %s", c, got, why) }
		fresh := c.d.State == DispatchAuthorized && c.d.ItemID == "" && c.d.QueueID == "" && c.d.SelectCount == 0 && !c.d.Charged
		// Only a fresh row is released, and only on its own receipt saying
		// nothing left.
		if (got.Action == DispatchRelease) != (fresh && (c.r.Outcome == ReceiptUnsent || c.r.Outcome == ReceiptReused && c.r.ItemID == "")) {
			fail("release")
		}
		// A charge never repeats, and nothing that sent nothing charges.
		wantCharge := !c.d.Charged && got.Action != DispatchWait && got.Action != DispatchRelease && !(fresh && c.r.Outcome == ReceiptReused)
		if got.Charge != wantCharge {
			fail("charge")
		}
		if !got.ReadAt.IsZero() && got.Action != DispatchWait ||
			got.ItemID != "" && got.Action != DispatchBind && got.Action != DispatchFollow && got.Action != DispatchResume ||
			got.QueueID != "" && got.Action != DispatchFollow || got.Ours && got.Action == DispatchRelease {
			fail("fields of another action")
		}
		var want DispatchDecision
		switch r := c.r; {
		case fresh && (r.Outcome == ReceiptUnsent || r.Outcome == ReceiptReused && r.ItemID == ""):
			want = DispatchDecision{Action: DispatchRelease}
		case fresh && r.Outcome == ReceiptReused:
			want = DispatchDecision{Action: DispatchBind, ItemID: r.ItemID}
		case r.Outcome == ReceiptRejected || r.Outcome == ReceiptFailed:
			want = DispatchDecision{Action: DispatchClose}
		case r.Outcome == ReceiptReady && r.ItemID != "":
			want = DispatchDecision{Action: DispatchBind, ItemID: r.ItemID}
		case r.Outcome == ReceiptPending && (r.ItemID != "" || r.QueueID != ""):
			want = DispatchDecision{Action: DispatchFollow, ItemID: r.ItemID, QueueID: r.QueueID}
		case r.Outcome == ReceiptInterrupted && r.ItemID != "":
			want = DispatchDecision{Action: DispatchFollow, ItemID: r.ItemID}
			if wantLink(c.d, r, c.c, r.ItemID, "") >= LinkSelect {
				want.Action = DispatchResume
			}
		case c.d.AuthorizedAt.IsZero():
			// No authorization time: no reading can be shown to have begun
			// 60 s after it, so nothing decides and the caller sets the
			// next reading.
			want = DispatchDecision{Action: DispatchWait}
		case age < atSixty:
			// The 60 s rule: an early reading decides nothing.
			want = DispatchDecision{Action: DispatchWait, ReadAt: settleAuthorized.Add(atSixty)}
		case c.read.State != ReadComplete:
			want = DispatchDecision{Action: DispatchWait}
		case c.read.Item != ItemAbsent && c.read.ItemID == "" && (c.read.QueueID == "" || c.read.Item == ItemUsable || c.read.Item == ItemSelect):
			want = DispatchDecision{Action: DispatchWait}
		default:
			link := wantLink(c.d, c.r, c.c, c.read.ItemID, c.read.QueueID)
			switch {
			case c.read.Item == ItemUsable:
				want = DispatchDecision{Action: DispatchBind, ItemID: c.read.ItemID}
			case c.read.Item == ItemAbsent || c.read.Item == ItemFailed:
				// Gone or failed: closed. A present item of the content that
				// is not linked to the add is followed like a linked one
				// (below), only without selection authority.
				want = DispatchDecision{Action: DispatchClose}
			case c.read.Item == ItemSelect && link >= LinkSelect:
				want = DispatchDecision{Action: DispatchResume, ItemID: c.read.ItemID}
			default:
				want = DispatchDecision{Action: DispatchFollow, ItemID: c.read.ItemID, QueueID: c.read.QueueID}
			}
		}
		// Ours, on every path, is the link of the item or queue entry
		// acted on: never a receipt that only names it.
		if want.Action == DispatchBind || want.Action == DispatchFollow || want.Action == DispatchResume {
			link := wantLink(c.d, c.r, c.c, want.ItemID, want.QueueID)
			want.Ours, want.Created = link != LinkNone, link == LinkCreated
		}
		if got.Ours && wantLink(c.d, c.r, c.c, got.ItemID, got.QueueID) == LinkNone {
			fail("ours without a link")
		}
		// A selection goes only to an item with the row's own recorded
		// selection or strong proof that this add created it.
		if got.Created && !got.Ours {
			fail("created but not ours")
		}
		recorded := got.ItemID == c.d.ItemID && c.d.SelectCount > 0
		byClaim := c.c.State == ClaimAcked && c.c.ClaimID == c.d.ClaimID && c.c.InstallID == c.d.InstallID && c.d.ClaimID != "" && c.d.InstallID != "" &&
			c.c.ItemID == got.ItemID && c.c.Origin == ClaimOriginCreated && c.c.Proof == ClaimProofStrong && c.c.KeepLane
		byReceipt := c.d.ClaimID != "" && c.r.ClaimID == c.d.ClaimID && c.r.ItemID == got.ItemID && c.r.Origin == ClaimOriginCreated && c.r.Proof == ClaimProofStrong
		if got.Action == DispatchResume && !recorded && !byClaim && !byReceipt {
			fail("resume without a recorded selection or strong proof of creation")
		}
		// Only strong proof by claim or receipt shows the item created; a
		// recorded selection carries no provenance.
		if got.Created && !byClaim && !byReceipt {
			fail("created without strong proof by claim or receipt")
		}
		want.Charge = got.Charge
		if got != want {
			fail(fmt.Sprintf("want %+v", want))
		}
	}
	t.Logf("%d cases", n)
}

// The claims record alone never closes, releases or makes a row wait:
// with every other input fixed it can only link an item, turning a follow
// into a resume, or marking an item ours or created.
func TestClaimsAloneNeverClose(t *testing.T) {
	for c := range settleCases {
		got, base := SettleDecision(c.d, c.r, c.c, c.read), SettleDecision(c.d, c.r, Claim{}, c.read)
		if got == base {
			continue
		}
		switch {
		case base.Action == DispatchFollow && got.Action == DispatchResume:
		case base.Action == got.Action && base.ItemID == got.ItemID && base.QueueID == got.QueueID && got.Ours && (!base.Ours || got.Created && !base.Created):
		default:
			t.Fatalf("%v: the claim changed %+v into %+v", c, base, got)
		}
		if c.c.State != ClaimAcked {
			t.Fatalf("%v: an unanswered claim changed %+v into %+v", c, base, got)
		}
	}
}

// The link levels as rows: the three proofs and each of their guards.
func TestLinkLevels(t *testing.T) {
	base := Dispatch{ClaimID: "c1", InstallID: "inst"}
	created := Claim{State: ClaimAcked, Origin: ClaimOriginCreated, Proof: ClaimProofStrong, KeepLane: true, ClaimID: "c1", InstallID: "inst", ItemID: "I1"}
	for _, tc := range []struct {
		name        string
		change      func(*Dispatch, *Claim)
		item, queue string
		want        Link
	}{
		{"created Keep claim", func(*Dispatch, *Claim) {}, "I1", "", LinkCreated},
		{"created Keep claim, partial proof", func(_ *Dispatch, c *Claim) { c.Proof = ClaimProofPartial }, "I1", "", LinkFollow},
		{"created Keep claim, weak proof", func(_ *Dispatch, c *Claim) { c.Proof = ClaimProofWeak }, "I1", "", LinkFollow},
		{"created Keep claim, no proof", func(_ *Dispatch, c *Claim) { c.Proof = "" }, "I1", "", LinkFollow},
		{"created claim of another lane", func(_ *Dispatch, c *Claim) { c.KeepLane = false }, "I1", "", LinkFollow},
		{"claim of unknown origin", func(_ *Dispatch, c *Claim) { c.Origin = ClaimOriginUnknown }, "I1", "", LinkFollow},
		{"claim reconciled", func(_ *Dispatch, c *Claim) { c.Origin = ClaimOriginReconciled }, "I1", "", LinkFollow},
		{"claim only sent", func(_ *Dispatch, c *Claim) { c.State = ClaimSent }, "I1", "", LinkNone},
		{"claim unclear", func(_ *Dispatch, c *Claim) { c.State = ClaimUnclear }, "I1", "", LinkNone},
		{"claim of another add", func(_ *Dispatch, c *Claim) { c.ClaimID = "c2" }, "I1", "", LinkNone},
		{"claim of another installation", func(_ *Dispatch, c *Claim) { c.InstallID = "x" }, "I1", "", LinkNone},
		{"no claim ID on either", func(d *Dispatch, c *Claim) { d.ClaimID, c.ClaimID = "", "" }, "I1", "", LinkNone},
		{"no install ID on either", func(d *Dispatch, c *Claim) { d.InstallID, c.InstallID = "", "" }, "I1", "", LinkNone},
		{"claim names another item", func(*Dispatch, *Claim) {}, "I2", "", LinkNone},
		{"claim queue entry", func(_ *Dispatch, c *Claim) { c.ItemID, c.QueueID, c.Origin = "", "Q1", ClaimOriginUnknown }, "", "Q1", LinkFollow},
		{"claim queue entry asked as an item", func(_ *Dispatch, c *Claim) { c.ItemID, c.QueueID = "", "Q1" }, "Q1", "", LinkNone},
		{"claim item asked as a queue entry", func(*Dispatch, *Claim) {}, "", "I1", LinkNone},
		{"row item after a selection", func(d *Dispatch, c *Claim) { *c = Claim{}; d.ItemID, d.SelectCount = "I1", 1 }, "I1", "", LinkSelect},
		{"row item after a selection, claim reconciled", func(d *Dispatch, c *Claim) { c.Origin = ClaimOriginReconciled; d.ItemID, d.SelectCount = "I1", 1 }, "I1", "", LinkSelect},
		{"row item after a selection, claim created with partial proof", func(d *Dispatch, c *Claim) { c.Proof = ClaimProofPartial; d.ItemID, d.SelectCount = "I1", 1 }, "I1", "", LinkSelect},
		{"row item without a selection", func(d *Dispatch, c *Claim) { *c = Claim{}; d.ItemID = "I1" }, "I1", "", LinkFollow},
		{"row queue entry", func(d *Dispatch, c *Claim) { *c = Claim{}; d.QueueID = "Q1" }, "", "Q1", LinkFollow},
		{"row queue entry asked as an item", func(d *Dispatch, c *Claim) { *c = Claim{}; d.QueueID = "Q1" }, "Q1", "", LinkNone},
		{"nothing", func(_ *Dispatch, c *Claim) { *c = Claim{} }, "I1", "Q1", LinkNone},
	} {
		d, c := base, created
		tc.change(&d, &c)
		if got := linkOf(d, Receipt{}, c, tc.item, tc.queue); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}

// A live receipt links the item only when it proves this add created it:
// a provider may answer an add with an item that was there before.
func TestReceiptLinks(t *testing.T) {
	d := Dispatch{ClaimID: "c1", InstallID: "inst"}
	for _, tc := range []struct {
		name string
		d    Dispatch
		r    Receipt
		item string
		want Link
	}{
		{"created by this add", d, Receipt{ItemID: "I1", ClaimID: "c1", Origin: ClaimOriginCreated, Proof: ClaimProofStrong}, "I1", LinkCreated},
		{"created by this add, partial proof: follow", d, Receipt{ItemID: "I1", ClaimID: "c1", Origin: ClaimOriginCreated, Proof: ClaimProofPartial}, "I1", LinkFollow},
		{"created by this add, weak proof", d, Receipt{ItemID: "I1", ClaimID: "c1", Origin: ClaimOriginCreated, Proof: ClaimProofWeak}, "I1", LinkNone},
		{"created by this add, proof not reported", d, Receipt{ItemID: "I1", ClaimID: "c1", Origin: ClaimOriginCreated}, "I1", LinkNone},
		{"created by this add, asked for another item", d, Receipt{ItemID: "I1", ClaimID: "c1", Origin: ClaimOriginCreated, Proof: ClaimProofStrong}, "I2", LinkNone},
		{"reused by this add", d, Receipt{ItemID: "I1", ClaimID: "c1", Origin: ClaimOriginReused}, "I1", LinkNone},
		{"reconciled by this add", d, Receipt{ItemID: "I1", ClaimID: "c1", Origin: ClaimOriginReconciled}, "I1", LinkNone},
		{"of unknown origin", d, Receipt{ItemID: "I1", ClaimID: "c1", Origin: ClaimOriginUnknown}, "I1", LinkNone},
		{"created by another claim", d, Receipt{ItemID: "I1", ClaimID: "c2", Origin: ClaimOriginCreated, Proof: ClaimProofStrong}, "I1", LinkNone},
		{"created, no claim on either", Dispatch{InstallID: "inst"}, Receipt{ItemID: "I1", Origin: ClaimOriginCreated, Proof: ClaimProofStrong}, "I1", LinkNone},
		{"names the item only", d, Receipt{ItemID: "I1"}, "I1", LinkNone},
	} {
		if got := linkOf(tc.d, tc.r, Claim{}, tc.item, ""); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}

// Release, as a table over the row's state and the receipt: only a row
// showing no sign of a send is released, on a receipt saying nothing left.
func TestReleaseOnlyFreshRows(t *testing.T) {
	for _, row := range []string{"fresh", "charged", "selected", "item recorded", "queued", "selection only"} {
		for _, r := range []Receipt{{Outcome: ReceiptUnsent}, {Outcome: ReceiptReused}, {Outcome: ReceiptReused, ItemID: "I5"}} {
			got := SettleDecision(settleRow(row), r, Claim{}, Reading{})
			var want DispatchDecision
			switch {
			case row == "fresh" && r.ItemID == "":
				want = DispatchDecision{Action: DispatchRelease}
			case row == "fresh":
				want = DispatchDecision{Action: DispatchBind, ItemID: "I5"}
			default:
				// Counted as no receipt: wait for a reading at 60 s.
				want = DispatchDecision{Action: DispatchWait, ReadAt: settleAuthorized.Add(atSixty)}
			}
			if got != want {
				t.Errorf("%s, %+v: %+v, want %+v", row, r, got, want)
			}
		}
	}
}

// The owner's ruling as rows, at literal times, and single-input changes
// of each guard.
func TestSettleDecisionRuling(t *testing.T) {
	d := settleRow("fresh")
	charged := settleRow("charged")
	selected := settleRow("selected")
	recorded := settleRow("item recorded")
	queued := settleRow("queued")
	unstamped := settleRow("no authorization time")
	at := func(age time.Duration, item ItemState, id string) Reading {
		return Reading{State: ReadComplete, At: settleAuthorized.Add(age), Item: item, ItemID: id}
	}
	early := DispatchDecision{Action: DispatchWait, ReadAt: settleAuthorized.Add(atSixty)}
	uncertain := Receipt{Outcome: ReceiptUncertain}
	created := Claim{State: ClaimAcked, Origin: ClaimOriginCreated, Proof: ClaimProofStrong, KeepLane: true, ClaimID: "c1", InstallID: "inst", ItemID: "I1"}
	partial := created
	partial.Proof = ClaimProofPartial
	reconciled := created
	reconciled.Origin = ClaimOriginReconciled
	unknown := Claim{State: ClaimAcked, Origin: ClaimOriginUnknown, ClaimID: "c1", InstallID: "inst", ItemID: "I1"}
	torbox := Claim{State: ClaimAcked, Origin: ClaimOriginUnknown, KeepLane: true, ClaimID: "c1", InstallID: "inst", QueueID: "555"}
	for _, tc := range []struct {
		name string
		d    Dispatch
		r    Receipt
		c    Claim
		read Reading
		want DispatchDecision
	}{
		// The 60 s rule, on both sides of the boundary.
		{"empty at 59.999 s: wait", d, uncertain, Claim{}, at(justBefore, ItemAbsent, ""), early},
		{"empty at 60 s: charged, closed, not blocked", d, uncertain, Claim{}, at(atSixty, ItemAbsent, ""), DispatchDecision{Action: DispatchClose, Charge: true}},
		{"usable at 59.999 s: wait", d, uncertain, Claim{}, at(justBefore, ItemUsable, "I7"), early},
		{"usable at 60 s: bound as a match", d, uncertain, Claim{}, at(atSixty, ItemUsable, "I7"), DispatchDecision{Action: DispatchBind, Charge: true, ItemID: "I7"}},
		{"our usable item at +1 s: wait", d, Receipt{}, created, at(time.Second, ItemUsable, "I1"), early},
		{"our usable item at 60 s: bound as ours", d, Receipt{}, created, at(atSixty, ItemUsable, "I1"), DispatchDecision{Action: DispatchBind, Charge: true, Ours: true, Created: true, ItemID: "I1"}},
		{"our failed item at +1 s: wait", d, uncertain, created, at(time.Second, ItemFailed, "I1"), early},
		{"our failed item at 59.999 s: wait", d, uncertain, created, at(justBefore, ItemFailed, "I1"), early},
		{"our failed item at 60 s: close", d, uncertain, created, at(atSixty, ItemFailed, "I1"), DispatchDecision{Action: DispatchClose, Charge: true}},
		{"our transfer at 59.999 s: wait", d, uncertain, unknown, at(justBefore, ItemTransfer, "I1"), early},
		{"our transfer at 60 s: followed, not closed", d, uncertain, unknown, at(atSixty, ItemTransfer, "I1"), DispatchDecision{Action: DispatchFollow, Charge: true, Ours: true, ItemID: "I1"}},
		{"our item awaiting selection at 59.999 s: wait", d, uncertain, created, at(justBefore, ItemSelect, "I1"), early},
		{"reading before the add", d, uncertain, created, at(-time.Millisecond, ItemFailed, "I1"), early},
		// No authorization time: every reading waits, with no reading time
		// and no charge; a definite receipt still decides.
		{"no authorization time, empty two hours on: wait", unstamped, uncertain, Claim{}, at(2*time.Hour, ItemAbsent, ""), DispatchDecision{}},
		{"no authorization time, usable: wait", unstamped, uncertain, created, at(2*time.Hour, ItemUsable, "I1"), DispatchDecision{}},
		{"no authorization time, reading at zero: wait", unstamped, uncertain, Claim{}, Reading{State: ReadComplete, Item: ItemAbsent}, DispatchDecision{}},
		{"no authorization time, refused: closed and charged", unstamped, Receipt{Outcome: ReceiptRejected}, Claim{}, at(2*time.Hour, ItemAbsent, ""), DispatchDecision{Action: DispatchClose, Charge: true}},
		{"no authorization time, unsent: released", unstamped, Receipt{Outcome: ReceiptUnsent}, Claim{}, Reading{}, DispatchDecision{Action: DispatchRelease}},
		// Readings that decide nothing.
		{"crash, partial list two hours on: wait", d, Receipt{}, Claim{}, Reading{State: ReadPartial, At: settleAuthorized.Add(2 * time.Hour)}, DispatchDecision{}},
		{"crash, failed read: wait", d, Receipt{}, created, Reading{State: ReadFailed, At: settleAuthorized.Add(2 * time.Hour)}, DispatchDecision{}},
		{"crash, claim refused, no read: wait", d, Receipt{}, Claim{State: ClaimRefused, ClaimID: "c1", InstallID: "inst"}, Reading{}, early},
		{"item present without an id", d, uncertain, created, at(atSixty, ItemSelect, ""), DispatchDecision{}},
		// What counts as ours, at 60 s.
		{"unlinked item awaiting selection: followed, not shown ours", d, uncertain, Claim{}, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchFollow, Charge: true, ItemID: "I1"}},
		{"unlinked transfer: followed, not shown ours", d, uncertain, Claim{}, at(atSixty, ItemTransfer, "I1"), DispatchDecision{Action: DispatchFollow, Charge: true, ItemID: "I1"}},
		{"unlinked queue entry: followed, not shown ours", d, uncertain, Claim{}, Reading{State: ReadComplete, At: settleAuthorized.Add(atSixty), Item: ItemTransfer, QueueID: "Q9"}, DispatchDecision{Action: DispatchFollow, Charge: true, QueueID: "Q9"}},
		{"unlinked failed item: closed", d, uncertain, Claim{}, at(atSixty, ItemFailed, "I1"), DispatchDecision{Action: DispatchClose, Charge: true}},
		{"unlinked item awaiting selection, no receipt: followed", d, Receipt{}, Claim{}, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchFollow, Charge: true, ItemID: "I1"}},
		{"our created item awaiting selection: resume", d, uncertain, created, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchResume, Charge: true, Ours: true, Created: true, ItemID: "I1"}},
		{"claim of unknown origin awaiting selection: follow only", d, uncertain, unknown, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchFollow, Charge: true, Ours: true, ItemID: "I1"}},
		{"created claim of another lane: follow only", d, uncertain, Claim{State: ClaimAcked, Origin: ClaimOriginCreated, ClaimID: "c1", InstallID: "inst", ItemID: "I1"}, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchFollow, Charge: true, Ours: true, ItemID: "I1"}},
		{"claim only sent: followed, not shown ours", d, uncertain, Claim{State: ClaimSent, Origin: ClaimOriginCreated, KeepLane: true, ClaimID: "c1", InstallID: "inst", ItemID: "I1"}, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchFollow, Charge: true, ItemID: "I1"}},
		{"claim of another add: followed, not shown ours", d, uncertain, Claim{State: ClaimAcked, Origin: ClaimOriginCreated, KeepLane: true, ClaimID: "c2", InstallID: "inst", ItemID: "I1"}, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchFollow, Charge: true, ItemID: "I1"}},
		{"claim of another installation: followed, not shown ours", d, uncertain, Claim{State: ClaimAcked, Origin: ClaimOriginCreated, KeepLane: true, ClaimID: "c1", InstallID: "x", ItemID: "I1"}, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchFollow, Charge: true, ItemID: "I1"}},
		{"empty claim ID on both: followed, not shown ours", settleRow("no claim id"), uncertain, Claim{State: ClaimAcked, Origin: ClaimOriginCreated, KeepLane: true, InstallID: "inst", ItemID: "I1"}, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchFollow, Charge: true, ItemID: "I1"}},
		{"empty install ID on both: followed, not shown ours", settleRow("no install"), uncertain, Claim{State: ClaimAcked, Origin: ClaimOriginCreated, KeepLane: true, ClaimID: "c1", ItemID: "I1"}, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchFollow, Charge: true, ItemID: "I1"}},
		{"claim names another item: followed, not shown ours", d, uncertain, Claim{State: ClaimAcked, Origin: ClaimOriginCreated, KeepLane: true, ClaimID: "c1", InstallID: "inst", ItemID: "I2"}, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchFollow, Charge: true, ItemID: "I1"}},
		{"TorBox queue entry by the claim: followed", d, uncertain, torbox, Reading{State: ReadComplete, At: settleAuthorized.Add(atSixty), Item: ItemTransfer, QueueID: "555"}, DispatchDecision{Action: DispatchFollow, Charge: true, Ours: true, QueueID: "555"}},
		{"queue entry by the row: followed", queued, Receipt{}, Claim{}, Reading{State: ReadComplete, At: settleAuthorized.Add(2 * time.Hour), Item: ItemTransfer, QueueID: "Q1"}, DispatchDecision{Action: DispatchFollow, Ours: true, QueueID: "Q1"}},
		{"queue id equal to an item id is not ours: followed as an item", queued, Receipt{}, Claim{}, at(atSixty, ItemTransfer, "Q1"), DispatchDecision{Action: DispatchFollow, ItemID: "Q1"}},
		{"row item after a selection: resume", selected, Receipt{}, Claim{}, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchResume, Ours: true, ItemID: "I1"}},
		{"row item without a selection: follow only", recorded, Receipt{}, Claim{}, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchFollow, Ours: true, ItemID: "I1"}},
		{"row item transferring", recorded, Receipt{}, Claim{}, at(atSixty, ItemTransfer, "I1"), DispatchDecision{Action: DispatchFollow, Ours: true, ItemID: "I1"}},
		{"row item failed", recorded, Receipt{}, Claim{}, at(atSixty, ItemFailed, "I1"), DispatchDecision{Action: DispatchClose}},
		{"row item gone", recorded, Receipt{}, Claim{}, at(atSixty, ItemAbsent, ""), DispatchDecision{Action: DispatchClose}},
		// Receipts.
		{"unsent receipt", d, Receipt{Outcome: ReceiptUnsent}, created, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchRelease}},
		{"unsent receipt on a selected row: no release", selected, Receipt{Outcome: ReceiptUnsent}, Claim{}, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchResume, Ours: true, ItemID: "I1"}},
		{"unsent receipt on a charged row: no release", charged, Receipt{Outcome: ReceiptUnsent}, Claim{}, at(atSixty, ItemAbsent, ""), DispatchDecision{Action: DispatchClose}},
		{"ready receipt naming an item: a match", d, Receipt{Outcome: ReceiptReady, ItemID: "I3"}, Claim{}, Reading{}, DispatchDecision{Action: DispatchBind, Charge: true, ItemID: "I3"}},
		{"ready receipt, the item was there before: a match", d, Receipt{Outcome: ReceiptReady, ItemID: "I3", ClaimID: "c1", Origin: ClaimOriginReused}, Claim{}, Reading{}, DispatchDecision{Action: DispatchBind, Charge: true, ItemID: "I3"}},
		{"ready receipt, created by this add: ours", d, Receipt{Outcome: ReceiptReady, ItemID: "I3", ClaimID: "c1", Origin: ClaimOriginCreated, Proof: ClaimProofStrong}, Claim{}, Reading{}, DispatchDecision{Action: DispatchBind, Charge: true, Ours: true, Created: true, ItemID: "I3"}},
		{"ready receipt, created with partial proof: ours", d, Receipt{Outcome: ReceiptReady, ItemID: "I3", ClaimID: "c1", Origin: ClaimOriginCreated, Proof: ClaimProofPartial}, Claim{}, Reading{}, DispatchDecision{Action: DispatchBind, Charge: true, Ours: true, ItemID: "I3"}},
		{"ready receipt, created under another claim: a match", d, Receipt{Outcome: ReceiptReady, ItemID: "I3", ClaimID: "c2", Origin: ClaimOriginCreated, Proof: ClaimProofStrong}, Claim{}, Reading{}, DispatchDecision{Action: DispatchBind, Charge: true, ItemID: "I3"}},
		{"ready receipt, our claim names it: ours", d, Receipt{Outcome: ReceiptReady, ItemID: "I1"}, unknown, Reading{}, DispatchDecision{Action: DispatchBind, Charge: true, Ours: true, ItemID: "I1"}},
		{"ready receipt without an id", d, Receipt{Outcome: ReceiptReady}, created, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchResume, Charge: true, Ours: true, Created: true, ItemID: "I1"}},
		{"reused: no charge, a match", d, Receipt{Outcome: ReceiptReused, ItemID: "I3"}, Claim{}, Reading{}, DispatchDecision{Action: DispatchBind, ItemID: "I3"}},
		{"refused: charged", d, Receipt{Outcome: ReceiptRejected}, Claim{}, Reading{}, DispatchDecision{Action: DispatchClose, Charge: true}},
		{"failed: charged", d, Receipt{Outcome: ReceiptFailed}, Claim{}, Reading{}, DispatchDecision{Action: DispatchClose, Charge: true}},
		{"refused on a charged row: not charged again", charged, Receipt{Outcome: ReceiptRejected}, Claim{}, Reading{}, DispatchDecision{Action: DispatchClose}},
		{"pending queue entry: followed, not shown ours", d, Receipt{Outcome: ReceiptPending, QueueID: "Q1"}, Claim{}, Reading{}, DispatchDecision{Action: DispatchFollow, Charge: true, QueueID: "Q1"}},
		{"pending queue entry of our claim: ours", d, Receipt{Outcome: ReceiptPending, QueueID: "555", ClaimID: "c1", Origin: ClaimOriginUnknown}, torbox, Reading{}, DispatchDecision{Action: DispatchFollow, Charge: true, Ours: true, QueueID: "555"}},
		{"pending item: followed, not shown ours", d, Receipt{Outcome: ReceiptPending, ItemID: "I1"}, Claim{}, Reading{}, DispatchDecision{Action: DispatchFollow, Charge: true, ItemID: "I1"}},
		{"pending without ids: no receipt", d, Receipt{Outcome: ReceiptPending}, Claim{}, Reading{}, early},
		{"interrupted, our created item: resume", d, Receipt{Outcome: ReceiptInterrupted, ItemID: "I1"}, created, Reading{}, DispatchDecision{Action: DispatchResume, Charge: true, Ours: true, Created: true, ItemID: "I1"}},
		{"interrupted, reconciled item: follow only", d, Receipt{Outcome: ReceiptInterrupted, ItemID: "I1"}, unknown, Reading{}, DispatchDecision{Action: DispatchFollow, Charge: true, Ours: true, ItemID: "I1"}},
		{"interrupted, no claim: follow only, not shown ours", d, Receipt{Outcome: ReceiptInterrupted, ItemID: "I1"}, Claim{}, Reading{}, DispatchDecision{Action: DispatchFollow, Charge: true, ItemID: "I1"}},
		{"interrupted, created by this add: resume", d, Receipt{Outcome: ReceiptInterrupted, ItemID: "I1", ClaimID: "c1", Origin: ClaimOriginCreated, Proof: ClaimProofStrong}, Claim{}, Reading{}, DispatchDecision{Action: DispatchResume, Charge: true, Ours: true, Created: true, ItemID: "I1"}},
		{"interrupted, created with partial proof: follow only", d, Receipt{Outcome: ReceiptInterrupted, ItemID: "I1", ClaimID: "c1", Origin: ClaimOriginCreated, Proof: ClaimProofPartial}, Claim{}, Reading{}, DispatchDecision{Action: DispatchFollow, Charge: true, Ours: true, ItemID: "I1"}},
		{"interrupted, partial receipt, partial claim: follow only", d, Receipt{Outcome: ReceiptInterrupted, ItemID: "I1", ClaimID: "c1", Origin: ClaimOriginCreated, Proof: ClaimProofPartial}, partial, Reading{}, DispatchDecision{Action: DispatchFollow, Charge: true, Ours: true, ItemID: "I1"}},
		{"selection awaited, claim created with partial proof: follow only", d, uncertain, partial, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchFollow, Charge: true, Ours: true, ItemID: "I1"}},
		{"usable item, claim created with partial proof: ours, not created", d, uncertain, partial, at(atSixty, ItemUsable, "I1"), DispatchDecision{Action: DispatchBind, Charge: true, Ours: true, ItemID: "I1"}},
		{"usable item, claim of unknown origin: ours, not created", d, uncertain, unknown, at(atSixty, ItemUsable, "I1"), DispatchDecision{Action: DispatchBind, Charge: true, Ours: true, ItemID: "I1"}},
		{"selection awaited, claim created with strong proof: resume", d, uncertain, created, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchResume, Charge: true, Ours: true, Created: true, ItemID: "I1"}},
		{"interrupted, reconciled by this add: follow only", d, Receipt{Outcome: ReceiptInterrupted, ItemID: "I1", ClaimID: "c1", Origin: ClaimOriginReconciled}, Claim{}, Reading{}, DispatchDecision{Action: DispatchFollow, Charge: true, ItemID: "I1"}},
		{"usable after a selection, no evidence: ours, not created", selected, Receipt{}, Claim{}, at(atSixty, ItemUsable, "I1"), DispatchDecision{Action: DispatchBind, Ours: true, ItemID: "I1"}},
		{"usable after a selection, claim reconciled: ours, not created", selected, uncertain, reconciled, at(atSixty, ItemUsable, "I1"), DispatchDecision{Action: DispatchBind, Ours: true, ItemID: "I1"}},
		{"selection awaited after a selection, claim reconciled: resume, not created", selected, uncertain, reconciled, at(atSixty, ItemSelect, "I1"), DispatchDecision{Action: DispatchResume, Ours: true, ItemID: "I1"}},
		{"interrupted after a selection: resume", selected, Receipt{Outcome: ReceiptInterrupted, ItemID: "I1"}, Claim{}, Reading{}, DispatchDecision{Action: DispatchResume, Ours: true, ItemID: "I1"}},
		{"interrupted without an id: no receipt", d, Receipt{Outcome: ReceiptInterrupted}, Claim{}, Reading{}, early},
	} {
		if got := SettleDecision(tc.d, tc.r, tc.c, tc.read); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
