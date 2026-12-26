package runner_test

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
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/store"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type idleStep struct{}

func (idleStep) Run(context.Context, keep.Job) runner.Result {
	return runner.Result{Verdict: runner.AwaitingAdd}
}

// A leader turn with reconciliation wired to a real debrid service, the
// real per-pass reader (keep/match) and the store, against a Real-Debrid
// account behind a transport that answers reads and fails the test on any
// other request, or on a request outside Keep's background lane: the removing records and the open adds are settled from
// reads alone (a by-id gone, a by-id present, a hash in the account's
// list and an account removed from configuration), and nothing that adds, deletes or selects is sent.
func TestReconcileSendsNoMutation(t *testing.T) {
	reconcileTransport(t, false)
}

// A failed backoff write leaves the earlier claim settled. Its warning
// must reach the operator in the failed turn, before the retry skips it.
func TestReconcilePartialRemovalPage(t *testing.T) {
	reconcileTransport(t, true)
}

func reconcileTransport(t *testing.T, partial bool) {
	ctx := t.Context()
	const successor = "fedcba9876543210fedcba9876543210"
	const install = "0123456789abcdef0123456789abcdef"
	hash := func(c string) string { return strings.Repeat(c, 40) }
	var mu sync.Mutex
	var seen, mutations, lanes []string
	answers := map[string]struct {
		status int
		body   string
	}{
		"/user":     {200, `{"username":"keeper","type":"premium"}`},
		"/torrents": {200, `[{"id":"13","hash":"` + hash("c") + `","status":"downloading","filename":"x","bytes":1,"progress":5}]`},
		// Removing records: one gone, one still there.
		"/torrents/info/21": {404, `{"error":"unknown_ressource","error_code":7}`},
		"/torrents/info/22": {200, `{"id":"22","hash":"` + hash("e") + `","status":"downloaded"}`},
		"/torrents/info/23": {503, `{}`},
		// Open adds: one gone, one downloading.
		"/torrents/info/11": {404, `{"error":"unknown_ressource","error_code":7}`},
		"/torrents/info/12": {200, `{"id":"12","hash":"` + hash("b") + `","status":"downloading"}`},
	}
	trap := roundTrip(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		if r.Method != http.MethodGet || strings.Contains(r.URL.Path, "delete") || strings.Contains(r.URL.Path, "add") || strings.Contains(r.URL.Path, "select") {
			mutations = append(mutations, r.Method+" "+r.URL.Path)
		}
		if lane.Of(r.Context()).Lane != lane.BackgroundKept {
			lanes = append(lanes, r.Method+" "+r.URL.Path)
		}
		mu.Unlock()
		a, ok := answers[r.URL.Path]
		if !ok {
			a.status, a.body = 404, `{}`
		}
		h := http.Header{}
		if r.URL.Path == "/torrents" {
			h.Set("X-Total-Count", fmt.Sprint(strings.Count(a.body, `"id"`)))
		}
		return &http.Response{Request: r, StatusCode: a.status, Header: h, Body: io.NopCloser(strings.NewReader(a.body))}, nil
	})
	db := store.OpenTest(t)
	if partial && store.DialectOf(db) != store.SQLite {
		t.Skip("the refusing trigger is written for SQLite")
	}
	cfg := config.Debrid{Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "test-key-123", Enabled: true}}}
	svc := debrid.NewService(cfg, debrid.Options{DB: db, InstallID: successor, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: trap}}})
	t.Cleanup(func() { svc.Close() })

	at := time.UnixMilli(1_900_000_000_000)
	var clockMu sync.Mutex
	clock := func(context.Context) (time.Time, error) { clockMu.Lock(); defer clockMu.Unlock(); return at, nil }
	advance := func(d time.Duration) { clockMu.Lock(); at = at.Add(d); clockMu.Unlock() }
	st := keep.NewStore(db, func() time.Time { t, _ := clock(ctx); return t })
	st.SetDatabaseClock(clock)

	var account debrid.Observation
	for _, o := range svc.ObserveKeepAccounts(ctx, clock) {
		if o.ProviderID == "rd" {
			account = o
		}
	}
	if account.CredentialFP == "" || account.AccountFP == "" {
		t.Fatalf("no reading of the account: %+v", account)
	}
	type removal struct{ id, item, hash string }
	removals := []removal{{"rm-gone", "21", hash("d")}, {"rm-left", "22", hash("e")}}
	if partial {
		removals = append(removals, removal{"rm-retry", "23", hash("f")})
	}
	for _, c := range removals {
		if _, err := db.ExecContext(ctx, `INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, install_id, purpose, state, sent_at, acked_at,
 item_id, item_kind, origin, proof, outcome, remove_state, remove_started_at, removed_at) VALUES (?, 'rd', ?, ?, ?, ?, 'trial', 'acked', 1, 1, ?, 'torrent', 'created', 'strong', 'not-cached', 'removing', ?, 0)`,
			c.id, config.DebridRealDebrid, account.CredentialFP, c.hash, install, c.item, at.Add(-time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	_, err := db.ExecContext(ctx, `INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, install_id, purpose, state, sent_at, acked_at,
 item_id, item_kind, origin, proof, outcome, remove_state, cleanup_due) VALUES ('trial', 'rd', ?, ?, ?, ?, 'trial', 'acked', 1, 1, '24', 'torrent', 'created', 'strong', 'not-cached', 'due', 1)`,
		config.DebridRealDebrid, account.CredentialFP, hash("9"), install)
	check(t, err)
	// Four open adds of jobs whose owner's lease ran out.
	type add struct {
		item, hash string
		id         string
	}
	adds := []*add{{item: "11", hash: hash("a")}, {item: "12", hash: hash("b")}, {item: "", hash: hash("c")}, {item: "14", hash: hash("f")}}
	for n, a := range adds {
		k, err := st.Add(ctx, keep.Keep{TitleKey: core.MovieKey(int64(n + 1))}, keep.Reason{Reason: "owner", Source: "1"})
		check(t, err)
		j, err := st.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd})
		check(t, err)
		j, err = st.Advance(ctx, j, "a", 0, func(_ *keep.Store, cur keep.Job, now time.Time, _ bool) (keep.Job, error) {
			cur.Status, cur.OwnerNode, cur.LeaseUntil = keep.JobRunning, "a", now.Add(90*time.Second)
			return cur, nil
		})
		check(t, err)
		provider := "rd"
		if a.item == "14" {
			provider = "retired"
		}
		d, err := st.BeginDispatch(ctx, keep.Dispatch{JobID: j.ID, KeepID: j.KeepID, TitleKey: j.TitleKey, Node: "a", ProviderID: provider, ProviderKind: config.DebridRealDebrid,
			AccountFP: account.AccountFP, CredentialFP: account.CredentialFP, ContentKey: a.hash, ReleaseID: "rel", Purpose: "keep-new", ClaimID: fmt.Sprintf("claim-%d", n), InstallID: install})
		check(t, err)
		a.id = d.ID
		if a.item == "12" {
			_, err = db.ExecContext(ctx, `INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, install_id, purpose, state, sent_at, acked_at,
 item_id, item_kind, origin, proof, lane) VALUES (?, 'rd', ?, ?, ?, ?, 'keep-new', 'acked', 1, 1, ?, 'torrent', 'created', 'strong', 'keep-add')`,
				d.ClaimID, d.ProviderKind, d.CredentialFP, a.hash, install, a.item)
			check(t, err)
		}
		if a.item != "" {
			if _, err := db.ExecContext(ctx, `UPDATE keep_dispatches SET item_id=? WHERE dispatch_id=?`, a.item, d.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	advance(10 * time.Minute)
	if _, err := st.RequeueExpired(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	seen = nil
	mu.Unlock()

	src := match.ReconcileSources{Configured: svc.KeepAccountConfigured, Observe: svc.ObserveKeepAccounts, Lookup: svc.LookupKeepItem, Claim: svc.ReadKeepClaim, Clock: st.DatabaseTime}
	r := runner.Runner{Store: st, NewPass: func(*keep.Store) runner.Step { return idleStep{} },
		Reconcile: &runner.Reconcile{Removals: svc.RecoverKeepRemovals, Evidence: src.Pass}}
	if partial {
		_, err = db.ExecContext(ctx, `CREATE TRIGGER refuse_lookup BEFORE UPDATE OF remove_lookup_at ON debrid_claims BEGIN SELECT RAISE(ABORT, 'refused'); END`)
		check(t, err)
		notes := runner.RecordWarnings(t)
		if err := runner.TurnOnce(ctx, r, "b"); err == nil || !strings.Contains(err.Error(), "refused") {
			t.Fatalf("want refused write, got %v", err)
		}
		var state string
		check(t, db.QueryRowContext(ctx, `SELECT remove_state FROM debrid_claims WHERE claim_id='rm-left'`).Scan(&state))
		if state != "kept" {
			t.Fatalf("rm-left after failed page: %q", state)
		}
		if got := strings.Join(notes(), "\n"); strings.Count(got, "claim=rm-left") != 1 {
			t.Errorf("want one warning for rm-left in the failed turn, got %q", got)
		}
		_, err = db.ExecContext(ctx, `DROP TRIGGER refuse_lookup`)
		check(t, err)
	}
	check(t, runner.TurnOnce(ctx, r, "b"))

	mu.Lock()
	defer mu.Unlock()
	if len(mutations) != 0 || len(lanes) != 0 {
		t.Fatalf("the pass sent %q; outside Keep's background lane %q", mutations, lanes)
	}
	for _, want := range []string{"GET /torrents/info/21", "GET /torrents/info/22", "GET /torrents/info/11", "GET /torrents/info/12", "GET /torrents"} {
		found := false
		for _, s := range seen {
			found = found || s == want
		}
		if !found {
			t.Fatalf("no %s in %q", want, seen)
		}
	}
	claim := func(id string) (state string) {
		check(t, db.QueryRowContext(ctx, `SELECT remove_state FROM debrid_claims WHERE claim_id=?`, id).Scan(&state))
		return state
	}
	if g, l := claim("rm-gone"), claim("rm-left"); g != "removed" || l == "removing" || l == "removed" {
		t.Fatalf("removing records: gone %q, left %q", g, l)
	}
	if state := claim("trial"); state != "due" {
		t.Fatalf("foreign trial: %q", state)
	}
	row := func(id string) (state, item string, err error) {
		err = db.QueryRowContext(ctx, `SELECT state,item_id FROM keep_dispatches WHERE dispatch_id=?`, id).Scan(&state, &item)
		return state, item, err
	}
	for _, a := range []*add{adds[0], adds[3]} {
		if _, _, err := row(a.id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("add for item %s: %v, want it closed", a.item, err)
		}
	}
	for _, a := range adds[1:3] {
		want := a.item
		if want == "" {
			want = "13"
		}
		if state, item, err := row(a.id); err != nil || state != keep.DispatchPending || item != want {
			t.Fatalf("add %s: %v %q item %q", a.hash[:4], err, state, item)
		}
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
