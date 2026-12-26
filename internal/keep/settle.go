package keep

import "time"

// The evidence an open dispatch is settled from, in Keep's own terms.

// ReceiptOutcome is what the add's receipt reported to its caller.
type ReceiptOutcome string

const (
	ReceiptNone        ReceiptOutcome = ""            // no receipt: the caller stopped before it
	ReceiptUnsent      ReceiptOutcome = "unsent"      // the request never left
	ReceiptReused      ReceiptOutcome = "reused"      // an existing holding, nothing sent
	ReceiptReady       ReceiptOutcome = "ready"       // the item is usable
	ReceiptPending     ReceiptOutcome = "pending"     // the item or queue entry is not usable yet
	ReceiptRejected    ReceiptOutcome = "rejected"    // the provider refused the add
	ReceiptFailed      ReceiptOutcome = "failed"      // the provider failed it
	ReceiptInterrupted ReceiptOutcome = "interrupted" // the item is known; Keep stopped following it
	ReceiptUncertain   ReceiptOutcome = "uncertain"   // sent, outcome unknown
)

// Receipt is the add's answer, when its caller lived to read it.
type Receipt struct {
	Outcome         ReceiptOutcome
	ItemID, QueueID string
	// ClaimID, Origin and Proof are the claim of the add request that
	// left and the provenance its answer proved there, and how strongly
	// (debrid.KeepReceipt); empty when no add left.
	ClaimID string
	Origin  ClaimOrigin
	Proof   ClaimProof
}

// ClaimState is the state of the debrid claims record of the add.
type ClaimState string

const (
	ClaimNone     ClaimState = ""          // no committed claim found
	ClaimSent     ClaimState = "sent"      // sent, no answer recorded
	ClaimAcked    ClaimState = "acked"     // answered with an item or queue entry
	ClaimRefused  ClaimState = "refused"   // recorded as refused (a send may still have left)
	ClaimNotAdded ClaimState = "not-added" // recorded as not added
	ClaimUnclear  ClaimState = "unclear"   // no answer arrived
)

// ClaimOrigin is what the answer proved about who made the item.
type ClaimOrigin string

const (
	ClaimOriginUnknown    ClaimOrigin = "unknown"
	ClaimOriginCreated    ClaimOrigin = "created"
	ClaimOriginReused     ClaimOrigin = "reused"
	ClaimOriginReconciled ClaimOrigin = "reconciled"
)

// ClaimProof is how strongly the answer proved its origin. Only strong
// proof of creation lets a selection go to an item: partial proof (an
// item's creation time inside the add's window) cannot tell this add from
// another application's add of the same hash a moment earlier.
type ClaimProof string

const (
	ClaimProofNone    ClaimProof = "none"
	ClaimProofWeak    ClaimProof = "weak"
	ClaimProofPartial ClaimProof = "partial"
	ClaimProofStrong  ClaimProof = "strong"
)

// Claim is the committed claims row of the add, if any.
type Claim struct {
	State              ClaimState
	Origin             ClaimOrigin
	Proof              ClaimProof
	KeepLane           bool // sent from the keep-add or kept-put-back lane
	ClaimID, InstallID string
	ItemID             string
	QueueID            string // the queue entry (the claims alt id), a separate namespace
}

// ReadState is how far a fresh reading of the account got.
type ReadState uint8

const (
	ReadNone     ReadState = iota // not read since the add
	ReadFailed                    // the reading failed
	ReadPartial                   // the list was incomplete or ambiguous
	ReadComplete                  // the whole account was read
	// ReadLookup: reconciliation looked for the add's own content on the
	// account, by the recorded item's id or by the hash in an account
	// reading of any coverage. It decides as a complete reading does; an
	// item it shows is there, whoever made it. Absent only after a clean
	// miss, which closes this add attempt and nothing else (it is not
	// evidence that a holding was lost). The leader only: SettleDispatch
	// refuses it from the owner inline.
	ReadLookup
	// ReadAdoption verifies only the pending item handed back to the job.
	// It says nothing about other items or absence.
	ReadAdoption
)

// ItemState is what a complete reading shows for the content.
type ItemState uint8

const (
	ItemAbsent    ItemState = iota // nothing with the hash on the account
	ItemUsable                     // a verified usable holding (whoever made it)
	ItemTransfer                   // present, downloading or queued
	ItemSelect                     // present, waiting for its file selection
	ItemFailed                     // present, failed on the provider
	ItemNoAccount                  // ReadLookup only: the configured account changed or was removed
)

// Reading is one fresh account reading taken for the dispatch.
type Reading struct {
	State  ReadState
	At     time.Time // database time the reading started
	Item   ItemState
	ItemID string
	// QueueID is the queue entry the reading shows, when the provider
	// names one; item and queue IDs are separate namespaces.
	QueueID string
}

// Link is how strongly an item is tied to a dispatch.
type Link uint8

const (
	// LinkNone: not shown to be ours. Bound only when usable, as a match;
	// followed, never selected, while not usable yet.
	LinkNone Link = iota
	// LinkFollow: ours, to wait on read-only. The dispatch recorded the
	// item or queue entry, or an answered claim of this add on this
	// installation names it.
	LinkFollow
	// LinkSelect: ours, and a file selection may go to it: the dispatch
	// recorded a selection to it. That is not proof this add created it
	// (a selection records no provenance).
	LinkSelect
	// LinkCreated: as LinkSelect, and this Keep add's claim or receipt
	// proves strongly that the add created the item.
	LinkCreated
)

// linkOf is the one test of whether an item or queue entry is the
// dispatch's own, for every decision, for Ours and for Created. A claim
// counts only when answered, with the dispatch's non-empty claim and
// installation IDs.
// A live receipt names an item, which may have been on the account
// before: it links the item only when it says this add created it (its
// claim is the dispatch's and its origin is created). Selection needs the
// dispatch's own recorded selection or strong proof of creation, by the
// claim or the receipt alike; only strong proof shows the item created.
// Creation with any weaker proof is followed only.
func linkOf(d Dispatch, r Receipt, c Claim, itemID, queueID string) Link {
	claim := d.ClaimID != "" && d.InstallID != "" && c.State == ClaimAcked && c.ClaimID == d.ClaimID && c.InstallID == d.InstallID
	if itemID != "" {
		claimCreated := claim && c.ItemID == itemID && c.Origin == ClaimOriginCreated && c.KeepLane
		receiptCreated := d.ClaimID != "" && r.ClaimID == d.ClaimID && r.Origin == ClaimOriginCreated && r.ItemID == itemID
		if claimCreated && c.Proof == ClaimProofStrong || receiptCreated && r.Proof == ClaimProofStrong {
			return LinkCreated
		}
		if itemID == d.ItemID && d.SelectCount > 0 {
			return LinkSelect
		}
		if itemID == d.ItemID || claim && c.ItemID == itemID || receiptCreated && r.Proof == ClaimProofPartial {
			return LinkFollow
		}
	}
	if queueID != "" && (queueID == d.QueueID || claim && c.QueueID == queueID) {
		return LinkFollow
	}
	return LinkNone
}

// fresh reports whether the row shows nothing of a send: no item, queue
// entry, selection or charge recorded. Only such a row may be released.
func fresh(d Dispatch) bool {
	return d.State == DispatchAuthorized && d.ItemID == "" && d.QueueID == "" && d.SelectCount == 0 && !d.Charged
}

// DispatchAction is what happens to the dispatch row.
type DispatchAction uint8

const (
	// DispatchWait keeps the row open, blocking another add of the content
	// to the account, until a later reading (at ReadAt, or the job's next
	// stored deadline when ReadAt is zero).
	DispatchWait DispatchAction = iota
	// DispatchRelease removes the row and frees its reserved send: nothing
	// was sent.
	DispatchRelease
	// DispatchBind binds the usable item (or records it unbound) and closes.
	DispatchBind
	// DispatchFollow keeps the row open as pending, read-only: an item or
	// queue entry of the content is on the account and not usable yet (or
	// waits for a selection Keep has no authority to send).
	DispatchFollow
	// DispatchResume keeps the row open as selecting: our item waits for its
	// file selection.
	DispatchResume
	// DispatchClose closes the row: the provider refused or failed the add,
	// or the content is not on the account. The release is not blocked from
	// later adds.
	DispatchClose
)

// DispatchDecision is the outcome of SettleDecision.
type DispatchDecision struct {
	Action DispatchAction
	// Charge: count the send in the job's adds now. Never for a row already
	// charged.
	Charge bool
	// Ours: the item or queue entry is linked to this add, so it may be
	// followed. It is not selection authority and not proof of creation.
	Ours bool
	// Created: this add is proved to have created the item, by strong
	// proof through its claim or its receipt (LinkCreated). A recorded
	// selection alone is not. Only a Bind with Created is recorded as
	// added by Keep; every other Bind, Ours or not, is a match, which Keep
	// never removes on its own.
	Created bool
	ItemID  string    // the item to bind, follow or select
	QueueID string    // the queue entry to follow
	ReadAt  time.Time // for a wait: the earliest reading that can decide
}

// SettleDecision is the one table that settles an open dispatch d from the
// add's receipt, the claims record and a fresh account reading. It is pure:
// the caller reads the evidence and applies the decision.
//
// A definite receipt decides; "nothing left" only for a row that shows no
// sign of a send. ReadAdoption without a receipt can only bind the
// charged pending item. Otherwise a complete reading begun at least
// DispatchReadAfter after authorization decides: a usable holding binds;
// an item or queue entry of the content that is not usable yet is
// followed, whether or not it is linked to the add (linkOf), and resumed
// for a selection only with selection authority; a failed item or no item
// closes. A matching item that is not linked is followed only: the match
// never gives selection authority. The claims record alone never decides:
// it only links an item.
// Reconciliation's lookup (ReadLookup) passes the same gate and then
// decides as a complete reading does.
// A row without an authorization time (zero) has no earliest deciding
// reading: unless a definite receipt decides, it waits with a zero ReadAt
// and the caller supplies the deadline of its next reading.
func SettleDecision(d Dispatch, r Receipt, c Claim, read Reading) DispatchDecision {
	charge := !d.Charged
	// on decides an action on an item or queue entry; Ours and Created
	// come from its link.
	on := func(a DispatchAction, charge bool, itemID, queueID string) DispatchDecision {
		link := linkOf(d, r, c, itemID, queueID)
		return DispatchDecision{Action: a, Charge: charge, Ours: link != LinkNone, Created: link == LinkCreated, ItemID: itemID, QueueID: queueID}
	}
	if read.State == ReadAdoption {
		if r == (Receipt{}) && d.State == DispatchPending && d.Charged && d.ItemID != "" && read.ItemID == d.ItemID &&
			read.Item == ItemUsable && ms(d.AuthorizedAt) != 0 && ms(read.At) >= ms(d.AuthorizedAt) {
			return on(DispatchBind, false, d.ItemID, "")
		}
		return DispatchDecision{Action: DispatchWait}
	}
	switch {
	case fresh(d) && (r.Outcome == ReceiptUnsent || r.Outcome == ReceiptReused && r.ItemID == ""):
		return DispatchDecision{Action: DispatchRelease}
	case fresh(d) && r.Outcome == ReceiptReused:
		return on(DispatchBind, false, r.ItemID, "")
	case r.Outcome == ReceiptRejected || r.Outcome == ReceiptFailed:
		return DispatchDecision{Action: DispatchClose, Charge: charge}
	case r.Outcome == ReceiptReady && r.ItemID != "":
		return on(DispatchBind, charge, r.ItemID, "")
	case r.Outcome == ReceiptPending && (r.ItemID != "" || r.QueueID != ""):
		return on(DispatchFollow, charge, r.ItemID, r.QueueID)
	case r.Outcome == ReceiptInterrupted && r.ItemID != "":
		if linkOf(d, r, c, r.ItemID, "") >= LinkSelect {
			return on(DispatchResume, charge, r.ItemID, "")
		}
		return on(DispatchFollow, charge, r.ItemID, "")
	}
	if ms(d.AuthorizedAt) == 0 {
		// A row without an authorization time cannot show that a reading
		// began late enough: it waits, and the caller sets the deadline.
		return DispatchDecision{Action: DispatchWait}
	}
	if earliest := ms(d.AuthorizedAt) + DispatchReadAfter.Milliseconds(); read.State != ReadComplete && read.State != ReadLookup || ms(read.At) < earliest {
		w := DispatchDecision{Action: DispatchWait}
		if ms(read.At) < earliest {
			w.ReadAt = fromMS(earliest)
		}
		return w
	}
	if read.State == ReadLookup && read.Item == ItemNoAccount {
		return DispatchDecision{Action: DispatchClose, Charge: charge}
	}
	if read.Item != ItemAbsent && read.ItemID == "" && (read.QueueID == "" || read.Item == ItemUsable || read.Item == ItemSelect) {
		// Contradictory evidence is never a miss.
		return DispatchDecision{Action: DispatchWait}
	}
	link := linkOf(d, r, c, read.ItemID, read.QueueID)
	switch {
	case read.Item == ItemUsable:
		return on(DispatchBind, charge, read.ItemID, "")
	case read.Item == ItemAbsent:
	case read.Item == ItemTransfer || read.Item == ItemSelect && link < LinkSelect:
		return on(DispatchFollow, charge, read.ItemID, read.QueueID)
	case read.Item == ItemSelect:
		return on(DispatchResume, charge, read.ItemID, "")
	}
	return DispatchDecision{Action: DispatchClose, Charge: charge}
}
