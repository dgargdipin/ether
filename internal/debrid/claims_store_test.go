package debrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

var claimTestNow = time.Unix(1_800_000_000, 0)

const claimTestInstall = "0123456789abcdef0123456789abcdef"

// claimStatementTimeoutDefault is the deadline the package gives writers,
// kept before init raises it for the tests.
var claimStatementTimeoutDefault = claimStatementTimeout

// Tests count rows: on a busy machine a statement could run past the real
// deadline and be lost (counted, by design), which says nothing about what
// they check. Each writer here gets a generous deadline; the test of the
// deadline itself sets the real one.
func init() { claimStatementTimeout = 10 * time.Second * raceSlowdown }

// flushClaims waits until every statement queued before it has run. Only
// tests wait for the writer this way.
func flushClaims(t *testing.T, w *claimWriter) {
	t.Helper()
	if w == nil {
		return
	}
	for {
		done := make(chan error, 1)
		more := false
		flush := func(err error) {
			if err == nil {
				w.mu.Lock()
				more = len(w.queue) > 0 // statements queued by earlier ones (prune batches)
				w.mu.Unlock()
			}
			done <- err
		}
		for !w.enqueue(claimOp{kind: "flush", after: flush}) {
			if err := <-done; !errors.Is(err, errClaimDropped) {
				t.Fatal(err)
			}
			// A full queue takes no statement: wait until the writer has
			// made room.
			waitFor(t, "the claims queue has room", func() bool {
				w.mu.Lock()
				defer w.mu.Unlock()
				return len(w.queue) < claimQueueLimit
			})
		}
		<-done
		if !more {
			return
		}
	}
}

// stallWriter blocks w on a statement queued before the test's own, and
// returns the function that lets it go.
func stallWriter(t *testing.T, w *claimWriter) func() {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	w.beforeWrite = func(context.Context) bool {
		once.Do(func() {
			close(entered)
			<-release
		})
		return true
	}
	w.write("test", `SELECT 1`)
	<-entered
	return func() { close(release) }
}

func claimIDs(t *testing.T, db *sql.DB, query string) map[string]string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var id, v string
		if err := rows.Scan(&id, &v); err != nil {
			t.Fatal(err)
		}
		got[id] = v
	}
	return got
}

// Statements run in the order they were queued.
func TestClaimWriterKeepsOrder(t *testing.T) {
	db := store.OpenTest(t)
	w := newClaimWriter(db, nil)
	w.write("insert", `INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, purpose, state, sent_at) VALUES ('c', 'p', 'k', 'fp', 'h', 'trial', 'sent', 1)`)
	for _, state := range []string{claimAcked, claimRefused, claimUnclear} {
		w.write("update", `UPDATE debrid_claims SET state=? WHERE claim_id='c'`, state)
	}
	flushClaims(t, w)
	if got := claimIDs(t, db, `SELECT claim_id, state FROM debrid_claims`); got["c"] != claimUnclear {
		t.Fatalf("states %v", got)
	}
}

func TestClaimWriterConditionalWrite(t *testing.T) {
	const exists = `SELECT EXISTS(SELECT 1 FROM debrid_claims WHERE claim_id=?)`
	for _, tc := range []struct {
		name, exists, id, want string
	}{
		{name: "sees earlier queued insert", exists: exists, id: "c", want: claimUnclear},
		{name: "skips write with no match", exists: exists, id: "absent", want: claimSent},
		{name: "writes after check error", exists: `SELECT EXISTS(SELECT 1 FROM missing_claims WHERE claim_id=?)`, id: "c", want: claimUnclear},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			w := newClaimWriter(db, nil)
			release := stallWriter(t, w)
			w.write("insert", `INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, purpose, state, sent_at) VALUES ('c', 'p', 'k', 'fp', 'h', 'trial', 'sent', 1)`)
			// The update changes the row whenever it runs, so the no-match
			// case detects even an unnecessary call to execute the update.
			w.writeIfAny("stale", tc.exists, `UPDATE debrid_claims SET state=? WHERE CAST(? AS TEXT) <> ''`, claimUnclear, tc.id)
			release()
			flushClaims(t, w)
			if got := claimIDs(t, db, `SELECT claim_id, state FROM debrid_claims`)["c"]; got != tc.want {
				t.Fatalf("state %q, want %q", got, tc.want)
			}
		})
	}
}

// Shutdown with the database stuck returns once its context ends: the
// statement in flight is cancelled and the rest are abandoned and counted;
// every one of them still hears its result.
func TestClaimWriterCloseWithStalledDatabase(t *testing.T) {
	db := store.OpenTest(t)
	w := newClaimWriter(db, nil)
	entered := make(chan struct{})
	var once sync.Once
	w.beforeWrite = func(ctx context.Context) bool {
		once.Do(func() { close(entered) })
		<-ctx.Done() // stuck until the drain gives up
		return false
	}
	const n = 50
	var heard atomic.Int32
	for range n {
		w.enqueue(claimOp{kind: "test", query: `SELECT 1`, after: func(err error) {
			if err != nil {
				heard.Add(1)
			}
		}})
	}
	<-entered
	abandoned := claimsAbandoned.Load()
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the drain has no time left
	w.close(ctx)
	if got := heard.Load(); got != n {
		t.Fatalf("%d of %d statements heard their result", got, n)
	}
	if got := claimsAbandoned.Load() - abandoned; got != n-1 {
		t.Fatalf("abandoned %d, want %d", got, n-1)
	}
	if w.enqueue(claimOp{kind: "test"}) {
		t.Fatal("a closed writer took a statement")
	}
	w.close(ctx) // a second close returns too
}

// Shutdown returns once its context ends even when the statement in flight
// never returns (a driver that ignores the cancellation): every queued
// statement is abandoned, counted and hears it.
func TestClaimWriterCloseWithHungStatement(t *testing.T) {
	db := store.OpenTest(t)
	w := newClaimWriter(db, nil)
	entered, hang := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(hang) })
	var once sync.Once
	w.beforeWrite = func(context.Context) bool {
		once.Do(func() { close(entered); <-hang }) // ignores ctx
		return false
	}
	const n = 20
	var heard atomic.Int32
	for range n {
		w.enqueue(claimOp{kind: "test", query: `SELECT 1`, after: func(err error) {
			if errors.Is(err, errClaimAbandoned) {
				heard.Add(1)
			}
		}})
	}
	<-entered
	abandoned := claimsAbandoned.Load()
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // shutdown's time is already up
	returned := make(chan struct{})
	go func() { w.close(ctx); close(returned) }()
	select {
	case <-returned:
	case <-time.After(10 * time.Second): // a hang guard only
		t.Fatal("close waited for a statement that never returns")
	}
	if got := heard.Load(); got != n-1 {
		t.Fatalf("%d of %d queued statements heard they were abandoned", got, n-1)
	}
	if got := claimsAbandoned.Load() - abandoned; got != n-1 {
		t.Fatalf("abandoned %d, want %d", got, n-1)
	}
}

// The retention delete walks an index of the claims it may delete, not
// the whole table.
func TestClaimPruneUsesIndex(t *testing.T) {
	db := store.OpenTest(t)
	if want := fmt.Sprintf(`(state IN ('%s', '%s') OR removed_at>0 OR (state='%s' AND item_kind IN ('%s', '%s')))`, claimRefused, claimNotAdded, claimAcked, itemStream, itemTransfer); claimPrunable != want {
		t.Fatalf("prunable predicate %s drifted from the constants: %s", claimPrunable, want)
	}
	inner := claimPruneQuery[strings.Index(claimPruneQuery, "SELECT claim_id"):strings.LastIndex(claimPruneQuery, ")")]
	if store.DialectOf(db) == store.Postgres {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.Exec(`SET LOCAL enable_seqscan = off`); err != nil {
			t.Fatal(err)
		}
		rows, err := tx.Query(`EXPLAIN `+inner, claimTestNow.UnixMilli(), 100)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var plan []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, line)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(plan, "\n")
		t.Logf("plan:\n%s", joined)
		if !strings.Contains(joined, "Index") || !strings.Contains(joined, "debrid_claims_prunable") {
			t.Fatalf("plan %q, want an index scan of debrid_claims_prunable", joined)
		}
		return
	}
	rows, err := db.Query(`EXPLAIN QUERY PLAN `+inner, claimTestNow.UnixMilli(), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	t.Logf("plan: %q", plan)
	if len(plan) != 1 || !strings.Contains(plan[0], "USING") || !strings.Contains(plan[0], "debrid_claims_prunable") {
		t.Fatalf("plan %q, want a search of debrid_claims_prunable", plan)
	}
}

// A full queue takes no more statements: each drop is counted by kind and
// its caller hears it.
func TestClaimWriterQueueFull(t *testing.T) {
	db := store.OpenTest(t)
	w := newClaimWriter(db, nil)
	release := stallWriter(t, w)
	defer release()
	for range claimQueueLimit {
		if !w.enqueue(claimOp{kind: "fill"}) {
			t.Fatal("queue full too early")
		}
	}
	before := claimDrops.get("ack")
	var heard error
	if w.enqueue(claimOp{kind: "ack", after: func(err error) { heard = err }}) {
		t.Fatal("a full queue took a statement")
	}
	if !errors.Is(heard, errClaimDropped) || claimDrops.get("ack") != before+1 {
		t.Fatalf("drop: %v, counted %d", heard, claimDrops.get("ack")-before)
	}
	if !strings.Contains(claimDrops.String(), "ack=") {
		t.Fatalf("drop counters %q", claimDrops.String())
	}
}

func TestLoadInstallID(t *testing.T) {
	dir := t.TempDir()
	id, err := LoadInstallID(dir)
	if err != nil || len(id) != 32 {
		t.Fatalf("first load %q %v", id, err)
	}
	if again, err := LoadInstallID(dir); err != nil || again != id {
		t.Fatalf("second load %q %v, want %q", again, err, id)
	}
	if other, _ := LoadInstallID(t.TempDir()); other == id {
		t.Fatal("two data directories share an installation id")
	}
	if err := os.WriteFile(filepath.Join(dir, InstallFile), []byte("not an id\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadInstallID(dir); err == nil || got != "" {
		t.Fatalf("damaged file: %q %v", got, err)
	}
	if got, err := LoadInstallID(""); got != "" || err != nil {
		t.Fatalf("no data directory: %q %v", got, err)
	}
}

// The start-up sweep marks rows still "sent" from before the start as
// unclear: this installation's. Another installation's add in flight is
// left alone, and with no id at all nothing is swept.
func TestClaimStartupMarksStaleRows(t *testing.T) {
	start := claimTestNow
	type row struct {
		id, install, state string
		sentAt             time.Time
	}
	rows := []row{
		{"own-old", claimTestInstall, claimSent, start.Add(-time.Second)},
		{"own-new", claimTestInstall, claimSent, start.Add(time.Second)},
		{"own-acked", claimTestInstall, claimAcked, start.Add(-time.Second)},
		{"other", "fedcba9876543210fedcba9876543210", claimSent, start.Add(-time.Second)},
		{"none-old", "", claimSent, start.Add(-time.Second)},
	}
	for _, tc := range []struct {
		install string
		want    map[string]string
	}{
		{claimTestInstall, map[string]string{"own-old": claimUnclear, "own-new": claimSent, "own-acked": claimAcked, "other": claimSent, "none-old": claimSent}},
		// Neither an installation nor a node id: nothing tells rows apart.
		{"", map[string]string{"own-old": claimSent, "own-new": claimSent, "own-acked": claimAcked, "other": claimSent, "none-old": claimSent}},
	} {
		db := store.OpenTest(t)
		for _, r := range rows {
			if _, err := db.Exec(`INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, install_id, purpose, state, sent_at) VALUES (?, 'p', 'realdebrid', 'fp', ?, ?, 'trial', ?, ?)`,
				r.id, testHash, r.install, r.state, r.sentAt.UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
		s := NewService(config.Debrid{}, Options{DB: db, Now: func() time.Time { return start }, InstallID: tc.install})
		flushClaims(t, s.claims)
		got := claimIDs(t, db, `SELECT claim_id, state FROM debrid_claims`)
		s.Close()
		for id, state := range tc.want {
			if got[id] != state {
				t.Fatalf("install %q: states %v, want %v", tc.install, got, tc.want)
			}
		}
	}
}

// The claims table is shared and dumped like the other debrid tables, and
// its PostgreSQL form has no 32-bit integer columns for millisecond times.
func TestClaimsMigration(t *testing.T) {
	pg := store.TranslateDDL(claimsTableSQL)
	if strings.Contains(pg, " INTEGER") || !strings.Contains(pg, "sent_at BIGINT") {
		t.Fatalf("PostgreSQL DDL:\n%s", pg)
	}
	db := store.OpenTest(t)
	if _, err := db.Exec(`INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, node_id, install_id, lane, site, purpose, cached_only, state, sent_at, acked_at, item_id, item_kind, alt_id, origin, proof, evidence, baseline_at, baseline_complete, selection, outcome, cleanup_due, remove_state, remove_started_at, removed_at, removed_by, remove_confirmed, revision)
VALUES ('c', 'p', 'torbox', 'fp', ?, 'n', 'i', 'play', 'acquire', 'keep-new', 1, 'acked', ?, ?, '77', 'torrent', 'q9', 'created', 'partial', '{}', 1, 1, '3', 'ready', 2, 'removed', 3, 4, 'replaced', 1, 2)`,
		testHash, claimTestNow.UnixMilli(), claimTestNow.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// Two claims may name one hash and one item: there is no uniqueness.
	if _, err := db.Exec(`INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, purpose, state, sent_at, item_id, item_kind) VALUES ('d', 'p', 'torbox', 'fp', ?, 'trial', 'acked', 0, '77', 'torrent')`, testHash); err != nil {
		t.Fatal(err)
	}
	var dump strings.Builder
	if err := store.ExportLogical(context.Background(), db, &dump); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dump.String(), "debrid_claims") || !strings.Contains(dump.String(), "replaced") {
		t.Fatal("debrid_claims rows are missing from the logical dump")
	}
}

// After the retention, finished claims are pruned: refused ones, answers
// that added nothing, removed items, streams and transfers. Claims that may still name an item held on
// the account (a failed trial whose removal is not recorded, say) stay
// however old.
func TestPruneClaims(t *testing.T) {
	db := store.OpenTest(t)
	now := claimTestNow
	old := now.Add(-claimRetention - time.Hour).UnixMilli()
	for _, r := range []struct {
		id, state, purpose, itemKind, outcome string
		removedAt, sentAt                     int64
	}{
		{"refused-old", claimRefused, purposeTrial, "", "not-sent", 0, old},
		{"removed-old", claimAcked, purposeTrial, itemTorrent, "not-cached", old, old},
		{"stream-old", claimAcked, purposeTrial, itemStream, "ready", 0, old},
		{"transfer-old", claimAcked, purposeDownload, itemTransfer, "pending", 0, old},
		{"trial-failed-old", claimAcked, purposeTrial, itemTorrent, "failed", 0, old},
		{"trial-ready-old", claimAcked, purposeTrial, itemTorrent, "ready", 0, old},
		{"download-old", claimAcked, purposeDownload, itemTorrent, "pending", 0, old},
		{"unclear-old", claimUnclear, purposeTrial, "", "", 0, old},
		{"not-added-old", claimNotAdded, purposeTrial, itemPlugin, "ready", 0, old},
		{"refused-new", claimRefused, purposeTrial, "", "", 0, now.UnixMilli()},
		{"not-added-new", claimNotAdded, purposeTrial, itemPlugin, "ready", 0, now.UnixMilli()},
		{"stream-new", claimAcked, purposeTrial, itemStream, "ready", 0, now.UnixMilli()},
	} {
		if _, err := db.Exec(`INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, purpose, state, sent_at, removed_at, item_kind, outcome) VALUES (?, 'p', 'realdebrid', 'fp', ?, ?, ?, ?, ?, ?, ?)`,
			r.id, testHash, r.purpose, r.state, r.sentAt, r.removedAt, r.itemKind, r.outcome); err != nil {
			t.Fatal(err)
		}
	}
	// More old prunable rows than one batch: the writer queues batch after
	// batch until one comes back short.
	for i := range 2*claimPruneBatch + 7 {
		if _, err := db.Exec(`INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, purpose, state, sent_at) VALUES (?, 'p', 'realdebrid', 'fp', ?, 'trial', ?, ?)`,
			fmt.Sprintf("bulk-%d", i), testHash, claimRefused, old); err != nil {
			t.Fatal(err)
		}
	}
	s := NewService(config.Debrid{}, Options{DB: db, Now: func() time.Time { return now }})
	defer s.Close()
	pruned := claimsPruned.Load()
	if _, err := s.Prune(context.Background()); err != nil {
		t.Fatal(err)
	}
	flushClaims(t, s.claims)
	if got := claimsPruned.Load() - pruned; got != 2*claimPruneBatch+7+5 {
		t.Fatalf("pruned %d", got)
	}
	got := claimIDs(t, db, `SELECT claim_id, state FROM debrid_claims`)
	left := make([]string, 0, len(got))
	for id := range got {
		left = append(left, id)
	}
	slices.Sort(left)
	if want := []string{"download-old", "not-added-new", "refused-new", "stream-new", "trial-failed-old", "trial-ready-old", "unclear-old"}; !slices.Equal(left, want) {
		t.Fatalf("left %v, want %v", left, want)
	}
}

// A failing claims table never fails the prune: the other tables are
// pruned and Prune reports no error.
func TestPruneSurvivesFailingClaims(t *testing.T) {
	db := store.OpenTest(t)
	now := claimTestNow
	if _, err := db.Exec(`INSERT INTO debrid_leases (provider_id, torrent_id, node_id, expires_at) VALUES ('p', 'T1', 'n1', ?)`,
		now.Add(-2*leasePruneMargin).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE debrid_claims`); err != nil {
		t.Fatal(err)
	}
	s := NewService(config.Debrid{}, Options{DB: db, Now: func() time.Time { return now }})
	defer s.Close()
	n, err := s.Prune(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("prune: %d, %v", n, err)
	}
	var leases int
	if err := db.QueryRow(`SELECT COUNT(*) FROM debrid_leases`).Scan(&leases); err != nil || leases != 0 {
		t.Fatalf("leases left %d (%v)", leases, err)
	}
}

// Without an installation id, a cluster node sweeps the rows that name no
// installation and that node.
func TestClaimStaleSweepByNode(t *testing.T) {
	db := store.OpenTest(t)
	for _, r := range [][2]string{{"mine", "n1"}, {"theirs", "n2"}, {"nobody", ""}} {
		if _, err := db.Exec(`INSERT INTO debrid_claims (claim_id, provider_id, provider_kind, account_fp, info_hash, node_id, purpose, state, sent_at) VALUES (?, 'p', 'realdebrid', 'fp', ?, ?, 'trial', 'sent', 1)`,
			r[0], testHash, r[1]); err != nil {
			t.Fatal(err)
		}
	}
	w := newClaimWriter(db, nil)
	w.markStale("", "n1", claimTestNow)
	w.markStale("", "", claimTestNow)
	flushClaims(t, w)
	got := claimIDs(t, db, `SELECT claim_id, state FROM debrid_claims`)
	if got["mine"] != claimUnclear || got["theirs"] != claimSent || got["nobody"] != claimSent {
		t.Fatalf("states %v", got)
	}
}

// PostgreSQL has no single-writer gate to hold open, so production writers on
// PostgreSQL get claimPostgresWriteTimeout while SQLite stays capped at
// claimWriteTimeout.
func TestClaimWriterTimeoutByDialect(t *testing.T) {
	db := store.OpenTest(t)
	want := claimWriteTimeout
	if store.DialectOf(db) == store.Postgres {
		want = claimPostgresWriteTimeout
	}
	if got := claimWriterTimeout(db, claimStatementTimeoutDefault); got != want {
		t.Fatalf("dialect %v: timeout %v, want %v", store.DialectOf(db), got, want)
	}
	if got := claimWriterTimeout(db, claimStatementTimeout); got != claimStatementTimeout {
		t.Fatalf("dialect %v: test timeout %v, want %v", store.DialectOf(db), got, claimStatementTimeout)
	}
}
