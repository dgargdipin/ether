package availability

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/yenc"
)

// dayClock is a fixed clock a budget hook may move from another goroutine.
type dayClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *dayClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *dayClock) set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

func (c *dayClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// midnightFixture starts the fixed clock one second before a UTC midnight.
func midnightFixture(t *testing.T) (*fixture, *dayClock) {
	t.Helper()
	x := setup(t)
	clk := &dayClock{t: time.Date(2026, 12, 1, 23, 59, 59, 0, time.UTC)}
	x.s.now = clk.now
	return x, clk
}

const (
	day1 = "2026-12-01"
	day2 = "2026-12-02"
	day3 = "2026-12-03"
)

// dayUsed reads one dated allowance row directly; a missing row is 0.
func dayUsed(t *testing.T, s *Service, day, resource string) int64 {
	t.Helper()
	var n int64
	err := s.db.QueryRowContext(context.Background(), `SELECT used FROM availability_budget WHERE day=? AND resource=?`, day, resource).Scan(&n)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	return n
}

// reserveBytes admits n background bytes through ctx's budget hook and
// returns the settlement for that one reservation.
func reserveBytes(ctx context.Context, n int64) (func(used int64), error) {
	return core.ReserveBackground(ctx, "bytes", "usenet", n)
}

func mustReserve(t *testing.T, ctx context.Context, n int64) func(int64) {
	t.Helper()
	settle, err := reserveBytes(ctx, n)
	if err != nil {
		t.Fatal(err)
	}
	return settle
}

// A refund goes back to the day the reservation charged, not the day the
// settlement happens to arrive on (#1406).
func TestByteRefundReturnsToTheReservationsDay(t *testing.T) {
	x, clk := midnightFixture(t)
	ctx := x.s.budgetContext(t.Context(), verifyCheck)
	first := mustReserve(t, ctx, 100)
	clk.add(2 * time.Second)
	second := mustReserve(t, ctx, 60)
	first(20) // 80 unused
	if got1, got2 := dayUsed(t, x.s, day1, "bytes"), dayUsed(t, x.s, day2, "bytes"); got1 != 20 || got2 != 60 {
		t.Fatalf("after settling the first reservation: %s=%d %s=%d, want 20 and 60", day1, got1, day2, got2)
	}
	second(60)
	if got1, got2 := dayUsed(t, x.s, day1, "bytes"), dayUsed(t, x.s, day2, "bytes"); got1 != 20 || got2 != 60 {
		t.Fatalf("after settling the second reservation: %s=%d %s=%d, want 20 and 60", day1, got1, day2, got2)
	}
}

// A settlement that does not come from a reservation keeps returning bytes
// to the current day, as before.
func TestUnreservedSettleStillRefundsTheCurrentDay(t *testing.T) {
	x, clk := midnightFixture(t)
	ctx := x.s.budgetContext(t.Context(), verifyCheck)
	if err := core.SpendBackground(ctx, "bytes", "usenet", 100); err != nil {
		t.Fatal(err)
	}
	clk.add(2 * time.Second)
	if err := core.SpendBackground(ctx, "bytes", "usenet", 60); err != nil {
		t.Fatal(err)
	}
	core.SettleBackground(ctx, "bytes", "usenet", 100, 20)
	if got1, got2 := dayUsed(t, x.s, day1, "bytes"), dayUsed(t, x.s, day2, "bytes"); got1 != 100 || got2 != 0 {
		t.Fatalf("%s=%d %s=%d, want 100 and 0", day1, got1, day2, got2)
	}
}

func TestByteSettleOnceAndNeverBelowZero(t *testing.T) {
	t.Run("double settle", func(t *testing.T) {
		x, _ := midnightFixture(t)
		settle := mustReserve(t, x.s.budgetContext(t.Context(), verifyCheck), 100)
		settle(20)
		settle(20)
		if got := dayUsed(t, x.s, day1, "bytes"); got != 20 {
			t.Fatalf("%s=%d after settling twice, want 20", day1, got)
		}
	})
	t.Run("floor", func(t *testing.T) {
		x, clk := midnightFixture(t)
		settle := mustReserve(t, x.s.budgetContext(t.Context(), verifyCheck), 100)
		if _, err := x.s.db.ExecContext(t.Context(), `UPDATE availability_budget SET used=10 WHERE day=? AND resource='bytes'`, day1); err != nil {
			t.Fatal(err)
		}
		clk.add(2 * time.Second)
		settle(20)
		if got1, got2 := dayUsed(t, x.s, day1, "bytes"), dayUsed(t, x.s, day2, "bytes"); got1 != 0 || got2 != 0 {
			t.Fatalf("%s=%d %s=%d, want 0 and 0", day1, got1, day2, got2)
		}
	})
}

// A plugin check returned after midnight goes back to the day it was admitted.
func TestPluginCheckRefundReturnsToTheAdmittedDay(t *testing.T) {
	x, clk := midnightFixture(t)
	x.c.Availability.PluginUsenetChecks = 2
	_, refund, _, err := x.s.AdmitPluginUsenetCheck(t.Context(), "plug.a")
	if err != nil {
		t.Fatal(err)
	}
	clk.add(2 * time.Second)
	if _, _, _, err := x.s.AdmitPluginUsenetCheck(t.Context(), "plug.a"); err != nil {
		t.Fatal(err)
	}
	refund()
	bucket := PluginUsenetCheckBucket("plug.a")
	if got1, got2 := dayUsed(t, x.s, day1, bucket), dayUsed(t, x.s, day2, bucket); got1 != 0 || got2 != 1 {
		t.Fatalf("%s=%d %s=%d, want 0 and 1", day1, got1, day2, got2)
	}
}

// An uncharged plugin reservation leaves earlier byte usage intact.
func TestPluginSettleWithoutByteChargePreservesCurrentDayUsage(t *testing.T) {
	x, _ := midnightFixture(t)
	x.c.Availability.PluginUsenetChecks = 2
	if err := x.s.spend(t.Context(), "bytes", 500, 1000); err != nil {
		t.Fatal(err)
	}
	x.c.Availability.CheckBytes = 0
	pctx, _, _, err := x.s.AdmitPluginUsenetCheck(t.Context(), "plug.a")
	if err != nil {
		t.Fatal(err)
	}
	mustReserve(t, pctx, 100)(0)
	if got := dayUsed(t, x.s, day1, "bytes"); got != 500 {
		t.Fatalf("%s=%d, want 500", day1, got)
	}
}

// forwarding mirrors the plugin probe hook (probeCheckedNZB): its own hook
// forwards each spend to the admitted budget with
// core.InheritBackground(spendCtx, outer).
func forwarding(outer context.Context, before func(n int64)) context.Context {
	return core.WithBackgroundBudget(context.Background(), func(spendCtx context.Context, resource, source string, n int64) error {
		if before != nil {
			before(n)
		}
		return core.SpendBackground(core.InheritBackground(spendCtx, outer), resource, source, n)
	})
}

// Overlapping reservations on different days, settled after both through a
// forwarding hook or a context without cancellation, each refund their own day.
func TestForwardedSettlesRefundTheirOwnDay(t *testing.T) {
	run := func(t *testing.T, x *fixture, clk *dayClock, ctx context.Context) {
		t.Helper()
		first := mustReserve(t, ctx, 100)
		clk.add(2 * time.Second)
		second := mustReserve(t, ctx, 60)
		clk.add(24 * time.Hour)
		second(50)
		first(20)
		for _, c := range []struct {
			day  string
			want int64
		}{{day1, 20}, {day2, 50}, {day3, 0}} {
			if got := dayUsed(t, x.s, c.day, "bytes"); got != c.want {
				t.Errorf("%s=%d, want %d", c.day, got, c.want)
			}
		}
	}
	t.Run("availability hook forwarded", func(t *testing.T) {
		x, clk := midnightFixture(t)
		run(t, x, clk, forwarding(x.s.budgetContext(t.Context(), verifyCheck), nil))
	})
	t.Run("plugin hook forwarded", func(t *testing.T) {
		x, clk := midnightFixture(t)
		x.c.Availability.PluginUsenetChecks = 2
		pctx, _, _, err := x.s.AdmitPluginUsenetCheck(t.Context(), "plug.a")
		if err != nil {
			t.Fatal(err)
		}
		run(t, x, clk, forwarding(pctx, nil))
	})
	t.Run("without cancel", func(t *testing.T) {
		x, clk := midnightFixture(t)
		parent, cancel := context.WithCancel(t.Context())
		ctx := context.WithoutCancel(x.s.budgetContext(parent, verifyCheck))
		cancel()
		run(t, x, clk, ctx)
	})
}

// meteredRead reads one article of about 300 KiB through a metered
// background BODY read, forwarding each spend to the real availability hook
// and moving the fixed clock: the first chunk is charged on day 1, later
// ones on day 2, and the settlement arrives on day 3. during runs after
// each successful charge.
func meteredRead(t *testing.T, during func(charge int, cancel context.CancelFunc)) (x *fixture, net int64, charges int, err error) {
	t.Helper()
	x, clk := midnightFixture(t)
	start := clk.now()
	srv := nntptest.Start(t, nntptest.Options{})
	data := bytes.Repeat([]byte("ether"), 60<<10)
	if _, err := srv.AddYenc("m@x", data, yenc.EncodeOptions{Name: "f.bin", Part: 1, Total: 1, FileSize: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	f := usenet.New([]config.UsenetProvider{srv.Provider("p", 1)}, usenet.Options{MinIdle: -1, DialTimeout: 2 * time.Second, CommandTimeout: 5 * time.Second})
	t.Cleanup(func() { _ = f.Close() })
	outer := x.s.budgetContext(t.Context(), verifyCheck)
	readCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var mu sync.Mutex
	hook := func(spendCtx context.Context, resource, source string, n int64) error {
		mu.Lock()
		defer mu.Unlock()
		if n > 0 {
			// 23:59:59 for the first chunk, after midnight for the rest.
			clk.set(start.Add(time.Duration(charges) * 2 * time.Second))
		} else {
			clk.set(start.Add(24*time.Hour + 2*time.Second))
		}
		e := core.SpendBackground(core.InheritBackground(spendCtx, outer), resource, source, n)
		if e == nil && resource == "bytes" {
			net += n
			if n > 0 {
				charges++
				if during != nil {
					during(charges, cancel)
				}
			}
		}
		return e
	}
	ctx := core.WithMeteredUsenetBody(core.WithBackgroundBudget(readCtx, hook))
	_, _, err = f.BodyPart(ctx, "m@x", nil, core.PriorityPrefetch)
	mu.Lock()
	defer mu.Unlock()
	return x, net, charges, err
}

// A metered read that takes one 256 KiB chunk before midnight and one after,
// settled on a later day still, returns unused bytes only to the day of the
// chunk that left them.
func TestMeteredReadRefundsEachChunkToItsDay(t *testing.T) {
	x, net, charges, err := meteredRead(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	if charges != 2 {
		t.Fatalf("%d chunks charged, want 2 (article size changed?)", charges)
	}
	const chunk = 256 << 10
	got1, got2, got3 := dayUsed(t, x.s, day1, "bytes"), dayUsed(t, x.s, day2, "bytes"), dayUsed(t, x.s, day3, "bytes")
	if net <= chunk || net >= 2*chunk {
		t.Fatalf("net charge %d, want a settled second chunk between %d and %d", net, chunk, 2*chunk)
	}
	if got1 != chunk || got2 != net-chunk || got3 != 0 {
		t.Fatalf("%s=%d %s=%d %s=%d, want %d, %d, 0", day1, got1, day2, got2, day3, got3, chunk, net-chunk)
	}
}

// Cancelling a metered read after its second chunk still settles that chunk
// against the day it was charged.
func TestCancelledMeteredReadRefundsItsChunkDay(t *testing.T) {
	x, net, charges, err := meteredRead(t, func(charge int, cancel context.CancelFunc) {
		if charge == 2 {
			cancel()
		}
	})
	t.Logf("read error after cancel: %v", err)
	if charges != 2 {
		t.Fatalf("%d chunks charged, want 2", charges)
	}
	const chunk = 256 << 10
	got1, got2, got3 := dayUsed(t, x.s, day1, "bytes"), dayUsed(t, x.s, day2, "bytes"), dayUsed(t, x.s, day3, "bytes")
	if net < chunk || net >= 2*chunk {
		t.Fatalf("net charge %d, want a settled second chunk in [%d, %d)", net, chunk, 2*chunk)
	}
	if got1 != chunk || got2 != net-chunk || got3 != 0 {
		t.Fatalf("%s=%d %s=%d %s=%d, want %d, %d, 0", day1, got1, day2, got2, day3, got3, chunk, net-chunk)
	}
}

// A check unit refused by another allowance during a verification that runs
// past midnight goes back to the day it was charged.
func TestRefusedCheckUnitReturnsToItsDay(t *testing.T) {
	x, clk := midnightFixture(t)
	x.f.pages = [][]core.Release{{x.release("r")}}
	x.v.failure = core.ErrBudgetExhausted
	x.v.after = func() { clk.add(2 * time.Second) }
	if err := x.s.Cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if x.v.calls != 1 {
		t.Fatalf("%d verifications, want 1", x.v.calls)
	}
	if got1, got2 := dayUsed(t, x.s, day1, "checks"), dayUsed(t, x.s, day2, "checks"); got1 != 0 || got2 != 0 {
		t.Fatalf("checks %s=%d %s=%d, want 0 and 0", day1, got1, day2, got2)
	}
}
