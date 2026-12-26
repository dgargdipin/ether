package debrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// fakeKeep is Keep's protection as the removal rule sees it: the item held
// under some claim, or not, or an unreadable answer. Inside every call it
// checks that the delete's own removing record has committed.
type fakeKeep struct {
	mode  string // "clear", "protected", "own-claim", "error", "panic"
	db    *sql.DB
	own   atomic.Value // the add's own claim id, for "own-claim"
	calls atomic.Int32
	mu    sync.Mutex
	asked []KeepRemoval
	wrong []string // what the protection saw that it must not
}

func (k *fakeKeep) protected(ctx context.Context, item KeepRemoval) (bool, error) {
	k.calls.Add(1)
	var state string
	err := k.db.QueryRowContext(ctx, `SELECT remove_state FROM debrid_claims WHERE claim_id=?`, item.ClaimID).Scan(&state)
	k.mu.Lock()
	k.asked = append(k.asked, item)
	if err != nil || state != "removing" {
		k.wrong = append(k.wrong, fmt.Sprintf("asked with the claim's record %q (%v)", state, err))
	}
	k.mu.Unlock()
	switch k.mode {
	case "protected":
		return true, nil
	case "own-claim":
		// Keep's record of the item is the add's own: only another claim's
		// record protects it.
		own, _ := k.own.Load().(string)
		return item.ClaimID != own, nil
	case "error":
		return false, errors.New("keep records unreadable")
	case "panic":
		panic("keep records")
	}
	return false, nil
}

// keepRuleRow is one combination of the removal rule with Keep's
// protection.
type keepRuleRow struct {
	path       string // immediate, deferred, startup, ready-loser, blocked-link, queued
	clustered  bool
	lane       string // play, keep, background
	protection string // none, clear, protected, own-claim, error, panic
	purpose    string // the claim's purpose, as the base writes it
	cachedOnly bool
	proof      string // rd-strong, rd-partial, ad-partial, tb-partial, pm-partial, torrin-strong, rd-weak, rd-reconciled
}

func (r keepRuleRow) name() string {
	topo := "standalone"
	if r.clustered {
		topo = "clustered"
	}
	mode := "download"
	if r.cachedOnly {
		mode = "cached-only"
	}
	return strings.Join([]string{r.path, topo, r.lane, r.protection, r.purpose + "-" + mode, r.proof}, "/")
}

// proven is the rule's own part, written out on its own: the add's own
// uncached trial of a cached-only add, created by it with strong proof.
func (r keepRuleRow) proven() bool {
	switch r.proof {
	case "rd-strong", "torrin-strong":
		return r.purpose == "trial" && r.cachedOnly
	}
	return false
}

// wantDelete: proven, decided where a delete may leave, and not held by
// Keep under another claim.
func (r keepRuleRow) wantDelete() bool {
	leaves := r.path == "immediate" || r.path == "deferred" || r.path == "startup"
	free := r.protection == "none" || r.protection == "clear" || r.protection == "own-claim"
	return r.proven() && leaves && free
}

// asks reports a row where Keep's protection is asked: everything else of
// the rule allowed the delete.
func (r keepRuleRow) asks() bool {
	return r.protection != "none" && r.proven() && (r.path == "immediate" || r.path == "deferred" || r.path == "startup")
}

// onCaller reports a row whose delete has left (or not) by the time the
// decision returns: a standalone server without protection deletes a
// committed claim's item inline, as the base; with protection installed a
// background or Keep caller here records and decides it on its own goroutine.
func (r keepRuleRow) onCaller() bool {
	if r.path != "immediate" && r.path != "deferred" {
		return false
	}
	if r.protection == "none" {
		return r.path == "immediate" && !r.clustered
	}
	return r.lane != "play"
}

func keepRuleRows() []keepRuleRow {
	protections := []string{"none", "clear", "protected", "own-claim", "error", "panic"}
	type claim struct {
		purpose    string
		cachedOnly bool
	}
	claims := []claim{{"trial", true}, {"download", true}, {"download", false}}
	// purposes the rule never deletes for, on proofs it would accept
	more := []claim{{"trial", false}, {"", true}, {"restore", true}}
	proofs := []string{"rd-strong", "rd-partial", "ad-partial", "tb-partial", "pm-partial", "torrin-strong", "rd-weak", "rd-reconciled"}
	lanes := []string{"play", "keep", "background"}
	var rows []keepRuleRow
	for _, clustered := range []bool{false, true} {
		for _, protection := range protections {
			for _, proof := range proofs {
				cs := claims
				if proof == "rd-strong" || proof == "tb-partial" {
					cs = append(slices.Clone(claims), more...)
				}
				for _, c := range cs {
					for _, path := range []string{"immediate", "deferred"} {
						for _, lane := range lanes {
							rows = append(rows, keepRuleRow{path: path, clustered: clustered, lane: lane, protection: protection, purpose: c.purpose, cachedOnly: c.cachedOnly, proof: proof})
						}
					}
					if strings.HasPrefix(proof, "rd-") { // the start's fixture is a Real-Debrid account
						rows = append(rows, keepRuleRow{path: "startup", clustered: clustered, lane: "start", protection: protection, purpose: c.purpose, cachedOnly: c.cachedOnly, proof: proof})
					}
				}
			}
			for _, path := range []string{"ready-loser", "blocked-link", "queued"} {
				for _, lane := range lanes {
					rows = append(rows, keepRuleRow{path: path, clustered: clustered, lane: lane, protection: protection, purpose: "trial", cachedOnly: true, proof: "rd-strong"})
				}
			}
		}
	}
	return rows
}

func laneCtx(t *testing.T, lane string) context.Context {
	switch lane {
	case "keep":
		return core.WithKeepAdd(t.Context())
	case "background":
		return core.WithBackgroundBudget(t.Context(), func(context.Context, string, string, int64) error { return nil })
	}
	return core.WithExplicitPlay(t.Context())
}

func proofAnswer(proof string) (string, claimAnswer) {
	switch proof {
	case "rd-partial":
		return config.DebridRealDebrid, claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofPartial, noDate: true}
	case "ad-partial":
		return config.DebridAllDebrid, claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofPartial, noDate: true}
	case "tb-partial":
		return config.DebridTorBox, claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofPartial, noDate: true}
	case "pm-partial":
		return config.DebridPremiumize, claimAnswer{itemID: "T1", itemKind: itemTransfer, origin: originCreated, proof: proofPartial, noDate: true}
	case "torrin-strong":
		return config.DebridTorrin, claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofStrong}
	case "rd-weak":
		return config.DebridRealDebrid, claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofWeak}
	case "rd-reconciled":
		return config.DebridRealDebrid, claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originReconciled, proof: proofStrong}
	}
	return config.DebridRealDebrid, claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofStrong}
}

func TestRemovalRuleKeepProtection(t *testing.T) {
	for _, row := range keepRuleRows() {
		t.Run(row.name(), func(t *testing.T) {
			var r keepRuleResult
			if row.path == "startup" {
				r = runKeepStartRow(t, row)
			} else {
				r = runKeepRuleRow(t, row)
			}
			want := int32(0)
			if row.wantDelete() {
				want = 1
			}
			if r.deletes != want {
				t.Fatalf("deletes %d, want %d", r.deletes, want)
			}
			if row.path != "startup" {
				wantAtReturn := int32(0)
				if row.onCaller() {
					wantAtReturn = want
				}
				if r.atReturn != wantAtReturn {
					t.Fatalf("%d deletes when the decision returned, want %d", r.atReturn, wantAtReturn)
				}
			}
			if r.keep == nil {
				return
			}
			if len(r.keep.wrong) > 0 {
				t.Fatalf("protection: %v", r.keep.wrong)
			}
			asks := r.keep.calls.Load()
			if !row.asks() {
				if asks != 0 {
					t.Fatalf("protection asked %d times where the rule keeps the item", asks)
				}
				return
			}
			wantAsks := int32(1)
			if row.protection == "error" || row.protection == "panic" {
				wantAsks = 3
			}
			if asks != wantAsks {
				t.Fatalf("protection asked %d times, want %d", asks, wantAsks)
			}
			got := r.keep.asked[0]
			if got.ClaimID != r.claimID || got.ItemID != "T1" || got.InfoHash != testHash || got.CredentialFP == "" || got.ProviderID == "" ||
				len(got.OnAccount) == 0 || got.OnAccount[0] != got.ProviderID {
				t.Fatalf("protection asked about %+v (claim %s)", got, r.claimID)
			}
			// A decision that asked ends removed or kept, never left as
			// removing without a delete.
			if wantState := map[bool]string{true: "removed", false: "kept"}[want == 1]; r.state != wantState {
				t.Fatalf("remove_state %q, want %q", r.state, wantState)
			}
		})
	}
}

type keepRuleResult struct {
	deletes, atReturn int32
	keep              *fakeKeep
	claimID, state    string
}

// runKeepRuleRow decides one removal from the row's caller: with the claim
// committed (immediate), with its ack still queued (deferred), or for a
// ready loser, a blocked link or a TorBox queued entry, through the calls
// production makes. A decision made off its caller is held at its record
// until the caller's return was observed; a decision recorded on its
// caller is let go once it waits for the claim's ack.
func runKeepRuleRow(t *testing.T, row keepRuleRow) keepRuleResult {
	db := store.OpenTest(t)
	kind, ans := proofAnswer(row.proof)
	scope := claimTestScope(db, kind, row.cachedOnly)
	scope.purpose = row.purpose
	var svc *Service
	if row.clustered {
		svc = clusterNodeSvc(t, db, clusterbus.NewHub().Node("a"), newFakeProvider("realdebrid", nil, nil), time.Now)
	} else {
		svc = &Service{db: db, cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
	}
	scope.svc = svc
	var r keepRuleResult
	if row.protection != "none" {
		r.keep = &fakeKeep{mode: row.protection, db: db}
		svc.SetKeepProtected(r.keep.protected)
	}
	ctx := laneCtx(t, row.lane)
	a := scope.begin()
	a.send(ctx)
	flushClaims(t, scope.w)
	r.claimID = a.id
	if r.keep != nil {
		r.keep.own.Store(a.id)
	}
	var release func()
	if row.path == "deferred" {
		release = stallWriter(t, scope.w)
	}
	if row.path == "queued" {
		ans = claimAnswer{itemKind: itemQueued, altID: "T1", origin: originCreated, proof: proofStrong}
	}
	a.ack(ans)
	if release == nil {
		flushClaims(t, scope.w)
		if !row.onCaller() {
			release = stallWriter(t, scope.w)
		}
	}
	var n atomic.Int32
	remove := func(ctx context.Context, _ string) error { return fakeDelete(ctx, &n) }
	req := AcquireRequest{claims: scope, RemoveUncached: true}
	decide := func() {
		switch row.path {
		case "immediate", "deferred":
			req.cleanupAdded(ctx, reasonUncachedTrial, true, "T1", remove)
		case "queued":
			req.removeTrial(ctx, a, reasonQueuedTrial, "T1", req.mayRemove, remove)
		case "ready-loser": // play_trials.go: no attempt
			removeProviderItem(ctx, nil, reasonReadyLoser, "T1", true, nil, remove)
		case "blocked-link": // service.go blockedFile: no attempt
			removeProviderItem(ctx, nil, reasonBlockedLink, "T1", true, nil, remove)
		}
	}
	if row.path == "deferred" && row.onCaller() {
		// Recorded on its caller: the decision waits for the claim's ack.
		returned := make(chan struct{})
		go func() { decide(); close(returned) }()
		waitFor(t, "the decision waits for the ack", func() bool {
			a.mu.Lock()
			defer a.mu.Unlock()
			return len(a.known) > 0
		})
		select {
		case <-returned:
			t.Fatal("the decision returned before its claim was known")
		default:
		}
		release()
		<-returned
		r.atReturn = n.Load()
	} else {
		decide()
		r.atReturn = n.Load()
		if r.keep != nil && !row.onCaller() && r.keep.calls.Load() != 0 {
			t.Fatal("Keep's protection was asked on the caller's path")
		}
		if release != nil {
			release()
		}
	}
	scope.settle(nil, core.ErrNotCached)
	settleRemovals(t, scope)
	r.deletes = n.Load()
	_ = db.QueryRow(`SELECT remove_state FROM debrid_claims WHERE claim_id=?`, a.id).Scan(&r.state)
	return r
}

// runKeepStartRow leaves a trial's removal armed by a crash, gives its
// claim the row's purpose and proof, and starts again with Keep's
// protection given through Options: the start's cleanup asks it.
func runKeepStartRow(t *testing.T, row keepRuleRow) keepRuleResult {
	db := store.OpenTest(t)
	f := &fakeRD{cached: false}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	var node, again clusterbus.Node
	if row.clustered {
		hub := clusterbus.NewHub()
		node, again = hub.Node("one"), hub.Node("one")
	}
	firstRun(t, startRun(t, db, f, srv.URL, claimTestNow, node), true, "removing", "removed")
	var r keepRuleResult
	if err := db.QueryRow(`SELECT claim_id FROM debrid_claims WHERE remove_state='due'`).Scan(&r.claimID); err != nil {
		t.Fatalf("no removal armed by the crash: %v", err)
	}
	_, ans := proofAnswer(row.proof)
	if _, err := db.Exec(`UPDATE debrid_claims SET purpose=?, cached_only=?, origin=?, proof=?`, row.purpose, boolInt(row.cachedOnly), ans.origin, ans.proof); err != nil {
		t.Fatal(err)
	}
	var hook KeepProtected
	if row.protection != "none" {
		r.keep = &fakeKeep{mode: row.protection, db: db}
		r.keep.own.Store(r.claimID)
		hook = r.keep.protected
	}
	svc := startKeepRun(t, db, srv.URL, claimTestNow.Add(5*time.Second), again, hook)
	svc.SetCluster(nil)
	svc.Close()
	_ = db.QueryRow(`SELECT remove_state FROM debrid_claims WHERE claim_id=?`, r.claimID).Scan(&r.state)
	f.mu.Lock()
	defer f.mu.Unlock()
	r.deletes = int32(len(f.deleted))
	return r
}

// startKeepRun is startRun with Keep's protection given at construction.
func startKeepRun(t *testing.T, db *sql.DB, url string, now time.Time, node clusterbus.Node, hook KeepProtected) *Service {
	t.Helper()
	svc := newKeepRun(t, db, url, now, hook)
	if node != nil {
		svc.SetCluster(node)
	}
	svc.cleanups.Wait()
	return svc
}

func newKeepRun(t *testing.T, db *sql.DB, url string, now time.Time, hook KeepProtected) *Service {
	t.Helper()
	cfg := config.Debrid{CachedOnly: true, RemoveUncached: true, Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: testKey, Enabled: true}}}
	return NewService(cfg, Options{DB: db, InstallID: claimTestInstall, Now: func() time.Time { return now }, KeepProtected: hook,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		NewProvider: func(_ config.DebridProvider, o ProviderOptions) (Provider, error) {
			fast := fastOpts(url)
			o.BaseURL, o.PollInterval, o.ReadyPolls, o.RealDebridAddSpacing = fast.BaseURL, fast.PollInterval, fast.ReadyPolls, fast.RealDebridAddSpacing
			return newRealDebrid(testKey, o), nil
		}})
}

// The protection's answer is the one decision on it: only "not held",
// with no error and no panic, on a ctx alive before and after the call,
// with a database, an account and an item, lets the delete leave. A
// protection that ignores cancellation does not hold the decision past
// ctx.
func TestKeepProtectionVetoIsTotal(t *testing.T) {
	type hook func(ctx context.Context, release <-chan struct{}) (bool, error)
	hooks := map[string]hook{
		"clear":     func(context.Context, <-chan struct{}) (bool, error) { return false, nil },
		"protected": func(context.Context, <-chan struct{}) (bool, error) { return true, nil },
		"error":     func(context.Context, <-chan struct{}) (bool, error) { return false, errors.New("unreadable") },
		"panic":     func(context.Context, <-chan struct{}) (bool, error) { panic("keep") },
		// answers "not held" once ctx is done, without looking at it again
		"late clear": func(ctx context.Context, _ <-chan struct{}) (bool, error) { <-ctx.Done(); return false, nil },
		// ignores ctx until the test lets it go
		"stuck": func(_ context.Context, release <-chan struct{}) (bool, error) { <-release; return false, nil },
		// "not held", with its ctx cut while it answered (cutCtx: Done
		// never closes, so only the check after the answer sees it)
		"cut while answering": func(ctx context.Context, _ <-chan struct{}) (bool, error) {
			ctx.(*cutCtx).cut.Store(true)
			return false, nil
		},
	}
	for name, h := range hooks {
		for _, when := range []string{"alive", "done before", "cancelled during"} {
			for _, input := range []string{"good", "no database", "no account", "no item"} {
				waits := name == "late clear" || name == "stuck"
				if waits && when == "alive" || name == "cut while answering" && when != "alive" {
					continue // they answer only once ctx is cut; the cut one cuts its own
				}
				t.Run(name+"/"+when+"/"+input, func(t *testing.T) {
					db := store.OpenTest(t)
					scope := claimTestScope(db, config.DebridRealDebrid, true)
					svc := &Service{db: db, cfg: removalOn}
					scope.svc = svc
					release := make(chan struct{})
					defer close(release)
					entered := make(chan struct{}, 1)
					svc.SetKeepProtected(func(ctx context.Context, _ KeepRemoval) (bool, error) {
						entered <- struct{}{}
						if when == "cancelled during" {
							<-ctx.Done() // it answers after its ctx was cut
						}
						return h(ctx, release)
					})
					id := "T1"
					switch input {
					case "no database":
						svc.db = nil
					case "no account":
						scope.accountFP = ""
					case "no item":
						id = ""
					}
					a := scope.begin()
					var ctx context.Context
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					if name == "cut while answering" {
						ctx = &cutCtx{Context: context.WithoutCancel(t.Context())}
					}
					if when == "done before" {
						cancel()
					}
					got := make(chan bool, 1)
					go func() { held, err := a.keepProtects(ctx, id); got <- held || err != nil }()
					if when == "cancelled during" {
						if input == "good" {
							<-entered // the protection is running
						}
						cancel()
					}
					protected := <-got
					want := !(name == "clear" && when == "alive" && input == "good")
					if protected != want {
						t.Fatalf("protected %t, want %t", protected, want)
					}
				})
			}
		}
	}
}

// cutCtx is a ctx whose cancellation shows only in Err.
type cutCtx struct {
	context.Context
	cut atomic.Bool
}

func (c *cutCtx) Err() error {
	if c.cut.Load() {
		return context.Canceled
	}
	return nil
}

// Keep's protection is asked last, once every other check of the rule
// allowed the delete: a claim another acquisition committed, or a lease
// found at the recheck, keeps the item without asking it.
func TestKeepProtectionAskedLast(t *testing.T) {
	for _, why := range []string{"other claim", "lease at the recheck"} {
		t.Run(why, func(t *testing.T) {
			e := newRecheckEnv(t)
			e.svc.db = e.db
			var asks atomic.Int32
			e.svc.SetKeepProtected(func(context.Context, KeepRemoval) (bool, error) { asks.Add(1); return false, nil })
			var deletes atomic.Int32
			e.req.cleanupAdded(e.ctx, reasonUncachedTrial, true, "T1", func(ctx context.Context, _ string) error { return fakeDelete(ctx, &deletes) })
			e.a.settle("not-cached", "")
			close(e.hold)
			<-e.recording
			switch why {
			case "other claim":
				e.otherClaim(t, "other", "T1", "")
			case "lease at the recheck":
				e.leased.Store(true)
			}
			close(e.record)
			settleRemovals(t, e.scope)
			if deletes.Load() != 0 || asks.Load() != 0 {
				t.Fatalf("deletes %d, protection asked %d times", deletes.Load(), asks.Load())
			}
		})
	}
}

// A protection that never answers does not hold Close: the start's
// decision is interrupted with the Service, its row stays removing, and
// the next start never sends it.
func TestKeepProtectionStuckAtClose(t *testing.T) {
	db := store.OpenTest(t)
	f := &fakeRD{cached: false}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	firstRun(t, startRun(t, db, f, srv.URL, claimTestNow, nil), true, "removing", "removed")
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	svc := newKeepRun(t, db, srv.URL, claimTestNow.Add(5*time.Second), func(context.Context, KeepRemoval) (bool, error) {
		close(entered)
		<-release
		return false, nil
	})
	waitClosed(t, entered)
	closed := make(chan struct{})
	go func() { svc.Close(); close(closed) }()
	waitFor(t, "Close returns", func() bool {
		select {
		case <-closed:
			return true
		default:
			return false
		}
	})
	var state string
	if err := db.QueryRow(`SELECT remove_state FROM debrid_claims`).Scan(&state); err != nil || state != "removing" {
		t.Fatalf("after Close: remove_state %q (%v), want removing", state, err)
	}
	again := startKeepRun(t, db, srv.URL, claimTestNow.Add(6*time.Second), nil, func(context.Context, KeepRemoval) (bool, error) { return false, nil })
	again.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.deleted) != 0 {
		t.Fatalf("deletes after the next start: %d, want none", len(f.deleted))
	}
}

// The answers a decision is given, with Keep's protection installed, end
// its removing record once, in the decision: a delete that answered ends
// removed, a veto kept. A refusal before the request, and a delete that
// may have left, stay removing (as a recorded delete without the
// protection) and are never sent again. A decision that did not commit
// the record never ends it.
func TestKeepRemovalIntentOwner(t *testing.T) {
	deferredRemoval := func(t *testing.T, e *recheckEnv, remove func(context.Context, string) error) {
		e.req.cleanupAdded(e.ctx, reasonUncachedTrial, true, "T1", remove)
		e.a.settle("not-cached", "")
		close(e.hold)
		<-e.recording
		close(e.record)
		settleRemovals(t, e.scope)
	}
	for _, s := range []struct {
		name      string
		run       func(t *testing.T, e *recheckEnv, n *atomic.Int32)
		wantState string
		deletes   int32
	}{
		{"deleted", func(t *testing.T, e *recheckEnv, n *atomic.Int32) {
			deferredRemoval(t, e, func(ctx context.Context, _ string) error { return fakeDelete(ctx, n) })
		}, "removed", 1},
		{"protected", func(t *testing.T, e *recheckEnv, n *atomic.Int32) {
			e.svc.SetKeepProtected(func(context.Context, KeepRemoval) (bool, error) { return true, nil })
			deferredRemoval(t, e, func(ctx context.Context, _ string) error { return fakeDelete(ctx, n) })
		}, "kept", 0},
		{"refused before the request", func(t *testing.T, e *recheckEnv, n *atomic.Int32) {
			deferredRemoval(t, e, func(context.Context, string) error { return core.ErrWaitingForSlot })
		}, "removing", 0},
		{"taken up at the last check", func(t *testing.T, e *recheckEnv, n *atomic.Int32) {
			deferredRemoval(t, e, func(ctx context.Context, id string) error {
				e.svc.TakeUpItem(e.scope.accountFP, id)
				return fakeDelete(ctx, n)
			})
		}, "kept", 0},
		{"cut during the request", func(t *testing.T, e *recheckEnv, n *atomic.Int32) {
			deferredRemoval(t, e, func(ctx context.Context, _ string) error {
				if err := fakeDelete(ctx, n); err != nil {
					return err
				}
				return context.DeadlineExceeded
			})
		}, "removing", 1},
		{"another decision finds the record taken", func(t *testing.T, e *recheckEnv, n *atomic.Int32) {
			// A second decision on the same claim (an overlapping start)
			// cannot commit the record and keeps: the owner's record stands.
			// It never noted the protection itself: the Service's is enough.
			other := &claimAttempt{scope: e.scope, id: e.a.id, sent: true, answered: true, state: claimAcked, deferred: true}
			deferredRemoval(t, e, func(ctx context.Context, _ string) error {
				if other.issue(ctx) {
					t.Error("a second decision committed the removing record")
				}
				other.settleKept()
				flushClaims(t, e.scope.w)
				if started, err := e.svc.RemovalStarted(ctx, e.scope.accountFP, "T1"); !started || err != nil {
					t.Errorf("another decision ended the owner's record (%v)", err)
				}
				return fakeDelete(ctx, n)
			})
		}, "removed", 1},
	} {
		t.Run(s.name, func(t *testing.T) {
			e := newRecheckEnv(t)
			e.svc.db = e.db
			e.svc.SetKeepProtected(func(context.Context, KeepRemoval) (bool, error) { return false, nil })
			var n atomic.Int32
			s.run(t, e, &n)
			var state string
			var removedAt int64
			if err := e.db.QueryRow(`SELECT remove_state, removed_at FROM debrid_claims WHERE claim_id=?`, e.a.id).Scan(&state, &removedAt); err != nil {
				t.Fatal(err)
			}
			if state != s.wantState || n.Load() != s.deletes {
				t.Fatalf("remove_state %q with %d deletes, want %q with %d", state, n.Load(), s.wantState, s.deletes)
			}
			started, err := e.svc.RemovalStarted(t.Context(), e.scope.accountFP, "T1")
			if err != nil || started != (state == "removing" || removedAt > 0) {
				t.Fatalf("removal started %t (%v) for a row %q", started, err, state)
			}
		})
	}
}

// With Keep's protection installed the settlement arms a deferred trial's
// start cleanup until the removing record commits, whatever the decision
// did before it: a crash between them leaves the row due. Without the
// protection the base's order stands.
func TestKeepSettlementBeforeRecord(t *testing.T) {
	for _, guarded := range []bool{false, true} {
		t.Run(fmt.Sprint("protection installed ", guarded), func(t *testing.T) {
			db := store.OpenTest(t)
			scope := claimTestScope(db, config.DebridRealDebrid, true)
			scope.svc = &Service{db: db, cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
			if guarded {
				scope.svc.SetKeepProtected(func(context.Context, KeepRemoval) (bool, error) { return false, nil })
			}
			a := scope.begin()
			a.send(t.Context())
			a.ack(claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofStrong})
			flushClaims(t, scope.w)
			a.noteTrial(reasonUncachedTrial)
			a.mu.Lock()
			a.deferred, a.issued = true, true // issued; its record not committed yet
			a.mu.Unlock()
			a.settle("not-cached", "")
			flushClaims(t, scope.w)
			var state string
			if err := db.QueryRow(`SELECT remove_state FROM debrid_claims`).Scan(&state); err != nil {
				t.Fatal(err)
			}
			if want := map[bool]string{false: "", true: "due"}[guarded]; state != want {
				t.Fatalf("remove_state %q, want %q", state, want)
			}
		})
	}
}

// Callers that yield to Play decide and record their removal on their own
// goroutine: with the account busy their delete is refused at once, as
// the base's inline delete is, and the row stays removing, as a recorded
// delete's does. A Play's deferred delete waits for its slot and leaves.
func TestKeepRemovalBusyAccount(t *testing.T) {
	for _, lane := range []string{"play", "keep", "background"} {
		for _, protected := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/protection %t", lane, protected), func(t *testing.T) {
				db := store.OpenTest(t)
				scope := claimTestScope(db, config.DebridRealDebrid, true)
				svc := &Service{db: db, cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
				scope.svc = svc
				if protected {
					svc.SetKeepProtected(func(context.Context, KeepRemoval) (bool, error) { return false, nil })
				}
				p := &accountPacer{kind: config.DebridRealDebrid}
				p.mu.Lock()
				p.foreground = 1 // a Play's request is in flight on the account
				p.mu.Unlock()
				ctx := laneCtx(t, lane)
				a := scope.begin()
				a.send(ctx)
				a.ack(claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofStrong})
				flushClaims(t, scope.w)
				var n atomic.Int32
				remove := func(ctx context.Context, _ string) error {
					_, done, err := p.reserve(ctx, false)
					if err != nil {
						return err
					}
					defer done()
					return fakeDelete(ctx, &n)
				}
				req := AcquireRequest{claims: scope, RemoveUncached: true}
				req.cleanupAdded(ctx, reasonUncachedTrial, true, "T1", remove)
				scope.settle(nil, core.ErrNotCached)
				settleRemovals(t, scope)
				want := int32(0)
				if lane == "play" {
					want = 1
				}
				if got := n.Load(); got != want {
					t.Fatalf("deletes %d, want %d", got, want)
				}
				var state string
				_ = db.QueryRow(`SELECT remove_state FROM debrid_claims`).Scan(&state)
				if protected && state != map[bool]string{true: "removed", false: "removing"}[want == 1] {
					t.Fatalf("remove_state %q after %d deletes", state, want)
				}
				if started, err := svc.RemovalStarted(t.Context(), scope.accountFP, "T1"); err != nil || started != (protected || want == 1) {
					t.Fatalf("removal started %t (%v)", started, err)
				}
			})
		}
	}
}

// fakeAdopter is Keep adopting an item on any node: it commits its own
// reference first (one its protection reads), then reads RemovalStarted;
// true or an error undoes the reference by a second write.
type fakeAdopter struct {
	svc     *Service
	account string
	mu      sync.Mutex
	ref     bool // the committed reference
	adopted bool
}

func (k *fakeAdopter) commitRef() {
	k.mu.Lock()
	k.ref = true
	k.mu.Unlock()
}

func (k *fakeAdopter) check(ctx context.Context) {
	started, err := k.svc.RemovalStarted(ctx, k.account, "T1")
	k.mu.Lock()
	defer k.mu.Unlock()
	if started || err != nil {
		k.ref = false // the compensating write
		return
	}
	k.adopted = true
}

func (k *fakeAdopter) protected(context.Context, KeepRemoval) (bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.ref, nil
}

// Every order of Keep's two steps (K1 commit its reference, K2 read
// RemovalStarted) against the removal's two (R1 commit removing, R2 the
// protection reads): the item is never both deleted and adopted. When
// neither happened it is settled kept and Keep's next pass adopts it.
func TestKeepAdoptionInterleavings(t *testing.T) {
	orders := []string{"R1 R2 K1 K2", "R1 K1 R2 K2", "R1 K1 K2 R2", "K1 R1 R2 K2", "K1 R1 K2 R2", "K1 K2 R1 R2"}
	for _, order := range orders {
		t.Run(order, func(t *testing.T) {
			e := newRecheckEnv(t)
			e.svc.db = e.db
			k := &fakeAdopter{svc: e.svc, account: e.scope.accountFP}
			atHook, hookGo, afterRead, finish := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			e.svc.SetKeepProtected(func(ctx context.Context, item KeepRemoval) (bool, error) {
				close(atHook)
				<-hookGo
				held, err := k.protected(ctx, item)
				close(afterRead)
				<-finish
				return held, err
			})
			var deletes atomic.Int32
			e.req.cleanupAdded(e.ctx, reasonUncachedTrial, true, "T1", func(ctx context.Context, _ string) error { return fakeDelete(ctx, &deletes) })
			e.a.settle("not-cached", "")
			close(e.hold)
			<-e.recording
			for _, ev := range strings.Fields(order) {
				switch ev {
				case "K1":
					k.commitRef()
				case "K2":
					k.check(t.Context())
				case "R1": // the removing record commits; the removal reaches the protection
					close(e.record)
					<-atHook
				case "R2": // the protection reads Keep's reference
					close(hookGo)
					<-afterRead
				}
			}
			close(finish)
			settleRemovals(t, e.scope)
			n := deletes.Load()
			if n > 1 {
				t.Fatalf("%d deletes of the item", n)
			}
			if n > 0 && k.adopted {
				t.Fatal("deleted and adopted")
			}
			removed := n == 1
			if !removed && !k.adopted {
				k.commitRef()
				k.check(t.Context())
				if !k.adopted {
					t.Fatal("kept, yet Keep's next pass could not adopt it")
				}
			}
		})
	}
}

// TakeUpItem keeps an item whose delete is pending at each point before the
// request: decided and waiting for its record, recorded, and past every
// check but the last.
func TestKeepTakeUpItem(t *testing.T) {
	for _, at := range []string{"none", "while the delete's record waits", "after the record, as the rule rechecks", "right before the request"} {
		t.Run(at, func(t *testing.T) {
			e := newRecheckEnv(t)
			e.svc.db = e.db
			takeUp := func() { e.svc.TakeUpItem(e.scope.accountFP, "T1") }
			var deletes atomic.Int32
			remove := func(ctx context.Context, _ string) error {
				if at == "right before the request" {
					takeUp()
				}
				return fakeDelete(ctx, &deletes)
			}
			e.req.cleanupAdded(e.ctx, reasonUncachedTrial, true, "T1", remove)
			e.a.settle("not-cached", "")
			close(e.hold)
			<-e.recording
			switch at {
			case "while the delete's record waits":
				takeUp()
			case "after the record, as the rule rechecks":
				var once sync.Once
				e.stall.Store(func() { once.Do(takeUp) })
			}
			close(e.record)
			settleRemovals(t, e.scope)
			want := int32(0)
			if at == "none" {
				want = 1
			}
			if got := deletes.Load(); got != want {
				t.Fatalf("deletes %d, want %d", got, want)
			}
		})
	}
}

// RemovalStarted reads the record of a delete that began or finished, by
// the account and the item (a TorBox queued entry by its queue id, as
// TorBox's claims write it), and fails closed: an empty account or item,
// no database, or an unreadable answer is an error that reports true.
// TakeUpItem with an empty item marks nothing; with an empty account it
// marks the item on every account.
func TestKeepRemovalStartedRecords(t *testing.T) {
	db := store.OpenTest(t)
	svc := &Service{db: db}
	for i, r := range []struct {
		account, kind, item, alt, state string
		removedAt                       int64
	}{
		{"fp", itemTorrent, "T1", "", "removing", 0},
		{"fp", itemTorrent, "T2", "", "", 5},
		{"fp", itemQueued, "", "Q1", "removing", 0},
		{"fp", itemQueued, "", "Q2", "due", 0},
		{"fp", itemTorrent, "T3", "", "due", 0},
		{"fp", itemTorrent, "T4", "", "kept", 0},
		{"fp", "", "T5", "", "removing", 0},
		{"other", itemTorrent, "T6", "", "removing", 0},
	} {
		if _, err := db.Exec(`INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, purpose, state, sent_at, item_id, item_kind, alt_id, remove_state, removed_at)
VALUES (?, 'p', 'torbox', ?, ?, 'trial', 'acked', 1, ?, ?, ?, ?, ?)`, fmt.Sprint(i), r.account, testHash, r.item, r.kind, r.alt, r.state, r.removedAt); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		account, item string
		want, err     bool
	}{
		{"fp", "T1", true, false}, {"fp", "T2", true, false}, {"fp", "Q1", true, false}, {"fp", "Q2", false, false},
		{"fp", "T3", false, false}, {"fp", "T4", false, false}, {"fp", "T5", true, false}, {"fp", "T6", false, false},
		{"fp", "T9", false, false}, {"fp", "", true, true}, {"", "T1", true, true},
	} {
		got, err := svc.RemovalStarted(t.Context(), c.account, c.item)
		if got != c.want || (err != nil) != c.err {
			t.Errorf("%q/%q: removal started %t (%v), want %t (error %t)", c.account, c.item, got, err, c.want, c.err)
		}
	}
	if got, err := (&Service{}).RemovalStarted(t.Context(), "fp", "T1"); !got || err == nil {
		t.Errorf("no database: %t (%v)", got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := svc.RemovalStarted(ctx, "fp", "T3"); !got || err == nil {
		t.Errorf("unreadable: %t (%v)", got, err)
	}
	svc.pendingRemovals = map[removalKey]*pendingRemoval{{"fp", "T1"}: {}, {"other", "T1"}: {}, {"fp", ""}: {}}
	svc.TakeUpItem("fp", "")
	svc.TakeUpItem("", "T1")
	for k, p := range svc.pendingRemovals {
		if p.taken.Load() != (k.id == "T1") {
			t.Errorf("%+v taken %t", k, p.taken.Load())
		}
	}
}

// holdWrite stops the writer before the first statement of kind, until
// the returned release is called; entered closes when it got there.
func holdWrite(w *claimWriter, kind string) (entered <-chan struct{}, release func()) {
	in, out := make(chan struct{}), make(chan struct{})
	var once sync.Once
	w.beforeWrite = func(ctx context.Context) bool {
		if ctx.Value(claimOpKindKey{}) == kind {
			once.Do(func() { close(in); <-out })
		}
		return true
	}
	return in, sync.OnceFunc(func() { close(out) })
}

// An interrupted decision does nothing clever: wherever its ctx ends, it
// sends nothing it had not sent, undoes nothing, and stops. A removing
// record it queued stays removing (RemovalStarted reads it, a start never
// sends it again); before that record there is none, and nothing deletes
// the item later. The decision is a Keep add's, recorded on its caller
// (cleanupAdded's own ctx ends only at its timeout; Close is
// TestKeepProtectionStuckAtClose).
func TestKeepInterruptedDecisionLeavesRecord(t *testing.T) {
	for _, c := range []struct {
		at        string
		wantState string
		wantSent  int32
	}{
		{"the claim's ack queued", "", 0},
		{"the removing record queued", "removing", 0},
		{"the recheck's reads", "removing", 0},
		{"Keep's protection", "removing", 0},
		{"Keep's protection, taken up", "kept", 0},
		{"after the protection's answer", "removing", 0},
		{"the account's pacing", "removing", 0},
		{"the request, after it left", "removing", 1},
		{"Keep's protection, the Service closed", "removing", 0},
	} {
		t.Run(c.at, func(t *testing.T) {
			db := store.OpenTest(t)
			scope := claimTestScope(db, config.DebridRealDebrid, true)
			svc := &Service{db: db, cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
			scope.svc = svc
			ctx, cancel := context.WithCancel(core.WithKeepAdd(t.Context()))
			defer cancel()
			hookIn, hookGo := make(chan struct{}), make(chan struct{})
			svc.SetKeepProtected(func(context.Context, KeepRemoval) (bool, error) {
				switch c.at {
				case "Keep's protection, the Service closed":
					close(hookIn)
					<-hookGo // answers "not held" once Close returned
					return false, nil
				case "Keep's protection, taken up":
					svc.TakeUpItem(scope.accountFP, "T1") // a take-up is still an answer: the item is kept
					fallthrough
				case "Keep's protection":
					cancel()
				}
				return false, nil
			})
			a := scope.begin()
			a.send(ctx)
			flushClaims(t, scope.w)
			var entered <-chan struct{}
			release := func() {}
			switch c.at {
			case "the claim's ack queued":
				entered, release = holdWrite(scope.w, "ack")
			case "the removing record queued":
				entered, release = holdWrite(scope.w, "removing")
			}
			defer release()
			a.ack(claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofStrong})
			if c.at == "the claim's ack queued" {
				<-entered
			} else {
				flushClaims(t, scope.w)
			}
			var sent, reads atomic.Int32
			remove := func(rctx context.Context, _ string) error {
				switch c.at {
				case "after the protection's answer":
					cancel()
				case "the account's pacing":
					cancel()
					return rctx.Err() // the pacer gives up before the last check
				}
				if err := guardRemove(rctx); err != nil {
					return err
				}
				sent.Add(1)
				if c.at == "the request, after it left" {
					cancel()
				}
				return rctx.Err() // a cut request fails; one cut before it was written was not sent
			}
			mayRemove := func(context.Context, string) bool {
				if reads.Add(1) == 2 && c.at == "the recheck's reads" { // the first is before the record
					cancel()
				}
				return true
			}
			req := AcquireRequest{claims: scope, RemoveUncached: true}
			returned := make(chan struct{})
			go func() { req.removeTrial(ctx, a, reasonUncachedTrial, "T1", mayRemove, remove); close(returned) }()
			switch c.at {
			case "Keep's protection, the Service closed":
				waitClosed(t, hookIn)
				svc.Close()
				close(hookGo)
				waitClosed(t, returned)
			case "the claim's ack queued":
				waitFor(t, "the decision waits for the ack", func() bool {
					a.mu.Lock()
					defer a.mu.Unlock()
					return len(a.known) > 0
				})
				cancel()
				waitClosed(t, returned)
			case "the removing record queued":
				<-entered
				cancel()
				waitClosed(t, returned)
			default:
				waitClosed(t, returned)
			}
			release()
			settleRemovals(t, scope)
			var state string
			if err := db.QueryRow(`SELECT remove_state FROM debrid_claims WHERE claim_id=?`, a.id).Scan(&state); err != nil {
				t.Fatal(err)
			}
			started, err := svc.RemovalStarted(t.Context(), scope.accountFP, "T1")
			if sent.Load() != c.wantSent || state != c.wantState || started != (c.wantState == "removing") || err != nil {
				t.Fatalf("%d sent, remove_state %q, removal started %t (%v); want %d sent, %q", sent.Load(), state, started, err, c.wantSent, c.wantState)
			}
		})
	}
}

func waitClosed(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("the decision did not return")
	}
}

// Two starts on one database (an overlapping sweep): B holds row X in
// Keep's protection, A records row Y and waits in its own. Y is taken up
// on B, then B closes before it reaches Y. B's ending must not end A's
// removing record: Keep, reading it, does not adopt while A deletes.
func TestKeepOverlappingStartsKeepOwnerRecord(t *testing.T) {
	db := store.OpenTest(t)
	const hashX = "00000000000000000000000000000000000000aa"
	f := &fakeRD{cached: false, infoHashes: map[string]string{"TX": hashX}}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	firstRun(t, startRun(t, db, f, srv.URL, claimTestNow, nil), true, "removing", "removed")
	var y, account string
	if err := db.QueryRow(`SELECT claim_id, account_fp FROM debrid_claims WHERE remove_state='due'`).Scan(&y, &account); err != nil {
		t.Fatalf("no removal armed by the crash: %v", err)
	}
	copyClaim(t, db, y, "X", map[string]any{"item_id": "TX", "info_hash": hashX, "sent_at": claimTestNow.Add(-time.Second).UnixMilli()})
	bIn, aIn, aGo := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var bOnce, aOnce sync.Once
	hookB := func(ctx context.Context, r KeepRemoval) (bool, error) {
		if r.ItemID == "TX" {
			bOnce.Do(func() { close(bIn) })
			<-ctx.Done()
			return false, ctx.Err()
		}
		return false, nil
	}
	hookA := func(_ context.Context, r KeepRemoval) (bool, error) {
		if r.ItemID == "T1" {
			aOnce.Do(func() { close(aIn) })
			<-aGo
		}
		return false, nil
	}
	now := claimTestNow.Add(5 * time.Second)
	b := newKeepRun(t, db, srv.URL, now, hookB)
	waitClosed(t, bIn)
	a := newKeepRun(t, db, srv.URL, now, hookA)
	waitClosed(t, aIn)
	b.TakeUpItem(account, "T1")
	b.Close()
	var state string
	_ = db.QueryRow(`SELECT remove_state FROM debrid_claims WHERE claim_id=?`, y).Scan(&state)
	started, err := a.RemovalStarted(t.Context(), account, "T1")
	close(aGo)
	a.cleanups.Wait()
	a.Close()
	f.mu.Lock()
	deleted := slices.Clone(f.deleted)
	f.mu.Unlock()
	if state != "removing" || !started || err != nil || !slices.Equal(deleted, []string{"T1"}) {
		t.Fatalf("while A deleted: remove_state %q, removal started %t (%v); deleted %q, want T1 once", state, started, err, deleted)
	}
}

// copyClaim inserts a copy of claim from as claim id, with set changed.
func copyClaim(t *testing.T, db *sql.DB, from, id string, set map[string]any) {
	t.Helper()
	// The columns as both databases name them in a result.
	rows, err := db.Query(`SELECT * FROM debrid_claims WHERE 1=0`)
	if err != nil {
		t.Fatal(err)
	}
	cols, err := rows.Columns()
	rows.Close()
	if err != nil {
		t.Fatal(err)
	}
	var sel []string
	var args []any
	for _, c := range cols {
		switch v, ok := set[c]; {
		case c == "claim_id":
			sel, args = append(sel, "?"), append(args, id)
		case ok:
			sel, args = append(sel, "?"), append(args, v)
		default:
			sel = append(sel, c)
		}
	}
	if _, err := db.Exec(`INSERT INTO debrid_claims (`+strings.Join(cols, ", ")+`) SELECT `+strings.Join(sel, ", ")+` FROM debrid_claims WHERE claim_id=?`, append(args, from)...); err != nil {
		t.Fatal(err)
	}
}

// Every write of remove_state in the package sits in one of its few
// writers, and the end of a decision that sent nothing has one statement,
// in one function, whatever path ends it. The match reads the SQL, not
// its spelling: string literals, package constants and concatenations of
// them, inside a function or at package level, holding an UPDATE or an
// INSERT on debrid_claims that assigns remove_state.
func TestRemoveStateWriters(t *testing.T) {
	fset := token.NewFileSet()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	want := map[string]int{"settleKept": 1, "markRemoving": 1, "removed": 1, "claimRemoval": 1, "settle": 1, "settleRemoving": 1}
	if got := removeStateWriters(files); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("remove_state written in %v, want %v", got, want)
	}
	// The match itself: spacing, case, a package-level constant and a
	// concatenation are all writers; a read of remove_state is not.
	planted, err := parser.ParseFile(fset, "planted.go", `package debrid
const plantedQuery = "update  debrid_claims\n\tset revision=revision+1,\n remove_state = ? where claim_id=?"
var plantedInsert = "INSERT INTO debrid_claims (claim_id, " + "remove_state) VALUES (?, ?)"
const prefix = "UPDATE debrid_claims SET "
const plantedFolded = prefix + "remove_state = ? WHERE claim_id=?"
func sixth() { _ = `+"`UPDATE debrid_claims SET remove_state = ? WHERE claim_id=?`"+` }
func reader() { _ = "SELECT 1 FROM debrid_claims WHERE remove_state=?"; _ = "UPDATE debrid_claims SET state=? WHERE remove_state=?" }
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := removeStateWriters([]*ast.File{planted}); fmt.Sprint(got) != fmt.Sprint(map[string]int{"package": 3, "sixth": 1}) {
		t.Fatalf("planted writers found as %v", got)
	}
}

// removeStateWriters counts, per function (package-level declarations as
// "package"), the strings that write remove_state.
func removeStateWriters(files []*ast.File) map[string]int {
	space := regexp.MustCompile(`\s+`)
	update := regexp.MustCompile(`\bupdate (?:debrid_claims )?set (.*?)(?: where |$)`)
	assign := regexp.MustCompile(`(?:^|,) ?remove_state ?=`)
	insert := regexp.MustCompile(`\binsert into debrid_claims ?\(([^)]*)\)`)
	writes := func(q string) bool {
		q = strings.ToLower(space.ReplaceAllString(q, " "))
		if !strings.Contains(q, "debrid_claims") {
			return false
		}
		for _, m := range update.FindAllStringSubmatch(q, -1) {
			if assign.MatchString(m[1]) {
				return true
			}
		}
		for _, m := range insert.FindAllStringSubmatch(q, -1) {
			if strings.Contains(m[1], "remove_state") {
				return true
			}
		}
		return false
	}
	consts := map[string]ast.Expr{} // package constants, folded where a concatenation names one
	for _, f := range files {
		for _, d := range f.Decls {
			if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.CONST {
				for _, sp := range g.Specs {
					v := sp.(*ast.ValueSpec)
					for i, n := range v.Names {
						if i < len(v.Values) {
							consts[n.Name] = v.Values[i]
						}
					}
				}
			}
		}
	}
	var text func(ast.Expr) (string, bool)
	text = func(e ast.Expr) (string, bool) {
		switch e := e.(type) {
		case *ast.Ident:
			if v, ok := consts[e.Name]; ok {
				delete(consts, e.Name) // no cycles
				defer func() { consts[e.Name] = v }()
				return text(v)
			}
			return "", false
		case *ast.BasicLit:
			if e.Kind != token.STRING {
				return "", false
			}
			v, err := strconv.Unquote(e.Value)
			return v, err == nil
		case *ast.BinaryExpr:
			if e.Op != token.ADD {
				return "", false
			}
			l, ok1 := text(e.X)
			r, ok2 := text(e.Y)
			return l + r, ok1 && ok2
		case *ast.ParenExpr:
			return text(e.X)
		}
		return "", false
	}
	got := map[string]int{}
	for _, f := range files {
		for _, d := range f.Decls {
			owner := "package"
			if fn, ok := d.(*ast.FuncDecl); ok {
				owner = fn.Name.Name
			}
			ast.Inspect(d, func(n ast.Node) bool {
				e, ok := n.(ast.Expr)
				if _, ident := n.(*ast.Ident); !ok || ident {
					return true // a constant counts where it is declared
				}
				if q, ok := text(e); ok {
					if writes(q) {
						got[owner]++
					}
					return false
				}
				return true
			})
		}
	}
	return got
}

// Keep sees every delete the rule lets leave: whatever the item's kind on
// the row, a start asks the protection only about a delete RemovalStarted
// reads as started, and deletes nothing else.
func TestKeepSeesEveryEligibleDelete(t *testing.T) {
	for _, kind := range []string{"", itemTorrent, itemQueued, itemTransfer, itemStream, itemPlugin, "future-kind"} {
		t.Run("kind "+kind, func(t *testing.T) {
			db := store.OpenTest(t)
			f := &fakeRD{cached: false}
			srv := httptest.NewServer(f.handler(t))
			defer srv.Close()
			firstRun(t, startRun(t, db, f, srv.URL, claimTestNow, nil), true, "removing", "removed")
			if _, err := db.Exec(`UPDATE debrid_claims SET item_kind=?`, kind); err != nil {
				t.Fatal(err)
			}
			var asked, invisible atomic.Int32
			hook := func(ctx context.Context, r KeepRemoval) (bool, error) {
				asked.Add(1)
				var n int
				if err := db.QueryRowContext(ctx, removalStartedQuery, removalStartedArgs(r.CredentialFP, r.ItemID)...).Scan(&n); err != nil || n == 0 {
					invisible.Add(1)
				}
				return false, nil
			}
			svc := startKeepRun(t, db, srv.URL, claimTestNow.Add(5*time.Second), nil, hook)
			svc.Close()
			f.mu.Lock()
			deletes := len(f.deleted)
			f.mu.Unlock()
			if invisible.Load() != 0 || deletes > int(asked.Load()) {
				t.Fatalf("asked %d times, %d while RemovalStarted missed the record; %d deletes", asked.Load(), invisible.Load(), deletes)
			}
			if kind == itemTorrent && deletes != 1 || kind == "future-kind" && deletes != 0 {
				t.Fatalf("%d deletes for kind %q", deletes, kind)
			}
		})
	}
}

// A delete the provider's path refuses before the request ends in the same
// state with Keep's protection installed as on a clustered server without
// it: both record the delete, and the refusal leaves the record removing,
// never sent again. (A standalone server without the protection deletes
// inline without a record, so its row stays as it was.)
func TestKeepRefusalBeforeRequestMatchesRecordedBase(t *testing.T) {
	end := func(t *testing.T, hooked bool, lane string) string {
		db := store.OpenTest(t)
		scope := claimTestScope(db, config.DebridRealDebrid, true)
		if hooked {
			svc := &Service{db: db, cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
			svc.SetKeepProtected(func(context.Context, KeepRemoval) (bool, error) { return false, nil })
			scope.svc = svc
		} else {
			scope.svc = clusterNodeSvc(t, db, clusterbus.NewHub().Node("a"), newFakeProvider("realdebrid", nil, nil), time.Now)
		}
		ctx := laneCtx(t, lane)
		a := scope.begin()
		a.send(ctx)
		a.ack(claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofStrong})
		flushClaims(t, scope.w)
		req := AcquireRequest{claims: scope, RemoveUncached: true}
		req.cleanupAdded(ctx, reasonUncachedTrial, true, "T1", func(context.Context, string) error { return core.ErrWaitingForSlot })
		scope.settle(nil, core.ErrNotCached)
		settleRemovals(t, scope)
		var state string
		if err := db.QueryRow(`SELECT remove_state FROM debrid_claims`).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	for _, lane := range []string{"play", "keep", "background"} {
		t.Run(lane, func(t *testing.T) {
			hooked, base := end(t, true, lane), end(t, false, lane)
			if hooked != base || hooked != "removing" {
				t.Fatalf("refused delete ends %q with the protection, %q on a clustered server without it", hooked, base)
			}
		})
	}
}

// A Keep-held item is never deleted, by the durable protocol alone: the
// removing record commits before Keep's protection is asked, and Keep
// commits its reference before it reads RemovalStarted. Play's in-memory
// take-up is not relied on.
func TestKeepHeldItemNeverDeleted(t *testing.T) {
	setup := func(t *testing.T, ctx context.Context) (*claimScope, *Service, *fakeAdopter, *claimAttempt) {
		db := store.OpenTest(t)
		scope := claimTestScope(db, config.DebridRealDebrid, true)
		svc := &Service{db: db, cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
		scope.svc = svc
		k := &fakeAdopter{svc: svc, account: scope.accountFP}
		svc.SetKeepProtected(k.protected)
		a := scope.begin()
		a.send(ctx)
		a.ack(claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofStrong})
		flushClaims(t, scope.w)
		return scope, svc, k, a
	}
	// A delete held after its last check leaves after Close returned (as a
	// Play's always could): its record is removing then, and Keep, trying
	// to adopt the item meanwhile, backs out.
	t.Run("a late delete", func(t *testing.T) {
		ctx := core.WithKeepAdd(t.Context())
		scope, svc, k, a := setup(t, ctx)
		held, release := make(chan struct{}), make(chan struct{})
		var sent atomic.Int32
		var state string
		var started bool
		remove := func(rctx context.Context, _ string) error {
			if err := guardRemove(rctx); err != nil {
				return err
			}
			close(held) // past the last check, before the request is written
			<-release
			_ = scope.w.db.QueryRow(`SELECT remove_state FROM debrid_claims WHERE claim_id=?`, a.id).Scan(&state)
			started, _ = svc.RemovalStarted(context.Background(), scope.accountFP, "T1")
			sent.Add(1)
			return nil
		}
		returned := make(chan struct{})
		req := AcquireRequest{claims: scope, RemoveUncached: true}
		go func() { req.removeTrial(ctx, a, reasonUncachedTrial, "T1", nil, remove); close(returned) }()
		waitClosed(t, held)
		svc.Close()
		k.commitRef()
		k.check(context.Background())
		close(release)
		waitClosed(t, returned)
		k.mu.Lock()
		defer k.mu.Unlock()
		if sent.Load() != 1 || state != "removing" || !started || k.ref || k.adopted {
			t.Fatalf("%d sent with the record %q, RemovalStarted %t; Keep holds %t, adopted %t", sent.Load(), state, started, k.ref, k.adopted)
		}
	})
	// The take-up reaches no pending entry (none exists yet), so the
	// deferred decision never sees it; Keep's reference, committed first,
	// keeps the item.
	t.Run("a take-up the decision never sees", func(t *testing.T) {
		ctx := core.WithExplicitPlay(t.Context())
		scope, svc, k, a := setup(t, ctx)
		k.commitRef()
		svc.TakeUpItem(scope.accountFP, "T1")
		var sent atomic.Int32
		var taken bool
		remove := func(rctx context.Context, _ string) error {
			taken = a.isTaken()
			return fakeDelete(rctx, &sent)
		}
		req := AcquireRequest{claims: scope, RemoveUncached: true}
		req.removeTrial(ctx, a, reasonUncachedTrial, "T1", nil, remove)
		settleRemovals(t, scope)
		var state string
		_ = scope.w.db.QueryRow(`SELECT remove_state FROM debrid_claims WHERE claim_id=?`, a.id).Scan(&state)
		if sent.Load() != 0 || taken || a.isTaken() || state != "kept" {
			t.Fatalf("%d sent (take-up seen %t, %t), record %q; want none sent, the take-up unseen, kept", sent.Load(), taken, a.isTaken(), state)
		}
	})
}

// Without Keep's protection a take-up during a Keep add's wait for its
// claim's ack is not seen, as before: no delete is pending yet, so the
// delete leaves once the ack is known.
func TestAckWaitTakeUpUnseenWithoutProtection(t *testing.T) {
	old := keepClaimWait
	keepClaimWait = time.Hour
	defer func() { keepClaimWait = old }()
	db := store.OpenTest(t)
	scope := claimTestScope(db, config.DebridRealDebrid, true)
	svc := &Service{db: db, cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
	scope.svc = svc
	ctx := core.WithKeepAdd(t.Context())
	a := scope.begin()
	a.send(ctx)
	flushClaims(t, scope.w)
	entered, release := holdWrite(scope.w, "ack")
	defer release()
	a.ack(claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofStrong})
	<-entered
	var sent atomic.Int32
	remove := func(rctx context.Context, _ string) error { return fakeDelete(rctx, &sent) }
	returned := make(chan struct{})
	req := AcquireRequest{claims: scope, RemoveUncached: true}
	go func() { req.removeTrial(ctx, a, reasonUncachedTrial, "T1", nil, remove); close(returned) }()
	waitFor(t, "the decision waits for the ack", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return len(a.known) > 0
	})
	svc.takeUp(scope.accountFP, "T1") // as acks, acquisitions and Play reuse call it
	release()
	waitClosed(t, returned)
	if sent.Load() != 1 {
		t.Fatalf("%d sent, want the delete as before", sent.Load())
	}
}

func TestKeepProtectionRetry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int32
		held     bool
		state    string
	}{
		{"clear", 1, false, "removed"}, {"held", 1, true, "kept"}, {"persistent", 10, false, "kept"}, {"positive", 0, true, "kept"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			f := &fakeRD{cached: false}
			srv := httptest.NewServer(f.handler(t))
			defer srv.Close()
			firstRun(t, startRun(t, db, f, srv.URL, claimTestNow, nil), true, "removing", "removed")
			k := &fakeKeep{db: db}
			hook := func(ctx context.Context, item KeepRemoval) (bool, error) {
				if _, err := k.protected(ctx, item); err != nil {
					return false, err
				}
				if k.calls.Load() <= tc.failures {
					return false, errors.New("temporary read failure")
				}
				return tc.held, nil
			}
			startKeepRun(t, db, srv.URL, claimTestNow.Add(5*time.Second), nil, hook).Close()
			startKeepRun(t, db, srv.URL, claimTestNow.Add(10*time.Second), nil, k.protected).Close()
			var state string
			var due int64
			if err := db.QueryRow("SELECT remove_state,cleanup_due FROM debrid_claims").Scan(&state, &due); err != nil {
				t.Fatal(err)
			}
			if state != tc.state || due != 0 || len(f.deleted) != boolInt(tc.state == "removed") || len(k.wrong) > 0 || k.calls.Load() != min(tc.failures+1, 3) {
				t.Fatal(k.calls.Load(), f.deleted, state, due, k.wrong)
			}
		})
	}
}

// A clear Keep answer preserves TestRemovalRule's base row on every
// provider. A positive answer can only veto. Compare after cleanup drains.
func TestKeepRemovalParity(t *testing.T) {
	for _, c := range ruleClasses {
		t.Run(c.kind, func(t *testing.T) {
			for _, tc := range []struct{ held, warm bool }{{}, {held: true}, {warm: true}} {
				var trial *claimAttempt
				got := runRuleRow(t, c.kind, func(e *ruleEnv) {
					s := &Service{db: e.scope.w.db, cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
					s.SetKeepProtected(func(context.Context, KeepRemoval) (bool, error) { return tc.held, nil })
					e.scope.svc = s
					if tc.warm {
						// Play can join this preparation after the decision starts.
						e.ctx = core.WithNextEpisodePreparation(e.ctx, 1, func() bool { return true })
						e.after = func(e *ruleEnv) { trial = e.a }
					}
				})
				want := 0
				if tc.warm && c.deletes && !trial.deferred {
					t.Error("joinable trial checked Keep on the caller")
				}
				if c.deletes && !tc.held {
					want = 1
				}
				if got != want {
					t.Errorf("%+v: deletes %d, want %d", tc, got, want)
				}
			}
		})
	}
}

func TestKeepRemovalOtherClaim(t *testing.T) {
	for _, c := range ruleClasses {
		for _, hooked := range []bool{false, true} {
			for _, state := range []string{"refused", "declined", "duplicate", "lookup failed", "legacy", "server error", "sent", "unclear", "acked", "exact"} {
				t.Run(fmt.Sprintf("%s/hook=%t/%s", c.kind, hooked, state), func(t *testing.T) {
					got := runRuleRow(t, c.kind, func(e *ruleEnv) {
						db := e.scope.w.db
						if hooked {
							s := &Service{db: db, cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
							s.SetKeepProtected(func(context.Context, KeepRemoval) (bool, error) { return false, nil })
							e.scope.svc = s
						}
						other := claimTestScope(db, c.kind, true)
						if state == "duplicate" {
							// A second node got a duplicate but could not find the
							// item yet, as on TorBox before the first trial cleans up.
							e.after = func(e *ruleEnv) {
								other.nodeID = "second"
								a := other.begin()
								a.send(e.ctx)
								a.answer(409, time.Time{})
								a.fail(errDuplicateTorrent)
								flushClaims(e.t, other.w)
							}
							return
						}
						if state == "exact" {
							other.hash = strings.Repeat("b", 40)
						}
						a := other.begin()
						a.send(e.ctx)
						switch state {
						case "refused", "legacy":
							a.answer(400, time.Time{})
							a.fail(core.ErrReleaseRejected)
						case "declined":
							a.answer(451, time.Time{})
							a.fail(ErrAddRefused)
						case "lookup failed":
							a.answer(200, time.Time{})
							a.fail(errors.Join(errDuplicateTorrent, ErrBlockedHash))
						case "server error":
							a.answer(503, time.Time{})
							a.fail(core.ErrReleaseRejected)
						case "unclear":
							a.fail(ErrTransport)
						case "acked":
							a.ack(claimAnswer{itemKind: itemTorrent, itemID: "T2"})
						case "exact":
							a.ack(e.ans)
						}
						flushClaims(e.t, other.w)
						if state == "legacy" {
							if _, err := db.ExecContext(e.ctx, `UPDATE debrid_claims SET evidence='' WHERE claim_id=?`, a.id); err != nil {
								e.t.Fatal(err)
							}
						}
					})
					want := c.deletes && (!hooked || state == "refused" || state == "declined")
					if got != boolInt(want) {
						t.Fatalf("deletes %d, want %t", got, want)
					}
				})
			}
		}
	}
}
