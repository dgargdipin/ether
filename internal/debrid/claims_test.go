package debrid

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func claimTestScope(db *sql.DB, kind string, cachedOnly bool) *claimScope {
	return &claimScope{w: newClaimWriter(db, nil), now: func() time.Time { return claimTestNow }, providerID: kind + "-1",
		kind: kind, accountFP: "fp-" + kind, hash: testHash, installID: claimTestInstall, purpose: purposeTrial,
		cachedOnly: cachedOnly, site: "acquire"}
}

// askCtx is an owner's console check: the Ask lane.
func askCtx() context.Context {
	return core.WithIndexerPurpose(context.Background(), core.IndexerPurposeConsole)
}

type claimRowView struct {
	kind, state, lane, itemID, itemKind, altID, origin, proof, evidence, outcome, removedBy, install, selection string
}

func readClaims(t *testing.T, db *sql.DB) []claimRowView {
	t.Helper()
	rows, err := db.Query(`SELECT provider_kind, state, lane, item_id, item_kind, alt_id, origin, proof, evidence, outcome, removed_by, install_id, selection FROM debrid_claims ORDER BY sent_at, claim_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []claimRowView
	for rows.Next() {
		var r claimRowView
		if err := rows.Scan(&r.kind, &r.state, &r.lane, &r.itemID, &r.itemKind, &r.altID, &r.origin, &r.proof, &r.evidence, &r.outcome, &r.removedBy, &r.install, &r.selection); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// claimCase is one provider kind's fake and the claim its add should leave.
type claimCase struct {
	kind        string
	handler     func(t *testing.T) http.Handler
	provider    func(base string) Provider
	req         func() AcquireRequest
	itemKind    string
	item, alt   string
	origin      string
	proof       string
	wantErr     bool
	itemAnyNon0 bool
}

func claimCases() []claimCase {
	return []claimCase{
		{kind: config.DebridRealDebrid, handler: func(t *testing.T) http.Handler { return (&fakeRD{cached: true}).handler(t) },
			provider: func(b string) Provider { return newRealDebrid(testKey, fastOpts(b)) }, req: func() AcquireRequest { return acquireReq(true) },
			itemKind: itemTorrent, item: "T1", origin: originCreated, proof: proofStrong},
		{kind: config.DebridAllDebrid, handler: func(t *testing.T) http.Handler { return (&fakeAD{ready: true}).handler(t) },
			provider: func(b string) Provider { return newAllDebrid(testKey, fastOpts(b)) }, req: func() AcquireRequest { return acquireReq(true) },
			itemKind: itemTorrent, item: "555", origin: originCreated, proof: proofPartial},
		{kind: config.DebridTorBox, handler: func(t *testing.T) http.Handler { return (&fakeTorBox{cached: true}).handler(t) },
			provider: func(b string) Provider { return newTorBox(testKey, fastOpts(b)) }, req: func() AcquireRequest { return episodeReq(true) },
			itemKind: itemTorrent, item: "77", origin: originUnknown, proof: proofNone},
		{kind: config.DebridDebridLink, handler: func(t *testing.T) http.Handler { return (&fakeDL{cached: true}).handler(t) },
			provider: func(b string) Provider { return newDebridLink(testKey, fastOpts(b)) }, req: func() AcquireRequest { return episodeReq(true) },
			itemKind: itemTorrent, itemAnyNon0: true, origin: originUnknown, proof: proofNone},
		{kind: config.DebridOffcloud, handler: func(t *testing.T) http.Handler { return (&fakeOC{cached: true}).handler(t) },
			provider: func(b string) Provider { return newOffcloud(testKey, fastOpts(b)) }, req: func() AcquireRequest { return episodeReq(true) },
			itemKind: itemTorrent, itemAnyNon0: true, origin: originUnknown, proof: proofNone},
		{kind: config.DebridPremiumize, handler: func(t *testing.T) http.Handler { var n int; return premiumizeHandler(t, &n) },
			provider: func(b string) Provider { return newPremiumize(testKey, fastOpts(b)) }, req: func() AcquireRequest { return acquireReq(false) },
			itemKind: itemTransfer, alt: "x", origin: originUnknown, proof: proofNone, wantErr: true},
		{kind: config.DebridDebridge, handler: func(*testing.T) http.Handler { return debridgeStreamHandler() },
			provider: func(b string) Provider { return newDebridge(testKey, fastOpts(b)) }, req: func() AcquireRequest { return acquireReq(true) },
			itemKind: itemStream, item: testHash, origin: originUnknown, proof: proofNone},
	}
}

// tbDatedHandler answers createtorrent with a fixed Date and lists the item
// with createdAt.
func tbDatedHandler(date, createdAt string) http.Handler { return tbListedHandler(date, createdAt, 77) }

// tbListedHandler is tbDatedHandler whose listing answers with item id
// listed (the add answers 77).
func tbListedHandler(date, createdAt string, listed int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/torrents/createtorrent":
			w.Header().Set("Date", date)
			tbOK(w, `{"torrent_id":77}`)
		case "/torrents/mylist":
			tbOK(w, fmt.Sprintf(`{"id":%d,"hash":"%s","created_at":%s,"download_present":true,"download_finished":true,"files":[{"id":0,"name":"Movie.2024/Movie.2024.mkv","size":3000000000}]}`, listed, testHash, createdAt))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

// runClaimCase runs one Acquire against a fresh fake and returns the
// provider requests it made.
func runClaimCase(t *testing.T, tc claimCase, ctx context.Context, scope *claimScope) ([]string, *Acquired, error) {
	t.Helper()
	var log requestLog
	srv := httptest.NewServer(log.wrap(tc.handler(t)))
	defer srv.Close()
	req := tc.req()
	req.claims = scope
	acq, err := tc.provider(srv.URL).Acquire(ctx, req)
	scope.settle(acq, err)
	return log.snapshot(), acq, err
}

// Every provider kind leaves one claim for its add, completed with the
// item its answer named and what that answer proves.
func TestClaimRowsForEveryProviderKind(t *testing.T) {
	for _, tc := range claimCases() {
		t.Run(tc.kind, func(t *testing.T) {
			db := store.OpenTest(t)
			scope := claimTestScope(db, tc.kind, !tc.wantErr)
			_, _, err := runClaimCase(t, tc, context.Background(), scope)
			if (err != nil) != tc.wantErr {
				t.Fatalf("acquire: %v", err)
			}
			flushClaims(t, scope.w)
			rows := readClaims(t, db)
			if len(rows) != 1 {
				t.Fatalf("claims %+v, want one", rows)
			}
			r := rows[0]
			if r.kind != tc.kind || r.state != claimAcked || r.lane != "play" || r.itemKind != tc.itemKind || r.install != claimTestInstall ||
				r.origin != tc.origin || r.proof != tc.proof || r.altID != tc.alt {
				t.Fatalf("claim %+v, want %+v", r, tc)
			}
			if tc.itemAnyNon0 && r.itemID == "" || !tc.itemAnyNon0 && r.itemID != tc.item {
				t.Fatalf("claim item %q, want %q", r.itemID, tc.item)
			}
			if want := map[bool]string{false: "ready", true: "pending"}[tc.wantErr]; r.outcome != want {
				t.Fatalf("outcome %q, want %q", r.outcome, want)
			}
			if strings.Contains(r.selection, "://") {
				t.Fatalf("selection %q is a provider link", r.selection)
			}
			if hasDate := strings.Contains(r.evidence, `"date":`); hasDate == (tc.kind == config.DebridAllDebrid) {
				t.Fatalf("evidence %q: the answer's Date is kept except on AllDebrid", r.evidence)
			}
		})
	}
}

// Claims add no provider request: every acquisition sends the requests it
// sent before claims existed (recorded in claims_base_test.go), in the
// same order, on Play and on Ask, and each add leaves one claim.
func TestClaimsAddNoProviderRequest(t *testing.T) {
	for _, tc := range baseCases() {
		t.Run(tc.name, func(t *testing.T) {
			untracked := claimsUntracked.Load()
			for _, ctx := range []context.Context{context.Background(), askCtx()} {
				db := store.OpenTest(t)
				scope := claimTestScope(db, strings.Split(tc.name, "/")[0], true)
				log, _, acq, err := runBaseLog(t, tc, ctx, func(r *AcquireRequest) { r.claims = scope })
				scope.settle(acq, err)
				settleRemovals(t, scope)
				if on, want := log.snapshot(), ruleRequests(tc, true); errText(err) != tc.err || !slices.Equal(on, want) {
					t.Fatalf("requests with claims\n%q (%v)\nbefore claims, under the removal rule\n%q", on, err, want)
				}
				flushClaims(t, scope.w)
				if n := len(readClaims(t, db)); n != 1 {
					t.Fatalf("%d claims, want 1", n)
				}
			}
			if got := claimsUntracked.Load(); got != untracked {
				t.Fatalf("an add reached call() without a claim (%d)", got-untracked)
			}
		})
	}
}

// A plugin provider's add is claimed through the exported calls the adapter
// uses. Its row is queued, never waited for, even with the writer stuck;
// its answer proves nothing (an Added flag is not proof), so the removal
// rule keeps the item and no removal is recorded.
func TestPluginAddClaim(t *testing.T) {
	db := store.OpenTest(t)
	scope := claimTestScope(db, "plugin:demo", true)
	release := stallWriter(t, scope.w)
	req := AcquireRequest{claims: scope, RemoveUncached: true}
	c := req.ClaimAdd(askCtx()) // returns with the writer stuck
	if c == nil {
		t.Fatal("no claim")
	}
	c.Answered("P1", true, nil)
	var removedIDs []string
	remove := func(_ context.Context, id string) error { removedIDs = append(removedIDs, id); return nil }
	if req.RemoveAdded(context.Background(), c, "P1", remove) || len(removedIDs) != 0 {
		t.Fatalf("removal %v", removedIDs)
	}
	release()
	flushClaims(t, scope.w)
	rows := readClaims(t, db)
	if len(rows) != 1 || rows[0].itemID != "P1" || rows[0].itemKind != itemPlugin || rows[0].origin != originUnknown ||
		rows[0].state != claimAcked || rows[0].removedBy != "" || rows[0].lane != "ask" {
		t.Fatalf("claims %+v", rows)
	}
	// Removal off, or the item in use: no delete, as before.
	off := AcquireRequest{claims: scope}
	inUse := AcquireRequest{claims: scope, RemoveUncached: true, MayRemove: func(context.Context, string) bool { return false }}
	if off.RemoveAdded(context.Background(), nil, "P2", remove) || inUse.RemoveAdded(context.Background(), nil, "P3", remove) || len(removedIDs) != 0 {
		t.Fatalf("removed %v", removedIDs)
	}
	var none *AddClaim
	none.Answered("P2", true, nil) // a request without claims records nothing
	if c := (AcquireRequest{}).ClaimAdd(context.Background()); c != nil {
		t.Fatalf("no scope: %v", c)
	}
}

// claimRestart is the next start after a crash: a new writer marks this
// installation's rows still "sent" as unclear.
func claimRestart(t *testing.T, db *sql.DB) []claimRowView {
	t.Helper()
	w := newClaimWriter(db, nil)
	w.markStale(claimTestInstall, "", claimTestNow.Add(time.Minute))
	flushClaims(t, w)
	return readClaims(t, db)
}

// The process stops after the provider accepted an add whose "sent" row had
// reached disk, before the ack was written: the next start marks the row
// unclear, with no item id, so nothing can ever name the item as Ether's.
func TestClaimCrashAfterSentRowCommittedLeavesUnclear(t *testing.T) {
	db := store.OpenTest(t)
	f := &fakeRD{cached: true}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	scope := claimTestScope(db, config.DebridRealDebrid, true)
	writes := 0
	scope.w.beforeWrite = func(context.Context) bool { writes++; return writes == 1 } // only the "sent" row reaches disk
	req := acquireReq(true)
	req.claims = scope
	if _, err := newRealDebrid(testKey, fastOpts(srv.URL)).Acquire(askCtx(), req); err != nil {
		t.Fatal(err)
	}
	flushClaims(t, scope.w)
	if f.adds != 1 {
		t.Fatalf("adds %d", f.adds)
	}
	rows := claimRestart(t, db)
	if len(rows) != 1 || rows[0].state != claimUnclear || rows[0].itemID != "" {
		t.Fatalf("after restart %+v", rows)
	}
}

// The process stops after the provider accepted an add whose "sent" row was
// still queued (it never reached disk): there is no row at all after the
// next start, so no claim names the item and nothing keyed on claims can
// remove it. The record never waits for the row, so this window exists on
// every lane.
func TestClaimCrashBeforeSentRowCommittedLeavesNoRow(t *testing.T) {
	db := store.OpenTest(t)
	f := &fakeRD{cached: true}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	scope := claimTestScope(db, config.DebridRealDebrid, true)
	scope.w.beforeWrite = func(context.Context) bool { return false }
	req := acquireReq(true)
	req.claims = scope
	if _, err := newRealDebrid(testKey, fastOpts(srv.URL)).Acquire(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	flushClaims(t, scope.w)
	if f.adds != 1 {
		t.Fatalf("adds %d", f.adds)
	}
	if rows := claimRestart(t, db); len(rows) != 0 {
		t.Fatalf("after restart %+v", rows)
	}
}

// The process stops after the "sent" row committed and before the add
// request left: the next start marks the row unclear, as in the crash after
// the provider accepted. The disk cannot tell the two apart; nothing was
// added.
func TestClaimCrashBeforeRequestSentLeavesUnclear(t *testing.T) {
	db := store.OpenTest(t)
	scope := claimTestScope(db, config.DebridRealDebrid, true)
	att := scope.begin()
	claimSend(att.bind(askCtx())) // what call() does right before the request leaves
	flushClaims(t, scope.w)
	rows := claimRestart(t, db)
	if len(rows) != 1 || rows[0].state != claimUnclear || rows[0].itemID != "" || rows[0].outcome != "" {
		t.Fatalf("after restart %+v", rows)
	}
}

// The process stops after the ack committed and before the outcome: the row
// stays acked, created with strong proof, with no outcome and no cleanup
// due (only a failed settlement arms it), and the next start leaves it so
// (only "sent" rows are marked). Retention never deletes it, and the
// startup cleanup never takes it up.
func TestClaimCrashAfterAckBeforeOutcomeLeavesAckedWithoutOutcome(t *testing.T) {
	db := store.OpenTest(t)
	f := &fakeRD{cached: true}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	scope := claimTestScope(db, config.DebridRealDebrid, true)
	writes := 0
	scope.w.beforeWrite = func(context.Context) bool { writes++; return writes <= 2 } // the "sent" row and the ack
	req := acquireReq(true)
	req.claims = scope
	acq, err := newRealDebrid(testKey, fastOpts(srv.URL)).Acquire(askCtx(), req)
	if err != nil {
		t.Fatal(err)
	}
	scope.settle(acq, err)
	flushClaims(t, scope.w)
	rows := claimRestart(t, db)
	if len(rows) != 1 || rows[0].state != claimAcked || rows[0].itemID == "" || rows[0].origin != originCreated ||
		rows[0].proof != proofStrong || rows[0].outcome != "" {
		t.Fatalf("after restart %+v", rows)
	}
	var due int64
	if err := db.QueryRow(`SELECT cleanup_due FROM debrid_claims`).Scan(&due); err != nil || due != 0 {
		t.Fatalf("cleanup_due %d (%v)", due, err)
	}
	var prunable int
	if err := db.QueryRow(`SELECT COUNT(*) FROM debrid_claims WHERE ` + claimPrunable).Scan(&prunable); err != nil || prunable != 0 {
		t.Fatalf("prunable %d (%v)", prunable, err)
	}
}

// An ack lost while the row's "sent" statement is still queued (the queue
// was full, or the writer was closing) never loses the row: it is written
// as unclear, with no item.
func TestClaimAckLostBeforeRowWrittenLeavesUnclear(t *testing.T) {
	for _, how := range []string{"queue-full", "closed"} {
		t.Run(how, func(t *testing.T) {
			db := store.OpenTest(t)
			scope := claimTestScope(db, config.DebridRealDebrid, true)
			w := scope.w
			release := stallWriter(t, w)
			att := scope.begin()
			att.send(askCtx())
			closed := make(chan struct{})
			switch how {
			case "queue-full":
				for w.enqueue(claimOp{kind: "fill"}) {
				}
			case "closed":
				go func() {
					w.close(context.Background())
					close(closed)
				}()
				waitFor(t, "the writer is closed", func() bool {
					w.mu.Lock()
					defer w.mu.Unlock()
					return w.closed
				})
			}
			att.ack(claimAnswer{itemID: "X1", itemKind: itemTorrent, origin: originCreated, proof: proofStrong})
			if !att.lost.Load() {
				t.Fatal("the ack was taken")
			}
			release()
			if how == "closed" {
				<-closed
			} else {
				flushClaims(t, w)
			}
			rows := readClaims(t, db)
			if len(rows) != 1 || rows[0].state != claimUnclear || rows[0].itemID != "" {
				t.Fatalf("claims %+v", rows)
			}
		})
	}
}

// An ack lost while its row's insert is already being written (the insert
// passed gate as "sent", and did not commit yet) still leaves the row
// unclear once the insert commits, even with the queue full or the writer
// closing.
func TestClaimAckLostWhileInsertInFlightLeavesUnclear(t *testing.T) {
	for _, how := range []string{"queue-full", "closed"} {
		t.Run(how, func(t *testing.T) {
			db := store.OpenTest(t)
			scope := claimTestScope(db, config.DebridRealDebrid, true)
			w := scope.w
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			w.beforeWrite = func(context.Context) bool {
				once.Do(func() { // the insert: gate ran, the statement has not
					close(entered)
					<-release
				})
				return true
			}
			att := scope.begin()
			att.send(askCtx())
			<-entered
			closed := make(chan struct{})
			switch how {
			case "queue-full":
				for w.enqueue(claimOp{kind: "fill"}) {
				}
			case "closed":
				go func() {
					w.close(context.Background())
					close(closed)
				}()
				waitFor(t, "the writer is closed", func() bool {
					w.mu.Lock()
					defer w.mu.Unlock()
					return w.closed
				})
			}
			att.ack(claimAnswer{itemID: "X1", itemKind: itemTorrent, origin: originCreated, proof: proofStrong})
			if !att.lost.Load() || att.saved.Load() {
				t.Fatalf("lost=%v saved=%v, want the ack lost before the insert committed", att.lost.Load(), att.saved.Load())
			}
			close(release)
			if how == "closed" {
				<-closed
			} else {
				flushClaims(t, w)
			}
			rows := readClaims(t, db)
			if len(rows) != 1 || rows[0].state != claimUnclear || rows[0].itemID != "" {
				t.Fatalf("claims %+v", rows)
			}
		})
	}
}

// A plugin answer that says the call added nothing is no add: the row ends
// not-added (retention deletes it) and is not counted among adds.
func TestPluginAnswerNotAddedIsNoAdd(t *testing.T) {
	db := store.OpenTest(t)
	scope := claimTestScope(db, "plugin:demo", true)
	req := AcquireRequest{claims: scope}
	before := claimAdds.String()
	for _, id := range []string{"P7", ""} {
		c := req.ClaimAdd(askCtx())
		if c = req.ClaimAnswered(askCtx(), c, id, false, nil); c == nil {
			t.Fatal("no claim")
		}
	}
	scope.settle(&Acquired{TorrentID: "P7"}, nil)
	flushClaims(t, scope.w)
	rows := readClaims(t, db)
	if len(rows) != 2 || rows[0].state != claimNotAdded || rows[1].state != claimNotAdded {
		t.Fatalf("claims %+v", rows)
	}
	if after := claimAdds.String(); after != before {
		t.Fatalf("adds counted: %s -> %s", before, after)
	}
}

// Through the service, a claims table that fails changes nothing an
// acquisition does: an Ask acquisition and a queued download send the same
// requests and leave the same remembered answers, verdicts, add pacing,
// pause and breaker state as with the table working.
func TestServiceClaimWriteFailureChangesNothing(t *testing.T) {
	type trace struct {
		requests                []string
		errs                    [2]string
		answers, uncached, rows int
		paused                  bool
		state                   string
	}
	run := func(failing bool) trace {
		db := store.OpenTest(t)
		if failing {
			if _, err := db.Exec(`DROP TABLE debrid_claims`); err != nil {
				t.Fatal(err)
			}
		}
		var log requestLog
		f := &fakeRD{cached: true}
		srv := httptest.NewServer(log.wrap(f.handler(t)))
		defer srv.Close()
		cfg := config.Debrid{CachedOnly: true, RemoveUncached: true, Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: testKey, Enabled: true}}}
		svc := NewService(cfg, Options{DB: db, Now: func() time.Time { return claimTestNow }, NewProvider: func(_ config.DebridProvider, o ProviderOptions) (Provider, error) {
			fast := fastOpts(srv.URL)
			o.BaseURL, o.PollInterval, o.ReadyPolls, o.RealDebridAddSpacing = fast.BaseURL, fast.PollInterval, fast.ReadyPolls, fast.RealDebridAddSpacing
			return newRealDebrid(testKey, o), nil
		}})
		defer svc.Close()
		rel := core.Release{ID: "r1", Name: "Movie.2024.1080p", Protocol: core.ProtocolTorrent, InfoHash: testHash}
		var tr trace
		_, err := svc.Acquire(askCtx(), rel)
		tr.errs[0] = errText(err)
		rel.ID = "r2"
		_, err = svc.QueueDownload(askCtx(), rel)
		tr.errs[1] = errText(err)
		tr.requests = log.snapshot()
		_ = db.QueryRow(`SELECT COUNT(*) FROM debrid_answers`).Scan(&tr.answers)
		_ = db.QueryRow(`SELECT COUNT(*) FROM debrid_torrents WHERE cached=0`).Scan(&tr.uncached)
		_ = db.QueryRow(`SELECT COUNT(*) FROM debrid_rd_add_pacing`).Scan(&tr.rows)
		e := svc.active()[0]
		e.mu.Lock()
		tr.paused, tr.state = !e.addsUntil.IsZero(), e.state
		e.mu.Unlock()
		return tr
	}
	ok, failing := run(false), run(true)
	if !slices.Contains(ok.requests, "POST /torrents/addMagnet magnet=magnet%3A%3Fxt%3Durn%3Abtih%3Aabababababababababababababababababababab") {
		t.Fatalf("no add with the table working: %q", ok.requests)
	}
	if !slices.Equal(ok.requests, failing.requests) || ok.errs != failing.errs || ok.answers != failing.answers || ok.uncached != failing.uncached ||
		ok.rows != failing.rows || ok.paused != failing.paused || ok.state != failing.state {
		t.Fatalf("table failing\n%+v\nworking\n%+v", failing, ok)
	}
}

// TorBox: the item's created_at, read in the readiness poll Acquire already
// makes, is compared with the add answer's Date.
func TestTorBoxClaimRecordsDateAndCreatedAt(t *testing.T) {
	const date = "Sun, 13 Dec 2026 20:01:32 GMT"
	for _, tc := range []struct {
		created       string
		origin, proof string
		evidence      bool
	}{
		{`"2026-12-13T20:01:31Z"`, originCreated, proofPartial, true},
		{`"2026-12-13T19:00:00Z"`, originReused, proofStrong, true},
		{`"1765656091"`, originUnknown, proofNone, false}, // not a timestamp: no evidence, no error
	} {
		db := store.OpenTest(t)
		scope := claimTestScope(db, config.DebridTorBox, true)
		_, _, err := runClaimCase(t, claimCase{handler: func(*testing.T) http.Handler { return tbDatedHandler(date, tc.created) },
			provider: func(b string) Provider { return newTorBox(testKey, fastOpts(b)) }, req: func() AcquireRequest { return acquireReq(true) }},
			context.Background(), scope)
		if err != nil {
			t.Fatal(err)
		}
		flushClaims(t, scope.w)
		rows := readClaims(t, db)
		if len(rows) != 1 || rows[0].origin != tc.origin || rows[0].proof != tc.proof || rows[0].itemID != "77" ||
			strings.Contains(rows[0].evidence, `"created_at":`) != tc.evidence || !strings.Contains(rows[0].evidence, `"date":"2026-12-13T20:01:32Z"`) {
			t.Fatalf("created %s: claims %+v", tc.created, rows)
		}
	}
}

// A listing that answers with another item's id proves nothing about this
// add: no origin, no proof, no created_at evidence.
func TestTorBoxClaimIgnoresOtherItemsCreatedAt(t *testing.T) {
	db := store.OpenTest(t)
	scope := claimTestScope(db, config.DebridTorBox, true)
	_, _, err := runClaimCase(t, claimCase{handler: func(*testing.T) http.Handler {
		return tbListedHandler("Sun, 13 Dec 2026 20:01:32 GMT", `"2026-12-13T19:00:00Z"`, 78)
	},
		provider: func(b string) Provider { return newTorBox(testKey, fastOpts(b)) }, req: func() AcquireRequest { return acquireReq(true) }},
		context.Background(), scope)
	if err != nil {
		t.Fatal(err)
	}
	flushClaims(t, scope.w)
	rows := readClaims(t, db)
	if len(rows) != 1 || rows[0].itemID != "77" || rows[0].origin != originUnknown || rows[0].proof != proofNone || strings.Contains(rows[0].evidence, "created_at") {
		t.Fatalf("claims %+v", rows)
	}
}

func TestTorBoxCreatedProof(t *testing.T) {
	date := time.Date(2026, 12, 13, 20, 1, 32, 0, time.UTC)
	for _, tc := range []struct {
		createdAt     string
		date          time.Time
		held          bool
		origin, proof string
		evidence      string
	}{
		{"2026-12-13T20:01:31Z", date, false, originCreated, proofPartial, "2026-12-13T20:01:31Z"},
		{"2026-12-13T20:01:32Z", date, false, originCreated, proofPartial, "2026-12-13T20:01:32Z"},
		// After the answer's Date: no truncation widens the window.
		{"2026-12-13T20:01:32.700Z", date, false, originUnknown, proofNone, "2026-12-13T20:01:32.700Z"},
		{"2026-12-13T20:01:30.500Z", date, false, originReused, proofStrong, "2026-12-13T20:01:30.500Z"},
		{"2026-12-13T20:01:30Z", date, false, originReused, proofStrong, "2026-12-13T20:01:30Z"},
		{"2026-12-13T20:01:33Z", date, false, originUnknown, proofNone, "2026-12-13T20:01:33Z"},
		// The last account listing showed the hash: never created by this add.
		{"2026-12-13T20:01:31Z", date, true, originReused, proofPartial, "2026-12-13T20:01:31Z"},
		{"2026-12-13T20:01:31Z", time.Time{}, false, originUnknown, proofNone, "2026-12-13T20:01:31Z"},
		{"", date, false, originUnknown, proofNone, ""},
		{"yesterday", date, false, originUnknown, proofNone, ""},
		{"1765656091", date, false, originUnknown, proofNone, ""},
	} {
		tb := &tbTorrent{CreatedAt: tc.createdAt}
		origin, proof, ev := tb.createdProof(tc.date, tc.held)
		if origin != tc.origin || proof != tc.proof || ev["created_at"] != tc.evidence {
			t.Errorf("%q at %v held %v: %s/%s %v", tc.createdAt, tc.date, tc.held, origin, proof, ev)
		}
		// Recorded as created exactly when removal would treat it as made by this add.
		if created := !tc.held && tb.createdSince(tc.date); created != (origin == originCreated) {
			t.Errorf("%q at %v held %v: proof %s, removal rule %v", tc.createdAt, tc.date, tc.held, origin, created)
		}
	}
}

// An add of a hash the last account listing showed is never recorded as
// created by this add, even with a created_at inside the window.
func TestTorBoxClaimListedHashNotCreated(t *testing.T) {
	db := store.OpenTest(t)
	scope := claimTestScope(db, config.DebridTorBox, true)
	_, _, err := runClaimCase(t, claimCase{handler: func(*testing.T) http.Handler {
		return tbDatedHandler("Sun, 13 Dec 2026 20:01:32 GMT", `"2026-12-13T20:01:31Z"`)
	},
		provider: func(b string) Provider {
			p := newTorBox(testKey, fastOpts(b))
			p.list.noteListing(claimTestNow, []string{testHash})
			return p
		}, req: func() AcquireRequest { return acquireReq(true) }},
		context.Background(), scope)
	if err != nil {
		t.Fatal(err)
	}
	flushClaims(t, scope.w)
	rows := readClaims(t, db)
	if len(rows) != 1 || rows[0].origin != originReused || rows[0].proof != proofPartial || !strings.Contains(rows[0].evidence, `"listed":"true"`) {
		t.Fatalf("claims %+v", rows)
	}
}

// A statement of a row that is lost (dropped, or refused by the database)
// leaves the row no healthier than "unclear": a later completion of an add
// whose ack was lost marks it unclear instead of answered.
func TestClaimLostAckLeavesUnclear(t *testing.T) {
	db := store.OpenTest(t)
	f := &fakeRD{cached: true}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	scope := claimTestScope(db, config.DebridRealDebrid, true)
	writes := 0
	scope.w.beforeWrite = func(context.Context) bool { writes++; return writes != 2 } // the ack is lost
	req := acquireReq(true)
	req.claims = scope
	acq, err := newRealDebrid(testKey, fastOpts(srv.URL)).Acquire(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	scope.settle(acq, err)
	flushClaims(t, scope.w)
	if rows := readClaims(t, db); len(rows) != 1 || rows[0].state != claimUnclear || rows[0].itemID != "" || rows[0].outcome != "" {
		t.Fatalf("claims %+v", rows)
	}
	committed := true
	scope.attempts[0].whenAckKnown(func(c bool) { committed = c })
	if committed {
		t.Fatal("a lost ack reads as committed")
	}
}

// Real-Debrid proves creation only by a 201 answer.
func TestRealDebridClaimNeeds201(t *testing.T) {
	db := store.OpenTest(t)
	base := (&fakeRD{cached: true}).handler(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/torrents/addMagnet" {
			w = statusRewriter{ResponseWriter: w, from: http.StatusCreated, to: http.StatusOK}
		}
		base.ServeHTTP(w, r)
	}))
	defer srv.Close()
	scope := claimTestScope(db, config.DebridRealDebrid, true)
	req := acquireReq(true)
	req.claims = scope
	if _, err := newRealDebrid(testKey, fastOpts(srv.URL)).Acquire(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	flushClaims(t, scope.w)
	if rows := readClaims(t, db); len(rows) != 1 || rows[0].origin != originUnknown || rows[0].proof != proofNone || !strings.Contains(rows[0].evidence, `"status":"200"`) {
		t.Fatalf("claims %+v", rows)
	}
}

type statusRewriter struct {
	http.ResponseWriter
	from, to int
}

func (s statusRewriter) WriteHeader(code int) {
	if code == s.from {
		code = s.to
	}
	s.ResponseWriter.WriteHeader(code)
}

// AllDebrid: an upload answered with a new id while the account held only
// failed copies of the hash says so; it did not lack the hash.
func TestAllDebridClaimHeldOnlyFailed(t *testing.T) {
	db := store.OpenTest(t)
	f := &fakeAD{ready: true, held: []fakeADMagnet{{id: 9, status: 7}}, uploadID: 555}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	scope := claimTestScope(db, config.DebridAllDebrid, true)
	req := acquireReq(true)
	req.claims = scope
	if _, err := newAllDebrid(testKey, fastOpts(srv.URL)).Acquire(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	flushClaims(t, scope.w)
	if rows := readClaims(t, db); len(rows) != 1 || rows[0].itemID != "555" || rows[0].origin != originCreated ||
		!strings.Contains(rows[0].evidence, "held only failed copies") {
		t.Fatalf("claims %+v", rows)
	}
}

func TestRawID(t *testing.T) {
	for raw, want := range map[string]string{`"abc"`: "abc", `123`: "123", `null`: "", `{}`: "", ``: ""} {
		if got := rawID([]byte(raw)); got != want {
			t.Errorf("rawID(%s) = %q, want %q", raw, got, want)
		}
	}
}

func torBoxService(t *testing.T, db *sql.DB, handler http.Handler) *Service {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	p := newTorBox(testKey, fastOpts(srv.URL))
	cfg := config.Debrid{CachedOnly: true, RemoveUncached: true, Providers: []config.DebridProvider{{ID: "tb", Kind: config.DebridTorBox, APIKey: testKey, Enabled: true}}}
	svc := NewService(cfg, Options{DB: db, Now: func() time.Time { return claimTestNow }, InstallID: claimTestInstall,
		NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) { return p, nil }})
	t.Cleanup(svc.Close)
	return svc
}

var tbEpisode = core.Release{ID: "ep2", Name: "Show.S01", Protocol: core.ProtocolTorrent, InfoHash: testHash, Target: &core.ReleaseTarget{Season: 1, Episode: 2}}

// Provisioning that reaches call() without a claim (a Debridge link
// refresh) is counted, as is a plugin answer that added without one.
func TestUntrackedProvisioningCounted(t *testing.T) {
	before := claimsUntracked.Load()
	claimSend(context.Background())
	NoteUntrackedAdd()
	if got := claimsUntracked.Load() - before; got != 2 {
		t.Fatalf("untracked %d, want 2", got)
	}
}

// An AllDebrid upload answer whose magnet carries no id is never an
// acknowledgement: the row ends unclear with no item.
func TestAllDebridAnswerWithoutIDLeavesUnclear(t *testing.T) {
	db := store.OpenTest(t)
	base := (&fakeAD{}).handler(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v4/magnet/upload" {
			fmt.Fprint(w, `{"status":"success","data":{"magnets":[{"hash":"`+testHash+`","ready":false}]}}`)
			return
		}
		base.ServeHTTP(w, r)
	}))
	defer srv.Close()
	scope := claimTestScope(db, config.DebridAllDebrid, true)
	req := acquireReq(true)
	req.claims = scope
	acq, err := newAllDebrid(testKey, fastOpts(srv.URL)).Acquire(askCtx(), req)
	scope.settle(acq, err)
	flushClaims(t, scope.w)
	rows := readClaims(t, db)
	if len(rows) != 1 || rows[0].state != claimUnclear || rows[0].itemID != "" {
		t.Fatalf("claims %+v (acquire %v)", rows, err)
	}
}
