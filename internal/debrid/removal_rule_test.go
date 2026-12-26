package debrid

import (
	"context"
	"database/sql"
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

// The removal rule as one table. A provider item is deleted automatically
// only when it is this installation's own just-failed uncached trial add,
// the claim's ack named exactly that item with created proof the provider
// class can give, the ack (and any later proof) committed and changed its
// row, nothing shares or protects the item, removal of uncached adds is on,
// and the decision falls within the window after the answer. Every other
// row retains. Each row changes one condition of the base row; deletes
// are counted after the claim writer and any finished decision drained.

// ruleEnv is one row's acquisition: a claim scope with one answered add.
type ruleEnv struct {
	t       *testing.T
	scope   *claimScope
	a       *claimAttempt
	req     AcquireRequest
	ctx     context.Context
	reason  claimReason
	id      string
	route   string // "inline" (cleanupAdded), "trial" (removeTrial), "plugin", "loser", "blocked"
	ans     claimAnswer
	prove   bool             // TorBox: a later list read proves creation
	before  func(e *ruleEnv) // before the add is answered
	after   func(e *ruleEnv) // after the claim drained, before the decision
	pending func(e *ruleEnv) func()
	// keepWait: the decision may wait for the queued claim, which is
	// released while it waits; otherwise it must return with the claim
	// writer still stalled.
	keepWait bool
	atReturn int32 // deletes when the decision returned
	deletes  atomic.Int32
}

func ruleAnswer(kind string) (claimAnswer, bool) {
	switch kind {
	case config.DebridRealDebrid, config.DebridTorrin:
		return claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofStrong}, false
	case config.DebridAllDebrid:
		return claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofADFresh, baselineAt: claimTestNow, baselineComplete: true, noDate: true}, false
	case config.DebridTorBox:
		return claimAnswer{itemID: "T1", itemKind: itemTorrent}, true
	case config.DebridPremiumize:
		return claimAnswer{itemKind: itemTransfer, altID: "T1"}, false
	case config.DebridDebridge:
		return claimAnswer{itemID: "T1", itemKind: itemStream}, false
	}
	if strings.HasPrefix(kind, "plugin:") {
		return claimAnswer{itemID: "T1", itemKind: itemPlugin, evidence: map[string]string{"added": "true"}}, false
	}
	return claimAnswer{itemID: "T1", itemKind: itemTorrent}, false
}

func runRuleRow(t *testing.T, kind string, change func(*ruleEnv)) int {
	t.Helper()
	n, _ := runRuleRowAt(t, kind, change)
	return n
}

// runRuleRowAt also reports the deletes made before the decision returned.
// It runs in a synctest bubble, so whether the decision waits for its
// queued claim is read once every goroutine is blocked, never by time.
func runRuleRowAt(t *testing.T, kind string, change func(*ruleEnv)) (n, atReturn int) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) { n, atReturn = runRuleRowIn(t, kind, change) })
	return n, atReturn
}

func runRuleRowIn(t *testing.T, kind string, change func(*ruleEnv)) (int, int) {
	db := store.OpenTest(t)
	e := &ruleEnv{t: t, ctx: context.Background(), reason: reasonUncachedTrial, id: "T1", route: "inline"}
	e.scope = claimTestScope(db, kind, true)
	e.ans, e.prove = ruleAnswer(kind)
	if strings.HasPrefix(kind, "plugin:") {
		e.route = "plugin"
	}
	e.req = AcquireRequest{claims: e.scope, RemoveUncached: true}
	if change != nil {
		change(e)
	}
	e.a = e.scope.begin()
	e.a.send(e.ctx)
	flushClaims(t, e.scope.w)
	if e.before != nil {
		e.before(e)
	}
	var release func()
	if e.pending != nil {
		release = e.pending(e)
	}
	e.a.ack(e.ans)
	if e.prove {
		e.a.prove(originCreated, proofPartial, map[string]string{"created_at": "x"})
	}
	if release == nil {
		flushClaims(t, e.scope.w)
	}
	if e.after != nil {
		e.after(e)
	}
	remove := func(context.Context, string) error { e.deletes.Add(1); return nil }
	decide := func() {
		switch e.route {
		case "inline":
			e.req.cleanupAdded(e.ctx, e.reason, true, e.id, remove)
		case "trial":
			e.req.removeTrial(e.ctx, e.a, e.reason, e.id, e.req.mayRemove, remove)
		case "plugin":
			e.req.RemoveAdded(e.ctx, &AddClaim{a: e.a}, e.id, remove)
		}
	}
	if release == nil {
		decide()
		e.atReturn = e.deletes.Load()
	} else {
		returned := make(chan struct{})
		start := time.Now() // the bubble's clock: it moves only when every goroutine waits
		go func() { decide(); e.atReturn = e.deletes.Load(); close(returned) }()
		if e.keepWait {
			synctest.Wait() // the decision has returned, or waits for its claim
			release()
			<-returned
		} else {
			// The claim stays queued: a decision that waited for it would
			// leave every goroutine of the bubble blocked, which fails
			// the test. Only Keep work waits, and only keepClaimWait of
			// the bubble's time.
			<-returned
			bound := time.Duration(0)
			if core.KeepWork(e.ctx) {
				bound = keepClaimWait
			}
			if took := time.Since(start); took > bound {
				t.Fatalf("the decision waited %v for its queued claim, want at most %v", took, bound)
			}
			release()
		}
	}
	e.scope.settle(nil, core.ErrNotCached)
	settleRemovals(t, e.scope)
	return int(e.deletes.Load()), int(e.atReturn)
}

// ruleRows changes one condition of the base row each.
var ruleRows = []struct {
	name   string
	change func(*ruleEnv)
	want   int
}{
	{"base: own proven uncached trial", nil, 1},
	{"failed trial (dead or failed file choice)", func(e *ruleEnv) { e.reason = reasonFailedTrial }, 0},
	{"no claim for the item", func(e *ruleEnv) { e.id = "T9" }, 0},
	{"no claim record at all", func(e *ruleEnv) { e.req.claims = nil }, 0},
	{"different item than the claim named", func(e *ruleEnv) { e.route, e.id = "trial", "T2" }, 0},
	{"another installation", func(e *ruleEnv) { e.scope.installID = "" }, 0},
	{"reused item", func(e *ruleEnv) { e.ans.origin, e.ans.proof, e.prove = originReused, proofWeak, false }, 0},
	{"reconciled item", func(e *ruleEnv) { e.ans.origin, e.ans.proof, e.prove = originReconciled, proofWeak, false }, 0},
	{"origin unknown", func(e *ruleEnv) { e.ans.origin, e.ans.proof, e.prove = originUnknown, proofNone, false }, 0},
	{"created, with proof too weak for its class", func(e *ruleEnv) {
		e.ans.origin, e.ans.proof, e.prove = originCreated, proofWeak, false
	}, 0},
	{"origin unknown, with the proof its class accepts", func(e *ruleEnv) {
		e.ans.origin, e.prove = originUnknown, false
		if e.ans.proof == "" {
			e.ans.proof = proofPartial
		}
	}, 0},
	{"download, not a trial", func(e *ruleEnv) { e.scope.purpose = purposeDownload }, 0},
	{"not cached-only", func(e *ruleEnv) { e.scope.cachedOnly = false }, 0},
	{"shared: parallel acquisition", func(e *ruleEnv) {
		p := &accountPacer{acquiring: map[string]*hashOwner{}}
		o := &hashOwner{p: p, hash: testHash, parallel: 2}
		p.acquiring[testHash] = o
		e.ctx = context.WithValue(e.ctx, hashOwnerKey{}, o)
	}, 0},
	{"shared: superseded acquisition", func(e *ruleEnv) {
		p := &accountPacer{acquiring: map[string]*hashOwner{}}
		o := &hashOwner{p: p, hash: testHash, parallel: 1}
		p.acquiring[testHash] = &hashOwner{p: p, hash: testHash}
		e.ctx = context.WithValue(e.ctx, hashOwnerKey{}, o)
	}, 0},
	{"shared: unknown (pacer busy)", func(e *ruleEnv) {
		p := &accountPacer{acquiring: map[string]*hashOwner{}}
		o := &hashOwner{p: p, hash: testHash, parallel: 1}
		p.acquiring[testHash] = o
		e.ctx = context.WithValue(e.ctx, hashOwnerKey{}, o)
		e.after = func(*ruleEnv) { p.mu.Lock(); e.t.Cleanup(p.mu.Unlock) }
	}, 0},
	{"shared: another Play tracks it", func(e *ruleEnv) {
		e.scope.svc = &Service{cfg: removalOn, playTrials: map[leaseKey]*playTrial{{e.scope.providerID, "T1"}: {}}}
	}, 0},
	{"ack lost", func(e *ruleEnv) {
		n := 0
		e.before = func(*ruleEnv) {
			e.scope.w.beforeWrite = func(context.Context) bool { n++; return n != 1 }
		}
	}, 0},
	{"ack changed no row", func(e *ruleEnv) {
		e.before = func(*ruleEnv) {
			n := 0
			e.scope.w.beforeWrite = func(context.Context) bool {
				if n++; n == 1 {
					_, _ = e.scope.w.db.Exec(`DELETE FROM debrid_claims`)
				}
				return true
			}
		}
	}, 0},
	{"answer in the future", func(e *ruleEnv) {
		e.after = func(*ruleEnv) { e.scope.now = func() time.Time { return claimTestNow.Add(-time.Second) } }
	}, 0},
	{"window edge (30 s)", func(e *ruleEnv) {
		e.after = func(*ruleEnv) { e.scope.now = func() time.Time { return claimTestNow.Add(claimCleanupWindow) } }
	}, 1},
	{"window passed", func(e *ruleEnv) {
		e.after = func(*ruleEnv) {
			e.scope.now = func() time.Time { return claimTestNow.Add(claimCleanupWindow + time.Millisecond) }
		}
	}, 0},
	{"removal of uncached adds off", func(e *ruleEnv) { e.req.RemoveUncached = false }, 0},
	{"in use (lease, pin or Play protection)", func(e *ruleEnv) {
		e.req.MayRemove = func(context.Context, string) bool { return false }
	}, 0},
	{"ack still queued (Play never waits)", func(e *ruleEnv) {
		e.pending = func(*ruleEnv) func() { return stallWriter(e.t, e.scope.w) }
	}, 1},
	{"ack still queued, then lost", func(e *ruleEnv) {
		e.pending = func(*ruleEnv) func() {
			entered, release := make(chan struct{}), make(chan struct{})
			n := 0
			e.scope.w.beforeWrite = func(context.Context) bool {
				n++
				if n == 1 {
					close(entered)
					<-release
				}
				return n != 2 // the ack
			}
			e.scope.w.write("test", `SELECT 1`)
			<-entered
			return func() { close(release) }
		}
	}, 0},
	{"ack still queued, Keep work", func(e *ruleEnv) {
		e.ctx = core.WithKeepAdd(e.ctx)
		e.pending = func(*ruleEnv) func() { return stallWriter(e.t, e.scope.w) }
	}, 1},
	{"ack still queued, Play carrying a Keep mark", func(e *ruleEnv) {
		e.ctx = core.WithExplicitPlay(core.WithKeepAdd(e.ctx))
		e.pending = func(*ruleEnv) func() { return stallWriter(e.t, e.scope.w) }
	}, 1},
}

// Play never waits for the claim: a removal decided while the ack is
// queued leaves only after it committed. Keep work alone waits a bounded
// time and then decides at once.
func TestRemovalRuleNeverWaitsOnPlay(t *testing.T) {
	old := keepClaimWait
	keepClaimWait = time.Hour
	t.Cleanup(func() { keepClaimWait = old })
	for _, tc := range []struct {
		name     string
		ctx      func(context.Context) context.Context
		keepWait bool
		atReturn int
	}{
		{"play", func(ctx context.Context) context.Context { return ctx }, false, 0},
		{"play carrying a Keep mark", func(ctx context.Context) context.Context { return core.WithExplicitPlay(core.WithKeepAdd(ctx)) }, false, 0},
		{"keep", core.WithKeepAdd, true, 1},
	} {
		for _, kind := range deletingKinds {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				total, atReturn := runRuleRowAt(t, kind, func(e *ruleEnv) {
					e.ctx = tc.ctx(e.ctx)
					e.keepWait = tc.keepWait
					e.pending = func(*ruleEnv) func() { return stallWriter(e.t, e.scope.w) }
				})
				if total != 1 || atReturn != tc.atReturn {
					t.Errorf("deletes %d (%d when the decision returned), want 1 (%d)", total, atReturn, tc.atReturn)
				}
			})
		}
	}
}

// The classes that can give created proof delete on the base row; the
// others never do.
var ruleClasses = []struct {
	kind    string
	deletes bool
}{
	{config.DebridRealDebrid, true},
	{config.DebridAllDebrid, true},
	{config.DebridTorBox, false},
	{config.DebridTorrin, true},
	{config.DebridDebridLink, false},
	{config.DebridOffcloud, false},
	{config.DebridPremiumize, false},
	{config.DebridDebridge, false},
	{"plugin:example", false},
}

func TestRemovalRule(t *testing.T) {
	for _, c := range ruleClasses {
		for _, row := range ruleRows {
			want := row.want
			if !c.deletes {
				want = 0
			}
			t.Run(c.kind+"/"+row.name, func(t *testing.T) {
				if got := runRuleRow(t, c.kind, row.change); got != want {
					t.Errorf("deletes %d, want %d", got, want)
				}
			})
		}
	}
}

// Reasons other than an uncached trial never delete, on any route.
func TestRemovalRuleReasons(t *testing.T) {
	for _, c := range ruleClasses {
		for _, tc := range []struct {
			name  string
			setup func(*ruleEnv)
		}{
			{"queued entry", func(e *ruleEnv) {
				e.route, e.reason = "trial", reasonQueuedTrial
				e.ans = claimAnswer{itemKind: itemQueued, altID: "T1", origin: originUnknown, proof: proofPartial}
				e.prove = false
			}},
			{"queued entry named created", func(e *ruleEnv) {
				e.route, e.reason = "trial", reasonUncachedTrial
				e.ans = claimAnswer{itemID: "T1", altID: "T1", itemKind: itemQueued, origin: originCreated, proof: proofStrong}
				e.prove = false
			}},
			{"blocked link", func(e *ruleEnv) { e.route, e.reason = "trial", reasonBlockedLink }},
			{"ready loser", func(e *ruleEnv) { e.route, e.reason = "trial", reasonReadyLoser }},
		} {
			t.Run(c.kind+"/"+tc.name, func(t *testing.T) {
				if got := runRuleRow(t, c.kind, tc.setup); got != 0 {
					t.Errorf("deletes %d, want 0", got)
				}
			})
		}
	}
}

// A strong creation proof written after the answer must
// commit before the delete: while it is queued the decision waits for it
// off Play's path, and a lost one keeps the item.
func TestRemovalRuleProofPending(t *testing.T) {
	for _, tc := range []struct {
		name           string
		stall, lose    bool
		want, atReturn int32
	}{
		{"proof committed", false, false, 1, 1},
		{"proof queued (Play never waits)", true, false, 1, 0},
		{"proof queued, then lost", true, true, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scope := claimTestScope(store.OpenTest(t), config.DebridRealDebrid, true)
			a := scope.begin()
			a.send(ctx)
			a.ack(claimAnswer{itemID: "T1", itemKind: itemTorrent})
			flushClaims(t, scope.w)
			release := func() {}
			if tc.stall {
				hold, entered := make(chan struct{}), make(chan struct{})
				scope.w.beforeWrite = func(ctx context.Context) bool {
					switch ctx.Value(claimOpKindKey{}) {
					case "hold":
						close(entered)
						<-hold
					case "prove":
						return !tc.lose
					}
					return true
				}
				scope.w.write("hold", `SELECT 1`)
				<-entered
				release = func() { close(hold) }
			}
			a.prove(originCreated, proofStrong, nil)
			if !tc.stall {
				flushClaims(t, scope.w)
			}
			var deletes atomic.Int32
			req := AcquireRequest{claims: scope, RemoveUncached: true}
			req.cleanupAdded(ctx, reasonUncachedTrial, true, "T1", func(context.Context, string) error { deletes.Add(1); return nil })
			atReturn := deletes.Load()
			release()
			scope.settle(nil, core.ErrNotCached)
			settleRemovals(t, scope)
			if got := deletes.Load(); got != tc.want || atReturn != tc.atReturn {
				t.Fatalf("deletes %d (%d at return), want %d (%d)", got, atReturn, tc.want, tc.atReturn)
			}
		})
	}
}

// Every condition of the rule is checked once more after the delete's own
// record committed, right before the call: an item that another Play,
// acquisition, lease or node took up while that record waited, or whose
// window passed meanwhile, is kept, and its row never asks a later start to
// delete it.
func TestRemovalRuleRechecksAfterRecord(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, e *recheckEnv)
		want   int32
	}{
		{"nothing changed", nil, 1},
		{"window passed", func(_ *testing.T, e *recheckEnv) { e.offset.Store(int64(claimCleanupWindow + time.Second)) }, 0},
		{"another acquisition of the hash started", func(_ *testing.T, e *recheckEnv) {
			e.p.mu.Lock()
			e.p.acquiring[testHash] = &hashOwner{p: e.p, hash: testHash, parallel: 1}
			e.p.mu.Unlock()
		}, 0},
		{"another Play took the item up", func(_ *testing.T, e *recheckEnv) {
			e.svc.playTrialsMu.Lock()
			e.svc.playTrials[leaseKey{e.scope.providerID, "T1"}] = &playTrial{}
			e.svc.playTrialsMu.Unlock()
		}, 0},
		{"a node leased it", func(_ *testing.T, e *recheckEnv) { e.leased.Store(true) }, 0},
		{"another node recorded the item", func(t *testing.T, e *recheckEnv) {
			e.otherClaim(t, "other-item", "T1", "0000000000000000000000000000000000000009")
		}, 0},
		{"another node added the hash again", func(t *testing.T, e *recheckEnv) {
			e.otherClaim(t, "other-hash", "", testHash)
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecheckEnv(t)
			var deletes atomic.Int32
			remove := func(ctx context.Context, _ string) error { return fakeDelete(ctx, &deletes) }
			if !e.req.cleanupAdded(e.ctx, reasonUncachedTrial, true, "T1", remove) || deletes.Load() != 0 {
				t.Fatalf("decision: deletes %d", deletes.Load())
			}
			e.a.settle("not-cached", "")
			close(e.hold) // the ack commits; the delete's record is written next
			<-e.recording
			if tc.change != nil {
				tc.change(t, e)
			}
			close(e.record)
			settleRemovals(t, e.scope)
			if got := deletes.Load(); got != tc.want {
				t.Fatalf("deletes %d, want %d", got, tc.want)
			}
			var state string
			if err := e.db.QueryRow(`SELECT remove_state FROM debrid_claims WHERE claim_id=?`, e.a.id).Scan(&state); err != nil {
				t.Fatal(err)
			}
			if tc.want == 0 && (state == removeDue || state == removeStarting) {
				t.Fatalf("kept item's row left as %q: a start could delete it", state)
			}
		})
	}
}

type recheckEnv struct {
	db        *sql.DB
	scope     *claimScope
	svc       *Service
	p         *accountPacer
	a         *claimAttempt
	req       AcquireRequest
	ctx       context.Context
	leased    atomic.Bool
	offset    atomic.Int64  // the clock, after claimTestNow
	stall     atomic.Value  // func(), run inside MayRemove once armed
	hold      chan struct{} // releases the claim's ack
	recording chan struct{} // closed when the delete's record is about to be written
	record    chan struct{} // releases that record
}

// newRecheckEnv is a Play's Real-Debrid uncached trial whose ack is still
// queued at the decision, so the removal waits for it off the caller.
func newRecheckEnv(t *testing.T) *recheckEnv {
	return newRecheckEnvKind(t, config.DebridRealDebrid, nil)
}

// newRecheckEnvKind is newRecheckEnv on another provider class; edit
// changes the scope before the add is sent.
func newRecheckEnvKind(t *testing.T, kind string, edit func(*claimScope)) *recheckEnv {
	t.Helper()
	e := &recheckEnv{db: store.OpenTest(t), hold: make(chan struct{}), recording: make(chan struct{}), record: make(chan struct{})}
	e.scope = claimTestScope(e.db, kind, true)
	if edit != nil {
		edit(e.scope)
	}
	e.scope.now = func() time.Time { return claimTestNow.Add(time.Duration(e.offset.Load())) }
	e.svc = &Service{cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
	e.scope.svc = e.svc
	e.p = &accountPacer{acquiring: map[string]*hashOwner{}}
	o := &hashOwner{p: e.p, hash: testHash, parallel: 1}
	e.p.acquiring[testHash] = o
	e.ctx = context.WithValue(core.WithExplicitPlay(t.Context()), hashOwnerKey{}, o)
	e.req = AcquireRequest{claims: e.scope, RemoveUncached: true, MayRemove: func(context.Context, string) bool {
		if f, _ := e.stall.Load().(func()); f != nil {
			f()
		}
		return !e.leased.Load()
	}}
	e.a = e.scope.begin()
	e.a.send(e.ctx)
	flushClaims(t, e.scope.w)
	entered := make(chan struct{})
	var once sync.Once
	e.scope.w.beforeWrite = func(ctx context.Context) bool {
		switch ctx.Value(claimOpKindKey{}) {
		case "hold":
			close(entered)
			<-e.hold
		case "removing":
			once.Do(func() { close(e.recording); <-e.record })
		}
		return true
	}
	e.scope.w.write("hold", `SELECT 1`)
	<-entered
	ans, prove := ruleAnswer(kind)
	e.a.ack(ans)
	if prove {
		e.a.prove(originCreated, proofPartial, map[string]string{"created_at": "x"})
	}
	// The acquisition ends; its owner leaves the hash.
	e.p.mu.Lock()
	delete(e.p.acquiring, testHash)
	e.p.mu.Unlock()
	return e
}

// otherClaim commits another node's claim naming item (a torrent) or hash.
func (e *recheckEnv) otherClaim(t *testing.T, id, item, hash string) {
	t.Helper()
	kind := ""
	if item != "" {
		kind = itemTorrent
	}
	e.claimRow(t, id, e.scope.accountFP, kind, item, hash, claimTestNow.Add(time.Second))
}

// claimRow commits another acquisition's claim on account, naming item of
// kind, or hash, sent at sent.
func (e *recheckEnv) claimRow(t *testing.T, id, account, kind, item, hash string, sent time.Time) {
	t.Helper()
	if _, err := e.db.Exec(`INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, node_id, install_id, purpose, state, sent_at, item_id, item_kind)
VALUES (?, ?, ?, ?, ?, 'two', ?, ?, ?, ?, ?, ?)`, id, e.scope.providerID, e.scope.kind, account, hash, claimTestInstall, purposeTrial, claimAcked, sent.UnixMilli(), item, kind); err != nil {
		t.Fatal(err)
	}
}

// In a cluster the delete never leaves inline: Play returns at once, and
// the claims other nodes committed are read off the caller, after the
// delete's own record. An item another node took up is kept, even with no
// lease yet.
func TestRemovalRuleReadsOtherNodesClaims(t *testing.T) {
	for _, other := range []bool{false, true} {
		db := store.OpenTest(t)
		hub := clusterbus.NewHub()
		scope := claimTestScope(db, config.DebridRealDebrid, true)
		scope.svc = clusterNodeSvc(t, db, hub.Node("a"), newFakeProvider("realdebrid", nil, nil), time.Now)
		p := &accountPacer{acquiring: map[string]*hashOwner{}}
		o := &hashOwner{p: p, hash: testHash, parallel: 1}
		p.acquiring[testHash] = o
		ctx := context.WithValue(core.WithExplicitPlay(t.Context()), hashOwnerKey{}, o)
		a := scope.begin()
		a.send(ctx)
		a.ack(claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofStrong})
		flushClaims(t, scope.w)
		if other {
			e := &recheckEnv{db: db, scope: scope}
			e.otherClaim(t, "other-item", "T1", "0000000000000000000000000000000000000009")
		}
		var deletes atomic.Int32
		req := AcquireRequest{claims: scope, RemoveUncached: true}
		if !req.cleanupAdded(ctx, reasonUncachedTrial, true, "T1", func(context.Context, string) error { deletes.Add(1); return nil }) {
			t.Fatal("Play was not told the item is handled")
		}
		if n := deletes.Load(); n != 0 {
			t.Fatalf("deleted %d inline in a cluster", n)
		}
		settleRemovals(t, scope)
		if want := map[bool]int32{false: 1, true: 0}[other]; deletes.Load() != want {
			t.Fatalf("another node's claim %v: deletes %d, want %d", other, deletes.Load(), want)
		}
	}
}

// The last check before the call waits for nothing: a Play that takes the
// item up, or a window that passes, while a read after the delete's own
// record is still out keeps the item.
func TestRemovalRuleLastCheckWaitsForNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		during func(t *testing.T, e *recheckEnv)
		want   int32
	}{
		{"nothing changed", nil, 1},
		{"a Play takes the item up during the lease read", func(t *testing.T, e *recheckEnv) {
			if !e.svc.reusePlayTrial(core.WithExplicitPlay(t.Context()), Payload{Provider: e.scope.providerID, TorrentID: "T1"}, false) {
				t.Fatal("Play refused the item")
			}
		}, 0},
		{"the window passes during the lease read", func(_ *testing.T, e *recheckEnv) {
			e.offset.Store(int64(claimCleanupWindow + time.Second))
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecheckEnv(t)
			var deletes atomic.Int32
			remove := func(ctx context.Context, _ string) error { return fakeDelete(ctx, &deletes) }
			e.req.cleanupAdded(e.ctx, reasonUncachedTrial, true, "T1", remove)
			e.a.settle("not-cached", "")
			close(e.hold)
			<-e.recording
			if tc.during != nil {
				var once sync.Once
				e.stall.Store(func() { once.Do(func() { tc.during(t, e) }) })
			}
			close(e.record)
			settleRemovals(t, e.scope)
			if got := deletes.Load(); got != tc.want {
				t.Fatalf("deletes %d, want %d", got, tc.want)
			}
		})
	}
}

// fakeDelete stands in for a provider's delete request: like call, it
// runs the removal rule's last check where the request would leave.
func fakeDelete(ctx context.Context, deletes *atomic.Int32) error {
	if err := guardRemove(ctx); err != nil {
		return err
	}
	deletes.Add(1)
	return nil
}

// Another acquisition's committed claim keeps the item when it names the
// same account and the same item (of the same kind), or the same account
// and the trial's hash, sent from the window before the trial's answer
// on. The hash is compared lowercase, as claims record it. Checked after
// the delete's own record, on every class the rule deletes on.
func TestRemovalRuleOtherClaims(t *testing.T) {
	other := strings.Repeat("cd", 20)
	cutoff := claimTestNow.Add(-claimCleanupWindow)
	for _, kind := range deletingKindsWithAllDebrid {
		for _, tc := range []struct {
			name  string
			upper bool // the trial's hash given in capitals
			claim func(t *testing.T, e *recheckEnv)
			want  int32
		}{
			{"no other claim", false, nil, 1},
			{"the same item under another hash", false, func(t *testing.T, e *recheckEnv) {
				e.claimRow(t, "o", e.scope.accountFP, itemTorrent, "T1", other, claimTestNow.Add(time.Second))
			}, 0},
			{"the same id as another kind of item", false, func(t *testing.T, e *recheckEnv) {
				e.claimRow(t, "o", e.scope.accountFP, itemQueued, "T1", other, claimTestNow.Add(time.Second))
			}, 1},
			{"the hash, no item yet", false, func(t *testing.T, e *recheckEnv) {
				e.claimRow(t, "o", e.scope.accountFP, "", "", testHash, claimTestNow.Add(time.Second))
			}, 0},
			{"the hash, the trial's hash given in capitals", true, func(t *testing.T, e *recheckEnv) {
				e.claimRow(t, "o", e.scope.accountFP, "", "", testHash, claimTestNow.Add(time.Second))
			}, 0},
			{"the same item, the trial's hash given in capitals", true, func(t *testing.T, e *recheckEnv) {
				e.claimRow(t, "o", e.scope.accountFP, itemTorrent, "T1", testHash, cutoff.Add(-time.Hour))
			}, 0},
			{"the hash, sent at the cutoff", false, func(t *testing.T, e *recheckEnv) {
				e.claimRow(t, "o", e.scope.accountFP, "", "", testHash, cutoff)
			}, 0},
			{"the hash, sent before the cutoff", false, func(t *testing.T, e *recheckEnv) {
				e.claimRow(t, "o", e.scope.accountFP, itemTorrent, "T0", testHash, cutoff.Add(-time.Millisecond))
			}, 1},
			{"another account's claim on the item and the hash", false, func(t *testing.T, e *recheckEnv) {
				e.claimRow(t, "o", "fp-other", itemTorrent, "T1", testHash, claimTestNow.Add(time.Second))
			}, 1},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				e := newRecheckEnvKind(t, kind, func(s *claimScope) {
					if tc.upper {
						s.hash = strings.ToUpper(testHash)
					}
				})
				var deletes atomic.Int32
				remove := func(ctx context.Context, _ string) error { return fakeDelete(ctx, &deletes) }
				e.req.cleanupAdded(e.ctx, reasonUncachedTrial, true, "T1", remove)
				e.a.settle("not-cached", "")
				close(e.hold)
				<-e.recording
				if tc.claim != nil {
					tc.claim(t, e)
				}
				close(e.record)
				settleRemovals(t, e.scope)
				if got := deletes.Load(); got != tc.want {
					t.Fatalf("deletes %d, want %d", got, tc.want)
				}
			})
		}
		t.Run(kind+"/unreadable", func(t *testing.T) {
			scope := claimTestScope(store.OpenTest(t), kind, true)
			a := takeupAttempt(t, scope, "T1")
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if !a.othersCommitted(ctx, "T1") {
				t.Fatal("an unreadable answer let the delete leave")
			}
		})
	}
}
