package match

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/store"
)

// The rule under test (Reduce): the add's own account first (provider,
// kind, credential and user fingerprints, current, read at a known time).
// The recorded item's by-id answer decides when the row records one; a
// queue entry the queue no longer shows, and a provider without a lookup,
// fall through to the hash in the pass's reading. Present by id or by hash,
// whatever the reading's coverage: the item, linked or not, under the
// row's id or another (ReadLookup); finished only when the detail check
// passed for that item. A clean miss (by-id Gone, unless a reading the pass
// already holds shows the hash under another id, which a row of unknown
// state there turns into a wait; a complete clean walk or
// Real-Debrid's newest-first prefix at its budget without the hash): Absent.
// Everything else waits (ReadFailed): an unknown answer, a failed or
// partial walk without the hash, a row of unknown state for the hash, a
// claims read that failed, another account's reading.

var (
	rcHash  = strings.Repeat("ab", 20)
	rcOther = strings.Repeat("cd", 20)
	rcAt    = time.UnixMilli(1_900_000_100_000)
	rcLook  = rcAt.Add(time.Second)
)

func rcDispatch(change func(*keep.Dispatch)) keep.Dispatch {
	d := keep.Dispatch{ID: "D", ProviderID: "rd1", ProviderKind: "realdebrid", AccountFP: "user", CredentialFP: "cred", ContentKey: rcHash,
		ClaimID: "c1", InstallID: "inst", State: keep.DispatchAuthorized, AuthorizedAt: rcAt.Add(-2 * time.Minute)}
	if change != nil {
		change(&d)
	}
	return d
}

func rcReading(cov debrid.Coverage, err error, rows ...debrid.ObservedItem) debrid.Observation {
	return debrid.Observation{ProviderID: "rd1", Kind: "realdebrid", AccountFP: "user", CredentialFP: "cred", At: rcAt,
		Coverage: cov, Err: err, Rows: rows, Current: func() bool { return true }}
}

func rcRow(kind debrid.ItemKind, id, hash string, state debrid.ObservedState) debrid.ObservedItem {
	return debrid.ObservedItem{Kind: kind, ID: id, Hash: hash, State: state}
}

func torrent(id string, state debrid.ObservedState) debrid.ObservedItem {
	return rcRow(debrid.ObservedTorrent, id, rcHash, state)
}

func byIDAnswer(a debrid.KeepAnswer, hash string, state debrid.ObservedState) Evidence {
	return Evidence{Asked: true, Lookup: debrid.KeepLookup{Answer: a, Hash: hash, State: state}, LookupAt: rcLook}
}

func lookupErr(err error) Evidence {
	return Evidence{Asked: true, Lookup: debrid.KeepLookup{Err: err}, LookupAt: rcLook}
}

func TestReduceTable(t *testing.T) {
	stubPredicates(t)
	recordedItem := func(d *keep.Dispatch) { d.ItemID, d.State, d.Charged = "I1", keep.DispatchPending, true }
	recordedQueue := func(d *keep.Dispatch) { d.QueueID, d.State, d.Charged = "Q1", keep.DispatchPending, true }
	complete := func(rows ...debrid.ObservedItem) debrid.Observation {
		return rcReading(debrid.CoverageComplete, nil, rows...)
	}
	partial := func(rows ...debrid.ObservedItem) debrid.Observation {
		return rcReading(debrid.CoveragePartial, debrid.ErrListIncomplete, rows...)
	}
	budget := func(rows ...debrid.ObservedItem) debrid.Observation {
		// The same budget stop the Real-Debrid walk returns (realdebrid.go).
		return rcReading(debrid.CoveragePartial, rdBudgetErr(), rows...)
	}
	with := func(ev Evidence, o debrid.Observation) Evidence { ev.Reading = o; return ev }
	verified := func(ev Evidence, id string) Evidence { ev.Verified = id; return ev }
	other := func(change func(*debrid.Observation)) debrid.Observation {
		o := complete(torrent("I2", debrid.ObservedTransfer))
		change(&o)
		return o
	}
	look := func(item keep.ItemState, id, queue string, at time.Time) keep.Reading {
		return keep.Reading{State: keep.ReadLookup, At: at, Item: item, ItemID: id, QueueID: queue}
	}
	miss := func(at time.Time) keep.Reading {
		return keep.Reading{State: keep.ReadLookup, At: at, Item: keep.ItemAbsent}
	}
	wait := func(at time.Time) keep.Reading { return keep.Reading{State: keep.ReadFailed, At: at} }
	debridLink := func(d *keep.Dispatch) {
		recordedItem(d)
		d.ProviderID, d.ProviderKind = "dl1", "debridlink"
	}
	dlReading := func(cov debrid.Coverage, rows ...debrid.ObservedItem) debrid.Observation {
		o := rcReading(cov, nil, rows...)
		if cov == debrid.CoveragePartial {
			o.Err = debrid.ErrListIncomplete // Debrid-Link past its first page
		}
		o.ProviderID, o.Kind = "dl1", "debridlink"
		return o
	}
	present := debrid.KeepPresent
	for _, tc := range []struct {
		name string
		row  func(*keep.Dispatch)
		ev   Evidence
		want keep.Reading
	}{
		// Recorded item, by id.
		{"id: transfer", recordedItem, byIDAnswer(present, rcHash, debrid.ObservedTransfer), look(keep.ItemTransfer, "I1", "", rcLook)},
		{"id: awaiting selection", recordedItem, byIDAnswer(present, rcHash, debrid.ObservedAwaitSelection), look(keep.ItemSelect, "I1", "", rcLook)},
		{"id: finished, verified", recordedItem, verified(byIDAnswer(present, rcHash, debrid.ObservedFinished), "I1"), look(keep.ItemUsable, "I1", "", rcLook)},
		{"id: finished, not verified", recordedItem, byIDAnswer(present, rcHash, debrid.ObservedFinished), wait(rcLook)},
		{"id: finished, another item verified", recordedItem, verified(byIDAnswer(present, rcHash, debrid.ObservedFinished), "I2"), wait(rcLook)},
		{"id: failed", recordedItem, byIDAnswer(present, rcHash, debrid.ObservedFailed), look(keep.ItemFailed, "I1", "", rcLook)},
		{"id: unknown state", recordedItem, byIDAnswer(present, rcHash, debrid.ObservedUnknown), wait(time.Time{})},
		{"id: another hash", recordedItem, byIDAnswer(present, rcOther, debrid.ObservedTransfer), wait(time.Time{})},
		{"id: gone", recordedItem, byIDAnswer(debrid.KeepGone, "", 0), miss(rcLook)},
		// Gone by id, with a reading of the account the pass already holds: the
		// hash under another id there is the content (followed or adopted);
		// without such a row the miss closes.
		{"id: gone, the hash under another id in the reading: followed", recordedItem, with(byIDAnswer(debrid.KeepGone, "", 0), complete(torrent("I2", debrid.ObservedTransfer))), look(keep.ItemTransfer, "I2", "", rcAt)},
		{"id: gone, the hash under another id in a partial reading: followed", recordedItem, with(byIDAnswer(debrid.KeepGone, "", 0), partial(torrent("I2", debrid.ObservedAwaitSelection))), look(keep.ItemSelect, "I2", "", rcAt)},
		{"id: gone, finished under another id, verified: adopted", recordedItem, verified(with(byIDAnswer(debrid.KeepGone, "", 0), partial(torrent("I2", debrid.ObservedFinished))), "I2"), look(keep.ItemUsable, "I2", "", rcAt)},
		{"id: gone, finished under another id, not verified: waits", recordedItem, with(byIDAnswer(debrid.KeepGone, "", 0), partial(torrent("I2", debrid.ObservedFinished))), wait(rcAt)},
		{"id: gone, a queue entry with the hash: followed", recordedItem, with(byIDAnswer(debrid.KeepGone, "", 0), complete(rcRow(debrid.ObservedQueue, "Q7", rcHash, debrid.ObservedTransfer))), look(keep.ItemTransfer, "", "Q7", rcAt)},
		{"id: gone, a queue entry numbered as the gone item: followed", recordedItem, with(byIDAnswer(debrid.KeepGone, "", 0), complete(rcRow(debrid.ObservedQueue, "I1", rcHash, debrid.ObservedTransfer))), look(keep.ItemTransfer, "", "I1", rcAt)},
		// Failed by id, with a reading the pass already holds: the same rule as
		// gone. A viable row of the hash under another id is the content;
		// otherwise the failed item closes.
		{"id: transfer, another copy under another id in the reading: the recorded item", recordedItem, with(byIDAnswer(present, rcHash, debrid.ObservedTransfer), complete(torrent("I2", debrid.ObservedFinished))), look(keep.ItemTransfer, "I1", "", rcLook)},
		{"id: failed, a transfer under another id: followed", recordedItem, with(byIDAnswer(present, rcHash, debrid.ObservedFailed), partial(torrent("I2", debrid.ObservedTransfer))), look(keep.ItemTransfer, "I2", "", rcAt)},
		{"id: failed, finished under another id, verified: adopted", recordedItem, verified(with(byIDAnswer(present, rcHash, debrid.ObservedFailed), complete(torrent("I2", debrid.ObservedFinished))), "I2"), look(keep.ItemUsable, "I2", "", rcAt)},
		{"id: failed, a queue entry with the hash: followed", recordedItem, with(byIDAnswer(present, rcHash, debrid.ObservedFailed), complete(rcRow(debrid.ObservedQueue, "Q7", rcHash, debrid.ObservedTransfer))), look(keep.ItemTransfer, "", "Q7", rcAt)},
		{"id: failed, a row of unknown state under another id: waits", recordedItem, with(byIDAnswer(present, rcHash, debrid.ObservedFailed), complete(torrent("I2", debrid.ObservedUnknown))), wait(rcAt)},
		{"id: failed, another failed copy: closes", recordedItem, with(byIDAnswer(present, rcHash, debrid.ObservedFailed), complete(torrent("I2", debrid.ObservedFailed))), look(keep.ItemFailed, "I1", "", rcLook)},
		{"id: failed, the reading shows it under its own id: closes", recordedItem, with(byIDAnswer(present, rcHash, debrid.ObservedFailed), complete(torrent("I1", debrid.ObservedTransfer))), look(keep.ItemFailed, "I1", "", rcLook)},
		{"id: failed, the reading lacks the hash: closes", recordedItem, with(byIDAnswer(present, rcHash, debrid.ObservedFailed), complete()), look(keep.ItemFailed, "I1", "", rcLook)},
		{"queue: failed, a torrent with the hash: followed", recordedQueue, with(byIDAnswer(present, rcHash, debrid.ObservedFailed), complete(torrent("I5", debrid.ObservedTransfer))), look(keep.ItemTransfer, "I5", "", rcAt)},
		{"queue: failed, the reading shows it under its own id: closes", recordedQueue, with(byIDAnswer(present, rcHash, debrid.ObservedFailed), complete(rcRow(debrid.ObservedQueue, "Q1", rcHash, debrid.ObservedTransfer))), look(keep.ItemFailed, "", "Q1", rcLook)},
		{"id: gone, a row of unknown state under another id: waits", recordedItem, with(byIDAnswer(debrid.KeepGone, "", 0), complete(torrent("I2", debrid.ObservedUnknown))), wait(rcAt)},
		{"id: gone, a row of unknown state under the gone id: closes", recordedItem, with(byIDAnswer(debrid.KeepGone, "", 0), complete(torrent("I1", debrid.ObservedUnknown))), miss(rcLook)},
		{"id: gone, the reading shows the hash only under the gone id: closes", recordedItem, with(byIDAnswer(debrid.KeepGone, "", 0), complete(torrent("I1", debrid.ObservedTransfer))), miss(rcLook)},
		{"id: gone, the reading lacks the hash: closes", recordedItem, with(byIDAnswer(debrid.KeepGone, "", 0), partial(rcRow(debrid.ObservedTorrent, "I9", rcOther, debrid.ObservedTransfer))), miss(rcLook)},
		{"id: gone, a failed reading: closes", recordedItem, with(byIDAnswer(debrid.KeepGone, "", 0), rcReading(debrid.CoverageFailed, errors.New("throttled"))), miss(rcLook)},
		{"id: gone, another account's reading: closes", recordedItem, with(byIDAnswer(debrid.KeepGone, "", 0), other(func(o *debrid.Observation) { o.CredentialFP = "x" })), miss(rcLook)},
		{"id: unknown, never inferred from the reading", recordedItem, with(byIDAnswer(debrid.KeepUnknown, "", 0), complete()), wait(time.Time{})},
		{"id: unsupported, the reading decides: other id", recordedItem, with(byIDAnswer(debrid.KeepUnsupported, "", 0), complete(torrent("I2", debrid.ObservedTransfer))), look(keep.ItemTransfer, "I2", "", rcAt)},
		// Debrid-Link has no by-id lookup (Unsupported): its reading decides,
		// and a partial listing never closes.
		{"debrid-link: the reading shows the hash", debridLink, with(byIDAnswer(debrid.KeepUnsupported, "", 0), dlReading(debrid.CoveragePartial, torrent("I1", debrid.ObservedTransfer))), look(keep.ItemTransfer, "I1", "", rcAt)},
		{"debrid-link: partial listing without the hash waits", debridLink, with(byIDAnswer(debrid.KeepUnsupported, "", 0), dlReading(debrid.CoveragePartial)), wait(rcAt)},
		{"debrid-link: complete listing without the hash", debridLink, with(byIDAnswer(debrid.KeepUnsupported, "", 0), dlReading(debrid.CoverageComplete)), miss(rcAt)},
		{"debrid-link: no reading", debridLink, byIDAnswer(debrid.KeepUnsupported, "", 0), wait(time.Time{})},
		{"id: present, no lookup time", recordedItem, Evidence{Asked: true, Lookup: debrid.KeepLookup{Answer: present, Hash: rcHash, State: debrid.ObservedTransfer}}, wait(time.Time{})},
		// Recorded queue entry.
		{"queue: present", recordedQueue, byIDAnswer(present, rcHash, debrid.ObservedTransfer), look(keep.ItemTransfer, "", "Q1", rcLook)},
		{"queue: present, failed", recordedQueue, byIDAnswer(present, rcHash, debrid.ObservedFailed), look(keep.ItemFailed, "", "Q1", rcLook)},
		{"queue: not in the queue, a torrent with the hash", recordedQueue, with(lookupErr(notInQueue), complete(torrent("I5", debrid.ObservedTransfer))), look(keep.ItemTransfer, "I5", "", rcAt)},
		{"queue: not in the queue, clean miss", recordedQueue, with(lookupErr(notInQueue), complete()), miss(rcAt)},
		{"queue: lookup failed, never closed on the reading's miss", recordedQueue, with(lookupErr(errors.New("throttled")), complete()), wait(time.Time{})},
		{"queue: lookup failed, never followed from the reading", recordedQueue, with(lookupErr(errors.New("throttled")), complete(torrent("I5", debrid.ObservedTransfer))), wait(time.Time{})},
		{"queue: budget spent", recordedQueue, with(lookupErr(errLookupBudget), complete()), wait(time.Time{})},
		{"queue: gone is not a queue answer", recordedQueue, with(byIDAnswer(debrid.KeepGone, "", 0), complete()), wait(time.Time{})},
		{"queue: not in the queue, no reading", recordedQueue, lookupErr(notInQueue), wait(time.Time{})},
		// By hash, every coverage.
		{"hash: complete, transfer", nil, with(Evidence{}, complete(torrent("I1", debrid.ObservedTransfer))), look(keep.ItemTransfer, "I1", "", rcAt)},
		{"hash: partial, transfer", nil, with(Evidence{}, partial(torrent("I1", debrid.ObservedTransfer))), look(keep.ItemTransfer, "I1", "", rcAt)},
		{"hash: partial, awaiting selection", nil, with(Evidence{}, partial(torrent("I1", debrid.ObservedAwaitSelection))), look(keep.ItemSelect, "I1", "", rcAt)},
		{"hash: partial, finished, verified", nil, verified(with(Evidence{}, partial(torrent("I1", debrid.ObservedFinished))), "I1"), look(keep.ItemUsable, "I1", "", rcAt)},
		{"hash: complete, finished, not verified", nil, with(Evidence{}, complete(torrent("I1", debrid.ObservedFinished))), wait(rcAt)},
		{"hash: partial, failed", nil, with(Evidence{}, partial(torrent("I1", debrid.ObservedFailed))), look(keep.ItemFailed, "I1", "", rcAt)},
		{"hash: complete, queue entry", nil, with(Evidence{}, complete(rcRow(debrid.ObservedQueue, "Q7", rcHash, debrid.ObservedTransfer))), look(keep.ItemTransfer, "", "Q7", rcAt)},
		{"hash: complete, missing", nil, with(Evidence{}, complete(rcRow(debrid.ObservedTorrent, "I9", rcOther, debrid.ObservedTransfer))), miss(rcAt)},
		{"hash: partial, missing", nil, with(Evidence{}, partial(rcRow(debrid.ObservedTorrent, "I9", rcOther, debrid.ObservedTransfer))), wait(rcAt)},
		{"hash: budget stop, missing", nil, with(Evidence{}, budget(rcRow(debrid.ObservedTorrent, "I9", rcOther, debrid.ObservedTransfer))), wait(rcAt)},
		{"hash: budget stop, present", nil, with(Evidence{}, budget(torrent("I1", debrid.ObservedTransfer))), look(keep.ItemTransfer, "I1", "", rcAt)},
		{"hash: complete with an error, missing", nil, with(Evidence{}, rcReading(debrid.CoverageComplete, errors.New("late"))), wait(rcAt)},
		{"hash: failed reading", nil, with(Evidence{}, rcReading(debrid.CoverageFailed, errors.New("throttled"))), wait(rcAt)},
		{"hash: no reading", nil, Evidence{}, wait(time.Time{})},
		{"hash: a row of unknown state blocks the hash", nil, with(Evidence{}, complete(torrent("I1", debrid.ObservedTransfer), torrent("I2", debrid.ObservedUnknown))), wait(rcAt)},
		// Several rows with the hash.
		{"hash: failed and transfer: the transfer", nil, with(Evidence{}, complete(torrent("I1", debrid.ObservedFailed), torrent("I2", debrid.ObservedTransfer))), look(keep.ItemTransfer, "I2", "", rcAt)},
		{"hash: transfer and finished: the finished one", nil, verified(with(Evidence{}, complete(torrent("I2", debrid.ObservedTransfer), torrent("I3", debrid.ObservedFinished))), "I3"), look(keep.ItemUsable, "I3", "", rcAt)},
		{"hash: two transfers: the first listed", nil, with(Evidence{}, complete(torrent("I2", debrid.ObservedTransfer), torrent("I3", debrid.ObservedTransfer))), look(keep.ItemTransfer, "I2", "", rcAt)},
		{"hash: two transfers: the one the claim names", nil, with(Evidence{ClaimFound: true, Claim: debrid.KeepClaim{ItemID: "I3"}}, complete(torrent("I2", debrid.ObservedTransfer), torrent("I3", debrid.ObservedTransfer))), look(keep.ItemTransfer, "I3", "", rcAt)},
		{"hash: queue entry and torrent: the torrent", nil, with(Evidence{}, complete(rcRow(debrid.ObservedQueue, "Q1", rcHash, debrid.ObservedTransfer), torrent("I4", debrid.ObservedTransfer))), look(keep.ItemTransfer, "I4", "", rcAt)},
		// The account's identity.
		{"another credential", nil, with(Evidence{}, other(func(o *debrid.Observation) { o.CredentialFP = "x" })), wait(rcAt)},
		{"another user", nil, with(Evidence{}, other(func(o *debrid.Observation) { o.AccountFP = "x" })), wait(rcAt)},
		{"another kind", nil, with(Evidence{}, other(func(o *debrid.Observation) { o.Kind = "torbox" })), wait(rcAt)},
		{"another provider", nil, with(Evidence{}, other(func(o *debrid.Observation) { o.ProviderID = "x" })), wait(rcAt)},
		{"no longer current", nil, with(Evidence{}, other(func(o *debrid.Observation) { o.Current = func() bool { return false } })), wait(rcAt)},
		{"read at no known time", nil, with(Evidence{}, other(func(o *debrid.Observation) { o.At = time.Time{} })), wait(time.Time{})},
		// The claims record.
		{"claims read failed", nil, with(Evidence{ClaimErr: errors.New("db")}, complete(torrent("I1", debrid.ObservedTransfer))), wait(time.Time{})},
		{"unreadable row", func(d *keep.Dispatch) { d.Unreadable = true }, with(Evidence{}, complete(torrent("I1", debrid.ObservedTransfer))), wait(time.Time{})},
	} {
		d := rcDispatch(tc.row)
		got := Reduce(d, tc.ev)
		if got.Reading != tc.want || got.DispatchID != d.ID || got.Receipt != (keep.Receipt{}) || got.Publication != nil || !got.SentBy.IsZero() {
			t.Errorf("%s: %+v, want reading %+v", tc.name, got, tc.want)
		}
	}
}

// The claims record maps field by field; the Keep lanes are the two Keep add lanes.
func TestReduceClaim(t *testing.T) {
	for _, lane := range []string{"keep-add", "kept-put-back", "play", ""} {
		c := debrid.KeepClaim{ClaimID: "c1", InstallID: "inst", Lane: lane, State: "acked", Origin: "created", Proof: "strong", ItemID: "I1", QueueID: "Q1"}
		got := Reduce(rcDispatch(nil), Evidence{ClaimFound: true, Claim: c}).Claim
		want := keep.Claim{State: keep.ClaimAcked, Origin: keep.ClaimOriginCreated, Proof: keep.ClaimProofStrong, KeepLane: lane == "keep-add" || lane == "kept-put-back",
			ClaimID: "c1", InstallID: "inst", ItemID: "I1", QueueID: "Q1"}
		if got != want {
			t.Errorf("lane %q: %+v", lane, got)
		}
	}
	if got := Reduce(rcDispatch(nil), Evidence{}).Claim; got != (keep.Claim{}) {
		t.Errorf("no claim: %+v", got)
	}
}

// rdBudgetErr stands for the error a Keep reading of a Real-Debrid account
// over its row budget carries (debrid's own; the debrid tests show
// IsListBudgetStop on a real walk).
var budgetStop = errors.New("budget stop")

// notInQueue stands for debrid's "the queue was read and does not hold the
// entry" (debrid's tests show IsKeepNotQueued on real answers).
var notInQueue = errors.New("not in the queue")

func stubPredicates(t *testing.T) {
	savedQueue := notQueued
	notQueued = func(err error) bool { return errors.Is(err, notInQueue) }
	t.Cleanup(func() { notQueued = savedQueue })
}

func rdBudgetErr() error { return budgetStop }

// fakeAccounts records every read a pass sends.
type fakeAccounts struct {
	observe   int
	clocked   bool
	readings  []debrid.Observation
	lookups   []string
	answers   map[string]debrid.KeepLookup
	files     []string
	filesErr  error
	noFiles   bool
	claims    int
	claimErr  error
	clockCall int
}

func (f *fakeAccounts) sources() ReconcileSources {
	return ReconcileSources{
		Configured: func(string, string, string) bool { return true },
		Observe: func(ctx context.Context, clock func(context.Context) (time.Time, error)) []debrid.Observation {
			f.observe++
			if clock != nil {
				at, err := clock(ctx)
				f.clocked = err == nil && at.Equal(rcAt)
			}
			out := append([]debrid.Observation(nil), f.readings...)
			for i := range out {
				o := &out[i]
				if o.ProviderID != "" {
					o.Files = func(_ context.Context, hash, id string) ([]debrid.KeepFile, error) {
						f.files = append(f.files, o.ProviderID+"/"+hash[:4]+"/"+id)
						if f.filesErr != nil {
							return nil, f.filesErr
						}
						if f.noFiles {
							return []debrid.KeepFile{}, nil
						}
						return []debrid.KeepFile{{Path: "a.mkv"}}, nil
					}
				}
			}
			return out
		},
		Lookup: func(_ context.Context, providerID, credentialFP string, kind debrid.ItemKind, id string) debrid.KeepLookup {
			f.lookups = append(f.lookups, providerID+"/"+id)
			return f.answers[id]
		},
		Claim: func(_ context.Context, claimID, installID, providerID, credentialFP, hash string) (debrid.KeepClaim, bool, error) {
			f.claims++
			return debrid.KeepClaim{}, false, f.claimErr
		},
		Clock: func(context.Context) (time.Time, error) { f.clockCall++; return rcAt, nil },
	}
}

func onAccount(provider, credential string, change func(*keep.Dispatch)) keep.Dispatch {
	return rcDispatch(func(d *keep.Dispatch) {
		d.ProviderID, d.CredentialFP = provider, credential
		if change != nil {
			change(d)
		}
	})
}

func readingFor(provider, credential string, cov debrid.Coverage, rows ...debrid.ObservedItem) debrid.Observation {
	o := rcReading(cov, nil, rows...)
	o.ProviderID, o.CredentialFP = provider, credential
	if cov == debrid.CoverageFailed {
		o.Err = errors.New("throttled")
	}
	return o
}

func TestReconcileProviderRetryFloor(t *testing.T) {
	until := rcAt.Add(time.Hour)
	cooldown := &core.SourceCooldownError{Until: until}
	for _, source := range []string{"partial account", "detail", "lookup"} {
		t.Run(source, func(t *testing.T) {
			d := onAccount("a", "ca", nil)
			o := readingFor("a", "ca", debrid.CoveragePartial)
			f := &fakeAccounts{readings: []debrid.Observation{o}}
			switch source {
			case "partial account":
				f.readings[0].Err = cooldown
			case "detail":
				f.readings[0].Rows = []debrid.ObservedItem{torrent("I1", debrid.ObservedFinished)}
				f.filesErr = cooldown
			case "lookup":
				d.ItemID = "I1"
				f.answers = map[string]debrid.KeepLookup{"I1": {Err: cooldown}}
			}
			got, err := f.sources().Pass()(t.Context(), d)
			if got.Reading.State != keep.ReadFailed || !got.RetryAt.Equal(until) || !errors.Is(err, cooldown) {
				t.Fatalf("settlement = %+v, error = %v", got, err)
			}
		})
	}
}

// The rule under test (Accounts): one pass reads every account at most once
// (ObserveKeepAccounts, with the database clock), only when a dispatch
// needs a reading, and keeps every answer, a failed one or an account the
// reading did not name included; by-id lookups and detail reads take from a
// budget per account per pass, and a lookup that is not an answer spends
// the rest of it.
func TestAccountsPerPass(t *testing.T) {
	stubPredicates(t)
	ctx := t.Context()
	item := func(id string) func(*keep.Dispatch) { return func(d *keep.Dispatch) { d.ItemID = id } }
	t.Run("one reading per pass, failures and missing accounts kept", func(t *testing.T) {
		f := &fakeAccounts{readings: []debrid.Observation{
			readingFor("a", "ca", debrid.CoverageComplete, torrent("I1", debrid.ObservedTransfer)),
			readingFor("b", "cb", debrid.CoverageFailed),
			{Coverage: debrid.CoverageFailed, Err: debrid.ErrListIncomplete}, // the anonymous entry past the account bound
		}}
		accounts := f.sources().NewAccounts()
		var got []keep.Reading
		for _, d := range []keep.Dispatch{onAccount("a", "ca", nil), onAccount("b", "cb", nil), onAccount("b", "cb", nil), onAccount("c", "cc", nil), onAccount("a", "ca", nil)} {
			got = append(got, Reduce(d, accounts.Evidence(ctx, d)).Reading)
		}
		if f.observe != 1 || !f.clocked || len(f.lookups) != 0 {
			t.Fatalf("observed %d times, clock %v, lookups %v", f.observe, f.clocked, f.lookups)
		}
		for i, r := range got {
			if wantFound := i == 0 || i == 4; (r.State == keep.ReadLookup) != wantFound {
				t.Errorf("dispatch %d: %+v", i, r)
			}
		}
		if next := f.sources().NewAccounts(); next.Evidence(ctx, onAccount("a", "ca", nil)).Reading.ProviderID != "a" || f.observe != 2 {
			t.Errorf("a new pass reads again: %d", f.observe)
		}
	})
	t.Run("no reading when the lookup decides; none for a row that does not decode or a failed claims read", func(t *testing.T) {
		f := &fakeAccounts{answers: map[string]debrid.KeepLookup{"I1": {Answer: debrid.KeepPresent, Hash: rcHash, State: debrid.ObservedTransfer}, "I2": {Answer: debrid.KeepGone}}}
		accounts := f.sources().NewAccounts()
		for _, id := range []string{"I1", "I2"} {
			d := onAccount("a", "ca", item(id))
			if r := Reduce(d, accounts.Evidence(ctx, d)).Reading; r.State != keep.ReadLookup || !r.At.Equal(rcAt) {
				t.Errorf("%s: %+v", id, r)
			}
		}
		accounts.Evidence(ctx, onAccount("a", "ca", func(d *keep.Dispatch) { d.Unreadable = true }))
		f.claimErr = errors.New("db")
		accounts.Evidence(ctx, onAccount("a", "ca", item("I1")))
		if f.observe != 0 || len(f.lookups) != 2 || f.claims != 3 {
			t.Errorf("observed %d, lookups %v, claims %d", f.observe, f.lookups, f.claims)
		}
	})
	t.Run("gone or failed by id: the reading this pass already holds is looked at, never read for it", func(t *testing.T) {
		gone := debrid.KeepLookup{Answer: debrid.KeepGone}
		failed := debrid.KeepLookup{Answer: debrid.KeepPresent, Hash: rcHash, State: debrid.ObservedFailed}
		closedFailed := keep.Reading{State: keep.ReadLookup, At: rcAt, Item: keep.ItemFailed, ItemID: "A"}
		for _, tc := range []struct {
			name    string
			answer  debrid.KeepLookup
			loaded  bool // an earlier dispatch of the pass needed the reading
			row     debrid.ObservedItem
			want    keep.Reading
			details int
		}{
			{"gone, transfer under another id: followed", gone, true, torrent("B", debrid.ObservedTransfer), keep.Reading{State: keep.ReadLookup, At: rcAt, Item: keep.ItemTransfer, ItemID: "B"}, 0},
			{"gone, finished under another id: adopted after its detail read", gone, true, torrent("B", debrid.ObservedFinished), keep.Reading{State: keep.ReadLookup, At: rcAt, Item: keep.ItemUsable, ItemID: "B"}, 1},
			{"gone, only under the gone id: closes", gone, true, torrent("A", debrid.ObservedTransfer), keep.Reading{State: keep.ReadLookup, At: rcAt, Item: keep.ItemAbsent}, 0},
			{"gone, no reading loaded: closes without one", gone, false, torrent("B", debrid.ObservedTransfer), keep.Reading{State: keep.ReadLookup, At: rcAt, Item: keep.ItemAbsent}, 0},
			{"failed, transfer under another id: followed", failed, true, torrent("B", debrid.ObservedTransfer), keep.Reading{State: keep.ReadLookup, At: rcAt, Item: keep.ItemTransfer, ItemID: "B"}, 0},
			{"failed, finished under another id: adopted after its detail read", failed, true, torrent("B", debrid.ObservedFinished), keep.Reading{State: keep.ReadLookup, At: rcAt, Item: keep.ItemUsable, ItemID: "B"}, 1},
			{"failed, only under its own id: closes", failed, true, torrent("A", debrid.ObservedTransfer), closedFailed, 0},
			{"failed, no reading loaded: closes without one", failed, false, torrent("B", debrid.ObservedTransfer), closedFailed, 0},
		} {
			f := &fakeAccounts{readings: []debrid.Observation{readingFor("a", "ca", debrid.CoveragePartial, tc.row)},
				answers: map[string]debrid.KeepLookup{"A": tc.answer}}
			f.readings[0].Err = debrid.ErrListIncomplete
			accounts := f.sources().NewAccounts()
			if tc.loaded {
				accounts.Evidence(ctx, onAccount("a", "ca", func(d *keep.Dispatch) { d.ContentKey = rcOther }))
			}
			observed := f.observe
			d := onAccount("a", "ca", item("A"))
			r := Reduce(d, accounts.Evidence(ctx, d)).Reading
			if r != tc.want || f.observe != observed || len(f.lookups) != 1 || len(f.files) != tc.details {
				t.Errorf("%s: %+v (observed %d then %d, lookups %v, detail reads %v)", tc.name, r, observed, f.observe, f.lookups, f.files)
			}
		}
	})
	t.Run("a row that followed a replacement is looked up by it in the next pass", func(t *testing.T) {
		// Pass one: A gone, the held reading shows the hash as queue entry Q;
		// the settlement records Q on the row and clears A (keep's
		// TestSettleLookupFollowsReplacement). Pass two holds no reading: Q
		// is asked, A never again, and the add is not closed.
		f := &fakeAccounts{answers: map[string]debrid.KeepLookup{"A": {Answer: debrid.KeepGone}, "Q": {Answer: debrid.KeepPresent, Hash: rcHash, State: debrid.ObservedTransfer}}}
		d := onAccount("a", "ca", func(d *keep.Dispatch) { d.QueueID, d.State = "Q", keep.DispatchPending })
		r := Reduce(d, f.sources().NewAccounts().Evidence(ctx, d)).Reading
		if want := (keep.Reading{State: keep.ReadLookup, At: rcAt, Item: keep.ItemTransfer, QueueID: "Q"}); r != want || fmt.Sprint(f.lookups) != "[a/Q]" || f.observe != 0 {
			t.Errorf("%+v, lookups %v, observed %d", r, f.lookups, f.observe)
		}
	})
	t.Run("the account's current-ness is taken when the evidence is read", func(t *testing.T) {
		live := true
		o := readingFor("a", "ca", debrid.CoverageComplete, torrent("I1", debrid.ObservedTransfer))
		o.Current = func() bool { return live }
		f := &fakeAccounts{readings: []debrid.Observation{o}}
		d := onAccount("a", "ca", nil)
		ev := f.sources().NewAccounts().Evidence(ctx, d)
		live = false // replaced after the evidence was read
		if r := Reduce(d, ev).Reading; r.State != keep.ReadLookup {
			t.Errorf("%+v", r)
		}
		live = false
		ev = f.sources().NewAccounts().Evidence(ctx, d)
		live = true
		if r := Reduce(d, ev).Reading; r.State != keep.ReadFailed {
			t.Errorf("replaced before the evidence was read: %+v", r)
		}
	})
	t.Run("a finished item is verified by the detail read of the pass's reading", func(t *testing.T) {
		for i, filesErr := range []error{nil, errors.New("detail"), nil} {
			f := &fakeAccounts{filesErr: filesErr, noFiles: i == 2, answers: map[string]debrid.KeepLookup{"I1": {Answer: debrid.KeepPresent, Hash: rcHash, State: debrid.ObservedFinished}},
				readings: []debrid.Observation{readingFor("a", "ca", debrid.CoveragePartial)}}
			d := onAccount("a", "ca", item("I1"))
			r := Reduce(d, f.sources().NewAccounts().Evidence(ctx, d)).Reading
			if f.observe != 1 || len(f.files) != 1 || f.files[0] != "a/abab/I1" || (r.Item == keep.ItemUsable && r.State == keep.ReadLookup) != (i == 0) {
				t.Errorf("detail error %v: observed %d, files %v, %+v", filesErr, f.observe, f.files, r)
			}
		}
	})
	t.Run("budget per account; an unknown answer spends it", func(t *testing.T) {
		f := &fakeAccounts{answers: map[string]debrid.KeepLookup{}}
		for i := range reconcileRequests + 1 {
			f.answers[fmt.Sprint("I", i)] = debrid.KeepLookup{Answer: debrid.KeepPresent, Hash: rcHash, State: debrid.ObservedTransfer}
		}
		accounts := f.sources().NewAccounts()
		var decided int
		for i := range reconcileRequests + 1 {
			d := onAccount("a", "ca", item(fmt.Sprint("I", i)))
			if Reduce(d, accounts.Evidence(ctx, d)).Reading.State == keep.ReadLookup {
				decided++
			}
		}
		if decided != reconcileRequests || len(f.lookups) != reconcileRequests {
			t.Errorf("decided %d, lookups %d", decided, len(f.lookups))
		}
		// Another account has its own budget; an unknown answer there ends it.
		f.answers["QU"] = debrid.KeepLookup{Err: notInQueue}
		queued := onAccount("b", "cb", func(d *keep.Dispatch) { d.QueueID = "QU" })
		accounts.Evidence(ctx, queued) // a queue entry the queue no longer shows spends nothing more
		for _, id := range []string{"U1", "I0", "I1"} {
			d := onAccount("b", "cb", item(id))
			accounts.Evidence(ctx, d)
		}
		if n := len(f.lookups) - reconcileRequests; n != 2 {
			t.Errorf("account b asked %d times after an unknown answer", n)
		}
		// A failed queue lookup ends the budget too.
		before := len(f.lookups)
		f.answers["QF"] = debrid.KeepLookup{Err: errors.New("throttled")}
		for _, d := range []keep.Dispatch{onAccount("c", "cc", func(d *keep.Dispatch) { d.QueueID = "QF" }), onAccount("c", "cc", item("I0"))} {
			accounts.Evidence(ctx, d)
		}
		if n := len(f.lookups) - before; n != 1 {
			t.Errorf("account c asked %d times after a failed queue lookup", n)
		}
	})
}

// A sent and recorded the add. B takes over after A's lease expires.
// Only a matching claim can link the transfer to the dispatch.
func TestReconcileHandoff(t *testing.T) {
	for _, present := range []bool{true, false} {
		t.Run(fmt.Sprintf("present=%v", present), func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			now := rcAt.Add(-2 * time.Minute)
			st := keep.NewStore(db, func() time.Time { return now })
			st.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
			must(db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,1,'a',0)`))
			a := st.AsLeader("a", 1)
			k := must(a.Add(ctx, keep.Keep{TitleKey: core.MovieKey(1)}, keep.Reason{Reason: "owner", Source: "1"}))
			j := must(a.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))
			j = must(a.Advance(ctx, j, "a", 1, func(_ *keep.Store, cur keep.Job, at time.Time, _ bool) (keep.Job, error) {
				cur.Status, cur.OwnerNode, cur.LeaseUntil = keep.JobRunning, "a", at.Add(90*time.Second)
				return cur, nil
			}))
			d := rcDispatch(nil)
			d.JobID, d.KeepID, d.TitleKey, d.Node, d.Purpose = j.ID, k.ID, j.TitleKey, "a", "keep-new"
			d = must(a.BeginDispatch(ctx, d))
			must(db.ExecContext(ctx, `INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, install_id, purpose, state, sent_at, acked_at,
 item_id, item_kind, origin, proof, lane) VALUES (?, ?, ?, ?, ?, ?, 'keep-new', 'acked', 1, 1, 'T', 'torrent', 'created', 'strong', 'keep-add')`,
				d.ClaimID, d.ProviderID, d.ProviderKind, d.CredentialFP, d.ContentKey, d.InstallID))
			now = rcAt
			must(db.ExecContext(ctx, `UPDATE cluster_leader SET epoch=2,node_id='b' WHERE id=1`))
			b := st.AsLeader("b", 2)
			must(b.RequeueExpired(ctx))
			svc := debrid.NewService(config.Debrid{}, debrid.Options{DB: db, InstallID: "successor"})
			defer svc.Close()
			o := rcReading(debrid.CoverageComplete, nil)
			if present {
				o.Rows = []debrid.ObservedItem{torrent("T", debrid.ObservedTransfer)}
			}
			src := (&fakeAccounts{readings: []debrid.Observation{o}}).sources()
			src.Claim, src.Clock = svc.ReadKeepClaim, b.DatabaseTime
			settle := func() keep.Settled {
				rows := must(b.TitleDispatches(ctx, k.ID, j.TitleKey))
				if len(rows) != 1 {
					t.Fatalf("open dispatches: %v", rows)
				}
				row := rows[0]
				in := Reduce(row, src.NewAccounts().Evidence(ctx, row))
				return must(b.SettleDispatch(ctx, keep.Settler{Node: "b"}, in, runner.Continuation(runner.Result{})))
			}
			out := settle()
			if !out.Charged {
				t.Fatalf("unsettled add: %+v", out)
			}
			reason := "not-arrived"
			if present {
				if out.Decision.Action != keep.DispatchFollow || !out.Decision.Created || out.Decision.ItemID != "T" {
					t.Fatalf("transfer: %+v", out)
				}
				// The account disappears before the recheck of the charged add.
				now = out.ReadAt
				src.Configured = svc.KeepAccountConfigured
				out = settle()
				if out.Charged {
					t.Fatal("charged twice")
				}
				reason = "no-account"
			}
			j = must(b.Job(ctx, j.ID))
			if out.Decision.Action != keep.DispatchClose || out.Bound || out.Adopt || j.Adds != 1 || len(j.Attempts) == 0 || j.Attempts[len(j.Attempts)-1].Outcome != reason ||
				len(must(b.TitleDispatches(ctx, k.ID, j.TitleKey))) != 0 || len(must(b.DueJobs(ctx, 1))) != 1 {
				t.Fatalf("close: %+v job %+v", out, j)
			}
		})
	}
}

func TestReconcileNoAccount(t *testing.T) {
	for _, ids := range []struct{ item, queue string }{{"T", ""}, {"", "Q"}, {}} {
		d := rcDispatch(nil)
		d.ItemID, d.QueueID = ids.item, ids.queue
		f := &fakeAccounts{}
		src := f.sources()
		src.Configured = func(provider, kind, fp string) bool {
			if provider != d.ProviderID || kind != d.ProviderKind || fp != d.CredentialFP {
				t.Fatal("wrong dispatch identity")
			}
			return false
		}
		read := func() keep.Reading { return Reduce(d, src.NewAccounts().Evidence(t.Context(), d)).Reading }
		if r := read(); r != (keep.Reading{State: keep.ReadLookup, Item: keep.ItemNoAccount, At: rcAt}) || f.observe != 0 || len(f.lookups) != 0 {
			t.Fatalf("%+v: %+v, observations %d, lookups %v", ids, r, f.observe, f.lookups)
		}
		src.Clock = func(context.Context) (time.Time, error) { return rcAt, errors.New("clock") }
		if read().State != keep.ReadFailed {
			t.Fatal("closed without database time")
		}
	}
}
