package debrid

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// A provider method value may only be passed straight to a routing helper.
// This includes the plugin bridge and the separate TorBox queue operation.
func TestProviderRemovalRouting(t *testing.T) {
	fs := token.NewFileSet()
	for _, dir := range []string{".", adaptersDir} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		checked, full := 0, 0
		for _, path := range files {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			checked++
			if fullRemovalScan(path) {
				full++
			}
			file, err := parser.ParseFile(fs, path, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			bad, _ := fileRemovalBypasses(fs, path, file)
			for _, b := range bad {
				t.Error(b)
			}
		}
		if checked == 0 || full == 0 {
			t.Fatalf("%d files checked in %s, %d with every rule", checked, dir, full)
		}
	}
}

const adaptersDir = "../plugins/adapters"

// fullRemovalScan says whether every removal rule applies to path: the
// debrid package and the debrid adapter files. The other plugin adapters
// get only the debrid plugin's wire path check.
func fullRemovalScan(path string) bool {
	if filepath.Dir(path) != filepath.Clean(adaptersDir) {
		return true
	}
	ok, _ := filepath.Match("debrid*.go", filepath.Base(path))
	return ok
}

// fileRemovalBypasses applies the rules that fit path's place.
func fileRemovalBypasses(fs *token.FileSet, path string, file *ast.File) (bad []string, routed int) {
	if fullRemovalScan(path) {
		return removalBypasses(fs, file)
	}
	ast.Inspect(file, func(n ast.Node) bool {
		if x, ok := n.(*ast.BasicLit); ok && x.Value == pluginRemovePath {
			bad = append(bad, fmt.Sprintf("%s: debrid plugin removal outside adapter", fs.Position(x.Pos())))
		}
		return true
	})
	return bad, 0
}

// pluginRemovePath is the debrid plugin's removal route, quoted as in source.
const pluginRemovePath = `"/ether/debrid/remove"`

// removalBypasses reports each provider removal in file that does not go
// through a routing helper, and counts the routed ones.
func removalBypasses(fs *token.FileSet, file *ast.File) (bad []string, routed int) {
	ast.PreorderStack(file, nil, func(n ast.Node, stack []ast.Node) bool {
		if len(stack) < 2 {
			return true
		}
		decl, _ := stack[1].(*ast.FuncDecl)
		name := ""
		if decl != nil {
			name = decl.Name.Name
		}
		if removalWireOperation(n, stack[len(stack)-1]) && name != "Remove" && name != "removeQueued" && name != "endpointClass" {
			bad = append(bad, fmt.Sprintf("%s: raw provider removal outside adapter", fs.Position(n.Pos())))
		}
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if x.Sel.Name != "Remove" && x.Sel.Name != "removeQueued" {
				return true
			}
			call, ok := stack[len(stack)-1].(*ast.CallExpr)
			// Provider.Remove and removeQueued take (ctx, id); 1-arg .Remove(k)
			// calls are local caches, os.Remove, or container/list operations.
			if ok && call.Fun == x && len(call.Args) == 1 {
				return true
			}
			if ok && len(call.Args) > 0 && call.Args[len(call.Args)-1] == x {
				if fn, ok := call.Fun.(*ast.SelectorExpr); ok && slices.Contains([]string{"cleanupAdded", "RemoveAdded", "removeTrial"}, fn.Sel.Name) {
					routed++
					return true
				}
				if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == "removeProviderItem" {
					routed++
					return true
				}
			}
			bad = append(bad, fmt.Sprintf("%s: removal outside gate", fs.Position(x.Pos())))
		case *ast.CallExpr:
			if fn, ok := x.Fun.(*ast.Ident); ok && fn.Name == "remove" && len(x.Args) == 2 {
				if name != "removeProviderItem" {
					bad = append(bad, fmt.Sprintf("%s: direct removal callback", fs.Position(x.Pos())))
				}
			}
		}
		return true
	})
	return bad, routed
}

// The guard passes every route and harmless lookalike, and catches a raw
// delete in each shape a provider sends.
func TestProviderRemovalRoutingFixtures(t *testing.T) {
	for _, tc := range []struct {
		name        string
		src         string
		bad, routed int
		file        string // default: a debrid package file
	}{
		{"routes", `
func (p *realDebrid) Remove(ctx context.Context, id string) error {
	return p.do(ctx, apiRequest{method: http.MethodDelete, path: "/torrents/delete/" + id}, nil)
}
func (p *allDebrid) Remove(ctx context.Context, id string) error {
	_, err := p.do(ctx, apiRequest{method: http.MethodPost, path: "/v4/magnet/delete", form: url.Values{"id": {id}}})
	return err
}
func (p *offcloud) Remove(ctx context.Context, id string) error {
	_, err := p.do(ctx, apiRequest{method: http.MethodPost, path: "/cloud/remove"}, nil)
	return err
}
func (p *torBox) Remove(ctx context.Context, id string) error {
	body, _ := json.Marshal(map[string]any{"torrent_id": id, "operation": "delete"})
	_, err := p.do(ctx, apiRequest{method: http.MethodPost, path: "/torrents/controltorrent", body: body})
	return err
}
func (p *torBox) removeQueued(ctx context.Context, id string) error {
	body, _ := json.Marshal(map[string]any{"queued_id": id, "operation": "delete"})
	_, err := p.do(ctx, apiRequest{method: http.MethodPost, path: "/queued/controlqueued", body: body})
	return err
}
func (p *pluginProvider) Remove(ctx context.Context, id string) error {
	return p.call(ctx, "remove", map[string]string{"torrentId": id}, nil)
}
func endpointClass(r apiRequest) string {
	switch {
	case r.path == "/v4/magnet/delete", r.method == http.MethodDelete:
		return "delete"
	}
	return ""
}
func acquire() {
	req.cleanupAdded(ctx, reason, added, id, p.Remove) // Real-Debrid
	req.cleanupAdded(ctx, reason, added, id, p.Remove) // AllDebrid
	req.cleanupAdded(ctx, reason, added, id, p.Remove) // Debrid-Link
	req.cleanupAdded(ctx, reason, added, id, p.Remove) // Offcloud
	req.cleanupAdded(ctx, reason, created, id, p.Remove) // TorBox
	req.cleanupAdded(ctx, reason, added, job.ID, p.Remove) // Torrin
	req.removeTrial(rctx, att, reasonQueuedTrial, qid, req.mayRemove, p.removeQueued)
	q.RemoveAdded(ctx, claim, out.TorrentID, p.Remove)
	removeProviderItem(ctx, nil, reasonReadyLoser, p.TorrentID, true, s.mayRemove(p.Provider), e.p.Remove)
	removeProviderItem(rctx, nil, reasonBlockedLink, torrentID, true, mayRemove, e.p.Remove)
}
func removeProviderItem(ctx context.Context, id string, remove func(context.Context, string) error) error {
	return remove(ctx, id)
}`, 0, 10, ""},
		{"provider delete", `func f() { e.p.Remove(ctx, id) }`, 1, 0, ""},
		{"queued delete", `func f() { p.removeQueued(ctx, id) }`, 1, 0, ""},
		{"method value kept", `func f() { del := p.Remove; _ = del }`, 1, 0, ""},
		{"callback called", `func f(remove func(context.Context, string) error) { remove(ctx, id) }`, 1, 0, ""},
		{"HTTP delete", `func f() { p.do(ctx, apiRequest{method: http.MethodDelete, path: "/torrents/delete/" + id}, nil) }`, 1, 0, ""},
		{"POST delete", `func f() { p.do(ctx, apiRequest{method: http.MethodPost, path: "/v4/magnet/delete"}) }`, 1, 0, ""},
		{"operation delete", `func f() { json.Marshal(map[string]any{"torrent_id": id, "operation": "delete"}) }`, 1, 0, ""},
		{"plugin delete", `func f() { p.call(ctx, "remove", nil, nil) }`, 1, 0, ""},
		{"lookalikes", `
func f() {
	os.Remove(path)
	l.Remove(e)
	cache.Remove(key)
	s.items.Remove(key)
	_ = map[string]int{"delete": 1}
	_ = map[string]string{"action": "delete"}
	_ = strings.Contains(s, "remove")
	log.Debug("remove", "id", id)
	fmt.Sprint("remove")
}`, 0, 0, ""},
		{"DELETE map key", `func f() { _ = map[string]int{"DELETE": 1} }`, 0, 0, ""},
		{"DELETE method value", `func f() { p.do(ctx, apiRequest{method: "DELETE", path: "/torrents/delete/" + id}, nil) }`, 1, 0, ""},
		{"plugin wire path", `func f() { p.mgr.Call(ctx, id, plugins.Request{Method: "POST", Path: "/ether/debrid/remove"}) }`, 1, 0, ""},
		{"plugin wire path elsewhere", `func f() { mgr.Call(ctx, id, plugins.Request{Method: "POST", Path: "/ether/debrid/remove"}) }`, 1, 0, "livetv.go"},
		{"debrid adapter file", `func f() { e.p.Remove(ctx, id) }`, 1, 0, "debrid_extra.go"},
		{"other adapter lookalikes", `
func f() {
	store.Remove(ctx, id)
	p.call(ctx, "remove", req)
	p.do(ctx, apiRequest{method: http.MethodDelete, path: "/recordings/" + id}, nil)
	_ = map[string]any{"operation": "delete"}
	remove(ctx, r.ID)
}`, 0, 0, "metadata_source.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := token.NewFileSet()
			path := "fixture.go"
			if tc.file != "" {
				path = filepath.Join(adaptersDir, tc.file)
			}
			file, err := parser.ParseFile(fs, path, "package fixture\n"+tc.src, 0)
			if err != nil {
				t.Fatal(err)
			}
			bad, routed := fileRemovalBypasses(fs, path, file)
			if len(bad) != tc.bad || routed != tc.routed {
				t.Errorf("bypasses %q, routed %d; want %d bypasses, %d routed", bad, routed, tc.bad, tc.routed)
			}
		})
	}
}

// Check both HTTP deletes and the adapters that delete by POST or RPC.
func removalWireOperation(n, parent ast.Node) bool {
	switch x := n.(type) {
	case *ast.SelectorExpr:
		return x.Sel.Name == "MethodDelete"
	case *ast.BasicLit:
		switch x.Value {
		case `"DELETE"`, `"/v4/magnet/delete"`, `"/cloud/remove"`, `"/queued/controlqueued"`, `"/torrents/controltorrent"`, pluginRemovePath:
			kv, ok := parent.(*ast.KeyValueExpr)
			return ok && kv.Value == x
		case `"delete"`:
			kv, ok := parent.(*ast.KeyValueExpr)
			if !ok || kv.Value != x {
				return false
			}
			key, ok := kv.Key.(*ast.BasicLit)
			return ok && key.Value == `"operation"`
		case `"remove"`:
			call, ok := parent.(*ast.CallExpr)
			if !ok || len(call.Args) < 2 || call.Args[1] != x {
				return false
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			return ok && sel.Sel.Name == "call"
		}
	}
	return false
}

func TestRemovalDecisions(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	for _, tc := range []struct {
		kind          string
		reason        claimReason
		origin, proof string
		today, shadow bool
		veto          string
	}{
		{config.DebridRealDebrid, reasonUncachedTrial, originCreated, proofStrong, true, true, ""},
		{config.DebridAllDebrid, reasonUncachedTrial, originCreated, proofPartial, false, false, ""},
		{config.DebridTorBox, reasonUncachedTrial, originCreated, proofPartial, false, false, ""},
		{config.DebridTorrin, reasonUncachedTrial, originCreated, proofStrong, true, true, ""},
		{config.DebridDebridLink, reasonUncachedTrial, originUnknown, proofNone, false, false, ""},
		{config.DebridOffcloud, reasonUncachedTrial, originUnknown, proofNone, false, false, ""},
		{"plugin:example", reasonUncachedTrial, originUnknown, proofNone, false, false, ""},
		{config.DebridTorBox, reasonQueuedTrial, originUnknown, proofPartial, false, false, ""},
		{config.DebridRealDebrid, reasonFailedTrial, originCreated, proofStrong, false, false, ""},
		{config.DebridRealDebrid, reasonBlockedLink, "", "", false, false, ""},
		{config.DebridRealDebrid, reasonReadyLoser, "", "", false, false, ""},
		{config.DebridRealDebrid, reasonUncachedTrial, originCreated, proofStrong, false, false, vetoConfig},
		{config.DebridTorBox, reasonQueuedTrial, originUnknown, proofPartial, false, false, vetoInUse},
		{config.DebridRealDebrid, reasonBlockedLink, "", "", false, false, vetoInUse},
	} {
		t.Run(tc.kind+"/"+string(tc.reason)+tc.veto, func(t *testing.T) {
			scope := claimTestScope(db, tc.kind, true)
			var a *claimAttempt
			if tc.origin != "" {
				a = scope.begin()
				a.send(ctx)
				ans := claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: tc.origin, proof: tc.proof}
				if strings.HasPrefix(tc.kind, "plugin:") {
					ans.itemKind = itemPlugin
				}
				if tc.reason == reasonQueuedTrial {
					ans.itemID, ans.altID, ans.itemKind = "", "T1", itemQueued
				}
				a.ack(ans)
				flushClaims(t, scope.w)
			}
			veto := tc.veto
			if veto == "" && !tc.today {
				veto = vetoRule // the rule keeps it after the existing checks
			}
			match := func(k ClaimShadowKey) bool {
				return k.Kind == shadowKind(tc.kind) && k.Reason == string(tc.reason) && k.Veto == veto && k.Would() == tc.shadow && (k.Today == todayRemoved) == tc.today
			}
			before := shadowCountWhere(match)
			calls := 0
			remove := func(context.Context, string) error { calls++; return nil }
			req := AcquireRequest{claims: scope, RemoveUncached: tc.veto != vetoConfig, MayRemove: func(context.Context, string) bool {
				if tc.veto == vetoConfig {
					t.Fatal("checked active use with removal disabled")
				}
				return tc.veto != vetoInUse
			}}
			switch tc.reason {
			case reasonReadyLoser, reasonBlockedLink:
				f := &fakeRD{}
				srv := httptest.NewServer(f.handler(t))
				defer srv.Close()
				svc := rdService(t, srv.URL)
				e := svc.active()[0]
				if tc.reason == reasonBlockedLink {
					svc.blockedFile(ctx, e, testHash, "T1", true, req.MayRemove)
				} else {
					(&playTrial{svc: svc, entry: e, p: Payload{Provider: "rd", TorrentID: "T1", InfoHash: testHash}}).finish(ctx, Payload{})
				}
				calls = len(f.deleted)
			case reasonQueuedTrial:
				req.removeTrial(ctx, a, tc.reason, "T1", req.mayRemove, remove)
			default:
				if strings.HasPrefix(tc.kind, "plugin:") {
					req.RemoveAdded(ctx, &AddClaim{a: a}, "T1", remove)
				} else {
					req.cleanupAdded(ctx, tc.reason, true, "T1", remove)
				}
			}
			if calls != boolInt(tc.today) || shadowCountWhere(match)-before != 1 {
				t.Errorf("deletes %d, want today %v, shadow %v; counts %v", calls, tc.today, tc.shadow, ClaimShadowCounts())
			}
			flushClaims(t, scope.w)
		})
	}
}

// Exercise all combinations of recorded add sequences, inline vetoes and
// subsequent trial dispositions. The request lists are from before routing;
// under the removal rule they lose only the deletes it no longer makes
// (ruleTrace), and a ready loser is never deleted.
func TestRemovalSequences(t *testing.T) {
	ctx := t.Context()
	for _, tc := range baseCases() {
		t.Run(tc.name, func(t *testing.T) {
			for _, enabled := range []bool{false, true} {
				for _, allowed := range []bool{false, true} {
					scope := claimTestScope(store.OpenTest(t), strings.Split(tc.name, "/")[0], true)
					log, _, acq, err := runBaseLog(t, tc, ctx, func(r *AcquireRequest) {
						r.claims = scope
						r.RemoveUncached = enabled
						r.MayRemove = func(context.Context, string) bool { return allowed }
					})
					scope.settle(acq, err)
					settleRemovals(t, scope)
					got := log.snapshot()
					want := ruleTrace(tc.requests, tc.ruleKeeps || !enabled || !allowed, true)
					if acq != nil && tc.name == config.DebridRealDebrid {
						var log requestLog
						srv := httptest.NewServer(log.wrap((&fakeRD{}).handler(t)))
						defer srv.Close()
						svc := rdService(t, srv.URL)
						e := svc.active()[0]
						p := Payload{Provider: "rd", TorrentID: acq.TorrentID, InfoHash: testHash}
						trial := playTrial{svc: svc, entry: e, p: p, reused: !allowed}
						var winner Payload
						if !enabled {
							winner = p
						}
						trial.finish(ctx, winner)
						got = append(got, log.snapshot()...)
					}
					if !slices.Equal(got, want) {
						t.Errorf("enabled %v allowed %v: %q, want %q", enabled, allowed, got, want)
					}
				}
			}
		})
	}
}

// Possible sharing discovered after the add keeps the item: the removal
// rule counts unknown or possible sharing as shared.
func TestRemovalSharedTrial(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	svc := &Service{cfg: removalOn, playTrials: map[leaseKey]*playTrial{}}
	scope := claimTestScope(db, config.DebridRealDebrid, true)
	scope.svc = svc
	svc.playTrials[leaseKey{scope.providerID, "T1"}] = &playTrial{reused: true}
	a := scope.begin()
	a.send(ctx)
	a.ack(claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofStrong})
	flushClaims(t, scope.w)
	key := ClaimShadowKey{Kind: scope.kind, Reason: string(reasonUncachedTrial), Why: "sharing possible", Committed: true, Veto: vetoRule, Today: todayKept}
	before := shadowCount(key)
	r := AcquireRequest{claims: scope, RemoveUncached: true}
	if r.cleanupAdded(ctx, reasonUncachedTrial, true, "T1", func(context.Context, string) error { t.Error("deleted"); return nil }) || shadowCount(key)-before != 1 {
		t.Fatal("expected a shared item retained")
	}
	flushClaims(t, scope.w)
}

func TestRemovalProofAtDecision(t *testing.T) {
	scope := claimTestScope(store.OpenTest(t), config.DebridRealDebrid, true)
	a := scope.begin()
	a.send(t.Context())
	a.ack(claimAnswer{itemID: "T1", itemKind: itemTorrent})
	flushClaims(t, scope.w)
	release := stallWriter(t, scope.w)
	a.prove(originCreated, proofStrong, nil)
	check := func(id string, age time.Duration, want bool) {
		t.Helper()
		scope.now = func() time.Time { return claimTestNow.Add(age) }
		snap := snapshotRemoval(t.Context(), a, reasonUncachedTrial, id)
		got, why := snap.key.Policy, snap.key.Why
		if !snap.key.Committed || got != want {
			t.Errorf("id %s age %v: %v (%s), want %v", id, age, got, why, want)
		}
	}
	check("T1", 0, false)
	release()
	flushClaims(t, scope.w)
	check("other", 0, false)
	check("T1", -time.Second, false)
	check("T1", 30*time.Second, true)
	check("T1", 30*time.Second+time.Nanosecond, false)
}

func TestRemovalReporting(t *testing.T) {
	ctx := t.Context()
	remove := func(context.Context, string) error { return nil }
	r := AcquireRequest{RemoveUncached: true}
	unknown := func(k ClaimShadowKey) bool { return k.Kind == "unknown" }
	before := shadowCountWhere(unknown)
	if r.cleanupAdded(ctx, reasonUncachedTrial, true, "T1", remove) || shadowCountWhere(unknown) != before {
		t.Error("unscoped cleanup should keep the item without reporting")
	}

	scope := claimTestScope(store.OpenTest(t), config.DebridRealDebrid, true)
	r.claims = scope
	a := scope.begin()
	a.send(ctx)
	a.ack(claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofStrong})
	flushClaims(t, scope.w)
	match := func(k ClaimShadowKey) bool {
		return k.Kind == scope.kind && k.Reason == string(reasonUncachedTrial) && k.Today == todayRemoved
	}
	before = shadowCountWhere(match)
	scope.w.onEnqueue = func() {
		if shadowCountWhere(match) != before {
			t.Error("reported before queuing the removal")
		}
	}
	if !r.cleanupAdded(ctx, reasonUncachedTrial, true, "T1", remove) || shadowCountWhere(match) != before+1 {
		t.Error("missing removal report")
	}
	scope.w.onEnqueue = nil
	flushClaims(t, scope.w)
}

// A lost ack leaves the row uncommitted, not the creation unproven: a
// provider that never sends a later proof is still a proven trial whose row
// did not commit. Only a proof write that did not commit keeps it.
func TestRemovalLostAck(t *testing.T) {
	for _, tc := range []struct {
		kind, origin, proof string
		prove               bool
		why                 string
	}{
		{config.DebridRealDebrid, originCreated, proofStrong, false, "proven trial"},
		{config.DebridAllDebrid, originCreated, proofPartial, false, "proof not strong"},
		{config.DebridTorBox, originUnknown, proofNone, true, "creation not committed"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			scope := claimTestScope(store.OpenTest(t), tc.kind, true)
			writes := 0
			scope.w.beforeWrite = func(context.Context) bool { writes++; return writes != 2 } // the ack
			a := scope.begin()
			a.send(t.Context())
			a.ack(claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: tc.origin, proof: tc.proof})
			if tc.prove {
				a.prove(originCreated, proofPartial, nil)
			}
			flushClaims(t, scope.w)
			snap := snapshotRemoval(t.Context(), a, reasonUncachedTrial, "T1")
			if !snap.known || snap.key.Committed || snap.key.Why != tc.why || snap.key.Policy != (tc.why == "proven trial") {
				t.Errorf("snapshot %+v known %v, want %q and not committed", snap.key, snap.known, tc.why)
			}
		})
	}
}

// Creation counts as committed only once the latest proof write ran on a
// saved, sound row.
func TestRemovalProofWrite(t *testing.T) {
	for _, tc := range []struct {
		name      string
		drop      int // the statement that is lost: 1 the insert, 3 the proof
		why       string
		committed bool
	}{
		{"written", 0, "proof not strong", true},
		{"proof dropped", 3, "creation not committed", true},
		{"row never saved", 1, "creation not committed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := claimTestScope(store.OpenTest(t), config.DebridTorBox, true)
			writes := 0
			scope.w.beforeWrite = func(context.Context) bool { writes++; return writes != tc.drop }
			a := scope.begin()
			a.send(t.Context())
			a.ack(claimAnswer{itemID: "T1", itemKind: itemTorrent})
			a.prove(originCreated, proofPartial, nil)
			flushClaims(t, scope.w)
			snap := snapshotRemoval(t.Context(), a, reasonUncachedTrial, "T1")
			if snap.key.Why != tc.why || snap.key.Committed != tc.committed {
				t.Errorf("snapshot %+v, want %q committed %v", snap.key, tc.why, tc.committed)
			}
		})
	}

	// The callback of an earlier proof says nothing about a later one.
	t.Run("stale callback", func(t *testing.T) {
		scope := claimTestScope(store.OpenTest(t), config.DebridTorBox, true)
		a := scope.begin()
		a.send(t.Context())
		a.ack(claimAnswer{itemID: "T1", itemKind: itemTorrent})
		flushClaims(t, scope.w)
		entered, proceed := make(chan struct{}), make(chan bool)
		var steps atomic.Int32
		scope.w.beforeWrite = func(context.Context) bool {
			if steps.Add(1) > 2 {
				return true
			}
			entered <- struct{}{}
			return <-proceed
		}
		check := func(want string) {
			t.Helper()
			if snap := snapshotRemoval(t.Context(), a, reasonUncachedTrial, "T1"); snap.key.Why != want {
				t.Errorf("snapshot %+v, want %q", snap.key, want)
			}
		}
		a.prove(originCreated, proofPartial, nil)
		a.prove(originCreated, proofPartial, nil)
		<-entered
		proceed <- true // the first proof is written and heard
		<-entered       // the second is about to run
		check("creation not committed")
		proceed <- true
		flushClaims(t, scope.w)
		check("proof not strong")
	})
}

// countingCtx counts lookups of the hash owner, which only the sharing
// sample makes.
type countingCtx struct {
	context.Context
	n *int
}

func (c countingCtx) Value(key any) any {
	if _, ok := key.(hashOwnerKey); ok {
		*c.n++
	}
	return c.Context.Value(key)
}

// Sharing is sampled exactly where the gate reads it: also while the ack is
// still queued, and never after an earlier check already decided.
func TestRemovalSharingSample(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	claim := func(t *testing.T, kind, install string, ans claimAnswer) (*claimScope, *claimAttempt) {
		scope := claimTestScope(db, kind, true)
		scope.installID = install
		a := scope.begin()
		a.send(ctx)
		a.ack(ans)
		flushClaims(t, scope.w)
		return scope, a
	}
	created := claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofStrong}

	t.Run("pending ack", func(t *testing.T) {
		scope := claimTestScope(db, config.DebridRealDebrid, true)
		svc := &Service{cfg: removalOn, playTrials: map[leaseKey]*playTrial{{scope.providerID, "T1"}: {reused: true}}}
		scope.svc = svc
		a := scope.begin()
		a.send(ctx)
		flushClaims(t, scope.w)
		release := stallWriter(t, scope.w)
		a.ack(created)
		snap := snapshotRemoval(ctx, a, reasonUncachedTrial, "T1")
		release()
		flushClaims(t, scope.w)
		if snap.known || snap.key.Policy || snap.key.Why != "sharing possible" {
			t.Errorf("snapshot %+v known %v, want sharing possible while the ack is queued", snap.key, snap.known)
		}
	})

	for _, tc := range []struct {
		name    string
		reason  claimReason
		kind    string
		install string
		ans     claimAnswer
		id      string
		sampled int
	}{
		{"proven trial", reasonUncachedTrial, config.DebridRealDebrid, claimTestInstall, created, "T1", 1},
		{"failed trial", reasonFailedTrial, config.DebridRealDebrid, claimTestInstall, created, "T1", 0},
		{"ready loser", reasonReadyLoser, config.DebridRealDebrid, claimTestInstall, created, "T1", 0},
		{"other installation", reasonUncachedTrial, config.DebridRealDebrid, "", created, "T1", 0},
		{"queued", reasonUncachedTrial, config.DebridTorBox, claimTestInstall, claimAnswer{itemID: "T1", altID: "T1", itemKind: itemQueued, origin: originCreated}, "T1", 0},
		{"not created", reasonUncachedTrial, config.DebridDebridLink, claimTestInstall, claimAnswer{itemID: "T1", itemKind: itemTorrent}, "T1", 0},
		{"different item", reasonUncachedTrial, config.DebridRealDebrid, claimTestInstall, created, "T2", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, a := claim(t, tc.kind, tc.install, tc.ans)
			n := 0
			snapshotRemoval(countingCtx{ctx, &n}, a, tc.reason, tc.id)
			if n != tc.sampled {
				t.Errorf("sharing sampled %d times, want %d", n, tc.sampled)
			}
		})
	}
	t.Run("no claim", func(t *testing.T) {
		n := 0
		snapshotRemoval(countingCtx{ctx, &n}, nil, reasonUncachedTrial, "T1")
		if n != 0 {
			t.Errorf("sharing sampled %d times without a claim", n)
		}
	})
	// A nil attempt also fails the installation and origin checks. This
	// state is not reachable through the attempt's methods (only an ack sets
	// the origin); it leaves the claimed check as the only one that fails.
	t.Run("not acked", func(t *testing.T) {
		_, a := claim(t, config.DebridRealDebrid, claimTestInstall, created)
		a.mu.Lock()
		a.state = claimSent
		a.mu.Unlock()
		n := 0
		snapshotRemoval(countingCtx{ctx, &n}, a, reasonUncachedTrial, "T1")
		if n != 0 {
			t.Errorf("sharing sampled %d times without an acked claim", n)
		}
	})
}
