package match

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// The rule under test (ReconcileSources.Pass): one Accounts per pass; for
// each row the settlement is Reduce over that pass's Evidence, and the read
// that failed is returned only when the row waits on it: a claims read, a
// by-id lookup that was not an answer (not a spent budget, not a clean
// "not in the queue"), or the account's reading when it was needed and
// did not show the account.
func TestReconcilePass(t *testing.T) {
	stubPredicates(t)
	ctx := t.Context()
	transport := errors.New("transport")
	claimErr := errors.New("claims read failed")
	item := func(id string) func(*keep.Dispatch) { return func(d *keep.Dispatch) { d.ItemID = id } }
	queue := func(id string) func(*keep.Dispatch) { return func(d *keep.Dispatch) { d.QueueID = id } }
	f := &fakeAccounts{
		readings: []debrid.Observation{
			readingFor("a", "ca", debrid.CoverageComplete, torrent("I1", debrid.ObservedTransfer)),
			readingFor("b", "cb", debrid.CoverageFailed),
			readingFor("p", "cp", debrid.CoveragePartial),
		},
		answers: map[string]debrid.KeepLookup{
			"gone":    {Answer: debrid.KeepGone},
			"fails":   {Err: transport},
			"q-moved": {Err: notInQueue},
		},
	}
	for _, tc := range []struct {
		name    string
		d       keep.Dispatch
		claim   error
		state   keep.ReadState
		failure error // nil: none; errAny: some error
	}{
		{"present in the reading", onAccount("a", "ca", nil), nil, keep.ReadLookup, nil},
		{"gone by id", onAccount("a", "ca", item("gone")), nil, keep.ReadLookup, nil},
		{"queue entry promoted: read", onAccount("a", "ca", queue("q-moved")), nil, keep.ReadLookup, nil},
		{"partial reading without the hash", onAccount("p", "cp", nil), nil, keep.ReadFailed, nil},
		{"failed reading", onAccount("b", "cb", nil), nil, keep.ReadFailed, errAny},
		{"account not read", onAccount("c", "cc", nil), nil, keep.ReadFailed, errNoReading},
		{"claims read failed", onAccount("a", "ca", nil), claimErr, keep.ReadFailed, claimErr},
		{"failed lookup", onAccount("p", "cp", item("fails")), nil, keep.ReadFailed, transport},
		{"budget spent by that failure", onAccount("p", "cp", item("gone")), nil, keep.ReadFailed, nil},
	} {
		f.claimErr = tc.claim
		read := f.sources().Pass()
		// The same evidence through a fresh Accounts of its own, for the
		// settlement Reduce gives (the budget case keeps one pass).
		in, err := read(ctx, tc.d)
		if tc.name == "budget spent by that failure" {
			_, _ = read(ctx, onAccount("p", "cp", item("fails")))
			in, err = read(ctx, tc.d)
		}
		if in.Reading.State != tc.state || in.DispatchID != tc.d.ID {
			t.Errorf("%s: settlement %+v, want state %v", tc.name, in, tc.state)
		}
		switch {
		case tc.failure == errAny && err == nil, tc.failure != errAny && !errors.Is(err, tc.failure) && err != tc.failure:
			t.Errorf("%s: failure %v, want %v", tc.name, err, tc.failure)
		}
		if want := Reduce(tc.d, f.sources().NewAccounts().Evidence(ctx, tc.d)); tc.name != "budget spent by that failure" && !reflect.DeepEqual(in, want) {
			t.Errorf("%s: settlement %+v, Reduce gives %+v", tc.name, in, want)
		}
	}
	// One reading per pass, a new one for the next pass.
	f.claimErr, f.observe = nil, 0
	read := f.sources().Pass()
	_, _ = read(ctx, onAccount("a", "ca", nil))
	_, _ = read(ctx, onAccount("b", "cb", nil))
	if f.observe != 1 {
		t.Fatalf("one pass observed %d times", f.observe)
	}
	_, _ = f.sources().Pass()(ctx, onAccount("a", "ca", nil))
	if f.observe != 2 {
		t.Fatalf("a second pass observed %d times in all", f.observe)
	}
}

var errAny = errors.New("any error")

func TestSelectionPass(t *testing.T) {
	for _, name := range []string{"local", "disabled", "unsupported", "missing", "cooldown"} {
		t.Run(name, func(t *testing.T) {
			f := &fakeAccounts{answers: map[string]debrid.KeepLookup{"item": {Answer: debrid.KeepPresent, Hash: rcHash, State: debrid.ObservedAwaitSelection}}}
			until := rcAt.Add(time.Hour)
			if name == "cooldown" {
				f.answers["item"] = debrid.KeepLookup{Err: &core.SourceCooldownError{Until: until}}
			}
			src := f.sources()
			src.Claim = func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
				return debrid.KeepClaim{ItemID: "item"}, name != "missing", nil
			}
			src.CanResume = func(c debrid.KeepClaim, id string) bool { return name != "disabled" && c.ItemID == id }
			d := rcDispatch(func(d *keep.Dispatch) { d.ItemID = "item" })
			if name == "unsupported" {
				d.ProviderKind = "torbox"
			}
			got, err := src.Pass()(t.Context(), d)
			if name == "cooldown" {
				if !got.RetryAt.Equal(until) {
					t.Fatal(got.RetryAt, err)
				}
				return
			}
			if err != nil || got.CanResume != (name == "local") {
				t.Fatal(err, got)
			}
		})
	}
}
