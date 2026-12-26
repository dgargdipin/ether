package match

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Reconciliation of open Keep adds: what one pass finds for a due dispatch
// (Accounts.Evidence) and the pure reducer from it to the settlement's
// input (Reduce). The rule: if the add's own content is on its account, it
// is there; a clean miss or an account removed from configuration closes
// this add attempt only. Other answers wait.

// reconcileRequests bounds the by-id lookups and detail reads one pass
// sends to one account, beside its one shared reading.
const reconcileRequests = 16

var errLookupBudget = errors.New("keep: the account's lookups for this pass are spent")

var notQueued = debrid.IsKeepNotQueued

// ReconcileSources supplies a pass's reads: debrid.Service's
// ObserveKeepAccounts, LookupKeepItem, ReadKeepClaim, KeepAccountConfigured
// CanResumeKeepSelection and the database clock (keep.Store.DatabaseTime).
type ReconcileSources struct {
	CanResume  func(debrid.KeepClaim, string) bool
	Configured func(providerID, kind, credentialFP string) bool
	Observe    func(context.Context, func(context.Context) (time.Time, error)) []debrid.Observation
	Lookup     func(ctx context.Context, providerID, credentialFP string, kind debrid.ItemKind, id string) debrid.KeepLookup
	Claim      func(ctx context.Context, claimID, installID, providerID, credentialFP, hash string) (debrid.KeepClaim, bool, error)
	Clock      func(context.Context) (time.Time, error)
}

// Accounts is one pass's view of the accounts: one reading of every
// account, taken when the first dispatch needs it and kept, failed ones
// included, and a request budget per account that a failed lookup spends.
// A new pass starts a new one.
type Accounts struct {
	src      ReconcileSources
	observed bool
	readings map[account]debrid.Observation
	asked    map[account]int
}

type account struct{ provider, credential string }

func (s ReconcileSources) NewAccounts() *Accounts {
	return &Accounts{src: s, readings: make(map[account]debrid.Observation), asked: make(map[account]int)}
}

func accountOf(d keep.Dispatch) account { return account{d.ProviderID, d.CredentialFP} }

// reading is the pass's reading of d's account; the zero Observation (no
// authority) when the reading did not name it.
func (a *Accounts) reading(ctx context.Context, d keep.Dispatch) debrid.Observation {
	if !a.observed {
		a.observed = true
		for _, o := range a.src.Observe(ctx, a.src.Clock) {
			if o.ProviderID != "" { // not the anonymous entry past the account bound
				a.readings[account{o.ProviderID, o.CredentialFP}] = o
			}
		}
	}
	return a.readings[accountOf(d)]
}

// spend takes one request from the account's budget.
func (a *Accounts) spend(k account) bool {
	if a.asked[k] >= reconcileRequests {
		return false
	}
	a.asked[k]++
	return true
}

// Evidence reads what reconciliation settles d from: its claim, the by-id
// lookup of its recorded item or queue entry, the shared reading of its
// account when the lookup does not decide (or, already read, when the item
// is gone or failed by id), and the detail check of a finished item. A row that does not decode reads nothing (the caller
// defers it).
func (a *Accounts) Evidence(ctx context.Context, d keep.Dispatch) Evidence {
	var ev Evidence
	if d.Unreadable {
		return ev
	}
	if d.ClaimID != "" {
		ev.Claim, ev.ClaimFound, ev.ClaimErr = a.src.Claim(ctx, d.ClaimID, d.InstallID, d.ProviderID, d.CredentialFP, d.ContentKey)
		if ev.ClaimErr != nil {
			return ev
		}
	}
	// A missing observation alone says nothing about configuration.
	if !a.src.Configured(d.ProviderID, d.ProviderKind, d.CredentialFP) {
		if at, err := a.src.Clock(ctx); err == nil {
			ev.NoAccountAt = at
		}
		return ev
	}
	k := accountOf(d)
	if kind, id := recorded(d); id != "" {
		ev.Asked = true
		ev.Lookup = debrid.KeepLookup{Err: errLookupBudget}
		if a.spend(k) {
			if ev.LookupAt, ev.Lookup.Err = a.src.Clock(ctx); ev.Lookup.Err == nil {
				ev.Lookup = a.src.Lookup(ctx, d.ProviderID, d.CredentialFP, kind, id)
			}
			if ev.Lookup.Answer == debrid.KeepUnknown && !notQueued(ev.Lookup.Err) {
				// A failed lookup: the account gets no more requests this pass.
				a.asked[k] = reconcileRequests
			}
		}
	}
	f := find(d, ev)
	// A by-id answer that would close (gone, failed) also looks at the
	// reading when the pass already holds one (no request is made for it).
	if f.verdict == readNeeded || f.verdict == present && f.finished || closes(f) && a.observed {
		ev.Reading = a.reading(ctx, d)
		// Whether the account is still the one read, as of now: Reduce reads
		// no live state.
		current := ev.Reading.Current != nil && ev.Reading.Current()
		ev.Reading.Current = func() bool { return current }
		f = find(d, ev)
	}
	if o := ev.Reading; f.verdict == present && f.finished && own(d, o) && o.Files != nil && a.spend(k) {
		files, err := o.Files(ctx, d.ContentKey, f.id)
		ev.DetailErr = err
		if err == nil && len(files) > 0 {
			ev.Verified = f.id
		}
	}
	return ev
}

// Pass is one reconciliation pass's reader (the runner's
// Reconcile.Evidence): one Accounts for the pass, then for each due open
// add the settlement Reduce gives from its Evidence, and the read that
// failed when that left it undecided (Evidence.Failure).
func (s ReconcileSources) Pass() func(context.Context, keep.Dispatch) (keep.Settlement, error) {
	a := s.NewAccounts()
	return func(ctx context.Context, d keep.Dispatch) (keep.Settlement, error) {
		ev := a.Evidence(ctx, d)
		in := Reduce(d, ev)
		if in.Reading.Item == keep.ItemSelect && d.ProviderKind == config.DebridRealDebrid && ev.ClaimFound && s.CanResume != nil {
			in.CanResume = !d.Private && !core.PrivateHashSeen(d.ContentKey) && s.CanResume(ev.Claim, in.Reading.ItemID)
		}
		for _, err := range []error{ev.ClaimErr, ev.Lookup.Err, ev.Reading.Err, ev.DetailErr} {
			if at := core.SourceRetryAt(err); at.After(in.RetryAt) {
				in.RetryAt = at
			}
		}
		if in.Reading.State != keep.ReadFailed {
			return in, nil
		}
		return in, ev.Failure()
	}
}

// errNoReading: the account's reading was needed and did not show it
// (failed, not named, or no longer the account read).
var errNoReading = errors.New("keep: no usable reading of the account")

// Failure is the read that failed in ev: the claims record, the by-id
// lookup (not a spent budget, not a clean "not in the queue"), or the
// account's reading when it was needed. Nil when every read answered.
func (ev Evidence) Failure() error {
	l := ev.Lookup
	switch {
	case ev.ClaimErr != nil:
		return ev.ClaimErr
	case ev.Asked && l.Answer == debrid.KeepUnknown && l.Err != nil && !notQueued(l.Err) && !errors.Is(l.Err, errLookupBudget):
		return l.Err
	case ev.DetailErr != nil:
		return ev.DetailErr
	case ev.Reading.Current == nil: // not read
		return nil
	case ev.Reading.Err != nil:
		return ev.Reading.Err
	case !ev.Reading.CanShowPresence():
		return errNoReading
	}
	return nil
}

// Evidence is what one pass found for one open dispatch.
type Evidence struct {
	// NoAccountAt is the database time of a confirmed configuration mismatch.
	NoAccountAt time.Time
	// Asked: the row records an item or queue entry and the lookup was
	// asked (or refused by the budget); LookupAt is the database time read
	// before it.
	Asked    bool
	Lookup   debrid.KeepLookup
	LookupAt time.Time
	// Reading is the pass's reading of the account; zero when not needed.
	Reading debrid.Observation
	// The add's claims record: ClaimFound false with no error when there is
	// none; an error waits.
	Claim      debrid.KeepClaim
	ClaimFound bool
	ClaimErr   error
	// Verified is the finished item whose detail check passed (files read,
	// id and hash checked by the provider's detail read).
	Verified  string
	DetailErr error
}

// Reduce is the settlement input for d from ev: reconciliation's own, with
// no receipt and no publication. Present by id or by hash (any coverage):
// the item, linked or not, with Reading state ReadLookup; a finished item
// only when its detail check passed (Usable), else a wait. A clean miss
// (by-id Gone with no viable row of the hash under another id in the pass's
// reading, or no such hash in a reading that walked cleanly within its
// bound): Absent, and a failed item by id under the same proviso: Failed; which closes this add attempt and nothing else. Anything
// else waits (ReadFailed), except a confirmed account change (ItemNoAccount).
func Reduce(d keep.Dispatch, ev Evidence) keep.Settlement {
	in := keep.Settlement{DispatchID: d.ID, Reading: keep.Reading{State: keep.ReadFailed}}
	if ev.ClaimErr != nil || d.Unreadable {
		return in
	}
	if !ev.NoAccountAt.IsZero() {
		in.Reading = keep.Reading{State: keep.ReadLookup, At: ev.NoAccountAt, Item: keep.ItemNoAccount}
		return in
	}
	if ev.ClaimFound {
		in.Claim = claimEvidence(ev.Claim)
	}
	f := find(d, ev)
	if f.verdict == present && f.finished {
		f.item = keep.ItemUsable
		if ev.Verified == "" || ev.Verified != f.id {
			f.verdict = unknown
		}
	}
	in.Reading.At = f.at
	switch {
	case f.at.IsZero():
	case f.verdict == present:
		in.Reading = keep.Reading{State: keep.ReadLookup, At: f.at, Item: f.item, ItemID: f.id, QueueID: f.queue}
	case f.verdict == missing:
		in.Reading = keep.Reading{State: keep.ReadLookup, At: f.at, Item: keep.ItemAbsent}
	}
	return in
}

type verdict uint8

const (
	unknown    verdict = iota // not an answer: wait
	present                   // the content is on the account
	missing                   // a clean miss
	readNeeded                // the by-id answer does not decide: read the account
)

type found struct {
	verdict   verdict
	at        time.Time
	item      keep.ItemState
	id, queue string
	finished  bool
	blocked   bool // a row of a state Ether does not know carries the hash
}

// recorded is the row's item (preferred) or queue entry for the by-id lookup.
func recorded(d keep.Dispatch) (debrid.ItemKind, string) {
	if d.ItemID != "" {
		return debrid.ObservedTorrent, d.ItemID
	}
	if d.QueueID != "" {
		return debrid.ObservedQueue, d.QueueID
	}
	return 0, ""
}

// closes reports a by-id answer that would close the add: gone, or failed.
func closes(f found) bool {
	return f.verdict == missing || f.verdict == present && f.item == keep.ItemFailed
}

// find applies the evidence in its order: the by-id answer, then the hash
// in the reading. Content gone or failed by id is still there when the
// reading shows a viable row of its hash under another id (a row of unknown
// state there: wait).
func find(d keep.Dispatch, ev Evidence) found {
	if ev.Asked {
		f := byID(d, ev)
		if closes(f) && ev.Reading.ProviderID != "" {
			kind, id := recorded(d)
			if h := byHash(d, ev, kind, id); h.blocked || h.verdict == present && h.item != keep.ItemFailed {
				return h
			}
		}
		if f.verdict != readNeeded {
			return f
		}
	}
	if ev.Reading.ProviderID == "" {
		// Not read, or the reading did not name the account: Reduce waits.
		return found{verdict: readNeeded}
	}
	return byHash(d, ev, 0, "")
}

// byID: an item named with another hash is not an answer; a queue entry
// that a queue read cleanly did not hold may have become a torrent, so the
// reading decides it; a provider without a lookup is read. A lookup that
// failed (throttle, transport, budget) waits: it never falls through.
func byID(d keep.Dispatch, ev Evidence) found {
	kind, id := recorded(d)
	l := ev.Lookup
	switch {
	case l.Answer == debrid.KeepUnsupported, l.Answer == debrid.KeepUnknown && kind == debrid.ObservedQueue && notQueued(l.Err):
		return found{verdict: readNeeded}
	case l.Answer == debrid.KeepGone && kind == debrid.ObservedTorrent:
		return found{verdict: missing, at: ev.LookupAt}
	case l.Answer != debrid.KeepPresent || l.Hash != d.ContentKey:
		return found{}
	}
	f := row(debrid.ObservedItem{Kind: kind, ID: id, Hash: l.Hash, State: l.State})
	if f.verdict == present {
		f.at = ev.LookupAt
	}
	return f
}

// row is a present item as the settlement names it; a state Ether does not
// know is not an answer.
func row(r debrid.ObservedItem) found {
	f := found{verdict: present}
	switch r.State {
	case debrid.ObservedFailed:
		f.item = keep.ItemFailed
	case debrid.ObservedTransfer:
		f.item = keep.ItemTransfer
	case debrid.ObservedAwaitSelection:
		f.item = keep.ItemSelect
	case debrid.ObservedFinished:
		f.finished = true
	default:
		return found{}
	}
	if r.Kind == debrid.ObservedQueue {
		if f.item != keep.ItemFailed {
			f.item, f.finished = keep.ItemTransfer, false
		}
		f.queue = r.ID
	} else {
		f.id = r.ID
	}
	return f
}

// own reports whether o is a usable reading of d's own account.
func own(d keep.Dispatch, o debrid.Observation) bool {
	return o.CanShowPresence() && o.ProviderID == d.ProviderID && o.Kind == d.ProviderKind && o.AccountFP == d.AccountFP && o.CredentialFP == d.CredentialFP
}

// byHash picks the best row with d's hash: finished, then a transfer or
// selection, then a queue entry, then a failed item; among equals the one
// the row or its claim names, then the first listed. A row of a state
// Ether does not know blocks its hash. No row: a miss only after a clean
// walk of the full listing. The
// row of the recorded item or entry answered by id (skipKind, skipID), if
// any, does not count.
func byHash(d keep.Dispatch, ev Evidence, skipKind debrid.ItemKind, skipID string) found {
	o := ev.Reading
	item, queue := []string{d.ItemID}, []string{d.QueueID}
	if ev.ClaimFound {
		item, queue = append(item, ev.Claim.ItemID), append(queue, ev.Claim.QueueID)
	}
	if !own(d, o) {
		return found{at: o.At}
	}
	best, rank := found{}, 0
	for _, r := range o.Rows {
		if r.Hash != d.ContentKey || skipID != "" && r.Kind == skipKind && r.ID == skipID {
			continue
		}
		f := row(r)
		if f.verdict != present {
			return found{at: o.At, blocked: true}
		}
		var n int
		switch {
		case f.finished:
			n = 0
		case f.item == keep.ItemFailed:
			n = 6
		case f.queue == "":
			n = 2
		default:
			n = 4
		}
		named := item
		if r.Kind == debrid.ObservedQueue {
			named = queue
		}
		if !slices.Contains(named, r.ID) {
			n++
		}
		if best.verdict == unknown || n < rank {
			best, rank = f, n
		}
	}
	best.at = o.At
	if best.verdict == present {
		return best
	}
	// A bounded prefix has no reliable time horizon for this dispatch.
	if o.Coverage == debrid.CoverageComplete && o.Err == nil {
		return found{verdict: missing, at: o.At}
	}
	return found{at: o.At}
}

func claimEvidence(c debrid.KeepClaim) keep.Claim {
	return keep.Claim{State: keep.ClaimState(c.State), Origin: keep.ClaimOrigin(c.Origin), Proof: keep.ClaimProof(c.Proof),
		KeepLane: c.Lane == "keep-add" || c.Lane == "kept-put-back", ClaimID: c.ClaimID, InstallID: c.InstallID, ItemID: c.ItemID, QueueID: c.QueueID}
}
