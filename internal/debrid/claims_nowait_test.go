package debrid

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"modernc.org/sqlite"
)

// The record never delays or refuses an add. With the claims writer stuck
// on an earlier statement or the claims table failing, every base case on
// every lane sends exactly the requests recorded on the code before claims
// and ends with the same torrent and error, and it finishes while the
// writer is still stuck. Each add sent leaves one row once the writer runs again.
func TestClaimsNeverDelayOrRefuseAdds(t *testing.T) {
	golden := laneGolden(t)
	for _, tc := range baseCases() {
		kind, _, _ := strings.Cut(tc.name, "/")
		for _, ln := range claimLanes() {
			want, ok := golden[tc.name+"@"+ln.name]
			if !ok {
				t.Fatalf("%s@%s: no recorded sequence", tc.name, ln.name)
			}
			adds := 0
			for _, line := range want.Requests {
				if isAddRequest(line) {
					adds++
				}
			}
			for _, dbState := range []string{"ok", "stuck", "failing"} {
				t.Run(tc.name+"@"+ln.name+"/"+dbState, func(t *testing.T) {
					untracked := claimsUntracked.Load()
					db := store.OpenTest(t)
					scope := claimTestScope(db, kind, true)
					var release func()
					switch dbState {
					case "stuck":
						release = stallWriter(t, scope.w)
					case "failing":
						if _, err := db.Exec(`DROP TABLE debrid_claims`); err != nil {
							t.Fatal(err)
						}
					}
					ctx, cancel := context.WithTimeout(ln.ctx(), 30*time.Second) // a hang guard only
					defer cancel()
					var parked func() string
					if release != nil {
						// While the writer is stuck, no goroutine may ever be
						// parked inside a claim hook: a hook that waits for its
						// row, for any time, is seen parked there.
						parked = watchClaimHooks()
						defer parked()
					}
					log, _, acq, err := runBaseLog(t, tc, ctx, func(r *AcquireRequest) { r.claims = scope })
					// A committed claim may have started or completed cleanup
					// when Acquire returns. Check the full trace after it settles.
					got := log.snapshot()
					if parked != nil {
						if where := parked(); where != "" {
							t.Fatalf("an add waited in a claim hook with the writer stuck:\n%s", where)
						}
					}
					if ctx.Err() != nil {
						t.Fatal("the acquisition ran until its hang guard ended it")
					}
					scope.settle(acq, err)
					torrent := ""
					if acq != nil {
						torrent = acq.TorrentID
					}
					before := ruleTrace(want.Requests, tc.ruleKeeps, false)
					traceOK := slices.Equal(got, before)
					if dbState == "ok" && len(got) > len(before) {
						after := ruleTrace(want.Requests, tc.ruleKeeps, true)
						traceOK = len(got) <= len(after) && slices.Equal(got, after[:len(got)])
					}
					if !traceOK || errText(err) != want.Err || torrent != want.Torrent {
						t.Fatalf("requests %q (%v, torrent %q)\nbefore claims %q (%s, torrent %q)", got, err, torrent, before, want.Err, want.Torrent)
					}
					if claimsUntracked.Load() != untracked {
						t.Error("an add reached call() without a claim")
					}
					if release != nil {
						// Finished with the writer still stuck: nothing waited for it.
						if n := countClaims(t, db); n != 0 {
							t.Fatalf("%d rows written while the writer was stuck", n)
						}
						release()
					}
					settleRemovals(t, scope)
					if final, rule := log.snapshot(), ruleTrace(want.Requests, tc.ruleKeeps, dbState != "failing"); !slices.Equal(final, rule) {
						t.Fatalf("requests once the claim is known %q, want %q", final, rule)
					}
					if dbState == "failing" {
						return
					}
					flushClaims(t, scope.w)
					if n := countClaims(t, db); n != adds {
						t.Fatalf("%d claims for %d adds: %+v", n, adds, readClaims(t, db))
					}
				})
			}
		}
	}
}

func countClaims(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM debrid_claims`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// An add never waits for room in the writer's queue. With the writer stuck
// and its queue full, an acquisition through the service sends the requests
// recorded on the code before claims; the add's row is dropped and counted,
// and the add has no claim at all: its item is a leftover no later rule
// could remove on the strength of a claim.
func TestClaimQueueFullDelaysNoAdd(t *testing.T) {
	raw, err := os.ReadFile("testdata/claims_sweep.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden map[string]sweepResult
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	for _, c := range sweepCases() {
		if c.ids != "none" {
			continue
		}
		t.Run(c.name(), func(t *testing.T) {
			var release func()
			dropped := claimDrops.get("insert")
			env, got := runSweepCase(t, c, nil, func(env *sweepEnv) {
				release = stallWriter(t, env.svc.claims)
				for range claimQueueLimit {
					if !env.svc.claims.enqueue(claimOp{kind: "fill"}) {
						t.Fatal("queue full too early")
					}
				}
			})
			want := golden[c.name()]
			if !slices.Equal(got.Requests, want.Requests) || got.Torrent != want.Torrent || got.Err != want.Err {
				t.Fatalf("got %+v\nwant %+v", got, want)
			}
			if claimDrops.get("insert") == dropped {
				t.Fatal("the add's row was not dropped: the queue was not full")
			}
			release()
			flushClaims(t, env.svc.claims)
			if n := countClaims(t, env.db); n != 0 {
				t.Fatalf("%d claims, want none: the insert was dropped", n)
			}
		})
	}
}

// No claims code that an add or a removal runs can block on the writer or
// the database: no channel wait (a select needs a default), no Wait, no
// sleep and no database call outside the writer's own goroutine, its
// shutdown drain, the shadow's logging loop and the startup id file.
func TestClaimHooksNeverWait(t *testing.T) {
	exempt := map[string]bool{
		"(*claimWriter).run":           true, // the writer's goroutine
		"(*claimWriter).exec":          true, // runs only on the writer's goroutine (run)
		"(*claimWriter).close":         true, // shutdown drain, from Service.Close
		"RunClaimShadow":               true, // the shadow's logging loop
		"(*removalRecorder).run":       true,
		"(*removalRecorder).summarize": true,
		"LoadInstallID":                true, // startup, before any add
		// Keep work only, never Play, bounded by keepClaimWait
		// (TestRemovalRuleNeverWaitsOnPlay).
		"(*claimAttempt).waitKnown": true,
		// A deferred removal's own goroutine and the startup cleanup.
		"(*claimAttempt).markRemoving":  true,
		"(*Service).finishClaimCleanup": true,
		// After markRemoving committed, on the same goroutines; an inline
		// decision returns before reading (TestRemovalRuleReadsOtherNodesClaims).
		"(*claimAttempt).recheck":          true,
		"(*claimAttempt).othersCommitted":  true,
		"(*claimAttempt).adoptionRecorded": true,
		// Patient only off a caller's path (a deferred or start decision);
		// on it, one TryLock (TestRemovalSharingSampleWaitsOnlyOffCaller).
		"lockSoon": true,
	}
	blocking := []string{"Wait", "Sleep", "Exec", "ExecContext", "Query", "QueryContext", "QueryRow", "QueryRowContext", "Begin", "BeginTx", "Prepare", "PrepareContext"}
	fset := token.NewFileSet()
	files, err := filepath.Glob("claims*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			id := fn.Name.Name
			if fn.Recv != nil && len(fn.Recv.List) == 1 {
				recv := fn.Recv.List[0].Type
				star := ""
				if s, ok := recv.(*ast.StarExpr); ok {
					recv, star = s.X, "*"
				}
				if r, ok := recv.(*ast.Ident); ok {
					id = "(" + star + r.Name + ")." + id
				}
			}
			if exempt[id] {
				continue
			}
			checked++
			// Sends inside a select with a default never block.
			nonBlocking := map[ast.Node]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectStmt)
				if !ok {
					return true
				}
				hasDefault := false
				for _, cl := range sel.Body.List {
					if cc := cl.(*ast.CommClause); cc.Comm == nil {
						hasDefault = true
					}
				}
				if hasDefault {
					for _, cl := range sel.Body.List {
						if cc := cl.(*ast.CommClause); cc.Comm != nil {
							ast.Inspect(cc.Comm, func(m ast.Node) bool { nonBlocking[m] = true; return true })
						}
					}
				} else {
					t.Errorf("%s: %s: select without a default can block", fset.Position(sel.Pos()), id)
				}
				return true
			})
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if nonBlocking[n] {
					return true
				}
				switch x := n.(type) {
				case *ast.UnaryExpr:
					if x.Op == token.ARROW {
						t.Errorf("%s: %s: channel receive can block", fset.Position(x.Pos()), id)
					}
				case *ast.SendStmt:
					t.Errorf("%s: %s: channel send can block", fset.Position(x.Pos()), id)
				case *ast.CallExpr:
					if sel, ok := x.Fun.(*ast.SelectorExpr); ok && slices.Contains(blocking, sel.Sel.Name) {
						t.Errorf("%s: %s: %s can block", fset.Position(x.Pos()), id, sel.Sel.Name)
					}
				}
				return true
			})
		}
	}
	if checked < 30 {
		t.Fatalf("checked only %d functions: the files were not found", checked)
	}
}

// The SQL function signals entry into the statement after the driver acquires
// the gate. The recursive query then keeps SQLite busy until it is interrupted.
var claimGateBarriers sync.Map

func init() {
	sqlite.MustRegisterScalarFunction("ether_test_claim_gate", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		value, ok := claimGateBarriers.LoadAndDelete(args[0])
		if !ok {
			return nil, errors.New("missing claim gate barrier")
		}
		close(value.(chan struct{}))
		return int64(0), nil
	})
}

const slowClaimWrite = `INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, purpose, state, sent_at)
VALUES ('slow', 'p', 'k', 'fp', 'h', 'trial', 'sent',
    (WITH RECURSIVE spin(x) AS (SELECT ether_test_claim_gate(?) UNION ALL SELECT x FROM spin)
     SELECT sum(x) FROM spin))`

type claimDeadlineContext struct{ context.Context }

func (c claimDeadlineContext) Err() error {
	if context.Cause(c.Context) == context.DeadlineExceeded {
		return context.DeadlineExceeded
	}
	return c.Context.Err()
}

// gatedRD is a Real-Debrid service on a file-backed store, so its writes
// go through the store's write gate and its add pacing is a database
// transaction, as in production.
func gatedRD(t *testing.T) (*Service, *sql.DB, *fakeRD) {
	t.Helper()
	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &fakeRD{cached: true}
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	cfg := config.Debrid{CachedOnly: true, RemoveUncached: true, Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: testKey, Enabled: true}}}
	svc := NewService(cfg, Options{DB: db, NewProvider: func(_ config.DebridProvider, o ProviderOptions) (Provider, error) {
		fast := fastOpts(srv.URL)
		o.BaseURL, o.PollInterval, o.ReadyPolls, o.RealDebridAddSpacing = fast.BaseURL, fast.PollInterval, fast.ReadyPolls, fast.RealDebridAddSpacing
		return newRealDebrid(testKey, o), nil
	}})
	t.Cleanup(svc.Close)
	if !svc.active()[0].api.hasRDAddDB() {
		t.Fatal("Real-Debrid add pacing is not kept in the database: the test would not reach the gate")
	}
	return svc, db, f
}

func playRD(t *testing.T, svc *Service) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // a hang guard only
	defer cancel()
	rel := core.Release{ID: "movie", Name: "Movie.2024", Protocol: core.ProtocolTorrent, InfoHash: testHash}
	if _, err := svc.Acquire(ctx, rel); err != nil {
		t.Fatalf("play: %v", err)
	}
}

// A Play add marked as such (here an explicit Play) on Real-Debrid does not
// wait behind a claim statement that holds the store's write gate: its add
// pacing tries the gate without waiting and reserves in memory. The fixture
// expires the claim statement's deadline only after the add completes.
func TestExplicitPlayAddDoesNotWaitBehindClaimStatement(t *testing.T) {
	svc, db, f := gatedRD(t)
	flushClaims(t, svc.claims)
	svc.claims.mu.Lock()
	svc.claims.timeout = claimWriteTimeout
	svc.claims.mu.Unlock()
	slow, expire := startSlowClaim(t, svc, db)
	ctx, cancel := context.WithTimeout(core.WithExplicitPlay(context.Background()), 30*time.Second) // a hang guard only
	defer cancel()
	rel := core.Release{ID: "movie", Name: "Movie.2024", Protocol: core.ProtocolTorrent, InfoHash: testHash}
	if _, err := svc.Acquire(ctx, rel); err != nil {
		t.Fatalf("play: %v", err)
	}
	if f.adds != 1 {
		t.Fatalf("adds %d", f.adds)
	}
	if !gateHeld(db) {
		t.Fatal("the claim statement no longer holds the gate: the Play add may have waited for it")
	}
	expire()
	if err := slowClaimEnded(t, slow); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("claim statement returned %v, want deadline exceeded", err)
	}
}

// gateHeld reports whether a writer of this process holds db's write gate
// (a try that does not wait finds it busy).
func gateHeld(db *sql.DB) bool {
	_, err := db.ExecContext(store.WithoutSQLiteWriterWait(context.Background()), `DELETE FROM debrid_claims WHERE claim_id='none'`)
	return errors.Is(err, store.ErrWriteGateBusy)
}

// startSlowClaim waits for SQLite to enter a statement that holds the gate.
func startSlowClaim(t *testing.T, svc *Service, db *sql.DB) (<-chan error, func()) {
	t.Helper()
	entered := make(chan struct{})
	expiration, expire := context.WithCancel(context.Background())
	t.Cleanup(expire)
	t.Cleanup(func() { claimGateBarriers.Delete(t.Name()) })
	claimGateBarriers.Store(t.Name(), entered)
	done := make(chan error, 1)
	svc.claims.enqueue(claimOp{
		kind: "test", query: slowClaimWrite, args: []any{t.Name()},
		after: func(err error) { done <- err },
		withTimeout: func(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
			if timeout != claimWriteTimeout {
				t.Errorf("claim statement got timeout %v, want %v", timeout, claimWriteTimeout)
			}
			ctx, cancel := context.WithCancelCause(parent)
			stop := context.AfterFunc(expiration, func() { cancel(context.DeadlineExceeded) })
			return claimDeadlineContext{ctx}, func() {
				stop()
				cancel(context.Canceled)
			}
		},
	})
	timer := time.NewTimer(30 * time.Second) // hang guard
	defer timer.Stop()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("claim exited before reaching the gate: %v", err)
	case <-timer.C:
		t.Fatal("claim did not reach the gate")
	}
	if !gateHeld(db) {
		t.Fatal("claim statement entered SQLite without the write gate")
	}
	return done, expire
}

func slowClaimEnded(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("the slow claim statement is still running")
		return nil
	}
}

// Expire the production statement deadline while SQLite holds the gate.
// SQLite must interrupt the query and release the gate so other writers can run.
func TestClaimStatementHoldsWriteGateBriefly(t *testing.T) {
	if claimWriteTimeout > 25*time.Millisecond*raceSlowdown {
		t.Fatalf("claimWriteTimeout %v, want at most %v", claimWriteTimeout, 25*time.Millisecond*raceSlowdown)
	}
	if claimStatementTimeoutDefault != claimWriteTimeout {
		t.Fatalf("writers get %v, want claimWriteTimeout %v", claimStatementTimeoutDefault, claimWriteTimeout)
	}
	failed := claimsFailed.Load()
	svc, db, f := gatedRD(t)
	flushClaims(t, svc.claims)
	svc.claims.mu.Lock()
	if svc.claims.timeout != claimStatementTimeout {
		svc.claims.mu.Unlock()
		t.Fatalf("the service's writer got %v, want claimStatementTimeout %v", svc.claims.timeout, claimStatementTimeout)
	}
	svc.claims.timeout = claimWriteTimeout
	svc.claims.mu.Unlock()
	slow, expire := startSlowClaim(t, svc, db)
	expire()
	tx, err := db.BeginTx(t.Context(), nil) // takes the gate like the pacing transaction
	if err != nil {
		t.Fatalf("a writer behind the claim statement: %v", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM debrid_claims WHERE claim_id='none'`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := slowClaimEnded(t, slow); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("claim statement returned %v, want deadline exceeded", err)
	}

	slow, expire = startSlowClaim(t, svc, db)
	expire()
	playRD(t, svc)
	if err := slowClaimEnded(t, slow); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("claim statement returned %v, want deadline exceeded", err)
	}
	if f.adds != 1 {
		t.Fatalf("adds %d", f.adds)
	}
	flushClaims(t, svc.claims)
	var slowRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM debrid_claims WHERE claim_id='slow'`).Scan(&slowRows); err != nil || slowRows != 0 {
		t.Fatalf("slow claim rows %d (%v), want none", slowRows, err)
	}
	if got := claimsFailed.Load() - failed; got < 2 {
		t.Fatalf("%d stuck statements counted, want 2", got)
	}
}

// While another writer holds the store's write gate (Play's pacing
// transaction, say), the claims writer, retention batches included, does
// not queue for it: it retries after a pause, so a writer that queues after
// it still goes first, and nothing is lost or counted as failed.
func TestClaimWriterNeverQueuesAtWriteGate(t *testing.T) {
	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for i := range 3 {
		if _, err := db.Exec(`INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, purpose, state, sent_at) VALUES (?, 'p', 'k', 'fp', 'h', 'trial', ?, 1)`, fmt.Sprintf("old%d", i), claimRefused); err != nil {
			t.Fatal(err)
		}
	}
	w := newClaimWriter(db, nil)
	defer w.close(context.Background())
	holder, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(`DELETE FROM debrid_claims WHERE claim_id='none'`); err != nil {
		t.Fatal(err)
	}
	failed, busy := claimsFailed.Load(), claimsGateBusy.Load()
	w.prune(time.UnixMilli(2))
	for i := range 5 {
		w.write("test", `INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, purpose, state, sent_at) VALUES (?, 'p', 'k', 'fp', 'h', 'trial', 'sent', 1)`, fmt.Sprintf("c%d", i))
	}
	// The writer tries, finds the gate held and backs off (a writer that
	// queued for the gate instead would never count this).
	waitFor(t, "the claims writer tries the held gate and backs off", func() bool { return claimsGateBusy.Load() > busy })
	queuedCtx, queued := store.WithQueryStats(context.Background())
	next := make(chan int, 1)
	go func() {
		tx, err := db.BeginTx(queuedCtx, nil) // queues behind the holder
		if err != nil {
			next <- -1
			return
		}
		var n int
		_ = tx.QueryRow(`SELECT COUNT(*) FROM debrid_claims`).Scan(&n)
		_, _ = tx.Exec(`DELETE FROM debrid_claims WHERE claim_id='none'`)
		_ = tx.Commit()
		next <- n
	}()
	waitFor(t, "the second writer queues at the gate", func() bool { return queued.WaitTimes().WriterGate > 0 })
	// The claims writer tries again after the second writer queued.
	busy = claimsGateBusy.Load()
	waitFor(t, "the claims writer tries the held gate again", func() bool { return claimsGateBusy.Load() > busy })
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	if n := <-next; n != 3 {
		t.Fatalf("the writer queued after the claims writer found %d claim rows, want the 3 old ones untouched", n)
	}
	flushClaims(t, w)
	if got := countClaims(t, db); got != 5 {
		t.Fatalf("%d claim rows, want 5", got)
	}
	if claimsFailed.Load() != failed {
		t.Fatal("a statement that found the gate held was counted as failed")
	}
}

// claimHooks are the calls an add makes into the record. None may park.
var claimHooks = []string{
	"debrid.claimSend(", "debrid.(*claimAttempt).send(", "debrid.(*claimAttempt).ack(", "debrid.(*claimAttempt).fail(",
	"debrid.(*claimAttempt).notAdded(", "debrid.(*claimAttempt).prove(", "debrid.(*claimAttempt).settle(",
	"debrid.(*claimAttempt).write(", "debrid.(*claimWriter).enqueue(", "debrid.AcquireRequest.ClaimAdd(",
	"debrid.AcquireRequest.ClaimAnswered(", "debrid.(*claimScope).settle(",
}

// claimHookParked returns the stack of a goroutine parked (waiting on a
// channel, a select, a sleep or a wait group) with a claim hook on its
// stack, or "". A mutex held for a moment is not a wait.
func claimHookParked() string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	for _, g := range strings.Split(string(buf), "\n\n") {
		if hookParked(g) {
			return g
		}
	}
	return ""
}

// hookParked reports whether one goroutine of a runtime.Stack dump is
// parked with a claim hook on its stack.
//
// runtime.Stack hides the runtime's own frames. A goroutine parked on
// "semacquire" with no semaphore frame of the standard library on top
// is waiting inside the runtime: an allocation that starts a garbage
// collection or meets a stop-the-world (this watcher's own runtime.Stack
// is one) parks there for a moment. That is not a wait the hook made. The
// only semaphores code outside the runtime parks on with that status show
// their own frame on top.
func hookParked(g string) bool {
	head, rest, _ := strings.Cut(g, "\n")
	_, status, _ := strings.Cut(head, "[")
	parked := false
	for _, p := range []string{"select", "chan receive", "chan send", "sleep", "sync.Cond.Wait", "sync.WaitGroup.Wait", "semacquire"} {
		if strings.HasPrefix(status, p) {
			parked = true
		}
	}
	if parked && strings.HasPrefix(status, "semacquire") {
		top := strings.TrimSpace(rest)
		parked = strings.HasPrefix(top, "sync.runtime_Semacquire(") || strings.HasPrefix(top, "internal/poll.runtime_Semacquire(")
	}
	if !parked || strings.Contains(g, "debrid.(*claimWriter).run(") {
		return false
	}
	for _, hook := range claimHooks {
		if strings.Contains(g, hook) {
			return true
		}
	}
	return false
}

// A goroutine held by the runtime at an allocation is not parked in a
// hook; a hook waiting on a channel or on a semaphore of its own is.
func TestHookParkedIgnoresRuntimeWaits(t *testing.T) {
	const frames = "github.com/braedonsaunders/ether/internal/debrid.(*claimAttempt).send(0x1, {0x2, 0x3})\n" +
		"\tinternal/debrid/claims.go:277 +0x265\n" +
		"github.com/braedonsaunders/ether/internal/debrid.claimSend({0x2, 0x3})\n" +
		"\tinternal/debrid/claims.go:214 +0x57"
	for _, tc := range []struct {
		g    string
		want bool
	}{
		{"goroutine 1 [semacquire]:\n" + frames, false},
		{"goroutine 1 [semacquire, 2 minutes]:\n" + frames, false},
		{"goroutine 1 [chan receive]:\n" + frames, true},
		{"goroutine 1 [select]:\n" + frames, true},
		{"goroutine 1 [sleep]:\n" + frames, true},
		{"goroutine 1 [sync.WaitGroup.Wait]:\nsync.(*WaitGroup).Wait(0x1)\n\tsync/waitgroup.go:118 +0x48\n" + frames, true},
		{"goroutine 1 [semacquire]:\ninternal/poll.runtime_Semacquire(0x1)\n\truntime/sema.go:76 +0x25\n" + frames, true},
		{"goroutine 1 [semacquire]:\nsync.runtime_Semacquire(0x1)\n\truntime/sema.go:71 +0x25\n" + frames, true},
		{"goroutine 1 [sync.Mutex.Lock]:\n" + frames, false},
		{"goroutine 1 [chan receive]:\nmain.other()\n\tmain.go:1 +0x1", false},
	} {
		if got := hookParked(tc.g); got != tc.want {
			t.Errorf("hookParked(%q) = %v, want %v", tc.g, got, tc.want)
		}
	}
}

// watchClaimHooks looks for a parked claim hook until the returned func
// is called; that stops the watch and returns what it found ("" for
// nothing). It may be called again.
func watchClaimHooks() func() string {
	stop, found := make(chan struct{}), make(chan string, 1)
	go func() {
		for {
			if g := claimHookParked(); g != "" {
				found <- g
				return
			}
			select {
			case <-stop:
				found <- ""
				return
			default:
				runtime.Gosched()
			}
		}
	}()
	var once sync.Once
	var where string
	return func() string {
		once.Do(func() {
			close(stop)
			where = <-found
		})
		return where
	}
}
