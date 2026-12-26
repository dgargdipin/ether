package debrid

import (
	"context"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// deletingKinds covers providers with strong create receipts.
var deletingKinds = []string{"realdebrid", "torrin"}
var deletingKindsWithAllDebrid = append(slices.Clone(deletingKinds), config.DebridAllDebrid)

// takeupAttempt is a proven, committed uncached trial attempt naming id on
// scope, as a deferred or startup decision holds it.
func takeupAttempt(t *testing.T, scope *claimScope, id string) *claimAttempt {
	t.Helper()
	ans, prove := ruleAnswer(scope.kind)
	ans.itemID = id
	a := scope.begin()
	a.send(context.Background())
	a.ack(ans)
	if prove {
		a.prove(originCreated, proofPartial, map[string]string{"created_at": "x"})
	}
	a.noteTrial(reasonUncachedTrial)
	flushClaims(t, scope.w)
	return a
}

// sendsAt reports whether a's delete of id would leave at the wire now.
func sendsAt(a *claimAttempt, id string) bool {
	return guardRemove(a.lastCheck(context.Background(), reasonUncachedTrial, id)) == nil
}

// A pending delete's take-up guard lives as long as any registration of
// it: two removals of one item (a start and a live deferred decision, two
// starts, or one decision registered again inside the gate) share it, and
// a Play's take-up between the first completion and the last still keeps
// the item. Once every registration is done a fresh one starts untaken.
func TestRemovalPendingTakeupLifetime(t *testing.T) {
	type env struct {
		svc  *Service
		a, b *claimAttempt // two attempts naming T1
		c    *claimAttempt // an attempt naming T2
	}
	take := func(t *testing.T, e env, id string) {
		if !e.svc.reusePlayTrial(core.WithExplicitPlay(t.Context()), Payload{Provider: e.a.scope.providerID, TorrentID: id}, false) {
			t.Fatal("Play refused the item")
		}
	}
	for _, kind := range deletingKindsWithAllDebrid {
		for _, tc := range []struct {
			name string
			run  func(t *testing.T, e env) (survivor *claimAttempt, id string, sends bool)
		}{
			{"two registrations, first done, then a take-up", func(t *testing.T, e env) (*claimAttempt, string, bool) {
				doneA := e.a.pend("T1")
				_ = e.b.pend("T1")
				doneA()
				take(t, e, "T1")
				return e.b, "T1", false
			}},
			{"two registrations, second done, then a take-up", func(t *testing.T, e env) (*claimAttempt, string, bool) {
				_ = e.a.pend("T1")
				doneB := e.b.pend("T1")
				doneB()
				take(t, e, "T1")
				return e.a, "T1", false
			}},
			{"nested registration of one attempt, inner done, then a take-up", func(t *testing.T, e env) (*claimAttempt, string, bool) {
				_ = e.a.pend("T1")
				inner := e.a.pend("T1")
				inner()
				take(t, e, "T1")
				return e.a, "T1", false
			}},
			{"a done called twice does not end another registration", func(t *testing.T, e env) (*claimAttempt, string, bool) {
				doneA := e.a.pend("T1")
				_ = e.b.pend("T1")
				doneA()
				doneA()
				take(t, e, "T1")
				return e.b, "T1", false
			}},
			{"take-up of another item", func(t *testing.T, e env) (*claimAttempt, string, bool) {
				_ = e.a.pend("T1")
				_ = e.c.pend("T2")
				take(t, e, "T2")
				return e.a, "T1", true
			}},
			{"every registration done, then a fresh one", func(t *testing.T, e env) (*claimAttempt, string, bool) {
				doneA := e.a.pend("T1")
				doneB := e.b.pend("T1")
				take(t, e, "T1")
				doneA()
				doneB()
				_ = e.b.pend("T1")
				return e.b, "T1", true
			}},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				scope := claimTestScope(store.OpenTest(t), kind, true)
				e := env{svc: &Service{cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}}
				scope.svc = e.svc
				e.a, e.b, e.c = takeupAttempt(t, scope, "T1"), takeupAttempt(t, scope, "T1"), takeupAttempt(t, scope, "T2")
				survivor, id, want := tc.run(t, e)
				if got := sendsAt(survivor, id); got != want {
					t.Fatalf("delete leaves %v, want %v", got, want)
				}
				if !want && !survivor.isTaken() {
					t.Fatal("the surviving registration was not marked taken")
				}
			})
		}
	}
}

// A delete whose item was taken up while it was pending does no more work:
// no record that a delete may leave, no lease or identity read, and the
// provider's delete (which evicts its own caches first on AllDebrid and
// TorBox) is never entered. The row settles kept.
func TestRemovalTakenBeforeWorkBegins(t *testing.T) {
	for _, kind := range deletingKindsWithAllDebrid {
		t.Run(kind+"/deferred decision", func(t *testing.T) {
			db := store.OpenTest(t)
			scope := claimTestScope(db, kind, true)
			svc := &Service{cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
			scope.svc = svc
			a := takeupAttempt(t, scope, "T1")
			var removing atomic.Int32
			setBeforeWrite(scope.w, func(ctx context.Context) bool {
				if ctx.Value(claimOpKindKey{}) == "removing" {
					removing.Add(1)
				}
				return true
			})
			a.mu.Lock()
			a.deferred = true
			a.mu.Unlock()
			done := a.pend("T1")
			defer done()
			svc.reusePlayTrial(core.WithExplicitPlay(t.Context()), Payload{Provider: scope.providerID, TorrentID: "T1"}, false)
			var reads, entered atomic.Int32
			mayRemove := func(context.Context, string) bool { reads.Add(1); return true }
			remove := func(ctx context.Context, _ string) error { entered.Add(1); return guardRemove(ctx) }
			snap, err := removeProviderItem(t.Context(), a, reasonUncachedTrial, "T1", true, mayRemove, remove)
			flushClaims(t, scope.w)
			if err != nil || snap.key.Veto != vetoRule {
				t.Fatalf("veto %q err %v, want %q", snap.key.Veto, err, vetoRule)
			}
			if reads.Load() != 0 || entered.Load() != 0 || removing.Load() != 0 {
				t.Fatalf("reads %d, delete entered %d, removing records %d: want none", reads.Load(), entered.Load(), removing.Load())
			}
			var state string
			if err := db.QueryRow(`SELECT remove_state FROM debrid_claims WHERE claim_id=?`, a.id).Scan(&state); err != nil || state != removeKept {
				t.Fatalf("row %q (%v), want %q", state, err, removeKept)
			}
		})
	}
	// A start: the second armed row's item is taken up while the first
	// row is checked; the second row is never read by id nor recorded.
	t.Run("realdebrid/start", func(t *testing.T) {
		db := store.OpenTest(t)
		f := &fakeRD{cached: false}
		other := "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"
		f.infoHashes = map[string]string{"T2": other}
		srv := httptest.NewServer(f.handler(t))
		defer srv.Close()
		firstRun(t, startRun(t, db, f, srv.URL, claimTestNow, nil), true, "removing", "removed")
		if _, err := db.Exec(`UPDATE debrid_claims SET remove_state=''`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, node_id, install_id, purpose, state, sent_at, acked_at, item_id, item_kind, origin, proof, outcome, cached_only, cleanup_due, remove_state, lane, site)
SELECT 'second', provider_id, provider_kind, account_fp, ?, node_id, install_id, purpose, state, sent_at+1, acked_at, 'T2', item_kind, origin, proof, outcome, cached_only, cleanup_due, remove_state, lane, site FROM debrid_claims`, other); err != nil {
			t.Fatal(err)
		}
		svc := startRun(t, db, f, srv.URL, claimTestNow.Add(5*time.Second), nil)
		if _, err := db.Exec(`UPDATE debrid_claims SET remove_state=?, cleanup_due=?`, removeDue, claimTestNow.Add(claimCleanupWindow).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		var t2Reads atomic.Int32
		var once sync.Once
		f.mu.Lock()
		f.infoHook = func(id string) {
			if id == "T2" {
				t2Reads.Add(1)
			}
			once.Do(func() {
				svc.reusePlayTrial(core.WithExplicitPlay(context.Background()), Payload{Provider: "rd", TorrentID: "T2"}, false)
			})
		}
		f.mu.Unlock()
		c, _ := svc.claimCleanup("")
		svc.finishClaimCleanup(t.Context(), c)
		flushClaims(t, svc.claims)
		svc.Close()
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.deleted) != 1 || f.deleted[0] != "T1" || t2Reads.Load() != 0 {
			t.Fatalf("deleted %v, T2 reads %d: want T1 only, no T2 read", f.deleted, t2Reads.Load())
		}
		var state string
		var started int64
		if err := db.QueryRow(`SELECT remove_state, remove_started_at FROM debrid_claims WHERE claim_id='second'`).Scan(&state, &started); err != nil || state != removeKept || started != 0 {
			t.Fatalf("second row %q started %d (%v), want %q and never recorded as removing", state, started, err, removeKept)
		}
	})
}

// removalOn is the configuration of a test Service built by hand: the
// removal of uncached trials switched on, as the requests in these tests
// want it.
var removalOn = config.Debrid{RemoveUncached: true}
