package debrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

// recoveryService is a Service on db with one Real-Debrid account ("rd")
// answering by path from answers (500 otherwise); seen records each
// request's method and path.
func recoveryService(t *testing.T, db *sql.DB, answers map[string]lookupAnswer) (*Service, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	opts := keepReadOptions(func(r *http.Request) (int, string) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if a, ok := answers[r.URL.Path]; ok {
			return a.status, a.body
		}
		return http.StatusInternalServerError, `{}`
	})
	cfg := config.Debrid{Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: testKey, Enabled: true}}}
	s := NewService(cfg, Options{DB: db, InstallID: claimTestInstall, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		NewProvider: func(_ config.DebridProvider, o ProviderOptions) (Provider, error) {
			o.BaseURL, o.HTTPClient = opts.BaseURL, opts.HTTPClient
			return newRealDebrid(testKey, o), nil
		}})
	s.cleanups.Wait()
	t.Cleanup(func() { s.Close() })
	return s, func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := seen
		seen = nil
		return out
	}
}

// removingClaim is one claims row for the recovery tests.
type removingClaim struct {
	id, provider, kind, account, hash, install, itemKind, item, state string
	started, removed                                                  int64
}

func insertClaim(t *testing.T, db *sql.DB, c removingClaim) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, install_id, purpose, state, sent_at, acked_at,
 item_id, item_kind, origin, proof, outcome, remove_state, remove_started_at, removed_at) VALUES (?, ?, ?, ?, ?, ?, 'trial', 'acked', 1, 1, ?, ?, 'created', 'strong', 'not-cached', ?, ?, ?)`,
		c.id, c.provider, c.kind, c.account, c.hash, c.install, c.item, c.itemKind, c.state, c.started, c.removed); err != nil {
		t.Fatal(err)
	}
}

func claimRemoveState(t *testing.T, db *sql.DB, id string) (state string, removedAt int64, confirmed int) {
	t.Helper()
	if err := db.QueryRowContext(t.Context(), `SELECT remove_state, removed_at, remove_confirmed FROM debrid_claims WHERE claim_id=?`, id).Scan(&state, &removedAt, &confirmed); err != nil {
		t.Fatal(err)
	}
	return
}

// A removing record is decided only once the cleanup timeout and its
// margin have passed since its stamp, by the clock given (the database's),
// and then by one by-id lookup of its own item: gone settles it removed,
// present with its hash settles it kept and reports it as a leftover. A
// record that can never be decided ends too, kept and reported with its
// reason: its provider is no longer configured with its account and kind,
// its kind or provider has no lookup, its id now names another hash (the
// original is not claimed present), or the provider cannot address its
// id. Anything else (a failure, a throttle, an unreadable answer) leaves
// it removing and tries again after a backoff. All installations participate.
// Only removing records are read. No delete is ever sent.
func TestKeepRemovalRecovery(t *testing.T) {
	db := store.OpenTest(t)
	other := strings.Repeat("cd", 20)
	s, requests := recoveryService(t, db, map[string]lookupAnswer{
		"/torrents/info/2": {404, `{"error":"unknown_ressource","error_code":7}`},
		"/torrents/info/3": {200, `{"id":"3","hash":"` + strings.ToUpper(testHash) + `","status":"downloaded"}`},
		"/torrents/info/4": {200, `{"id":"4","hash":"` + other + `","status":"downloaded"}`},
		"/torrents/info/5": {503, `{}`},
	})
	acct := s.entryByID("rd").accountFP()
	now := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func(context.Context) (time.Time, error) {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now, nil
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	// The age floor, written out: 60 s after the stamp is decided, 59 s is not.
	old := now.Add(-60 * time.Second).UnixMilli()
	young := now.Add(-59 * time.Second).UnixMilli()
	rd := func(id, item string, started int64) removingClaim {
		return removingClaim{id: id, provider: "rd", kind: config.DebridRealDebrid, account: acct, hash: testHash, install: "another",
			itemKind: itemTorrent, item: item, state: removeStarting, started: started}
	}
	rows := []removingClaim{
		rd("a-young", "1", young),
		rd("b-gone", "2", old),
		rd("c-present", "3", old),
		rd("d-other-hash", "4", old),
		rd("e-unknown", "5", old),
	}
	for _, c := range []struct {
		id  string
		set func(*removingClaim)
	}{
		{"f-other-account", func(c *removingClaim) { c.account = "another" }},
		{"g-other-kind", func(c *removingClaim) { c.kind = config.DebridTorBox }},
		{"h-unconfigured", func(c *removingClaim) { c.provider = "gone-provider" }},
		{"i-no-lookup", func(c *removingClaim) { c.itemKind = itemTransfer }},
		{"n-bad-id", func(c *removingClaim) { c.item = "." }},
		{"o-queue-on-rd", func(c *removingClaim) { c.itemKind = itemQueued }},
	} {
		r := rd(c.id, "6", old)
		c.set(&r)
		rows = append(rows, r)
	}
	notRead := []removingClaim{
		func() removingClaim { r := rd("k-kept", "7", old); r.state = removeKept; return r }(),
		func() removingClaim { r := rd("l-due", "7", old); r.state = removeDue; return r }(),
		func() removingClaim { r := rd("m-removed", "7", old); r.removed = 1; return r }(),
	}
	for _, r := range append(append([]removingClaim{}, rows...), notRead...) {
		insertClaim(t, db, r)
	}

	page, err := s.RecoverKeepRemovals(t.Context(), clock, "", 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := requests(); fmt.Sprint(got) != "[GET /torrents/info/2 GET /torrents/info/3 GET /torrents/info/4 GET /torrents/info/5]" {
		t.Fatalf("requests %v", got)
	}
	if page.Removed != 1 || page.Next != "" {
		t.Fatalf("page %+v", page)
	}
	leftover := func(claim, provider, account, item string, state ObservedState, why KeepLeftoverReason) KeepLeftover {
		return KeepLeftover{ClaimID: claim, ProviderID: provider, CredentialFP: account, InfoHash: testHash, ItemID: item, State: state, Reason: why}
	}
	wantLeftovers := []KeepLeftover{
		leftover("c-present", "rd", acct, "3", ObservedFinished, KeepLeftoverPresent),
		leftover("d-other-hash", "rd", acct, "4", ObservedUnknown, KeepLeftoverOtherItem),
		leftover("f-other-account", "rd", "another", "6", ObservedUnknown, KeepLeftoverNoAccount),
		leftover("g-other-kind", "rd", acct, "6", ObservedUnknown, KeepLeftoverNoAccount),
		leftover("h-unconfigured", "gone-provider", acct, "6", ObservedUnknown, KeepLeftoverNoAccount),
		leftover("i-no-lookup", "rd", acct, "6", ObservedUnknown, KeepLeftoverNoLookup),
		leftover("n-bad-id", "rd", acct, ".", ObservedUnknown, KeepLeftoverBadID),
		leftover("o-queue-on-rd", "rd", acct, "", ObservedUnknown, KeepLeftoverNoLookup),
	}
	if fmt.Sprint(page.Leftovers) != fmt.Sprint(wantLeftovers) {
		t.Fatalf("leftovers\n%+v\nwant\n%+v", page.Leftovers, wantLeftovers)
	}
	want := map[string]string{"a-young": removeStarting, "b-gone": "removed", "c-present": removeKept, "d-other-hash": removeKept,
		"e-unknown": removeStarting, "f-other-account": removeKept, "g-other-kind": removeKept, "h-unconfigured": removeKept,
		"i-no-lookup": removeKept, "n-bad-id": removeKept, "o-queue-on-rd": removeKept,
		"k-kept": removeKept, "l-due": removeDue}
	for id, w := range want {
		if got, _, _ := claimRemoveState(t, db, id); got != w {
			t.Errorf("%s: remove_state %q, want %q", id, got, w)
		}
	}
	if _, at, confirmed := claimRemoveState(t, db, "b-gone"); at != now.UnixMilli() || confirmed != 1 {
		t.Errorf("removed at %d confirmed %d", at, confirmed)
	}
	// The young record is due when its age is reached; nothing else sooner.
	if wantNext := now.Add(time.Second); !page.NextAt.Equal(wantNext) {
		t.Fatalf("next at %v, want %v", page.NextAt, wantNext)
	}
	// What adoption reads follows: the kept item may be adopted, the
	// removed and the undecided ones may not.
	for item, started := range map[string]bool{"1": true, "2": true, "3": false, "4": false, "5": true} {
		if got, err := s.RemovalStarted(t.Context(), acct, item); err != nil || got != started {
			t.Errorf("RemovalStarted(%s) = %v, %v; want %v", item, got, err, started)
		}
	}

	// A stale result cannot settle a restarted or already settled removal.
	for id, stamp := range map[string]int64{"e-unknown": old - 1, "c-present": old} {
		if changed, err := s.settleRemoving(t.Context(), id, stamp, true, now, nil); err != nil || changed {
			t.Fatalf("stale settlement of %s: %v, %v", id, changed, err)
		}
	}

	// Before the backoff ends only the young record becomes due.
	advance(2 * time.Second)
	if _, err := s.RecoverKeepRemovals(t.Context(), clock, "", 100, nil); err != nil {
		t.Fatal(err)
	}
	if got := requests(); fmt.Sprint(got) != "[GET /torrents/info/1]" {
		t.Fatalf("requests before the backoff %v", got)
	}
	// Five minutes after the first pass the undecided records are asked
	// about once more; the young one, undecided 2 s later, is next.
	advance(5*time.Minute - 2*time.Second)
	page, err = s.RecoverKeepRemovals(t.Context(), clock, "", 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := requests(); fmt.Sprint(got) != "[GET /torrents/info/5]" {
		t.Fatalf("requests after the backoff %v", got)
	}
	if wantNext := now.Add(2 * time.Second); !page.NextAt.Equal(wantNext) {
		t.Fatalf("next at %v, want %v", page.NextAt, wantNext)
	}
}

// An undecided record's next lookup time lives on its row, on the clock
// given: a restarted service, and a second service over the same
// database, wait for it as the service that wrote it does, and the
// record is asked about again only once it has passed.
func TestKeepRemovalRecoveryBackoffOnRow(t *testing.T) {
	db := store.OpenTest(t)
	answers := map[string]lookupAnswer{"/torrents/info/5": {503, `{}`}}
	first, requests := recoveryService(t, db, answers)
	now := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)
	at := func(d time.Duration) func(context.Context) (time.Time, error) {
		return func(context.Context) (time.Time, error) { return now.Add(d), nil }
	}
	insertClaim(t, db, removingClaim{id: "e-unknown", provider: "rd", kind: config.DebridRealDebrid, account: first.entryByID("rd").accountFP(),
		hash: testHash, install: "another", itemKind: itemTorrent, item: "5", state: removeStarting, started: now.Add(-time.Hour).UnixMilli()})
	page, err := first.RecoverKeepRemovals(t.Context(), at(0), "", 10, nil)
	if err != nil || !page.NextAt.Equal(now.Add(5*time.Minute)) || fmt.Sprint(requests()) != "[GET /torrents/info/5]" {
		t.Fatalf("first pass: %+v, %v", page, err)
	}
	var stored int64
	if err := db.QueryRowContext(t.Context(), `SELECT remove_lookup_at FROM debrid_claims WHERE claim_id='e-unknown'`).Scan(&stored); err != nil ||
		stored != now.Add(5*time.Minute).UnixMilli() {
		t.Fatalf("stored next lookup %d, %v", stored, err)
	}
	// A second service over the same database, then the first restarted:
	// neither asks before the stored time, and both name it as next.
	second, secondRequests := recoveryService(t, db, answers)
	first.Close()
	restarted, restartedRequests := recoveryService(t, db, answers)
	for name, svc := range map[string]*Service{"second": second, "restarted": restarted} {
		page, err := svc.RecoverKeepRemovals(t.Context(), at(5*time.Minute-time.Millisecond), "", 10, nil)
		if err != nil || !page.NextAt.Equal(now.Add(5*time.Minute)) {
			t.Fatalf("%s before the stored time: %+v, %v", name, page, err)
		}
	}
	if got := append(secondRequests(), restartedRequests()...); len(got) != 0 {
		t.Fatalf("asked before the stored time: %v", got)
	}
	page, err = restarted.RecoverKeepRemovals(t.Context(), at(5*time.Minute), "", 10, nil)
	if err != nil || !page.NextAt.Equal(now.Add(10*time.Minute)) || fmt.Sprint(restartedRequests()) != "[GET /torrents/info/5]" {
		t.Fatalf("after the stored time: %+v, %v", page, err)
	}
}

func TestKeepRemovalRecoveryPersistsProviderRetryAfter(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)
	ctx := t.Context()
	requests := 0
	cfg := config.Debrid{Providers: []config.DebridProvider{{ID: "tb", Kind: config.DebridTorBox, APIKey: testKey, Enabled: true}}}
	newService := func() *Service {
		s := NewService(cfg, Options{DB: db, InstallID: claimTestInstall, Now: func() time.Time { return now },
			ProviderOptions: ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"1800"}},
					Body: io.NopCloser(strings.NewReader(`{"success":false,"error":"RATE_LIMITED"}`)), Request: r}, nil
			})}}})
		s.cleanups.Wait()
		t.Cleanup(func() { s.Close() })
		return s
	}
	first := newService()
	insertClaim(t, db, removingClaim{id: "throttled", provider: "tb", kind: config.DebridTorBox, account: first.entryByID("tb").accountFP(),
		hash: testHash, install: "another", itemKind: itemTorrent, item: "5", state: removeStarting, started: now.Add(-time.Hour).UnixMilli()})
	until := now.Add(30 * time.Minute)
	page, err := first.RecoverKeepRemovals(ctx, func(context.Context) (time.Time, error) { return now, nil }, "", 10, nil)
	if err != nil || !page.NextAt.Equal(until) || requests != 1 {
		t.Fatalf("Retry-After deadline: %+v, %v, %d requests", page, err, requests)
	}
	first.Close()
	afterRestart := newService()
	page, err = afterRestart.RecoverKeepRemovals(ctx, func(context.Context) (time.Time, error) {
		return until.Add(-time.Millisecond), nil
	}, "", 10, nil)
	if err != nil || !page.NextAt.Equal(until) || requests != 1 {
		t.Fatalf("retry after restart: %+v, %v, %d requests", page, err, requests)
	}
}

// A next lookup time that cannot be written is an error, not a backoff
// that only this pass knows. (SQLite: a trigger refuses the write.)
func TestKeepRemovalRecoveryBackoffWriteFails(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("the refusing trigger is written for SQLite")
	}
	s, _ := recoveryService(t, db, map[string]lookupAnswer{"/torrents/info/5": {503, `{}`}})
	now := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)
	insertClaim(t, db, removingClaim{id: "e-unknown", provider: "rd", kind: config.DebridRealDebrid, account: s.entryByID("rd").accountFP(),
		hash: testHash, install: claimTestInstall, itemKind: itemTorrent, item: "5", state: removeStarting, started: now.Add(-time.Hour).UnixMilli()})
	if _, err := db.ExecContext(t.Context(), `CREATE TRIGGER refuse_lookup BEFORE UPDATE OF remove_lookup_at ON debrid_claims BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecoverKeepRemovals(t.Context(), func(context.Context) (time.Time, error) { return now, nil }, "", 10, nil); err == nil {
		t.Fatal("a refused backoff write: want an error")
	}
}

func TestKeepRemovalRecoveryReportsSettlementFailure(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	const refusal = "test refuses removal settlement"
	statements := []string{
		`CREATE TRIGGER refuse_settlement BEFORE UPDATE OF remove_state ON debrid_claims BEGIN SELECT RAISE(ABORT, '` + refusal + `'); END`,
	}
	if store.DialectOf(db) == store.Postgres {
		statements = []string{
			`CREATE FUNCTION refuse_settlement() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION '` + refusal + `'; END; $$`,
			`CREATE TRIGGER refuse_settlement BEFORE UPDATE OF remove_state ON debrid_claims FOR EACH ROW EXECUTE FUNCTION refuse_settlement()`,
		}
	}
	for _, stmt := range statements {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	s, _ := recoveryService(t, db, map[string]lookupAnswer{"/torrents/info/5": {404, `{"error":"unknown_ressource","error_code":7}`}})
	now := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)
	insertClaim(t, db, removingClaim{id: "settle-failed", provider: "rd", kind: config.DebridRealDebrid, account: s.entryByID("rd").accountFP(),
		hash: testHash, install: "another", itemKind: itemTorrent, item: "5", state: removeStarting, started: now.Add(-time.Hour).UnixMilli()})
	page, err := s.RecoverKeepRemovals(ctx, func(context.Context) (time.Time, error) { return now, nil }, "", 10, nil)
	next := now.Add(keepRemovingBackoff)
	if err == nil || !strings.Contains(err.Error(), refusal) || page.Removed != 0 || len(page.Leftovers) != 0 || !page.NextAt.Equal(next) {
		t.Fatalf("recovery with refused settlement = %+v, %v", page, err)
	}
	var state string
	var lookupAt int64
	if err := db.QueryRowContext(ctx, `SELECT remove_state, remove_lookup_at FROM debrid_claims WHERE claim_id='settle-failed'`).Scan(&state, &lookupAt); err != nil ||
		state != removeStarting || lookupAt != next.UnixMilli() {
		t.Fatalf("claim after refusal = %s, lookup at %d, %v", state, lookupAt, err)
	}
}

func TestKeepRemovalRecoveryLeaderFence(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("the cluster leader epoch is stored on PostgreSQL")
	}
	ctx := t.Context()
	now := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)
	if _, err := db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES (1,2,'current',?)`, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	s, _ := recoveryService(t, db, map[string]lookupAnswer{"/torrents/info/5": {404, `{"error":"unknown_ressource","error_code":7}`}})
	insertClaim(t, db, removingClaim{id: "epoch", provider: "rd", kind: config.DebridRealDebrid, account: s.entryByID("rd").accountFP(),
		hash: testHash, install: "another", itemKind: itemTorrent, item: "5", state: removeStarting, started: now.Add(-time.Hour).UnixMilli()})
	clock := func(context.Context) (time.Time, error) { return now, nil }
	st := keep.NewStore(db, nil)
	page, err := s.RecoverKeepRemovals(ctx, clock, "", 10, st.AsLeader("former", 1).WithLeaderTx)
	if !errors.Is(err, keep.ErrNotLeader) || page.Removed != 0 {
		t.Fatalf("former leader recovered a removal: %+v, %v", page, err)
	}
	var status string
	var lookupAt int64
	if err := db.QueryRowContext(ctx, `SELECT remove_state, remove_lookup_at FROM debrid_claims WHERE claim_id='epoch'`).Scan(&status, &lookupAt); err != nil ||
		status != removeStarting || lookupAt != 0 {
		t.Fatalf("former leader changed the claim: %s, %d, %v", status, lookupAt, err)
	}
	page, err = s.RecoverKeepRemovals(ctx, clock, "", 10, st.AsLeader("current", 2).WithLeaderTx)
	if err != nil || page.Removed != 1 {
		t.Fatalf("current leader could not settle: %+v, %v", page, err)
	}
}

func TestKeepRemovalIntentWakesAfterCommit(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)
	s, _ := recoveryService(t, db, nil)
	for _, tc := range []struct {
		id      string
		publish bool
	}{
		{"committed-intent", true},
		{"rolled-back-intent", false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			insertClaim(t, db, removingClaim{id: tc.id, provider: "rd", kind: config.DebridRealDebrid, account: s.entryByID("rd").accountFP(),
				hash: testHash, install: claimTestInstall, itemKind: itemTorrent, item: "5"})
			s.opts.KeepRemovalNotifyTx = func(ctx context.Context, tx *sql.Tx) error {
				var state string
				if err := tx.QueryRowContext(ctx, `SELECT remove_state FROM debrid_claims WHERE claim_id=?`, tc.id).Scan(&state); err != nil {
					return err
				}
				if state != removeStarting {
					t.Errorf("notifying without the removal intent: %q", state)
				}
				if !tc.publish {
					return errors.New("notification failed")
				}
				return nil
			}
			wakes := make(chan struct{}, 1)
			defer s.SubscribeKeepRemovals(func() { wakes <- struct{}{} })()
			if tc.publish {
				beforeReady := &claimAttempt{id: tc.id, scope: &claimScope{svc: s, w: s.claims, now: func() time.Time { return now }}}
				if beforeReady.markRemoving(ctx) || len(wakes) != 0 {
					t.Fatal("committed a removal before the notification bus was ready")
				}
				s.StartDeferredClaimCleanup()
			}
			attempt := &claimAttempt{id: tc.id, scope: &claimScope{svc: s, w: s.claims, now: func() time.Time { return now }}}
			if got := attempt.markRemoving(ctx); got != tc.publish {
				t.Fatalf("intent committed %t, want %t", got, tc.publish)
			}
			woke := false
			select {
			case <-wakes:
				woke = true
			default:
			}
			state, _, _ := claimRemoveState(t, db, tc.id)
			if woke != tc.publish || (state == removeStarting) != tc.publish {
				t.Fatalf("persisted state %q, woke %t, publish %t", state, woke, tc.publish)
			}
		})
	}
}

func TestKeepRemovalAndAdoptionAcrossUnmappedCredentials(t *testing.T) {
	for _, order := range []string{"binding first", "removal intent first", "prior key removal intent first"} {
		t.Run(order, func(t *testing.T) {
			db := store.OpenTest(t)
			ctx := t.Context()
			now := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)
			const kind = config.DebridRealDebrid
			s := NewService(config.Debrid{Providers: []config.DebridProvider{
				{ID: "a", Kind: kind, APIKey: testKey, Enabled: true},
				{ID: "b", Kind: kind, APIKey: testKey + "-alias", Enabled: true},
			}}, Options{DB: db, InstallID: claimTestInstall, ProviderOptions: keepReadOptions(func(r *http.Request) (int, string) {
				t.Errorf("unexpected provider call %s %s", r.Method, r.URL.Path)
				return 500, `{}`
			})})
			t.Cleanup(func() { s.Close() })
			s.cleanups.Wait()
			a, b := s.entryByID("a").accountFP(), s.entryByID("b").accountFP()
			if a == b {
				t.Fatal("fixture must use distinct credentials")
			}
			st := keep.NewStore(db, nil)
			mark := func() {
				insertClaim(t, db, removingClaim{id: "removal", provider: "a", kind: kind, account: a, hash: testHash,
					install: claimTestInstall, itemKind: itemTorrent, item: "7", state: removeStarting, started: now.UnixMilli()})
			}
			if order != "binding first" {
				mark()
				if order == "prior key removal intent first" {
					s.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{
						{ID: "a", Kind: kind, APIKey: testKey + "-rotated", Enabled: true},
						{ID: "b", Kind: kind, APIKey: testKey + "-alias", Enabled: true},
					}})
					for _, identity := range [][2]string{{"7", strings.Repeat("cd", 20)}, {"8", testHash}} {
						if started, err := s.KeepAdoptionRemovalStarted(ctx, b, identity[0], identity[1]); !started || err != nil {
							t.Fatalf("rotated key intent missed by item/hash %v: %t, %v", identity, started, err)
						}
					}
					// Recovery may settle the old key kept after the no-send
					// interval. A completed keep no longer blocks adoption.
					page, err := s.RecoverKeepRemovals(ctx, func(context.Context) (time.Time, error) {
						return now.Add(keepRemovingAge), nil
					}, "", 10, nil)
					if err != nil || len(page.Leftovers) != 1 || page.Leftovers[0].Reason != KeepLeftoverNoAccount {
						t.Fatalf("rotated key recovery = %+v, %v", page, err)
					}
					if started, err := s.KeepAdoptionRemovalStarted(ctx, b, "7", testHash); started || err != nil {
						t.Fatalf("settled kept intent still blocks adoption: %t, %v", started, err)
					}
					return
				}
				if started, err := s.KeepAdoptionRemovalStarted(ctx, b, "7", testHash); !started || err != nil {
					t.Fatalf("alias missed committed removal: %t, %v", started, err)
				}
				return
			}
			k, err := st.Add(ctx, keep.Keep{TitleKey: core.MovieKey(1)}, keep.Reason{Reason: "owner"})
			if err != nil {
				t.Fatal(err)
			}
			hold, err := st.PutHold(ctx, keep.Hold{Protocol: core.ProtocolTorrent, ContentKey: testHash})
			if err != nil {
				t.Fatal(err)
			}
			if err := st.PutRoute(ctx, keep.Route{HoldID: hold.ID, ProviderID: "b", AccountFP: "same-user", ItemID: "7", Origin: keep.OriginMatched, Status: keep.RoutePresent}); err != nil {
				t.Fatal(err)
			}
			bindings, err := st.Bindings(ctx, k.ID)
			if err != nil || len(bindings) != 1 {
				t.Fatalf("bindings = %+v, %v", bindings, err)
			}
			binding := bindings[0]
			binding.HoldID, binding.BoundBy = hold.ID, keep.BoundByMatch
			if err := st.Bind(ctx, binding); err != nil {
				t.Fatal(err)
			}
			mark()
			s.SetKeepProtected(func(ctx context.Context, r KeepRemoval) (bool, error) {
				return st.ItemProtected(ctx, keep.ItemRef{ClaimID: r.ClaimID, ProviderID: r.ProviderID, CredentialFP: r.CredentialFP,
					ItemID: r.ItemID, InfoHash: r.InfoHash, OnAccount: r.OnAccount, Configured: r.Configured, PossibleAliases: r.PossibleAliases})
			})
			trial := &claimAttempt{id: "removal", itemKind: itemTorrent, scope: &claimScope{svc: s, providerID: "a", kind: kind, accountFP: a, hash: testHash}}
			if protected, err := trial.keepProtects(ctx, "7"); !protected || err != nil {
				t.Fatalf("alias missed existing Keep binding: %t, %v", protected, err)
			}
		})
	}
}

// Records are read in pages by claim id; a full page names the cursor of
// the next, the last page none. A record settled between pages does not
// move the others.
func TestKeepRemovalRecoveryPages(t *testing.T) {
	db := store.OpenTest(t)
	s, requests := recoveryService(t, db, map[string]lookupAnswer{})
	acct := s.entryByID("rd").accountFP()
	now := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)
	clock := func(context.Context) (time.Time, error) { return now, nil }
	for i := range 5 {
		insertClaim(t, db, removingClaim{id: fmt.Sprintf("c%d", i), provider: "rd", kind: config.DebridRealDebrid, account: acct, hash: testHash,
			install: fmt.Sprint(i % 2), itemKind: itemTorrent, item: fmt.Sprint(i), state: removeStarting, started: now.UnixMilli()})
	}
	var cursors []string
	after := ""
	for range 4 {
		page, err := s.RecoverKeepRemovals(t.Context(), clock, after, 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		cursors = append(cursors, page.Next)
		if after = page.Next; after == "" {
			break
		}
	}
	if fmt.Sprint(cursors) != "[c1 c3 ]" || len(requests()) != 0 {
		t.Fatalf("cursors %q", cursors)
	}
	if _, err := s.RecoverKeepRemovals(t.Context(), nil, "", 2, nil); err == nil {
		t.Fatal("no clock: want an error")
	}
}

// The read of removing records searches their own partial index, not the
// claims kept for retention, on a fresh database and on one migrated from
// the previous debrid version with the claims already written.
func TestKeepRemovingUsesIndex(t *testing.T) {
	for _, from := range []string{"fresh", "upgrade"} {
		t.Run(from, func(t *testing.T) {
			db := store.OpenTest(t)
			ctx := t.Context()
			if from == "upgrade" {
				for _, q := range []string{`DROP INDEX IF EXISTS debrid_claims_removing`, `DROP INDEX IF EXISTS debrid_claims_queued`, `DELETE FROM schema_migrations WHERE component='debrid' AND version=12`} {
					if _, err := db.ExecContext(ctx, q); err != nil {
						t.Fatal(err)
					}
				}
			}
			for i := range 1200 {
				state, started := removeKept, int64(0)
				if i%400 == 0 {
					state, started = removeStarting, 5
				}
				insertClaim(t, db, removingClaim{id: fmt.Sprintf("c%04d", i), provider: "rd", kind: config.DebridRealDebrid, account: "acct",
					hash: fmt.Sprintf("%040x", i), install: claimTestInstall, itemKind: itemTorrent, item: fmt.Sprint(i), state: state, started: started})
			}
			if from == "upgrade" {
				if err := store.Migrate(ctx, db); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.ExecContext(ctx, `ANALYZE`); err != nil {
				t.Fatal(err)
			}
			args := []any{"", 100}
			explain := `EXPLAIN QUERY PLAN `
			if store.DialectOf(db) == store.Postgres {
				explain = `EXPLAIN `
			}
			rows, err := db.QueryContext(ctx, explain+keepRemovingQuery, args...)
			if err != nil {
				t.Fatal(err)
			}
			var plan []string
			for rows.Next() {
				cols, _ := rows.Columns()
				vals := make([]any, len(cols))
				for i := range vals {
					vals[i] = new(any)
				}
				if err := rows.Scan(vals...); err != nil {
					t.Fatal(err)
				}
				plan = append(plan, fmt.Sprint(*vals[len(vals)-1].(*any)))
			}
			rows.Close()
			joined := strings.Join(plan, "\n")
			t.Logf("plan:\n%s", joined)
			if !strings.Contains(joined, "debrid_claims_removing") {
				t.Fatalf("plan %q, want a search of debrid_claims_removing", joined)
			}
			var n int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (`+keepRemovingQuery+`) q`, args...).Scan(&n); err != nil || n != 3 {
				t.Fatalf("%d records, %v; want 3", n, err)
			}
		})
	}
}

// On a database with the recorded migration, a missing index awaiting
// repair must still leave the removal reads correct.
func TestKeepReadsWithoutStep12Indexes(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	for _, q := range []string{`DROP INDEX debrid_claims_removing`, `DROP INDEX debrid_claims_queued`} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	s, requests := recoveryService(t, db, map[string]lookupAnswer{"/torrents/info/2": {404, `{"error":"unknown_ressource","error_code":7}`}})
	acct := s.entryByID("rd").accountFP()
	now := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)
	clock := func(context.Context) (time.Time, error) { return now, nil }
	insertClaim(t, db, removingClaim{id: "a-gone", provider: "rd", kind: config.DebridRealDebrid, account: acct, hash: testHash,
		install: claimTestInstall, itemKind: itemTorrent, item: "2", state: removeStarting, started: now.Add(-time.Hour).UnixMilli()})
	insertClaim(t, db, removingClaim{id: "b-queued", provider: "tb", kind: config.DebridTorBox, account: acct, hash: testHash,
		install: "another", itemKind: itemQueued, state: removeStarting, started: now.UnixMilli()})
	if _, err := db.ExecContext(ctx, `UPDATE debrid_claims SET alt_id='77' WHERE claim_id='b-queued'`); err != nil {
		t.Fatal(err)
	}
	page, err := s.RecoverKeepRemovals(ctx, clock, "", 10, nil)
	if err != nil || page.Removed != 1 || fmt.Sprint(requests()) != "[GET /torrents/info/2]" {
		t.Fatalf("page %+v, %v", page, err)
	}
	for id, want := range map[string]bool{"77": true, "78": false} {
		if got, err := s.RemovalStarted(ctx, acct, id); err != nil || got != want {
			t.Errorf("RemovalStarted(queue id %s) = %v, %v; want %v", id, got, err, want)
		}
	}
}

func TestKeepRemovalReadsWaitForUpgrade(t *testing.T) {
	for _, state := range []string{"indexes pending", "indexes and retry column pending"} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			openCtx := ctx
			if state == "indexes and retry column pending" {
				openCtx = store.WithMigrationCeiling(ctx, map[string]int{"debrid": 11})
			}
			db, err := store.OpenMemory(openCtx)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			if state == "indexes pending" {
				for _, q := range []string{"DROP INDEX debrid_claims_removing", "DROP INDEX debrid_claims_queued",
					"DELETE FROM schema_migrations WHERE component='debrid' AND version=12"} {
					if _, err := db.ExecContext(ctx, q); err != nil {
						t.Fatal(err)
					}
				}
			}

			s, requests := recoveryService(t, db, map[string]lookupAnswer{"/torrents/info/2": {404, `{"error":"unknown_ressource","error_code":7}`}})
			acct := s.entryByID("rd").accountFP()
			now := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)
			clock := func(context.Context) (time.Time, error) { return now, nil }
			insertClaim(t, db, removingClaim{id: "due", provider: "rd", kind: config.DebridRealDebrid, account: acct,
				hash: testHash, install: claimTestInstall, itemKind: itemTorrent, item: "2", state: removeStarting, started: now.Add(-time.Hour).UnixMilli()})
			insertClaim(t, db, removingClaim{id: "queued", provider: "rd", kind: config.DebridRealDebrid, account: acct,
				hash: testHash, install: "prior", itemKind: itemQueued, state: removeStarting, started: now.UnixMilli()})
			if _, err := db.ExecContext(ctx, "UPDATE debrid_claims SET alt_id='77' WHERE claim_id='queued'"); err != nil {
				t.Fatal(err)
			}
			assertReceiptOnly := func(stats *store.QueryStats) {
				t.Helper()
				statements := stats.Statements()
				if stats.Queries() != 1 || len(statements) != 1 || !strings.Contains(statements[0].SQL, "schema_migrations") {
					t.Fatalf("want only the migration receipt probe, got %+v", statements)
				}
			}
			probe, stats := store.WithQueryStats(ctx)
			stats.TrackAllStatements()
			page, err := s.RecoverKeepRemovals(probe, clock, "", 10, nil)
			if err != nil || page.Removed != 0 || page.Next != "" || !page.NextAt.Equal(now.Add(keepRemovalUpgradeRetry)) || len(requests()) != 0 {
				t.Fatalf("pending recovery: %+v, %v", page, err)
			}
			assertReceiptOnly(stats)
			otherHash := strings.Repeat("f", 40)
			probe, stats = store.WithQueryStats(ctx)
			stats.TrackAllStatements()
			if blocked, err := s.KeepAdoptionRemovalStarted(probe, acct, "78", otherHash); !blocked || err != nil {
				t.Fatalf("pending adoption must wait: %v, %v", blocked, err)
			}
			assertReceiptOnly(stats)

			if err := store.Migrate(ctx, db); err != nil {
				t.Fatal(err)
			}
			for id, want := range map[string]bool{"77": true, "78": false} {
				if blocked, err := s.KeepAdoptionRemovalStarted(ctx, acct, id, otherHash); blocked != want || err != nil {
					t.Fatalf("adoption after upgrade for %s: %v, %v, want %v", id, blocked, err, want)
				}
			}
			page, err = s.RecoverKeepRemovals(ctx, clock, "", 10, nil)
			if err != nil || page.Removed != 1 || fmt.Sprint(requests()) != "[GET /torrents/info/2]" {
				t.Fatalf("recovery after upgrade: %+v, %v", page, err)
			}
		})
	}
}

// One claim read for Keep: found only when it is the dispatch installation's
// claim for the provider, the credentials and the hash named (the hash in
// either case); no row is an answer, not an error; any other row, or a
// failed read, is an error and never an empty claim.
func TestKeepClaimRead(t *testing.T) {
	db := store.OpenTest(t)
	s, _ := recoveryService(t, db, nil)
	acct := s.entryByID("rd").accountFP()
	insertClaim(t, db, removingClaim{id: "c1", provider: "rd", kind: config.DebridRealDebrid, account: acct, hash: testHash, install: claimTestInstall,
		itemKind: itemQueued, item: "", state: ""})
	if _, err := db.ExecContext(t.Context(), `UPDATE debrid_claims SET alt_id='q9', lane='keep-add' WHERE claim_id='c1'`); err != nil {
		t.Fatal(err)
	}
	insertClaim(t, db, removingClaim{id: "c2", provider: "rd", kind: config.DebridRealDebrid, account: acct, hash: testHash, install: "another",
		itemKind: itemTorrent, item: "7"})
	c, ok, err := s.ReadKeepClaim(t.Context(), "c1", claimTestInstall, "rd", acct, strings.ToUpper(testHash))
	if err != nil || !ok {
		t.Fatalf("read %v %v", ok, err)
	}
	if want := (KeepClaim{ClaimID: "c1", InstallID: claimTestInstall, ProviderID: "rd", CredentialFP: acct, InfoHash: testHash, Lane: "keep-add",
		State: "acked", Origin: "created", Proof: "strong", ItemKind: itemQueued, QueueID: "q9"}); c != want {
		t.Fatalf("claim %+v, want %+v", c, want)
	}
	if c, ok, err := s.ReadKeepClaim(t.Context(), "c2", "another", "rd", acct, testHash); err != nil || !ok || c.InstallID != "another" {
		t.Errorf("former installation: %+v %v %v", c, ok, err)
	}
	if c, ok, err := s.ReadKeepClaim(t.Context(), "none", claimTestInstall, "rd", acct, testHash); err != nil || ok || c != (KeepClaim{}) {
		t.Fatalf("no row: %+v %v %v", c, ok, err)
	}
	if _, ok, err := s.ReadKeepClaim(t.Context(), "c1", "", "rd", acct, testHash); err == nil || ok {
		t.Fatal("accepted an empty expected installation")
	}
	for _, tc := range []struct{ name, id, provider, acct, hash string }{
		{"other installation", "c2", "rd", acct, testHash},
		{"other provider", "c1", "rd2", acct, testHash},
		{"other credentials", "c1", "rd", "another", testHash},
		{"other hash", "c1", "rd", acct, strings.Repeat("cd", 20)},
		{"no claim id", "", "rd", acct, testHash},
	} {
		if c, ok, err := s.ReadKeepClaim(t.Context(), tc.id, claimTestInstall, tc.provider, tc.acct, tc.hash); err == nil || ok || c != (KeepClaim{}) {
			t.Errorf("%s: %+v %v %v, want an error", tc.name, c, ok, err)
		}
	}
	db.Close()
	if c, ok, err := s.ReadKeepClaim(t.Context(), "c1", claimTestInstall, "rd", acct, testHash); err == nil || ok || c != (KeepClaim{}) {
		t.Fatalf("failed read: %+v %v %v", c, ok, err)
	}
}
