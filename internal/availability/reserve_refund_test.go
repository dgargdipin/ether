package availability

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/store"
)

// These tests drive a real indexer client's reservation under the real
// availability budget hook, both on one database. A reservation the indexer
// budget refuses (or cannot record) sends no request, so it must leave the
// availability allowances exactly as they were.

// budgetRow reads one allowance row's used count for the fixture's day; a
// missing row reads as zero.
type budgetRow struct{ used int64 }

func readRow(t *testing.T, x *fixture, resource string) budgetRow {
	t.Helper()
	var r budgetRow
	err := x.s.db.QueryRowContext(context.Background(), `SELECT used FROM availability_budget WHERE day=? AND resource=?`,
		x.now.UTC().Format("2006-01-02"), resource).Scan(&r.used)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	return r
}

func readRows(t *testing.T, x *fixture, resources ...string) map[string]budgetRow {
	t.Helper()
	out := map[string]budgetRow{}
	for _, r := range resources {
		out[r] = readRow(t, x, r)
	}
	return out
}

func sameRows(t *testing.T, what string, before, after map[string]budgetRow) {
	t.Helper()
	for k, b := range before {
		if a := after[k]; a != b {
			t.Errorf("%s: %s = %+v, want %+v as before the attempt", what, k, a, b)
		}
	}
}

// indexerServer counts requests and answers each with a minimal NZB (or
// status when it is not 200).
func indexerServer(t *testing.T, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		fmt.Fprint(w, `<?xml version="1.0"?><nzb><file/></nzb>`)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

// refundFixture is an availability service with one indexer feed "f" and a
// client for it, on the same database unless memory asks for the client's
// in-memory budget.
func refundFixture(t *testing.T, status, dailyGrabs int, memory bool) (*fixture, *newznab.Client, *atomic.Int32) {
	t.Helper()
	x := setup(t)
	x.c.Availability.ReservePercent = 50 // background indexer share: half
	x.c.Availability.Grabs = 20
	srv, n := indexerServer(t, status)
	var db *sql.DB
	if !memory {
		db = x.s.db
	}
	cfg := config.Indexer{ID: "f", Name: "Fake", URL: srv.URL, APIKey: "k", Enabled: true, DailyGrabs: dailyGrabs}
	c := newznab.New(cfg, db, newznab.Options{Now: func() time.Time { return x.now }})
	return x, c, n
}

func release(c *newznab.Client, id string) core.Release {
	return core.Release{ID: id, GUID: id, Name: "Film", Indexer: "Fake", NZBURL: c.Config().URL + "/nzb?id=" + id}
}

func skipOnPostgres(t *testing.T) {
	t.Helper()
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("uses a SQLite trigger to make one statement fail")
	}
}

func prefillGrabs(t *testing.T, x *fixture, grabs int) {
	t.Helper()
	if _, err := x.s.db.ExecContext(t.Context(), `INSERT INTO newznab_budget(indexer_id, day, grabs) VALUES ('f', ?, ?)
 ON CONFLICT(indexer_id, day) DO UPDATE SET grabs=excluded.grabs`, x.now.UTC().Format("2006-01-02"), grabs); err != nil {
		t.Fatal(err)
	}
}

func wantIndexerBudget(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, core.ErrBudgetExhausted) || !strings.Contains(err.Error(), "grab budget") {
		t.Fatalf("err = %v, want the indexer's own grab budget refusal", err)
	}
}

// The indexer's daily grab count is full: the verification's first grab
// (paced) is refused by the conditional update.
func TestRefusedGrabReturnsAvailabilityUnit(t *testing.T) {
	x, c, n := refundFixture(t, http.StatusOK, 10, false)
	prefillGrabs(t, x, 10)
	ctx := x.s.budgetContext(t.Context(), verifyCheck)
	before := readRows(t, x, "grabs")
	_, err := c.FetchNZB(ctx, release(c, "a"))
	wantIndexerBudget(t, err)
	sameRows(t, "conditional update refused", before, readRows(t, x, "grabs"))
	if got := n.Load(); got != 0 {
		t.Fatalf("requests = %d, want 0", got)
	}
}

// The in-memory indexer budget (no database) refuses: first a fallback
// grab in the same verification (unpaced), then a later verification's
// paced grab.
func TestRefusedInMemoryGrabReturnsAvailabilityUnit(t *testing.T) {
	x, c, n := refundFixture(t, http.StatusOK, 2, true) // background limit 1
	ctx := x.s.budgetContext(t.Context(), verifyCheck)
	if _, err := c.FetchNZB(ctx, release(c, "a")); err != nil {
		t.Fatal(err)
	}
	before := readRows(t, x, "grabs")
	if before["grabs"].used != 1 {
		t.Fatalf("after the first grab: %+v", before["grabs"])
	}
	_, err := c.FetchNZB(ctx, release(c, "b"))
	wantIndexerBudget(t, err)
	sameRows(t, "fallback grab refused in memory", before, readRows(t, x, "grabs"))

	x.now = x.now.Add(2 * time.Hour) // past the 72 minute spacing, same day
	_, err = c.FetchNZB(x.s.budgetContext(t.Context(), verifyCheck), release(c, "c"))
	wantIndexerBudget(t, err)
	sameRows(t, "paced grab refused in memory", before, readRows(t, x, "grabs"))
	if got := n.Load(); got != 1 {
		t.Fatalf("requests = %d, want only the first", got)
	}
}

// The indexer budget row cannot be inserted (a database error).
func TestGrabWithFailedBudgetInsertReturnsAvailabilityUnit(t *testing.T) {
	x, c, n := refundFixture(t, http.StatusOK, 10, false)
	if _, err := x.s.db.ExecContext(t.Context(), `DROP TABLE newznab_budget`); err != nil {
		t.Fatal(err)
	}
	before := readRows(t, x, "grabs")
	if _, err := c.FetchNZB(x.s.budgetContext(t.Context(), verifyCheck), release(c, "a")); err == nil {
		t.Fatal("grab succeeded without a budget table")
	}
	sameRows(t, "budget insert failed", before, readRows(t, x, "grabs"))
	if got := n.Load(); got != 0 {
		t.Fatalf("requests = %d, want 0", got)
	}
}

// The conditional update itself fails (a database error, not a refusal).
func TestGrabWithFailedBudgetUpdateReturnsAvailabilityUnit(t *testing.T) {
	skipOnPostgres(t)
	x, c, n := refundFixture(t, http.StatusOK, 10, false)
	if _, err := x.s.db.ExecContext(t.Context(), `CREATE TRIGGER newznab_budget_fails BEFORE UPDATE ON newznab_budget BEGIN SELECT RAISE(ABORT, 'budget update failed'); END`); err != nil {
		t.Fatal(err)
	}
	before := readRows(t, x, "grabs")
	_, err := c.FetchNZB(x.s.budgetContext(t.Context(), verifyCheck), release(c, "a"))
	if err == nil || !strings.Contains(err.Error(), "budget update failed") {
		t.Fatalf("err = %v, want the failed update", err)
	}
	sameRows(t, "budget update failed", before, readRows(t, x, "grabs"))
	if got := n.Load(); got != 0 {
		t.Fatalf("requests = %d, want 0", got)
	}
}

// A search hit charges several allowances (the indexer's own and the
// owner's total); all of them go back when the indexer budget cannot be
// recorded. Caps is the simplest hit to drive.
func TestHitWithFailedBudgetReturnsEveryAllowance(t *testing.T) {
	for _, tc := range []struct {
		name, sql string
		sqlite    bool
	}{
		{"insert", `DROP TABLE newznab_budget`, false},
		{"update", `CREATE TRIGGER newznab_budget_fails BEFORE UPDATE ON newznab_budget BEGIN SELECT RAISE(ABORT, 'budget update failed'); END`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.sqlite {
				skipOnPostgres(t)
			}
			x, c, n := refundFixture(t, http.StatusOK, 10, false)
			if _, err := x.s.db.ExecContext(t.Context(), tc.sql); err != nil {
				t.Fatal(err)
			}
			ctx := x.s.budgetContext(t.Context(), titleSearch)
			// A charged allowance first, so a refund to zero is not enough.
			if err := core.SpendBackground(ctx, "debrid", "x", 1); err != nil {
				t.Fatal(err)
			}
			before := readRows(t, x, indexerBucket("f"), "feedRequests")
			if before["feedRequests"].used != 1 {
				t.Fatalf("setup: %+v", before)
			}
			if _, err := c.Caps(ctx); err == nil {
				t.Fatal("caps succeeded without a budget")
			}
			sameRows(t, "hit "+tc.name+" failed", before, readRows(t, x, indexerBucket("f"), "feedRequests"))
			if got := n.Load(); got != 0 {
				t.Fatalf("requests = %d, want 0", got)
			}
		})
	}
}

// A grab the indexer takes is charged exactly as before: one paced unit,
// one indexer grab, one request.
func TestTakenGrabStaysCharged(t *testing.T) {
	x, c, n := refundFixture(t, http.StatusOK, 10, false)
	if _, err := c.FetchNZB(x.s.budgetContext(t.Context(), verifyCheck), release(c, "a")); err != nil {
		t.Fatal(err)
	}
	if got := readRow(t, x, "grabs"); got.used != 1 {
		t.Fatalf("grabs = %+v", got)
	}
	r, err := c.Remaining(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if r.GrabsUsed != 1 || n.Load() != 1 {
		t.Fatalf("indexer grabs %d, requests %d, want 1 and 1", r.GrabsUsed, n.Load())
	}
}

// A request that was sent and then failed is not handed back.
func TestFailedSentGrabStaysCharged(t *testing.T) {
	x, c, n := refundFixture(t, http.StatusInternalServerError, 10, false)
	if _, err := c.FetchNZB(x.s.budgetContext(t.Context(), verifyCheck), release(c, "a")); err == nil {
		t.Fatal("grab succeeded against a failing indexer")
	}
	if n.Load() == 0 {
		t.Fatal("no request was sent")
	}
	if got := readRow(t, x, "grabs"); got.used != 1 {
		t.Fatalf("grabs = %+v, want the sent grab charged", got)
	}
}

// Concurrent grabs from separate checks: exactly the grabs the indexer
// took stay charged, on the database and in memory.
func TestConcurrentRefusedGrabsReturnExactly(t *testing.T) {
	for _, memory := range []bool{false, true} {
		t.Run(fmt.Sprintf("memory=%v", memory), func(t *testing.T) {
			x, c, n := refundFixture(t, http.StatusOK, 10, memory) // background limit 5
			var db *sql.DB
			if !memory {
				db = x.s.db
			}
			c = newznab.New(c.Config(), db, newznab.Options{Now: func() time.Time { return x.now }, MaxPerHost: -1})
			const tries = 12
			var wg sync.WaitGroup
			var ok, refused atomic.Int32
			for i := range tries {
				wg.Go(func() {
					_, err := c.FetchNZB(x.s.ChannelCheckContext(t.Context()), release(c, fmt.Sprint("r", i)))
					switch {
					case err == nil:
						ok.Add(1)
					case errors.Is(err, core.ErrBudgetExhausted): // the indexer's share or its count
						refused.Add(1)
					default:
						t.Error(err)
					}
				})
			}
			wg.Wait()
			// In memory the count is exact. On the database the indexer's
			// purpose share (read before anything is charged) may refuse
			// some first, depending on scheduling.
			taken := ok.Load()
			if taken < 1 || taken+refused.Load() != tries || taken > 5 || (memory && taken != 5) || n.Load() != taken {
				t.Fatalf("taken %d refused %d requests %d", taken, refused.Load(), n.Load())
			}
			if got := readRow(t, x, "grabs").used; got != int64(taken) {
				t.Fatalf("availability grabs = %d, want the %d taken", got, taken)
			}
		})
	}
}

// A hand-back that cannot be written leaves the unit spent and the
// indexer's refusal is still what the caller sees.
func TestFailedHandBackKeepsIndexerError(t *testing.T) {
	skipOnPostgres(t)
	x, c, n := refundFixture(t, http.StatusOK, 10, false)
	prefillGrabs(t, x, 10)
	if _, err := x.s.db.ExecContext(t.Context(), `CREATE TRIGGER refund_fails BEFORE UPDATE ON availability_budget WHEN NEW.used < OLD.used BEGIN SELECT RAISE(ABORT, 'refund failed'); END`); err != nil {
		t.Fatal(err)
	}
	_, err := c.FetchNZB(x.s.budgetContext(t.Context(), verifyCheck), release(c, "a"))
	wantIndexerBudget(t, err)
	if got := readRow(t, x, "grabs"); got.used != 1 || n.Load() != 0 {
		t.Fatalf("grabs = %+v, requests %d, want the unit kept and no request", got, n.Load())
	}
}

// With no budget hook, or one that charges nothing, a refusal is unchanged.
func TestRefusedGrabWithoutQuotaHook(t *testing.T) {
	x, c, n := refundFixture(t, http.StatusOK, 10, false)
	prefillGrabs(t, x, 10)
	noop := core.WithBackgroundBudget(t.Context(), func(context.Context, string, string, int64) error { return nil })
	for _, ctx := range []context.Context{t.Context(), core.WithSpeculativeGrabs(noop)} {
		_, err := c.FetchNZB(ctx, release(c, "a"))
		wantIndexerBudget(t, err)
	}
	if n.Load() != 0 {
		t.Fatalf("requests = %d", n.Load())
	}
}

// A hand-back goes to the day the grab was charged on.
func TestPacedHandBackReturnsToItsDay(t *testing.T) {
	x, clk := midnightFixture(t)
	x.c.Availability.Grabs = 20
	settle, err := core.ReserveBackground(x.s.budgetContext(t.Context(), verifyCheck), "grab", "f", 1)
	if err != nil {
		t.Fatal(err)
	}
	clk.add(2 * time.Second)
	if _, err := core.ReserveBackground(x.s.budgetContext(t.Context(), titleSearch), "grab", "f", 1); err != nil {
		t.Fatal(err)
	}
	settle(0)
	if got1, got2 := dayUsed(t, x.s, day1, "grabs"), dayUsed(t, x.s, day2, "grabs"); got1 != 0 || got2 != 1 {
		t.Fatalf("%s grabs = %d, %s grabs = %d after the hand-back, want 0 and 1", day1, got1, day2, got2)
	}
}

// A hit reserved and never sent hands back every allowance the hook
// charged: a feed page's indexer, feed-page and feed total units, and a
// verification hit's indexer and check-request units.
func TestUnsentHitHandsBackEveryBucket(t *testing.T) {
	x := setup(t)
	x.f.sources[0].DailyFeedLimit = 1000
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		buckets []string
	}{
		{"feed page", core.WithIndexerPurpose(x.s.budgetContext(t.Context(), feedPage), core.IndexerPurposeFeed),
			[]string{indexerBucket("f"), feedPagesBucket("f"), "feedRequests"}},
		{"verification", x.s.budgetContext(t.Context(), verifyCheck),
			[]string{indexerBucket("f"), "checkRequests"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := readRows(t, x, tc.buckets...)
			settle, err := core.ReserveBackground(tc.ctx, "hit", "f", 1)
			if err != nil {
				t.Fatal(err)
			}
			for _, b := range tc.buckets {
				if got := readRow(t, x, b).used; got != before[b].used+1 {
					t.Fatalf("%s charged %d, want %d", b, got, before[b].used+1)
				}
			}
			settle(0)
			sameRows(t, tc.name+" handed back", before, readRows(t, x, tc.buckets...))
		})
	}
}
