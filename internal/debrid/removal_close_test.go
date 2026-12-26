package debrid

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// blockedCall is a provider request the fixture holds until the request
// ends, or the test does.
type blockedCall struct {
	entered, release chan struct{}
	running          chan struct{} // closed when the request has ended
	cancelled        bool
}

// block holds the first request hook sees; later ones pass.
func block(t *testing.T) (*blockedCall, func(context.Context)) {
	b := &blockedCall{entered: make(chan struct{}), release: make(chan struct{}), running: make(chan struct{})}
	t.Cleanup(func() { close(b.release) }) // before the fixture's server closes
	first := true
	return b, func(ctx context.Context) {
		if !first {
			return
		}
		first = false
		close(b.entered)
		select {
		case <-ctx.Done():
			b.cancelled = true
		case <-b.release:
		}
		close(b.running)
	}
}

// wait waits for the request to be held.
func (b *blockedCall) wait(t *testing.T) {
	t.Helper()
	select {
	case <-b.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no request reached the provider")
	}
}

// closeWithin closes s and fails unless Close returns within d.
func closeWithin(t *testing.T, s *Service, d time.Duration) {
	t.Helper()
	closed := make(chan struct{})
	go func() { s.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(d):
		t.Fatalf("Close still waiting after %v", d)
	}
}

// ended checks, when Close has returned, that the held request was
// cancelled by Close, not let go: the test never releases it, so it can
// only end by the cancellation, which the fixture's server notices a
// moment later. That Close waits for the removal work is shown in a
// bubble ("a deferred decision slow to return").
func (b *blockedCall) ended(t *testing.T, s *Service) {
	t.Helper()
	<-b.running
	if !b.cancelled {
		t.Fatal("the request ended without being cancelled")
	}
}

func removeStates(t *testing.T, e *adoptEnv) map[string]string {
	t.Helper()
	rows, err := e.db.Query(`SELECT claim_id, remove_state FROM debrid_claims`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, state string
		if err := rows.Scan(&id, &state); err != nil {
			t.Fatal(err)
		}
		out[id] = state
	}
	return out
}

// Close ends the removal work that runs off any caller before it returns,
// so none of it reaches the provider or the database after the database
// closes: a start's work and a deferred decision are cancelled where they
// are and waited for, nothing more starts, and rows a start had not
// reached stay due for the next one.
func TestRemovalServiceClose(t *testing.T) {
	for _, kind := range deletingKinds {
		for _, taken := range []bool{false, true} {
			name := kind + "/a start, during the item's read"
			if taken {
				name += ", the next item taken up"
			}
			t.Run(name, func(t *testing.T) {
				e := newAdoptEnv(t, kind, 0)
				e.crashed()
				// A second due row, another trial's item, after the first.
				if _, err := e.db.Exec(`INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, node_id, install_id, purpose, state, sent_at, acked_at, item_id, item_kind, origin, proof, outcome, cached_only, remove_state, cleanup_due)
SELECT 'second', provider_id, provider_kind, account_fp, ?, node_id, install_id, purpose, state, sent_at+1, acked_at, '78', item_kind, origin, proof, outcome, cached_only, remove_state, cleanup_due FROM debrid_claims`, strings.Repeat("cd", 20)); err != nil {
					t.Fatal(err)
				}
				b, hook := block(t)
				e.f.onItem.Store(hook)
				s := e.f.service(e.db, nil)
				b.wait(t)
				if taken {
					s.takeUp(s.active()[0].accountFP(), "78")
				}
				closeWithin(t, s, 10*time.Second)
				b.ended(t, s)
				if got := e.f.removes.Load(); got != 0 {
					t.Fatalf("deletes %d, want 0", got)
				}
				states := removeStates(t, e)
				if want := map[bool]string{false: removeDue, true: removeKept}[taken]; states["second"] != want {
					t.Fatalf("rows %v: the row the start had not reached is %q, want %q", states, states["second"], want)
				}
			})
		}
		t.Run(kind+"/a deferred decision, in the provider's delete", func(t *testing.T) {
			e := newAdoptEnv(t, kind, 1) // a cluster node defers every delete
			b, hook := block(t)
			e.f.onDelete.Store(hook)
			if err := e.f.run(core.WithExplicitPlay(t.Context()), e.a); err == nil {
				t.Fatal("trial cached")
			}
			b.wait(t)
			closeWithin(t, e.a, 10*time.Second)
			b.ended(t, e.a)
		})
		t.Run(kind+"/a start after Close", func(t *testing.T) {
			e := newAdoptEnv(t, kind, 2)
			e.crashed()
			s := e.f.service(e.db, nil) // a start for node "" finds nothing
			s.cleanups.Wait()
			closeWithin(t, s, 10*time.Second)
			// No start begins once Close began: nothing is registered to
			// wait for.
			s.SetCluster(clusterbus.NewHub().Node("a"))
			s.cleanups.Wait()
			if got := e.f.removes.Load(); got != 0 {
				t.Fatalf("deletes %d after Close, want 0", got)
			}
			if states := removeStates(t, e); len(states) != 1 || states[firstKey(states)] != removeDue {
				t.Fatalf("rows %v, want the row still due", states)
			}
			closeWithin(t, s, time.Second) // again
		})
	}
	// A deferred decision still busy at the provider when it is cancelled:
	// Close returns only once it has returned.
	// It runs in a synctest bubble: once every goroutine is blocked, Close
	// must still be waiting for the delete the test holds.
	t.Run("a deferred decision slow to return", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newRecheckEnv(t)
			entered, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var returned atomic.Bool
			remove := func(ctx context.Context, _ string) error {
				close(entered)
				<-ctx.Done()
				close(cancelled)
				<-release // still busy at the provider after the cancellation
				returned.Store(true)
				return ctx.Err()
			}
			e.req.cleanupAdded(e.ctx, reasonUncachedTrial, true, "T1", remove)
			e.a.settle("not-cached", "")
			close(e.hold)
			<-e.recording
			close(e.record)
			<-entered
			closed := make(chan struct{})
			go func() { e.svc.Close(); close(closed) }()
			<-cancelled
			synctest.Wait()
			select {
			case <-closed:
				t.Fatal("Close returned before the delete did")
			default:
			}
			close(release)
			<-closed
			if !returned.Load() {
				t.Fatal("Close returned before the delete did")
			}
		})
	})
	// The claim writer stalled in a statement: Close still returns within
	// its drain budget, and the deferred decision waiting on its record
	// ends with it.
	t.Run("a stalled writer", func(t *testing.T) {
		old := claimDrainWait
		claimDrainWait = 10 * time.Millisecond
		t.Cleanup(func() { claimDrainWait = old })
		e := newAdoptEnv(t, "realdebrid", 1)
		recording := make(chan struct{})
		var first bool
		setBeforeWrite(e.a.claims, func(ctx context.Context) bool {
			kind, _ := ctx.Value(claimOpKindKey{}).(string)
			if kind == "removing" && !first {
				first = true
				close(recording)
				<-ctx.Done()
			}
			return true
		})
		if err := e.f.run(core.WithExplicitPlay(t.Context()), e.a); err == nil {
			t.Fatal("trial cached")
		}
		<-recording
		closeWithin(t, e.a, claimDrainWait+5*time.Second)
		if got := e.f.removes.Load(); got != 0 {
			t.Fatalf("deletes %d, want 0", got)
		}
	})
}

func firstKey(m map[string]string) string {
	for k := range m {
		return k
	}
	return ""
}

// A deferred delete reads the removal switch again when it is decided:
// switched off meanwhile, the item is kept; a switch turned on meanwhile
// does not turn on a delete the request did not want. Every class the rule
// deletes on, a cluster node (which defers every delete).
func TestRemovalDeferredRechecksSwitch(t *testing.T) {
	for _, kind := range deletingKinds {
		for _, row := range []struct {
			name           string
			before, during bool // the switch at the trial and when the delete is decided
			removes        int32
		}{
			{"switched off meanwhile", true, false, 0},
			{"left on", true, true, 1},
			{"switched on meanwhile", false, true, 0},
		} {
			t.Run(kind+"/"+row.name, func(t *testing.T) {
				e := newAdoptEnv(t, kind, 1)
				set := func(on bool) {
					cfg := e.a.Config()
					cfg.RemoveUncached = on
					e.a.UpdateConfig(cfg)
				}
				set(row.before)
				hold, entered := make(chan struct{}), make(chan struct{})
				var once sync.Once
				setBeforeWrite(e.a.claims, func(ctx context.Context) bool {
					kind, _ := ctx.Value(claimOpKindKey{}).(string)
					e.mu.Lock()
					e.kinds[kind] = true
					e.mu.Unlock()
					if kind == "hold" {
						once.Do(func() { close(entered); <-hold })
					}
					return true
				})
				e.a.claims.write("hold", `SELECT 1`)
				<-entered
				_ = e.f.run(core.WithExplicitPlay(t.Context()), e.a)
				if e.f.adds.Load() != 1 {
					t.Fatalf("adds %d", e.f.adds.Load())
				}
				set(row.during)
				close(hold)
				if row.before {
					waitFor(t, "the delete's decision", func() bool { return e.saw("removed", "kept") })
				}
				flushClaims(t, e.a.claims)
				e.a.Close()
				if got := e.f.removes.Load(); got != row.removes {
					t.Fatalf("deletes %d, want %d", got, row.removes)
				}
			})
		}
	}
	// A private request's uncached item is removed whatever the switch
	// says; a request that did not want the delete never gets one.
	off := &Service{}
	on := &Service{cfg: config.Debrid{RemoveUncached: true}}
	for _, row := range []struct {
		name string
		req  AcquireRequest
		svc  *Service
		want bool
	}{
		{"wanted, switch on", AcquireRequest{RemoveUncached: true}, on, true},
		{"wanted, switch off", AcquireRequest{RemoveUncached: true}, off, false},
		{"not wanted, switch on", AcquireRequest{}, on, false},
		{"private, switch off", AcquireRequest{RemoveUncached: true, Private: true}, off, true},
		{"private, not wanted", AcquireRequest{Private: true}, on, false},
		{"no service", AcquireRequest{RemoveUncached: true}, nil, true},
	} {
		if got := row.req.enabledNow(row.svc); got != row.want {
			t.Errorf("%s: %v, want %v", row.name, got, row.want)
		}
	}
}

// While the Service closes, a veto that needed no read still settles the
// item kept; one that came from a read the closing cancelled leaves it to
// the next start.
func TestRemovalClosingVetoes(t *testing.T) {
	for _, row := range []struct {
		name string
		veto func(a *claimAttempt) (enabled bool, mayRemove func(context.Context, string) bool)
		kept bool
	}{
		{"switched off", func(*claimAttempt) (bool, func(context.Context, string) bool) { return false, nil }, true},
		{"taken up", func(a *claimAttempt) (bool, func(context.Context, string) bool) {
			a.scope.svc.takeUp(a.scope.accountFP, "T1")
			return true, nil
		}, true},
		{"a read cancelled", func(*claimAttempt) (bool, func(context.Context, string) bool) {
			return true, func(context.Context, string) bool { return false }
		}, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			scope := claimTestScope(store.OpenTest(t), "realdebrid", true)
			scope.svc = &Service{cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
			a := takeupAttempt(t, scope, "T1")
			done := a.pend("T1")
			defer done()
			scope.svc.endLife()
			enabled, mayRemove := row.veto(a)
			snap, _ := removeProviderItem(t.Context(), a, reasonUncachedTrial, "T1", enabled, mayRemove, func(context.Context, string) error {
				t.Fatal("deleted")
				return nil
			})
			a.mu.Lock()
			kept := a.kept
			a.mu.Unlock()
			if snap.key.Veto == "" || kept != row.kept {
				t.Fatalf("veto %q, kept %v, want %v", snap.key.Veto, kept, row.kept)
			}
		})
	}
}

// The sharing sample never waits on a caller's path: a busy lock there
// counts as shared at once. Off it (a deferred or start decision) a lock
// the finishing acquisition still holds for a moment is tried again for
// about a second, and only a lock busy all that time counts as shared.
func TestRemovalSharingSampleWaitsOnlyOffCaller(t *testing.T) {
	for _, row := range []struct {
		name    string
		patient bool
		holdFor time.Duration // how long the pacer's lock stays held (0: all along)
		cancel  bool
		shared  bool
		took    time.Duration // in the bubble's time
	}{
		{"caller, busy", false, 0, false, true, 0},
		// Tries at 0, 5, 25 and 100 ms: the lock is free at the fourth.
		{"off the caller, busy a moment", true, 60 * time.Millisecond, false, false, 100 * time.Millisecond},
		// Every pause of lockRetries, then busy counts as shared.
		{"off the caller, busy all along", true, 0, false, true, 900 * time.Millisecond},
		{"off the caller, closing", true, 0, true, true, 0},
	} {
		t.Run(row.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				scope := claimTestScope(nil, "realdebrid", true)
				p := &accountPacer{acquiring: map[string]*hashOwner{}}
				o := &hashOwner{p: p, hash: testHash, parallel: 1}
				p.acquiring[testHash] = o
				ctx, cancel := context.WithCancel(context.WithValue(t.Context(), hashOwnerKey{}, o))
				defer cancel()
				if row.cancel {
					cancel()
				}
				p.mu.Lock()
				released := make(chan struct{})
				if row.holdFor > 0 {
					go func() { time.Sleep(row.holdFor); p.mu.Unlock(); close(released) }()
				}
				start := time.Now()
				got := scope.sharingPossible(ctx, "T1", row.patient)
				took := time.Since(start)
				if row.holdFor > 0 {
					<-released
				} else {
					p.mu.Unlock()
				}
				if got != row.shared || took != row.took {
					t.Fatalf("shared %v after %v, want %v after %v", got, took, row.shared, row.took)
				}
			})
		})
	}
}

// Close begins while a deferred delete's acknowledgement is still queued,
// and the item was taken up meanwhile: the decision never runs, but the
// taken item is settled kept before its pending guard is dropped, so the
// trial's settlement does not arm the row and a start never deletes it.
// An item not taken up stays due for the next start.
func TestRemovalClosedBeforeDecisionKeepsTaken(t *testing.T) {
	for _, kind := range deletingKinds {
		for _, taken := range []bool{true, false} {
			name := kind + "/taken up"
			if !taken {
				name = kind + "/not taken up"
			}
			t.Run(name, func(t *testing.T) {
				db := store.OpenTest(t)
				scope := claimTestScope(db, kind, true)
				svc := &Service{cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
				scope.svc = svc
				hold, held := make(chan struct{}), make(chan struct{})
				var once sync.Once
				setBeforeWrite(scope.w, func(ctx context.Context) bool {
					if ctx.Value(claimOpKindKey{}) == "ack" {
						once.Do(func() { close(held); <-hold })
					}
					return true
				})
				ans, prove := ruleAnswer(kind)
				a := scope.begin()
				a.send(context.Background())
				a.ack(ans)
				<-held
				if prove {
					a.prove(originCreated, proofPartial, map[string]string{"created_at": "x"})
				}
				a.noteTrial(reasonUncachedTrial)
				AcquireRequest{RemoveUncached: true}.deferRemoval(t.Context(), a, reasonUncachedTrial, "T1", nil, func(context.Context, string) error {
					t.Error("deleted")
					return nil
				})
				if taken {
					svc.takeUp(scope.accountFP, "T1")
				}
				svc.endLife()
				close(hold)
				scope.removals.Wait()
				a.settle("not-cached", "")
				flushClaims(t, scope.w)
				var state string
				var due int64
				if err := db.QueryRow(`SELECT remove_state, cleanup_due FROM debrid_claims WHERE claim_id=?`, a.id).Scan(&state, &due); err != nil {
					t.Fatal(err)
				}
				if taken && (state != removeKept || due != 0) {
					t.Fatalf("row %q due %d, want kept and not due", state, due)
				}
				if !taken && (state != removeDue || due == 0) {
					t.Fatalf("row %q due %d, want due for the next start", state, due)
				}
			})
		}
	}
}

// A deferred decision that is deferred again (a proof write queued behind
// it) while the Service closes is kept, not removed: nothing is sent, no
// removal is recorded or reported, and the row stays for the next start,
// unless the item was taken up meanwhile: a take-up is final and is
// settled kept even while closing.
func TestRemovalDeferredAgainWhileClosing(t *testing.T) {
	for _, kind := range deletingKinds {
		for _, taken := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/taken=%v", kind, taken), func(t *testing.T) {
				db := store.OpenTest(t)
				scope := claimTestScope(db, kind, true)
				svc := &Service{cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
				scope.svc = svc
				hold, held, acked := make(chan struct{}), make(chan struct{}), make(chan struct{})
				var once sync.Once
				var removedWrites atomic.Int32
				setBeforeWrite(scope.w, func(ctx context.Context) bool {
					switch ctx.Value(claimOpKindKey{}) {
					case "ack":
						<-acked // both callbacks wait for the ack, in order
					case "prove":
						once.Do(func() { close(held); <-hold })
					case "removed":
						removedWrites.Add(1)
					}
					return true
				})
				ans, _ := ruleAnswer(kind)
				ans.origin, ans.proof = originCreated, proofStrong
				a := scope.begin()
				a.send(context.Background())
				a.ack(ans)
				a.noteTrial(reasonUncachedTrial)
				// Queued ahead of the deferred decision: when the ack is known,
				// a proof write is queued again before the decision reads.
				a.whenKnown(func() { a.prove(originCreated, proofStrong, map[string]string{"created_at": "x"}) })
				AcquireRequest{RemoveUncached: true}.deferRemoval(t.Context(), a, reasonUncachedTrial, "T1",
					func(context.Context, string) bool {
						svc.endLife()
						if taken {
							// After the decision's own take-up check.
							svc.takeUp(scope.accountFP, "T1")
						}
						return true
					},
					func(context.Context, string) error { t.Error("deleted"); return nil })
				close(acked)
				<-held
				scope.removals.Wait()
				close(hold)
				flushClaims(t, scope.w)
				a.mu.Lock()
				removedOK, kept := a.removedOK, a.kept
				a.mu.Unlock()
				if removedOK || removedWrites.Load() != 0 {
					t.Fatalf("a delete never sent was recorded as removed (%v, writes %d)", removedOK, removedWrites.Load())
				}
				var state string
				if err := db.QueryRow(`SELECT remove_state FROM debrid_claims WHERE claim_id=?`, a.id).Scan(&state); err != nil {
					t.Fatal(err)
				}
				switch {
				case taken && (!kept || state != removeKept):
					t.Fatalf("taken up while closing: kept %v, row %q, want settled kept", kept, state)
				case !taken && (kept || state == removeKept):
					t.Fatalf("settled kept while closing (row %q): the next start no longer decides it", state)
				}
			})
		}
	}
}

// The same under a real Close: the trial's settlement is already queued
// behind the acknowledgement when the item is taken up and Close begins.
// The row is not left due, and a second start deletes nothing.
func TestRemovalClosedBeforeDecisionKeepsTakenAtClose(t *testing.T) {
	for _, kind := range deletingKinds {
		t.Run(kind, func(t *testing.T) {
			e := newAdoptEnv(t, kind, 0)
			hold, entered := make(chan struct{}), make(chan struct{})
			var once sync.Once
			setBeforeWrite(e.a.claims, func(ctx context.Context) bool {
				if ctx.Value(claimOpKindKey{}) == "hold" {
					once.Do(func() { close(entered); <-hold })
				}
				return true
			})
			e.a.claims.write("hold", `SELECT 1`)
			<-entered
			if err := e.f.run(core.WithExplicitPlay(t.Context()), e.a); !errors.Is(err, core.ErrNotCached) {
				t.Fatalf("trial: %v", err)
			}
			e.a.takeUp(e.a.active()[0].accountFP(), "77")
			closed := make(chan struct{})
			go func() { e.a.Close(); close(closed) }()
			waitFor(t, "Close to begin", e.a.closing)
			close(hold)
			<-closed
			if got := e.f.removes.Load(); got != 0 {
				t.Fatalf("deletes %d, want 0", got)
			}
			var state string
			var due int64
			if err := e.db.QueryRow(`SELECT remove_state, cleanup_due FROM debrid_claims ORDER BY sent_at, claim_id LIMIT 1`).Scan(&state, &due); err != nil || state == removeDue || due != 0 {
				t.Fatalf("row %q due %d (%v): a taken item was left due", state, due, err)
			}
			e.f.listed.Store(true)
			e.f.clock.add(2 * time.Second)
			s := e.f.service(e.db, nil)
			s.cleanups.Wait()
			flushClaims(t, s.claims)
			if got := e.f.removes.Load(); got != 0 {
				t.Fatalf("a second start deleted the taken item (%d)", got)
			}
		})
	}
}
