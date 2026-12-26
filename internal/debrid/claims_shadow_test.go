package debrid

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func shadowCount(k ClaimShadowKey) uint64 {
	for _, c := range ClaimShadowCounts() {
		if c.ClaimShadowKey == k {
			return c.Count
		}
	}
	return 0
}

func shadowCountWhere(match func(ClaimShadowKey) bool) uint64 {
	var n uint64
	for _, c := range ClaimShadowCounts() {
		if match(c.ClaimShadowKey) {
			n += c.Count
		}
	}
	return n
}

// waitShadow waits for the writer to run everything queued, so a removal
// pending on its claim's ack has been counted.
func waitShadow(t *testing.T, w *claimWriter) {
	t.Helper()
	flushClaims(t, w)
}

func TestGateWouldRemove(t *testing.T) {
	proven := claimFacts{claimed: true, origin: originCreated, proof: proofStrong, ownInstall: true, withinWindow: true}
	queued := claimFacts{claimed: true, queued: true, origin: originUnknown, proof: proofPartial, ownInstall: true, withinWindow: true}
	with := func(f claimFacts, edit func(*claimFacts)) claimFacts { edit(&f); return f }
	for _, tc := range []struct {
		reason claimReason
		facts  claimFacts
		want   bool
		why    string
	}{
		{reasonUncachedTrial, proven, true, "proven trial"},
		{reasonUncachedTrial, with(proven, func(f *claimFacts) { f.mismatch = true }), false, "different item"},
		{reasonUncachedTrial, with(proven, func(f *claimFacts) { f.proofPending = true }), false, "creation not committed"},
		{reasonQueuedTrial, queued, false, "queued entry unmeasured"},
		{reasonQueuedTrial, with(queued, func(f *claimFacts) { f.origin, f.proof = originCreated, proofStrong }), false, "queued entry unmeasured"},
		{reasonUncachedTrial, with(proven, func(f *claimFacts) { f.queued = true }), false, "queued entry unmeasured"},
		{reasonFailedTrial, proven, false, "reason keeps"},
		{reasonBlockedLink, proven, false, "reason keeps"},
		{reasonReadyLoser, proven, false, "reason keeps"},
		{reasonUncachedTrial, claimFacts{}, false, "no claim"},
		{reasonUncachedTrial, with(proven, func(f *claimFacts) { f.ownInstall = false }), false, "other installation"},
		{reasonUncachedTrial, with(proven, func(f *claimFacts) { f.origin = originReconciled }), false, "not created"},
		{reasonUncachedTrial, with(proven, func(f *claimFacts) { f.origin = originUnknown }), false, "not created"},
		{reasonUncachedTrial, with(proven, func(f *claimFacts) { f.withinWindow = false }), false, "window passed"},
		{reasonUncachedTrial, with(proven, func(f *claimFacts) { f.proof = proofPartial }), false, "proof not strong"},
	} {
		if got, why := gateWouldRemove(tc.reason, tc.facts); got != tc.want || why != tc.why {
			t.Errorf("%s %+v: %v %q, want %v %q", tc.reason, tc.facts, got, why, tc.want, tc.why)
		}
	}
}

// The partial evidence used by the removal shadow stays partial in
// the record. Of the providers in claimCases only Real-Debrid records
// strong creation evidence.
func TestOnlyStrongCreationProofQualifies(t *testing.T) {
	for _, tc := range claimCases() {
		if strong := tc.origin == originCreated && tc.proof == proofStrong; strong != (tc.kind == config.DebridRealDebrid) {
			t.Errorf("%s records %s/%s", tc.kind, tc.origin, tc.proof)
		}
	}
	// Over every answer the rules can see, TorBox's created_at and
	// AllDebrid's list read never prove creation strongly.
	answered := claimTestNow
	for ms := -60_000; ms <= 60_000; ms += 250 {
		at := answered.Add(time.Duration(ms) * time.Millisecond).UTC().Format(time.RFC3339Nano)
		for _, held := range []bool{false, true} {
			if origin, proof, _ := (&tbTorrent{CreatedAt: at}).createdProof(answered, held); origin == originCreated && proof == proofStrong {
				t.Fatalf("torbox created_at %s held %v proves creation strongly", at, held)
			}
		}
	}
	for _, added := range []bool{false, true} {
		for _, baseline := range []time.Time{{}, answered} {
			for _, failed := range [][]string{nil, {"9"}} {
				if a := adClaimAnswer("9", added, baseline, failed); a.origin == originCreated && a.proof == proofStrong {
					t.Fatalf("alldebrid added %v baseline %v failed %v proves creation strongly", added, baseline, failed)
				}
			}
		}
	}
}

func TestClaimShadowKeyAnswers(t *testing.T) {
	k := ClaimShadowKey{Policy: true, Committed: false, Today: todayRemoved}
	if k.Would() || !k.WouldIfCommitted() || !k.Differs() {
		t.Fatalf("uncommitted proven removal: %+v", k)
	}
	k.Committed = true
	if !k.Would() || k.Differs() {
		t.Fatalf("committed proven removal: %+v", k)
	}
	k.Veto, k.Today = vetoInUse, todayKept
	if k.Would() || k.WouldIfCommitted() || k.Differs() {
		t.Fatalf("vetoed: %+v", k)
	}
	if !(ClaimShadowKey{Today: todayFailed}).Differs() {
		t.Fatal("a failed delete today is a removal the gate would not try")
	}
}

// A Real-Debrid uncached trial on Play. With the ack row written by the
// decision the gate removes it at once. With the writer stuck the decision
// never waits: the removal is deferred, leaves once the ack committed, and
// is counted then. With the ack lost, before or after the decision, the
// row never committed and the rule keeps the item.
func TestClaimShadowAtRemoval(t *testing.T) {
	// lost: the ack was dropped before the decision; lost-pending: the ack
	// was still queued at the decision and is dropped afterwards.
	for _, tc := range []string{"committed", "late", "lost", "lost-pending"} {
		t.Run(tc, func(t *testing.T) {
			db := store.OpenTest(t)
			f := &fakeRD{cached: false}
			scope := claimTestScope(db, config.DebridRealDebrid, true)
			base := f.handler(t)
			first := true
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if (tc == "committed" || tc == "lost") && first && strings.HasPrefix(r.URL.Path, "/torrents/info/") {
					first = false
					flushClaims(t, scope.w) // the ack's fate is settled before the item is looked at
				}
				base.ServeHTTP(w, r)
			}))
			defer srv.Close()
			var release func()
			switch tc {
			case "late":
				release = stallWriter(t, scope.w)
			case "lost":
				writes := 0
				scope.w.beforeWrite = func(context.Context) bool { writes++; return writes != 2 }
			case "lost-pending":
				held := make(chan struct{})
				writes := 0
				scope.w.beforeWrite = func(context.Context) bool {
					writes++
					if writes == 2 {
						<-held
					}
					return writes != 2
				}
				release = func() { close(held) }
			}
			// A lost ack is a proven trial whose row did not commit.
			removes := tc == "committed" || tc == "late"
			key := ClaimShadowKey{Kind: config.DebridRealDebrid, Reason: string(reasonUncachedTrial), Policy: true, Why: "proven trial",
				Committed: removes, Today: todayRemoved}
			if !removes {
				key.Veto, key.Today = vetoRule, todayKept
			}
			before := shadowCount(key)
			pending := removalShadow.pending.Load()
			req := acquireReq(true)
			req.claims = scope
			req.RemoveUncached = true
			if _, err := newRealDebrid(testKey, fastOpts(srv.URL)).Acquire(context.Background(), req); !errors.Is(err, core.ErrNotCached) {
				t.Fatalf("acquire: %v", err)
			}
			if want := boolInt(tc == "committed"); len(f.deleted) != want {
				t.Fatalf("deleted %v at the decision, want %d", f.deleted, want)
			}
			if release != nil {
				if got := shadowCount(key) - before; got != 0 {
					t.Fatalf("counted %d before the ack ran", got)
				}
				release()
			}
			scope.settle(nil, core.ErrNotCached)
			settleRemovals(t, scope)
			waitShadow(t, scope.w)
			if want := boolInt(removes); len(f.deleted) != want {
				t.Fatalf("deleted %v, want %d", f.deleted, want)
			}
			if got := shadowCount(key) - before; got != 1 || removalShadow.pending.Load() != pending {
				t.Fatalf("shadow %+v counted %d, pending %d, all %v", key, got, removalShadow.pending.Load()-pending, ClaimShadowCounts())
			}
		})
	}
}

// Today's vetoes are reported apart from the policy: removal switched off,
// and an item a node streams from.
func TestClaimShadowVetoes(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*AcquireRequest)
		veto string
	}{
		{"config", func(r *AcquireRequest) { r.RemoveUncached = false }, vetoConfig},
		{"in-use", func(r *AcquireRequest) {
			r.RemoveUncached = true
			r.MayRemove = func(context.Context, string) bool { return false }
		}, vetoInUse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			f := &fakeRD{cached: false}
			srv := httptest.NewServer(f.handler(t))
			defer srv.Close()
			scope := claimTestScope(db, config.DebridRealDebrid, true)
			match := func(k ClaimShadowKey) bool {
				return k.Kind == config.DebridRealDebrid && k.Reason == string(reasonUncachedTrial) && k.Policy && k.Veto == tc.veto && k.Today == todayKept
			}
			before := shadowCountWhere(match)
			req := acquireReq(true)
			req.claims = scope
			tc.edit(&req)
			if _, err := newRealDebrid(testKey, fastOpts(srv.URL)).Acquire(context.Background(), req); err == nil {
				t.Fatal("acquire of an uncached torrent succeeded")
			}
			if len(f.deleted) != 0 {
				t.Fatalf("deleted %v despite the veto", f.deleted)
			}
			waitShadow(t, scope.w)
			if got := shadowCountWhere(match) - before; got != 1 {
				t.Fatalf("shadow counted %d, all %v", got, ClaimShadowCounts())
			}
		})
	}
}

// A TorBox queued answer to a cached-only add is claimed by its queued id.
// That the id is the add's own is not measured, so the rule keeps it. The
// decision follows the ack at once, so at the decision the ack is never
// committed: it counts as not committed and, once the ack lands, late.
func TestTorBoxQueuedClaim(t *testing.T) {
	db := store.OpenTest(t)
	scope := claimTestScope(db, config.DebridTorBox, true)
	release := stallWriter(t, scope.w)
	key := ClaimShadowKey{Kind: config.DebridTorBox, Reason: string(reasonQueuedTrial), Policy: false, Why: "queued entry unmeasured",
		Committed: false, Late: true, Veto: vetoRule, Today: todayKept}
	before := shadowCount(key)
	tc := baseCase{handler: func(*testing.T) http.Handler { return tbQueuedHandler() },
		provider: func(b string) Provider { return newTorBox(testKey, fastOpts(b)) }, req: func() AcquireRequest { return acquireReq(true) }}
	lines, _, err := runBase(t, tc, context.Background(), func(r *AcquireRequest) { r.claims, r.RemoveUncached = scope, true })
	if !errors.Is(err, core.ErrNotCached) || len(lines) != 1 {
		t.Fatalf("acquire: %v, requests %v", err, lines)
	}
	if got := shadowCount(key) - before; got != 0 {
		t.Fatalf("counted %d before the ack ran", got)
	}
	release()
	waitShadow(t, scope.w)
	if got := shadowCount(key) - before; got != 1 {
		t.Fatalf("shadow counted %d, all %v", got, ClaimShadowCounts())
	}
	rows := readClaims(t, db)
	if len(rows) != 1 || rows[0].itemKind != itemQueued || rows[0].altID != "456" || rows[0].itemID != "" ||
		rows[0].origin != originUnknown || rows[0].proof != proofPartial || rows[0].removedBy != "" {
		t.Fatalf("claims %+v", rows)
	}
}

func rdService(t *testing.T, srvURL string) *Service {
	t.Helper()
	cfg := config.Debrid{CachedOnly: true, RemoveUncached: true, Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: testKey, Enabled: true}}}
	svc := NewService(cfg, Options{DB: store.OpenTest(t), Now: func() time.Time { return claimTestNow }, NewProvider: func(_ config.DebridProvider, o ProviderOptions) (Provider, error) {
		fast := fastOpts(srvURL)
		o.BaseURL, o.PollInterval, o.ReadyPolls, o.RealDebridAddSpacing = fast.BaseURL, fast.PollInterval, fast.ReadyPolls, fast.RealDebridAddSpacing
		return newRealDebrid(testKey, o), nil
	}})
	t.Cleanup(svc.Close)
	return svc
}

// The removal sites outside a provider's Acquire report what they did,
// with the veto: a blocked link, and a ready Play trial that lost. Neither
// is an uncached trial, so the rule keeps both after the existing checks.
func TestClaimShadowServiceSites(t *testing.T) {
	f := &fakeRD{cached: true}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	svc := rdService(t, srv.URL)
	e := svc.active()[0]
	key := func(reason claimReason, veto, today string) ClaimShadowKey {
		return ClaimShadowKey{Kind: config.DebridRealDebrid, Reason: string(reason), Why: "reason keeps", Veto: veto, Today: today}
	}
	count := func(k ClaimShadowKey) func() uint64 {
		before := shadowCount(k)
		return func() uint64 { return shadowCount(k) - before }
	}

	removedBlocked := count(key(reasonBlockedLink, vetoRule, todayKept))
	svc.blockedFile(context.Background(), e, testHash, "T1", true, nil)
	inUseBlocked := count(key(reasonBlockedLink, vetoInUse, todayKept))
	svc.blockedFile(context.Background(), e, testHash, "T2", true, func(context.Context, string) bool { return false })
	if removedBlocked() != 1 || inUseBlocked() != 1 {
		t.Fatalf("blocked link: removed %d, in use %d, all %v", removedBlocked(), inUseBlocked(), ClaimShadowCounts())
	}

	removedLoser := count(key(reasonReadyLoser, vetoRule, todayKept))
	(&playTrial{svc: svc, entry: e, p: Payload{Provider: "rd", TorrentID: "T1", InfoHash: testHash}}).finish(context.Background(), Payload{Provider: "rd", TorrentID: "W"})
	// A trial reused by another Play is no loser: nothing is counted.
	reused := &playTrial{svc: svc, entry: e, p: Payload{Provider: "rd", TorrentID: "T3", InfoHash: testHash}, reused: true}
	keptLoser := count(key(reasonReadyLoser, vetoInUse, todayKept))
	reused.finish(context.Background(), Payload{Provider: "rd", TorrentID: "W"})
	if removedLoser() != 1 || keptLoser() != 0 || len(f.deleted) != 0 {
		t.Fatalf("ready loser: removed %d, kept %d, all %v", removedLoser(), keptLoser(), ClaimShadowCounts())
	}
}

// The hourly summary logs at Info only when a difference appears for the
// first time; a known difference that keeps occurring stays at Debug.
func TestClaimShadowSummaryLevel(t *testing.T) {
	r := &removalRecorder{counts: map[ClaimShadowKey]uint64{}, quiet: map[ClaimShadowKey]time.Time{}, lines: make(chan ClaimShadowCount, 64)}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	differs := ClaimShadowKey{Kind: config.DebridRealDebrid, Reason: string(reasonFailedTrial), Why: "reason keeps", Today: todayRemoved}
	level := func(last map[ClaimShadowKey]uint64) (string, map[ClaimShadowKey]uint64) {
		buf.Reset()
		cur := r.summarize(context.Background(), log, last)
		return buf.String(), cur
	}
	r.note(differs)
	out, last := level(nil)
	if !strings.Contains(out, "level=INFO") || !strings.Contains(out, "would_if_committed=") || !strings.Contains(out, "claims_dropped=") {
		t.Fatalf("first difference: %s", out)
	}
	r.note(differs)
	if out, _ = level(last); !strings.Contains(out, "level=DEBUG") {
		t.Fatalf("known difference: %s", out)
	}
}

// A plugin add of an item the acquisition already named is recorded after
// the answer; a plugin's answer proves nothing about who made the item, so
// the rule keeps it and no removal lands on the row.
func TestPluginNamedAddRemovalRecorded(t *testing.T) {
	db := store.OpenTest(t)
	scope := claimTestScope(db, "plugin:demo", true)
	req := AcquireRequest{claims: scope, RemoveUncached: true, TorrentID: "P0"}
	c := req.ClaimAnswered(askCtx(), nil, "P1", true, nil)
	if c == nil {
		t.Fatal("the named add was not recorded")
	}
	match := func(k ClaimShadowKey) bool {
		return k.Kind == "plugin" && k.Reason == string(reasonUncachedTrial) && !k.Policy && k.Why == "not created" && k.Veto == vetoRule && k.Today == todayKept
	}
	before := shadowCountWhere(match)
	remove := func(context.Context, string) error { return nil }
	if req.RemoveAdded(context.Background(), c, "P1", remove) {
		t.Fatal("removed")
	}
	flushClaims(t, scope.w)
	rows := readClaims(t, db)
	if len(rows) != 1 || rows[0].itemID != "P1" || rows[0].removedBy != "" {
		t.Fatalf("claims %+v", rows)
	}
	if got := shadowCountWhere(match) - before; got != 1 {
		t.Fatalf("shadow counted %d, all %v", got, ClaimShadowCounts())
	}
}
