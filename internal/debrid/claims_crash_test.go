package debrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// startRun starts one run of the process on a shared database: a
// Real-Debrid account whose deletes are counted, this installation, an
// optional node. It returns once the start's cleanup has run.
func startRun(t *testing.T, db *sql.DB, f *fakeRD, url string, now time.Time, node clusterbus.Node) *Service {
	t.Helper()
	cfg := config.Debrid{CachedOnly: true, RemoveUncached: true, Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: testKey, Enabled: true}}}
	svc := NewService(cfg, Options{DB: db, InstallID: claimTestInstall, Now: func() time.Time { return now },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		NewProvider: func(_ config.DebridProvider, o ProviderOptions) (Provider, error) {
			fast := fastOpts(url)
			o.BaseURL, o.PollInterval, o.ReadyPolls, o.RealDebridAddSpacing = fast.BaseURL, fast.PollInterval, fast.ReadyPolls, fast.RealDebridAddSpacing
			return newRealDebrid(testKey, o), nil
		}})
	if node != nil {
		svc.SetCluster(node)
	}
	svc.cleanups.Wait()
	return svc
}

// setBeforeWrite sets the writer's test hook under its lock: a service's
// writer may already be running.
func setBeforeWrite(w *claimWriter, fn func(context.Context) bool) {
	w.mu.Lock()
	w.beforeWrite = fn
	w.mu.Unlock()
}

// crashDrops stops the process at the first of the named statements: it
// and every statement after it are lost, as a process stopping there
// would lose them. The first statement (a marker) holds the writer until
// release, so the add's own writes are still queued when the removal is
// decided.
func crashDrops(t *testing.T, w *claimWriter, kinds ...string) (release func()) {
	t.Helper()
	hold := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	var stopped atomic.Bool
	setBeforeWrite(w, func(ctx context.Context) bool {
		kind, _ := ctx.Value(claimOpKindKey{}).(string)
		if kind == "hold" {
			once.Do(func() { close(entered); <-hold })
			return true
		}
		if stopped.Load() || kind == "lost" {
			return false
		}
		for _, k := range kinds {
			if kind == k {
				stopped.Store(true)
				return false
			}
		}
		return true
	})
	w.write("hold", `SELECT 1`)
	<-entered
	return sync.OnceFunc(func() { close(hold) })
}

// firstRun makes a Real-Debrid uncached trial add on svc and stops the
// process at the point the dropped statements describe. deferred is a Play
// with the writer held, so the removal is decided after the claim's writes
// are known; otherwise Keep waits for them (without a time limit here) and
// decides inline.
func firstRun(t *testing.T, svc *Service, deferred bool, drops ...string) {
	t.Helper()
	e := svc.active()[0]
	scope := svc.claimScope(e, testHash, false, true)
	release := crashDrops(t, svc.claims, drops...)
	ctx := core.WithExplicitPlay(t.Context())
	if !deferred {
		release()
		old := keepClaimWait
		keepClaimWait = time.Hour
		t.Cleanup(func() { keepClaimWait = old })
		ctx = bindTicket(keepAdmitted(t.Context()), svc, testHash)
	}
	req := acquireReq(true)
	req.claims = scope
	req.MayRemove = svc.mayRemove(e.config().ID)
	acq, err := e.p.Acquire(ctx, req)
	if !errors.Is(err, core.ErrNotCached) {
		t.Fatalf("acquire: %v", err)
	}
	scope.settle(acq, err)
	release()
	settleRemovals(t, scope)
	svc.SetCluster(nil)
	svc.Close() // the process stops; nothing after this runs
}

type crashRow struct {
	state, outcome, removeState, removedBy string
	due                                    int64
}

func readCrashRow(t *testing.T, db *sql.DB) crashRow {
	t.Helper()
	var r crashRow
	if err := db.QueryRow(`SELECT state, outcome, remove_state, removed_by, cleanup_due FROM debrid_claims`).Scan(&r.state, &r.outcome, &r.removeState, &r.removedBy, &r.due); err != nil {
		t.Fatal(err)
	}
	return r
}

// A crash at each point between the add's answer and its settlement never
// deletes an item a committed record does not prove is the add's own, and
// never sends a second delete: a start inside the window finishes only a
// removal the settlement armed and no delete has started for.
func TestRemovalCrashRows(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deferred bool
		drops    []string
		before   int    // deletes before the crash
		row      string // remove_state after the crash
		after    int    // deletes after the restart
	}{
		// Answer, then crash before the ack is recorded: no committed
		// record, so the rule keeps the item, before and after.
		{name: "answer, no record", drops: []string{"ack", "settle"}},
		{name: "answer, no record, deferred", deferred: true, drops: []string{"ack", "settle"}},
		// Record committed inline, delete sent, crash before the
		// settlement: nothing armed, nothing sent again.
		{name: "delete, no settlement", drops: []string{"settle", "removed"}, before: 1},
		// Record committed after the decision, settlement armed the
		// cleanup, crash before the delete's own record: the start sends
		// the one delete the crash left out.
		{name: "record, no delete", deferred: true, drops: []string{"removing", "removed"}, row: removeDue, after: 1},
		// The delete's record committed and the delete left, crash before
		// it was recorded as done: never sent again.
		{name: "delete started, not recorded", deferred: true, drops: []string{"removed"}, before: 1, row: removeStarting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			f := &fakeRD{cached: false}
			srv := httptest.NewServer(f.handler(t))
			defer srv.Close()
			firstRun(t, startRun(t, db, f, srv.URL, claimTestNow, nil), tc.deferred, tc.drops...)
			if len(f.deleted) != tc.before {
				t.Fatalf("deleted %v before the crash, want %d", f.deleted, tc.before)
			}
			if r := readCrashRow(t, db); r.removeState != tc.row {
				t.Fatalf("after the crash %+v, want remove_state %q", r, tc.row)
			}
			// Two starts, one after the other: at most one delete in all.
			for range 2 {
				svc := startRun(t, db, f, srv.URL, claimTestNow.Add(5*time.Second), nil)
				flushClaims(t, svc.claims)
				svc.Close()
			}
			if len(f.deleted) != tc.before+tc.after {
				t.Fatalf("deleted %v after the restarts, want %d", f.deleted, tc.before+tc.after)
			}
			if r := readCrashRow(t, db); tc.after == 1 && (r.removedBy != string(reasonUncachedTrial) || r.due != 0) {
				t.Fatalf("finished removal not recorded: %+v", r)
			}
		})
	}
}

// The armed cleanup is finished only by a start of the same node of this
// installation, inside the window, while nothing else uses the item.
func TestRemovalCrashRestartScope(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(t *testing.T, db *sql.DB, now *time.Time, node *string)
		after int
	}{
		{name: "same node, in the window", after: 1},
		{name: "window passed", edit: func(_ *testing.T, _ *sql.DB, now *time.Time, _ *string) {
			*now = claimTestNow.Add(claimCleanupWindow + time.Second)
		}},
		{name: "another node", edit: func(_ *testing.T, _ *sql.DB, _ *time.Time, node *string) { *node = "two" }},
		{name: "another installation", edit: func(t *testing.T, db *sql.DB, _ *time.Time, _ *string) {
			if _, err := db.Exec(`UPDATE debrid_claims SET install_id='other'`); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "item named by another claim", edit: func(t *testing.T, db *sql.DB, _ *time.Time, _ *string) {
			if _, err := db.Exec(`INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, install_id, purpose, state, sent_at, item_id, item_kind)
SELECT 'reuse', provider_id, provider_kind, account_fp, 'other', install_id, purpose, 'acked', sent_at+1, item_id, item_kind FROM debrid_claims`); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "hash added again", edit: func(t *testing.T, db *sql.DB, _ *time.Time, _ *string) {
			if _, err := db.Exec(`INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, install_id, purpose, state, sent_at)
SELECT 'again', provider_id, provider_kind, account_fp, info_hash, install_id, purpose, 'sent', sent_at+1 FROM debrid_claims`); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "legacy row armed on its ack", edit: func(t *testing.T, db *sql.DB, _ *time.Time, _ *string) {
			if _, err := db.Exec(`UPDATE debrid_claims SET remove_state=''`); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "removal switched off", edit: nil, after: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			f := &fakeRD{cached: false}
			srv := httptest.NewServer(f.handler(t))
			defer srv.Close()
			hub := clusterbus.NewHub()
			firstRun(t, startRun(t, db, f, srv.URL, claimTestNow, hub.Node("one")), true, "removing", "removed")
			if len(f.deleted) != 0 {
				t.Fatalf("deleted %v before the crash", f.deleted)
			}
			now, node := claimTestNow.Add(5*time.Second), "one"
			if tc.edit != nil {
				tc.edit(t, db, &now, &node)
			}
			svc := startRunOff(t, db, f, srv.URL, now, hub.Node(node), tc.after < 0)
			svc.SetCluster(nil)
			svc.Close()
			if want := max(tc.after, 0); len(f.deleted) != want {
				t.Fatalf("deleted %v after the restart, want %d", f.deleted, want)
			}
		})
	}
}

func TestRemovalCrashRestartRequiresStrongCreationProof(t *testing.T) {
	for _, tc := range []struct {
		name, kind, proof string
		baseline          bool
		status            int
		wantDeletes       int32
	}{
		{"realdebrid-strong", config.DebridRealDebrid, proofStrong, false, 0, 1},
		{"alldebrid-old-partial", config.DebridAllDebrid, proofPartial, true, 0, 0},
		{"alldebrid-fresh", config.DebridAllDebrid, proofADFresh, true, 1, 1},
		{"alldebrid-fresh-but-now-ready", config.DebridAllDebrid, proofADFresh, true, 4, 0},
		{"alldebrid-missing-baseline", config.DebridAllDebrid, proofADFresh, false, 0, 0},
		{"torbox-partial", config.DebridTorBox, proofPartial, false, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads, deletes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/torrents/info/77":
					fmt.Fprintf(w, `{"id":"77","hash":%q}`, testHash)
				case r.Method == http.MethodDelete && r.URL.Path == "/torrents/delete/77":
					deletes.Add(1)
					w.WriteHeader(http.StatusNoContent)
				case r.Method == http.MethodGet && r.URL.Path == "/v4.1/magnet/status" && r.URL.Query().Get("id") == "77":
					reads.Add(1)
					fmt.Fprintf(w, `{"status":"success","data":{"magnets":{"id":77,"hash":%q,"statusCode":%d}}}`, testHash, tc.status)
				case r.Method == http.MethodPost && r.URL.Path == "/v4/magnet/delete":
					if err := r.ParseForm(); err != nil || r.PostForm.Get("id") != "77" {
						t.Errorf("delete did not name the saved item: %v", err)
					}
					deletes.Add(1)
					fmt.Fprint(w, `{"status":"success","data":{"message":"Magnet was successfully deleted"}}`)
				default:
					t.Errorf("unexpected provider request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			db := store.OpenTest(t)
			provider := config.DebridProvider{ID: "test", Kind: tc.kind, APIKey: testKey, Enabled: true}
			stamp := claimTestNow.UnixMilli()
			baseline := int64(0)
			if tc.baseline {
				baseline = stamp - 5
			}
			if _, err := db.Exec(`INSERT INTO debrid_claims
(claim_id, provider_id, provider_kind, account_fp, info_hash, install_id, purpose, state, sent_at, acked_at, item_id, item_kind, origin, proof, baseline_at, baseline_complete, outcome, cached_only, cleanup_due, remove_state)
VALUES ('earlier', ?, ?, ?, ?, ?, 'trial', 'acked', ?, ?, '77', 'torrent', 'created', ?, ?, ?, 'not-cached', 1, ?, 'due')`,
				provider.ID, provider.Kind, newEntry(provider, 1).accountFP(), testHash, claimTestInstall,
				stamp-1, stamp, tc.proof, baseline, boolInt(tc.baseline), claimTestNow.Add(claimCleanupWindow).UnixMilli()); err != nil {
				t.Fatal(err)
			}
			svc := NewService(config.Debrid{CachedOnly: true, RemoveUncached: true, Providers: []config.DebridProvider{provider}}, Options{
				DB: db, InstallID: claimTestInstall, Now: func() time.Time { return claimTestNow.Add(time.Second) },
				NewProvider: func(cfg config.DebridProvider, _ ProviderOptions) (Provider, error) {
					return NewProvider(cfg, fastOpts(srv.URL))
				},
			})
			svc.cleanups.Wait()
			flushClaims(t, svc.claims)
			svc.Close()
			if got := deletes.Load(); got != tc.wantDeletes {
				t.Fatalf("provider deletes %d, want %d", got, tc.wantDeletes)
			}
			if got, want := reads.Load(), int32(boolInt(tc.status != 0)); got != want {
				t.Fatalf("AllDebrid final status calls %d, want %d", got, want)
			}
			if row := readCrashRow(t, db); tc.wantDeletes == 0 && (row.due != 0 || row.removeState != removeKept || row.removedBy != "") {
				t.Fatalf("persisted unproven claim was not kept: %+v", row)
			}
		})
	}
}

// startRunOff is startRun with removal optionally switched off.
func startRunOff(t *testing.T, db *sql.DB, f *fakeRD, url string, now time.Time, node clusterbus.Node, off bool) *Service {
	t.Helper()
	if !off {
		return startRun(t, db, f, url, now, node)
	}
	cfg := config.Debrid{CachedOnly: true, Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: testKey, Enabled: true}}}
	svc := NewService(cfg, Options{DB: db, InstallID: claimTestInstall, Now: func() time.Time { return now },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		NewProvider: func(_ config.DebridProvider, o ProviderOptions) (Provider, error) {
			o.BaseURL = url
			return newRealDebrid(testKey, o), nil
		}})
	if node != nil {
		svc.SetCluster(node)
	}
	svc.cleanups.Wait()
	return svc
}

// Two starts take up the same armed row at once (a run that overlaps the
// next): the record that a delete may leave changes the row for one of
// them only, so one delete leaves.
func TestRemovalCrashConcurrentStarts(t *testing.T) {
	db := store.OpenTest(t)
	f := &fakeRD{cached: false}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	firstRun(t, startRun(t, db, f, srv.URL, claimTestNow, nil), true, "removing", "removed")
	arm := func(state string) {
		if _, err := db.Exec(`UPDATE debrid_claims SET remove_state=?`, state); err != nil {
			t.Fatal(err)
		}
	}
	arm("") // both starts pass over it, then it is armed again
	a := startRun(t, db, f, srv.URL, claimTestNow.Add(time.Second), nil)
	b := startRun(t, db, f, srv.URL, claimTestNow.Add(time.Second), nil)
	arm(removeDue)
	// Each start's record waits until both have read the row armed.
	var arrived sync.WaitGroup
	arrived.Add(2)
	for _, s := range []*Service{a, b} {
		setBeforeWrite(s.claims, func(ctx context.Context) bool {
			if ctx.Value(claimOpKindKey{}) == "removing" {
				arrived.Done()
				arrived.Wait()
			}
			return true
		})
	}
	var wg sync.WaitGroup
	for _, s := range []*Service{a, b} {
		wg.Go(func() { c, _ := s.claimCleanup(""); s.finishClaimCleanup(t.Context(), c) })
	}
	wg.Wait()
	flushClaims(t, a.claims)
	flushClaims(t, b.claims)
	a.Close()
	b.Close()
	if len(f.deleted) != 1 {
		t.Fatalf("deleted %v, want exactly one delete", f.deleted)
	}
}

// crashTrial records a Real-Debrid uncached trial on svc whose ack has
// committed, as the deferred removal finds it.
func crashTrial(t *testing.T, svc *Service) (*claimScope, *claimAttempt) {
	t.Helper()
	scope := svc.claimScope(svc.active()[0], testHash, false, true)
	a := scope.begin()
	a.send(t.Context())
	a.ack(claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofStrong})
	a.noteTrial(reasonUncachedTrial)
	flushClaims(t, svc.claims)
	a.mu.Lock()
	a.deferred = true
	a.mu.Unlock()
	return scope, a
}

// The settlement may be decided before the delete's record and written
// after it. It must not turn "a delete may have left" back into "due":
// a start after a crash would send that delete again.
func TestRemovalCrashSettlementAfterRecord(t *testing.T) {
	db := store.OpenTest(t)
	f := &fakeRD{cached: false}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	svc := startRun(t, db, f, srv.URL, claimTestNow, nil)
	_, a := crashTrial(t, svc)
	if !a.markRemoving(t.Context()) {
		t.Fatal("the delete's record did not commit")
	}
	if err := svc.active()[0].p.Remove(t.Context(), "T1"); err != nil { // the delete leaves
		t.Fatal(err)
	}
	a.mu.Lock()
	a.issued = false // the settlement was decided before the record
	a.mu.Unlock()
	a.settle("not-cached", "")
	flushClaims(t, svc.claims)
	svc.Close() // crash before the delete is recorded as done
	if r := readCrashRow(t, db); r.removeState != removeStarting || r.due != 0 {
		t.Fatalf("after the crash %+v, want %q and no cleanup due", r, removeStarting)
	}
	startRun(t, db, f, srv.URL, claimTestNow.Add(5*time.Second), nil).Close()
	if len(f.deleted) != 1 {
		t.Fatalf("deleted %v, want the one delete before the crash", f.deleted)
	}
}

// A start deletes an armed item only if the provider still names the
// trial's hash for that id (one read by id): an id the provider reused for
// another item, an item gone, or an answer it could not read keeps it.
func TestRemovalCrashRestartChecksIdentity(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*fakeRD)
		after int
	}{
		{"same item", nil, 1},
		{"the id now names another item", func(f *fakeRD) { f.infoHash = "0000000000000000000000000000000000000009" }, 0},
		{"gone", func(f *fakeRD) { f.infoStatus = http.StatusNotFound }, 0},
		{"unreadable", func(f *fakeRD) { f.infoStatus = http.StatusInternalServerError }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			f := &fakeRD{cached: false}
			srv := httptest.NewServer(f.handler(t))
			defer srv.Close()
			firstRun(t, startRun(t, db, f, srv.URL, claimTestNow, nil), true, "removing", "removed")
			if tc.edit != nil {
				tc.edit(f)
			}
			svc := startRun(t, db, f, srv.URL, claimTestNow.Add(5*time.Second), nil)
			flushClaims(t, svc.claims)
			svc.Close()
			if len(f.deleted) != tc.after {
				t.Fatalf("deleted %v, want %d", f.deleted, tc.after)
			}
		})
	}
}

// A start checks the rule again after its own record committed: an item
// another node recorded or leased meanwhile is kept, and its row settles
// as kept.
func TestRemovalCrashRestartRechecksAfterRecord(t *testing.T) {
	for _, tc := range []struct {
		name  string
		other bool
		after int
	}{
		{"nothing changed", false, 1},
		{"another node recorded the item", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			f := &fakeRD{cached: false}
			srv := httptest.NewServer(f.handler(t))
			defer srv.Close()
			firstRun(t, startRun(t, db, f, srv.URL, claimTestNow, nil), true, "removing", "removed")
			arm := func(state string) {
				if _, err := db.Exec(`UPDATE debrid_claims SET remove_state=?`, state); err != nil {
					t.Fatal(err)
				}
			}
			arm("")
			svc := startRun(t, db, f, srv.URL, claimTestNow.Add(5*time.Second), nil)
			arm(removeDue)
			recording, record := make(chan struct{}), make(chan struct{})
			var once sync.Once
			setBeforeWrite(svc.claims, func(ctx context.Context) bool {
				if ctx.Value(claimOpKindKey{}) == "removing" {
					once.Do(func() { close(recording); <-record })
				}
				return true
			})
			done := make(chan struct{})
			go func() {
				defer close(done)
				c, _ := svc.claimCleanup("")
				svc.finishClaimCleanup(t.Context(), c)
			}()
			<-recording
			if tc.other {
				if _, err := db.Exec(`INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, node_id, install_id, purpose, state, sent_at, item_id, item_kind)
SELECT 'two', provider_id, provider_kind, account_fp, '0000000000000000000000000000000000000009', 'two', install_id, purpose, 'acked', sent_at+1, item_id, item_kind FROM debrid_claims`); err != nil {
					t.Fatal(err)
				}
			}
			close(record)
			<-done
			flushClaims(t, svc.claims)
			svc.Close()
			if len(f.deleted) != tc.after {
				t.Fatalf("deleted %v, want %d", f.deleted, tc.after)
			}
		})
	}
}

// An item a Play takes up while its delete waits for its own record is
// never deleted. On one node the Play's take-up (reusePlayTrial, which
// Play calls for an item it did not add) marks the pending delete; on two
// nodes the other node's stream lease, or its committed claim on the item,
// is read after the record. A take-up through Find alone on another node
// records nothing until its lease: that remains, as today.
func TestRemovalPlayTakesItemUp(t *testing.T) {
	for _, tc := range []struct {
		name  string
		nodes int
		take  func(t *testing.T, db *sql.DB, a, b *Service)
		after int
	}{
		{"one node, nothing taken", 1, nil, 1},
		{"one node, Play takes it up", 1, func(t *testing.T, _ *sql.DB, a, _ *Service) {
			ctx := core.WithExplicitPlay(t.Context())
			if !a.reusePlayTrial(ctx, Payload{Provider: "rd", TorrentID: "T1"}, false) {
				t.Fatal("Play refused the item")
			}
		}, 0},
		{"two nodes, nothing taken", 2, nil, 1},
		{"two nodes, the other node streams it", 2, func(t *testing.T, db *sql.DB, _, _ *Service) {
			if _, err := db.Exec(`INSERT INTO debrid_leases (provider_id, torrent_id, node_id, expires_at) VALUES ('rd', 'T1', 'b', ?)`, claimTestNow.Add(time.Minute).Unix()); err != nil {
				t.Fatal(err)
			}
		}, 0},
		{"two nodes, the other node recorded it", 2, func(t *testing.T, db *sql.DB, _, _ *Service) {
			if _, err := db.Exec(`INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, node_id, install_id, purpose, state, sent_at, item_id, item_kind, origin)
SELECT 'two', provider_id, provider_kind, account_fp, info_hash, 'b', install_id, purpose, 'acked', sent_at+1, item_id, item_kind, 'reused' FROM debrid_claims`); err != nil {
				t.Fatal(err)
			}
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			f := &fakeRD{cached: false}
			srv := httptest.NewServer(f.handler(t))
			defer srv.Close()
			hub := clusterbus.NewHub()
			var na, nb clusterbus.Node
			if tc.nodes == 2 {
				na, nb = hub.Node("a"), hub.Node("b")
			}
			a := startRun(t, db, f, srv.URL, claimTestNow, na)
			defer a.Close()
			b := a
			if tc.nodes == 2 {
				b = startRun(t, db, f, srv.URL, claimTestNow, nb)
				defer b.Close()
			}
			e := a.active()[0]
			scope := a.claimScope(e, testHash, false, true)
			hold, entered, recording, record := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			var o1, o2 sync.Once
			setBeforeWrite(a.claims, func(ctx context.Context) bool {
				switch ctx.Value(claimOpKindKey{}) {
				case "hold":
					o1.Do(func() { close(entered); <-hold })
				case "removing":
					o2.Do(func() { close(recording); <-record })
				}
				return true
			})
			a.claims.write("hold", `SELECT 1`)
			<-entered
			req := acquireReq(true)
			req.claims = scope
			req.MayRemove = a.mayRemove(e.config().ID)
			acq, err := e.p.Acquire(core.WithExplicitPlay(t.Context()), req)
			if !errors.Is(err, core.ErrNotCached) {
				t.Fatalf("acquire: %v", err)
			}
			scope.settle(acq, err)
			close(hold)
			<-recording // the delete's own record is being written
			if tc.take != nil {
				tc.take(t, db, a, b)
			}
			close(record)
			settleRemovals(t, scope)
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.deleted) != tc.after {
				t.Fatalf("deleted %v, want %d", f.deleted, tc.after)
			}
		})
	}
}

// Every class the rule deletes on can read an item's hash by its id.
var _ = []itemHasher{(*realDebrid)(nil), (*allDebrid)(nil), (*torBox)(nil), (*torrin)(nil)}

// A start's last check before its delete waits for nothing: a Play that
// takes the item up, or a window that passes, while the start's read of
// the item is still out keeps it.
func TestRemovalCrashRestartLastCheckWaitsForNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		during func(svc *Service, clock *atomic.Int64)
		after  int
	}{
		{"nothing changed", nil, 1},
		{"a Play takes the item up during the read", func(svc *Service, _ *atomic.Int64) {
			svc.reusePlayTrial(core.WithExplicitPlay(context.Background()), Payload{Provider: "rd", TorrentID: "T1"}, false)
		}, 0},
		{"the window passes during the read", func(_ *Service, clock *atomic.Int64) {
			clock.Store(int64(claimCleanupWindow + time.Second))
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			f := &fakeRD{cached: false}
			srv := httptest.NewServer(f.handler(t))
			defer srv.Close()
			firstRun(t, startRun(t, db, f, srv.URL, claimTestNow, nil), true, "removing", "removed")
			arm := func(state string) {
				if _, err := db.Exec(`UPDATE debrid_claims SET remove_state=?`, state); err != nil {
					t.Fatal(err)
				}
			}
			arm("")
			svc := startRun(t, db, f, srv.URL, claimTestNow.Add(5*time.Second), nil)
			arm(removeDue)
			var clock atomic.Int64
			clock.Store(int64(5 * time.Second))
			if tc.during != nil {
				var once sync.Once
				f.mu.Lock()
				f.infoHook = func(string) { once.Do(func() { tc.during(svc, &clock) }) }
				f.mu.Unlock()
			}
			c, _ := svc.claimCleanup("")
			c.now = func() time.Time { return claimTestNow.Add(time.Duration(clock.Load())) }
			svc.finishClaimCleanup(t.Context(), c)
			flushClaims(t, svc.claims)
			svc.Close()
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.deleted) != tc.after {
				t.Fatalf("deleted %v, want %d", f.deleted, tc.after)
			}
		})
	}
}

// Each reader trusts an answer only for the id it asked for: another id,
// no item, or more than one keeps the item.
func TestItemHashReadsOnlyTheAskedID(t *testing.T) {
	type shapes struct{ match, other, none, two string }
	h := testHash
	for _, tc := range []struct {
		kind string
		mk   func(url string) itemHasher
		body shapes
	}{
		{"realdebrid", func(u string) itemHasher { return newRealDebrid(testKey, fastOpts(u)) }, shapes{
			`{"id":"555","hash":"` + h + `"}`, `{"id":"556","hash":"` + h + `"}`, `{}`,
			`[{"id":"555","hash":"` + h + `"},{"id":"555","hash":"` + h + `"}]`}},
		{"alldebrid", func(u string) itemHasher { return newAllDebrid(testKey, fastOpts(u)) }, shapes{
			`{"status":"success","data":{"magnets":{"id":555,"hash":"` + h + `"}}}`,
			`{"status":"success","data":{"magnets":[{"id":556,"hash":"` + h + `"}]}}`,
			`{"status":"success","data":{"magnets":[]}}`,
			`{"status":"success","data":{"magnets":[{"id":555,"hash":"` + h + `"},{"id":555,"hash":"` + h + `"}]}}`}},
		{"torbox", func(u string) itemHasher { return newTorBox(testKey, fastOpts(u)) }, shapes{
			`{"success":true,"data":{"id":555,"hash":"` + h + `"}}`, `{"success":true,"data":{"id":556,"hash":"` + h + `"}}`,
			`{"success":true,"data":null}`,
			`{"success":true,"data":[{"id":555,"hash":"` + h + `"},{"id":555,"hash":"` + h + `"}]}`}},
		{"torrin", func(u string) itemHasher { return newTorrin(testKey, fastOpts(u)) }, shapes{
			`{"id":"555","info_hash":"` + h + `"}`, `{"id":"556","info_hash":"` + h + `"}`, `{}`,
			`[{"id":"555","info_hash":"` + h + `"},{"id":"555","info_hash":"` + h + `"}]`}},
	} {
		for _, row := range []struct {
			name, body string
			ok         bool
		}{{"same id", tc.body.match, true}, {"another id", tc.body.other, false}, {"no item", tc.body.none, false}, {"two items", tc.body.two, false}} {
			t.Run(tc.kind+"/"+row.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, row.body)
				}))
				defer srv.Close()
				got, err := tc.mk(srv.URL).itemHash(t.Context(), "555")
				if ok := err == nil && got == h; ok != row.ok {
					t.Fatalf("hash %q err %v, want trusted %v", got, err, row.ok)
				}
			})
		}
	}
}

// A start marks every due row pending before it works on any: a Play that
// takes up the second row's item while the first row's delete is still
// being checked keeps it.
func TestRemovalCrashRestartArmsEveryRowFirst(t *testing.T) {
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
SELECT 'second', provider_id, provider_kind, account_fp, ?, node_id, install_id, purpose, state, sent_at, acked_at, 'T2', item_kind, origin, proof, outcome, cached_only, cleanup_due, remove_state, lane, site FROM debrid_claims`, other); err != nil {
		t.Fatal(err)
	}
	svc := startRun(t, db, f, srv.URL, claimTestNow.Add(5*time.Second), nil)
	if _, err := db.Exec(`UPDATE debrid_claims SET remove_state=?, cleanup_due=?`, removeDue, claimTestNow.Add(claimCleanupWindow).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var taken atomic.Value
	var once sync.Once
	f.mu.Lock()
	f.infoHook = func(id string) {
		once.Do(func() {
			next := map[string]string{"T1": "T2", "T2": "T1"}[id]
			taken.Store(next)
			svc.reusePlayTrial(core.WithExplicitPlay(context.Background()), Payload{Provider: "rd", TorrentID: next}, false)
		})
	}
	f.mu.Unlock()
	c, _ := svc.claimCleanup("")
	svc.finishClaimCleanup(t.Context(), c)
	flushClaims(t, svc.claims)
	svc.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.deleted) != 1 || f.deleted[0] == taken.Load() {
		t.Fatalf("deleted %v, want only the item not taken up (taken %v)", f.deleted, taken.Load())
	}
}

// A removal vetoed after its settlement armed the row (removal switched
// off, the item in use or protected, or the rule) settles the row kept: a
// start inside the window never reverses that decision.
func TestRemovalCrashVetoIsFinal(t *testing.T) {
	db := store.OpenTest(t)
	f := &fakeRD{cached: false}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	svc := startRun(t, db, f, srv.URL, claimTestNow, nil)
	e := svc.active()[0]
	scope := svc.claimScope(e, testHash, false, true)
	release := crashDrops(t, svc.claims)
	req := acquireReq(true)
	req.claims = scope
	var checks atomic.Int32
	// Free at the decision, protected (a pin, a lease) by the time the
	// deferred decision runs.
	req.MayRemove = func(context.Context, string) bool { return checks.Add(1) == 1 }
	acq, err := e.p.Acquire(core.WithExplicitPlay(t.Context()), req)
	if !errors.Is(err, core.ErrNotCached) {
		t.Fatalf("acquire: %v", err)
	}
	scope.settle(acq, err) // armed: the removal still waits for the claim
	release()
	settleRemovals(t, scope)
	svc.Close() // crash
	if checks.Load() < 2 {
		t.Fatal("the deferred decision never ran")
	}
	if r := readCrashRow(t, db); r.removeState != removeKept {
		t.Fatalf("after the veto %+v, want %q", r, removeKept)
	}
	startRun(t, db, f, srv.URL, claimTestNow.Add(5*time.Second), nil).Close()
	if len(f.deleted) != 0 {
		t.Fatalf("deleted %v after a veto", f.deleted)
	}
}

// A Play trial carries protection a start cannot check again (the Play's
// owner choice and owner pins live in its session): it is never armed for
// a start.
func TestRemovalProtectedPlayTrialIsNotArmed(t *testing.T) {
	for _, protected := range []bool{false, true} {
		db := store.OpenTest(t)
		scope := claimTestScope(db, config.DebridRealDebrid, true)
		ctx := core.WithExplicitPlay(t.Context())
		if protected {
			ctx = context.WithValue(ctx, playTrialsKey{}, NewPlaybackTrials(func(Payload) bool { return false }))
		}
		a := scope.begin()
		a.send(ctx)
		flushClaims(t, scope.w)
		release := crashDrops(t, scope.w)
		a.ack(claimAnswer{itemID: "T1", itemKind: itemTorrent, origin: originCreated, proof: proofStrong})
		req := AcquireRequest{claims: scope, RemoveUncached: true}
		req.removeTrial(ctx, a, reasonUncachedTrial, "T1", nil, func(context.Context, string) error { return nil })
		a.mu.Lock()
		due := a.cleanupDueLocked()
		a.mu.Unlock()
		release()
		settleRemovals(t, scope)
		if (due != 0) == protected {
			t.Fatalf("protected %v: cleanup due %d", protected, due)
		}
	}
}
