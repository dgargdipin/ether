package safety

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestDownloadAllowanceAndOwnerExemption(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	s.SetDownloadDefaults(func() core.DownloadAllowance {
		return core.DownloadAllowance{
			LimitUnit:   "titles",
			LimitAmount: 3,
			LimitPeriod: "day",
			MaxHeight:   1080,
			NoTranscode: true,
		}
	})

	owner := &core.User{ID: 1, IsOwner: true}
	friend := &core.User{ID: 2}

	// Owner is never limited on titles/GB or per-viewer height, while server-wide
	// NoTranscode still applies.
	oa := s.DownloadAllowance(owner)
	if oa.LimitUnit != "" || oa.LimitAmount != 0 || oa.MaxHeight != 0 || !oa.NoTranscode {
		t.Fatalf("owner allowance = %+v, want unlimited with NoTranscode=true", oa)
	}
	if dec := s.AdmitDownload(ctx, owner, core.MovieKey(1), 100<<30); !dec.Allowed || dec.Reserved {
		t.Fatalf("owner AdmitDownload = %+v, want allowed without reservation", dec)
	}

	// Friend inherits server defaults.
	fa := s.DownloadAllowance(friend)
	if fa.LimitUnit != "titles" || fa.LimitAmount != 3 || fa.LimitPeriod != "day" || fa.MaxHeight != 1080 || !fa.NoTranscode {
		t.Fatalf("friend default allowance = %+v", fa)
	}

	// DownloadMaxHeight is lower-only: raising above server 1080 stays 1080; lowering to 720 takes effect.
	if err := s.Put(ctx, friend.ID, Policy{DownloadMaxHeight: 2160, DownloadLimitUnit: "none"}); err != nil {
		t.Fatal(err)
	}
	fa = s.DownloadAllowance(friend)
	if fa.MaxHeight != 1080 || fa.LimitUnit != "" {
		t.Fatalf("friend raised height / none limit = %+v, want MaxHeight=1080, LimitUnit=''", fa)
	}
	if err := s.Put(ctx, friend.ID, Policy{DownloadMaxHeight: 720, DownloadLimitUnit: "gb", DownloadLimitAmount: 5, DownloadLimitPeriod: "month"}); err != nil {
		t.Fatal(err)
	}
	fa = s.DownloadAllowance(friend)
	if fa.MaxHeight != 720 || fa.LimitUnit != "gb" || fa.LimitAmount != 5 || fa.LimitPeriod != "month" {
		t.Fatalf("friend lower height / month GB = %+v", fa)
	}

	// Per-viewer DownloadTranscodingDisabled works independently of server switch and playback switch.
	s.SetDownloadDefaults(func() core.DownloadAllowance { return core.DownloadAllowance{} })
	if err := s.Put(ctx, friend.ID, Policy{VideoTranscodingDisabled: true}); err != nil {
		t.Fatal(err)
	}
	if s.DownloadAllowance(friend).NoTranscode {
		t.Fatalf("playback VideoTranscodingDisabled must not disable download conversion")
	}
	if err := s.Put(ctx, friend.ID, Policy{DownloadTranscodingDisabled: true}); err != nil {
		t.Fatal(err)
	}
	if !s.DownloadAllowance(friend).NoTranscode || s.VideoTranscodingDisabled(friend) {
		t.Fatalf("DownloadTranscodingDisabled must be independent of VideoTranscodingDisabled")
	}
}

func TestDownloadLimitReservationReconcileReleaseAndRollover(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 3, 15, 14, 30, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	friend := &core.User{ID: 2}
	if err := s.Put(ctx, friend.ID, Policy{
		DownloadLimitUnit:   "gb",
		DownloadLimitAmount: 5,
		DownloadLimitPeriod: "day",
	}); err != nil {
		t.Fatal(err)
	}

	k1, k2, k3 := core.MovieKey(101), core.MovieKey(102), core.MovieKey(103)

	// 1. Reserve 3 GB for k1 while in-flight.
	dec1 := s.AdmitDownload(ctx, friend, k1, 3<<30)
	if !dec1.Allowed || !dec1.Reserved {
		t.Fatalf("k1 admit = %+v, want allowed+reserved", dec1)
	}

	// 2. Concurrent k2 estimated at 3 GB cannot overshoot the 5 GB limit while k1 is in-flight.
	dec2 := s.AdmitDownload(ctx, friend, k2, 3<<30)
	wantReset := time.Date(2026, 3, 16, 0, 0, 0, 0, time.UTC)
	if dec2.Allowed || dec2.Unit != "gb" || dec2.Period != "day" || !dec2.ResetAt.Equal(wantReset) {
		t.Fatalf("k2 concurrent overshoot = %+v, want refused gb/day reset %v", dec2, wantReset)
	}

	// 3. Reconciling k1 to actual prepared 2 GB frees room so k2 (3 GB) now fits.
	if rec := s.ReconcileDownloadBytes(ctx, friend, k1, dec1.Booking, 2<<30); !rec.Allowed {
		t.Fatalf("k1 reconcile 2GB = %+v, want allowed", rec)
	}
	dec2 = s.AdmitDownload(ctx, friend, k2, 3<<30)
	if !dec2.Allowed || !dec2.Reserved {
		t.Fatalf("k2 admit after reconcile = %+v, want allowed+reserved", dec2)
	}

	// 4. Reconciling k2 to actual 4 GB overshoots 2 + 4 > 5 GB -> refused; caller releases k2's reservation.
	if rec := s.ReconcileDownloadBytes(ctx, friend, k2, dec2.Booking, 4<<30); rec.Allowed || rec.Unit != "gb" || !rec.ResetAt.Equal(wantReset) {
		t.Fatalf("k2 reconcile overshoot = %+v, want refused gb reset %v", rec, wantReset)
	}
	s.ReleaseDownloadReservation(ctx, friend, k2, dec2.Booking)

	// 5. After releasing k2, k3 at 2 GB fits cleanly.
	dec3 := s.AdmitDownload(ctx, friend, k3, 2<<30)
	if !dec3.Allowed || !dec3.Reserved {
		t.Fatalf("k3 admit after release = %+v, want allowed+reserved", dec3)
	}
	s.RecordDownloadBytes(ctx, friend, k3, dec3.Booking, 2<<30)

	// 6. Re-downloading k1 on the same day is free and returns Reserved=false.
	reK1 := s.AdmitDownload(ctx, friend, k1, 3<<30)
	if !reK1.Allowed || reK1.Reserved {
		t.Fatalf("same-day re-download k1 = %+v, want allowed without new reservation", reK1)
	}

	// 7. After UTC midnight, daily quota resets.
	now = time.Date(2026, 3, 16, 0, 5, 0, 0, time.UTC)
	nextDay := s.AdmitDownload(ctx, friend, k2, 4<<30)
	if !nextDay.Allowed || !nextDay.Reserved {
		t.Fatalf("next-day admit = %+v, want allowed after UTC reset", nextDay)
	}

	// 8. Monthly title limit resets on the 1st of the next month UTC.
	if err := s.Put(ctx, friend.ID, Policy{
		DownloadLimitUnit:   "titles",
		DownloadLimitAmount: 3,
		DownloadLimitPeriod: "month",
	}); err != nil {
		t.Fatal(err)
	}
	// Currently in March 2026: k1 (Mar 15), k3 (Mar 15), k2 (Mar 16) = 3 titles.
	overMonth := s.AdmitDownload(ctx, friend, core.MovieKey(104), 0)
	wantMonthReset := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	if overMonth.Allowed || overMonth.Unit != "titles" || overMonth.Period != "month" || !overMonth.ResetAt.Equal(wantMonthReset) {
		t.Fatalf("monthly over-limit = %+v, want refused titles/month reset %v", overMonth, wantMonthReset)
	}
	now = time.Date(2026, 4, 1, 0, 1, 0, 0, time.UTC)
	if ok := s.AdmitDownload(ctx, friend, core.MovieKey(104), 0); !ok.Allowed {
		t.Fatalf("new-month admit = %+v, want allowed", ok)
	}
}

// A grant takes ownership of the shared reservation even if an earlier Plex
// or Jellyfin attempt later cancels. Its receipt survives the quota reset.
func TestOfflineDownloadSharesReservationAcrossReset(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	s, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 25, 23, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	s.SetDownloadDefaults(func() core.DownloadAllowance {
		return core.DownloadAllowance{LimitUnit: "titles", LimitAmount: 1, LimitPeriod: "day"}
	})
	viewer := &core.User{ID: 2}
	title, other := core.MovieKey(101), core.MovieKey(102)
	attempt := s.AdmitDownload(ctx, viewer, title, 10)
	if !attempt.Reserved {
		t.Fatalf("initial reservation = %+v", attempt)
	}
	binding := core.OfflineDownloadBinding{Release: "release", VersionID: "version", ETag: `"original"`}
	grant := func() {
		t.Helper()
		if decision, err := s.AdmitOfflineDownload(ctx, viewer, title, "receipt", binding, "", 20); err != nil || !decision.Allowed {
			t.Fatalf("grant = %+v, %v", decision, err)
		}
	}
	grant()
	s.ReleaseDownloadReservation(ctx, viewer, title, attempt.Booking)
	if decision := s.AdmitDownload(ctx, viewer, other, 10); decision.Allowed {
		t.Fatalf("canceling another protocol's attempt erased the grant: %+v", decision)
	}
	now = now.AddDate(0, 0, 1)
	grant()
	if got, err := s.OfflineDownloadReceipt(ctx, viewer, "receipt"); err != nil || got.Release != binding.Release || got.VersionID != binding.VersionID || got.ETag != binding.ETag || got.Day != "2026-11-25" {
		t.Fatalf("replayed binding = %+v, %v", got, err)
	}
	if decision := s.AdmitDownload(ctx, viewer, other, 10); !decision.Allowed {
		t.Fatalf("renewing the ticket consumed the next day's quota: %+v", decision)
	}
}

// An unpinned receipt whose release went bad moves to a replacement file. Its
// title stays charged once, against the usage row of the day it was admitted.
func TestOfflineDownloadRebindChargesOnce(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	s, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 25, 23, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	s.SetDownloadDefaults(func() core.DownloadAllowance {
		return core.DownloadAllowance{LimitUnit: "gb", LimitAmount: 1, LimitPeriod: "day"}
	})
	viewer := &core.User{ID: 2}
	title := core.MovieKey(101)
	usage := func(day string) (bytes, offline int64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT bytes, offline_bytes FROM safety_download_usage WHERE user_id=? AND day=? AND item_key=?`, viewer.ID, day, int64(title)).Scan(&bytes, &offline); err != nil {
			t.Fatalf("usage row %s: %v", day, err)
		}
		return bytes, offline
	}
	rows := func() int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM safety_download_usage WHERE user_id=?`, viewer.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	admit := func(receipt string, b core.OfflineDownloadBinding, expected string, size int64) (core.DownloadLimitDecision, error) {
		t.Helper()
		return s.AdmitOfflineDownload(ctx, viewer, title, receipt, b, expected, size)
	}
	receipt := func(name string) core.OfflineDownloadBinding {
		t.Helper()
		b, err := s.OfflineDownloadReceipt(ctx, viewer, name)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	first := core.OfflineDownloadBinding{Release: "r1", ETag: `"e1"`}
	if d, err := admit("receipt", first, "", 100); err != nil || !d.Allowed {
		t.Fatalf("first grant = %+v, %v", d, err)
	}
	old := receipt("receipt")
	if old.Day != "2026-11-25" || old.VersionID != "" || old.ETag != `"e1"` || old.PreviousRelease != "" {
		t.Fatalf("new receipt = %+v, want unpinned, dated by its UTC admission day and never rebound", old)
	}
	// A receipt rebinds once, so each case below uses its own receipt for
	// the title. Further receipts on the same day share the title's row.
	for _, name := range []string{"late", "larger"} {
		if d, err := admit(name, core.OfflineDownloadBinding{Release: name + "1", ETag: `"` + name + `1"`}, "", 100); err != nil || !d.Allowed {
			t.Fatalf("%s grant = %+v, %v", name, d, err)
		}
	}
	if b, o := usage("2026-11-25"); rows() != 1 || b != 100 || o != 100 {
		t.Fatalf("same-day receipts usage = %d/%d over %d rows, want one row of 100", b, o, rows())
	}

	// Same day: the replacement takes over the receipt without a new charge,
	// and the receipt records the release it replaced.
	second := old
	second.Release, second.ETag = "r2", `"e2"`
	if d, err := admit("receipt", second, `"e1"`, 100); err != nil || !d.Allowed {
		t.Fatalf("same-day rebind = %+v, %v", d, err)
	}
	want := second
	want.PreviousRelease = "r1"
	if got := receipt("receipt"); got != want {
		t.Fatalf("rebound receipt = %+v, want %+v", got, want)
	}
	if b, o := usage("2026-11-25"); rows() != 1 || b != 100 || o != 100 {
		t.Fatalf("same-day rebind usage = %d/%d over %d rows, want one row of 100", b, o, rows())
	}

	// A stale expected ETag and a replay of the replaced file both lose.
	stale := second
	stale.Release, stale.ETag = "r3", `"e3"`
	if _, err := admit("receipt", stale, `"e1"`, 100); !errors.Is(err, core.ErrSourceChanged) {
		t.Fatalf("stale rebind err = %v, want ErrSourceChanged", err)
	}
	if _, err := admit("receipt", first, "", 100); !errors.Is(err, core.ErrSourceChanged) {
		t.Fatalf("replay of the replaced file err = %v, want ErrSourceChanged", err)
	}

	// After UTC midnight a replacement no larger than the charge stays on
	// the row its receipt was charged on: the title is not charged again.
	now = time.Date(2026, 11, 26, 0, 30, 0, 0, time.UTC)
	late := receipt("late")
	third := late
	third.Release, third.ETag = "r3", `"e3"`
	if d, err := admit("late", third, late.ETag, 100); err != nil || !d.Allowed {
		t.Fatalf("next-day rebind = %+v, %v", d, err)
	}
	want = third
	want.PreviousRelease = late.Release
	if got := receipt("late"); got != want {
		t.Fatalf("next-day rebind receipt = %+v, want %+v", got, want)
	}
	if b, o := usage("2026-11-25"); rows() != 1 || b != 100 || o != 100 {
		t.Fatalf("next-day rebind usage = %d/%d over %d rows, want one row of 100", b, o, rows())
	}

	// Another receipt for the title makes today's row. A larger replacement
	// on yesterday's receipt is admitted in today's period, on that row, and
	// the receipt moves to it; yesterday's row keeps its charge.
	if d, err := admit("other", core.OfflineDownloadBinding{Release: "r9", ETag: `"e9"`}, "", 200); err != nil || !d.Allowed {
		t.Fatalf("next-day grant = %+v, %v", d, err)
	}
	larger := receipt("larger")
	fourth := larger
	fourth.Release, fourth.ETag, fourth.Day = "r4", `"e4"`, "2026-11-26"
	if d, err := admit("larger", fourth, larger.ETag, 300); err != nil || !d.Allowed {
		t.Fatalf("larger next-day rebind = %+v, %v", d, err)
	}
	want = fourth
	want.PreviousRelease = larger.Release
	if got := receipt("larger"); got != want {
		t.Fatalf("larger next-day rebind receipt = %+v, want %+v", got, want)
	}
	if b, o := usage("2026-11-25"); b != 100 || o != 100 {
		t.Fatalf("yesterday's row = %d/%d, want 100 kept", b, o)
	}
	if b, o := usage("2026-11-26"); rows() != 2 || b != 300 || o != 300 {
		t.Fatalf("today's row = %d/%d over %d rows, want both raised to 300 on the shared row", b, o, rows())
	}

	// A smaller replacement refunds nothing.
	other := receipt("other")
	fifth := other
	fifth.Release, fifth.ETag = "r5", `"e5"`
	if d, err := admit("other", fifth, other.ETag, 50); err != nil || !d.Allowed {
		t.Fatalf("smaller rebind = %+v, %v", d, err)
	}
	if b, o := usage("2026-11-26"); b != 300 || o != 300 {
		t.Fatalf("smaller rebind usage = %d/%d, want 300 kept", b, o)
	}

	// Growth past the current period's GB limit is refused and leaves the
	// receipt as it was.
	if d, err := admit("spare", core.OfflineDownloadBinding{Release: "s1", ETag: `"s1"`}, "", 100); err != nil || !d.Allowed {
		t.Fatalf("spare grant = %+v, %v", d, err)
	}
	spare := receipt("spare")
	over := spare
	over.Release, over.ETag = "r6", `"e6"`
	d, err := admit("spare", over, spare.ETag, 1<<30+200)
	if err != nil || d.Allowed || d.Unit != "gb" || !d.ResetAt.Equal(time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("over-cap rebind = %+v, %v", d, err)
	}
	if got := receipt("spare"); got != spare {
		t.Fatalf("refused rebind changed the receipt to %+v", got)
	}
	if b, _ := usage("2026-11-26"); b != 300 {
		t.Fatalf("refused rebind charged %d", b)
	}
}

// Growth on a receipt from an earlier period is admitted against the current
// period and recorded there, so it cannot spend a period's GB cap twice.
func TestOfflineDownloadRebindAcrossResetUsesCurrentPeriod(t *testing.T) {
	const mib = 1 << 20
	setup := func(t *testing.T, sizes ...int64) (func() string, func(string, core.OfflineDownloadBinding, string, int64) (core.DownloadLimitDecision, error), func(string) core.OfflineDownloadBinding) {
		t.Helper()
		ctx := context.Background()
		db := store.OpenTest(t)
		s, err := New(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 11, 25, 22, 0, 0, 0, time.UTC)
		s.now = func() time.Time { return now }
		s.SetDownloadDefaults(func() core.DownloadAllowance {
			return core.DownloadAllowance{LimitUnit: "gb", LimitAmount: 1, LimitPeriod: "day"}
		})
		viewer := &core.User{ID: 2}
		admit := func(receipt string, b core.OfflineDownloadBinding, expected string, size int64) (core.DownloadLimitDecision, error) {
			t.Helper()
			title := core.MovieKey(int64(100 + receipt[0]))
			return s.AdmitOfflineDownload(ctx, viewer, title, receipt, b, expected, size)
		}
		receipt := func(name string) core.OfflineDownloadBinding {
			t.Helper()
			b, err := s.OfflineDownloadReceipt(ctx, viewer, name)
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
		usage := func() string {
			t.Helper()
			rows, err := db.QueryContext(ctx, `SELECT day, item_key, bytes, offline_bytes FROM safety_download_usage WHERE user_id=? ORDER BY day, item_key`, viewer.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var out string
			for rows.Next() {
				var day string
				var item, bytes, offline int64
				if err := rows.Scan(&day, &item, &bytes, &offline); err != nil {
					t.Fatal(err)
				}
				out += fmt.Sprintf("%s/%d=%d/%d ", day, item, bytes, offline)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			return out
		}
		for n, size := range sizes {
			name := string(rune('a' + n))
			if d, err := admit(name, core.OfflineDownloadBinding{Release: name + "1", ETag: `"` + name + `1"`}, "", size); err != nil || !d.Allowed {
				t.Fatalf("grant %s = %+v, %v", name, d, err)
			}
		}
		now = time.Date(2026, 11, 26, 0, 30, 0, 0, time.UTC)
		return usage, admit, receipt
	}
	rebind := func(receipt core.OfflineDownloadBinding, release string) core.OfflineDownloadBinding {
		receipt.Release, receipt.ETag = release, `"`+release+`"`
		return receipt
	}
	refused := func(t *testing.T, d core.DownloadLimitDecision, err error) {
		t.Helper()
		if err != nil || d.Allowed || d.Unit != "gb" || !d.ResetAt.Equal(time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)) {
			t.Fatalf("decision = %+v, %v; want refused until the next UTC day", d, err)
		}
	}

	t.Run("growth spends today's cap", func(t *testing.T) {
		usage, admit, receipt := setup(t, 256*mib)
		old := receipt("a")
		next := rebind(old, "a2")
		if d, err := admit("a", next, old.ETag, 1<<30); err != nil || !d.Allowed {
			t.Fatalf("rebind = %+v, %v", d, err)
		}
		next.Day, next.PreviousRelease = "2026-11-26", old.Release
		if got := receipt("a"); got != next {
			t.Fatalf("receipt = %+v, want %+v", got, next)
		}
		if got, want := usage(), fmt.Sprintf("2026-11-25/%d=%d/%d 2026-11-26/%d=%d/%d ", int64(core.MovieKey(197)), 256*mib, 256*mib, int64(core.MovieKey(197)), 1<<30, 1<<30); got != want {
			t.Fatalf("usage = %s, want %s", got, want)
		}
		before := usage()
		d, err := admit("d", core.OfflineDownloadBinding{Release: "d1", ETag: `"d1"`}, "", 1<<30)
		refused(t, d, err)
		if got := usage(); got != before {
			t.Fatalf("refused grant changed usage to %s", got)
		}
	})

	t.Run("replacement larger than the cap", func(t *testing.T) {
		usage, admit, receipt := setup(t, 100)
		old, before := receipt("a"), usage()
		d, err := admit("a", rebind(old, "a2"), old.ETag, 1<<30+50)
		refused(t, d, err)
		if got := receipt("a"); got != old {
			t.Fatalf("refused rebind changed the receipt to %+v", got)
		}
		if got := usage(); got != before {
			t.Fatalf("refused rebind changed usage from %s to %s", before, got)
		}
	})

	t.Run("earlier receipts share today's cap", func(t *testing.T) {
		usage, admit, receipt := setup(t, 100, 100)
		a, b := receipt("a"), receipt("b")
		if d, err := admit("a", rebind(a, "a2"), a.ETag, 1<<30); err != nil || !d.Allowed {
			t.Fatalf("first rebind = %+v, %v", d, err)
		}
		before := usage()
		d, err := admit("b", rebind(b, "b2"), b.ETag, 1<<30)
		refused(t, d, err)
		if got := receipt("b"); got != b {
			t.Fatalf("refused rebind changed the receipt to %+v", got)
		}
		if got := usage(); got != before {
			t.Fatalf("refused rebind changed usage from %s to %s", before, got)
		}
	})
}

// A replacement whose reported length would overflow the same-period GB sum is
// refused like any other growth past the cap.
func TestOfflineDownloadRebindRefusesOversizedGrowth(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	s, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) }
	s.SetDownloadDefaults(func() core.DownloadAllowance {
		return core.DownloadAllowance{LimitUnit: "gb", LimitAmount: 1, LimitPeriod: "day"}
	})
	viewer := &core.User{ID: 2}
	title := core.MovieKey(101)
	if d, err := s.AdmitOfflineDownload(ctx, viewer, core.MovieKey(102), "other", core.OfflineDownloadBinding{Release: "o1", ETag: `"o1"`}, "", 200); err != nil || !d.Allowed {
		t.Fatalf("other grant = %+v, %v", d, err)
	}
	if d, err := s.AdmitOfflineDownload(ctx, viewer, title, "receipt", core.OfflineDownloadBinding{Release: "r1", ETag: `"e1"`}, "", 100); err != nil || !d.Allowed {
		t.Fatalf("first grant = %+v, %v", d, err)
	}
	old, err := s.OfflineDownloadReceipt(ctx, viewer, "receipt")
	if err != nil {
		t.Fatal(err)
	}
	usage := func() string {
		t.Helper()
		var n int
		var bytes, offline int64
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(bytes),0), COALESCE(SUM(offline_bytes),0) FROM safety_download_usage WHERE user_id=?`, viewer.ID).Scan(&n, &bytes, &offline); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%d rows %d/%d", n, bytes, offline)
	}
	before := usage()
	next := old
	next.Release, next.ETag = "r2", `"e2"`
	d, err := s.AdmitOfflineDownload(ctx, viewer, title, "receipt", next, old.ETag, math.MaxInt64)
	if err != nil || d.Allowed || d.Unit != "gb" {
		t.Fatalf("oversized rebind = %+v, %v; want refused", d, err)
	}
	if got, err := s.OfflineDownloadReceipt(ctx, viewer, "receipt"); err != nil || got != old {
		t.Fatalf("refused rebind changed the receipt to %+v, %v", got, err)
	}
	if got := usage(); got != before {
		t.Fatalf("refused rebind changed usage from %s to %s", before, got)
	}
}

// Two retries of one receipt that both found its release bad: the first
// rebinds, the second is idempotent when it opened the same replacement and
// loses otherwise. Only the first reconciles usage.
func TestOfflineDownloadCompetingRebinds(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	s, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) }
	viewer := &core.User{ID: 2}
	title := core.MovieKey(101)
	if d, err := s.AdmitOfflineDownload(ctx, viewer, title, "receipt", core.OfflineDownloadBinding{Release: "r1", ETag: `"e1"`}, "", 100); err != nil || !d.Allowed {
		t.Fatalf("first grant = %+v, %v", d, err)
	}
	old, err := s.OfflineDownloadReceipt(ctx, viewer, "receipt")
	if err != nil {
		t.Fatal(err)
	}
	winner, loser := old, old
	winner.Release, winner.ETag = "r2", `"e2"`
	loser.Release, loser.ETag = "r3", `"e3"`
	if d, err := s.AdmitOfflineDownload(ctx, viewer, title, "receipt", winner, `"e1"`, 150); err != nil || !d.Allowed {
		t.Fatalf("winner = %+v, %v", d, err)
	}
	if _, err := s.AdmitOfflineDownload(ctx, viewer, title, "receipt", loser, `"e1"`, 150); !errors.Is(err, core.ErrSourceChanged) {
		t.Fatalf("loser err = %v, want ErrSourceChanged", err)
	}
	if d, err := s.AdmitOfflineDownload(ctx, viewer, title, "receipt", winner, `"e1"`, 150); err != nil || !d.Allowed {
		t.Fatalf("same replacement = %+v, %v", d, err)
	}
	var n int
	var bytes int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(bytes),0) FROM safety_download_usage WHERE user_id=?`, viewer.ID).Scan(&n, &bytes); err != nil || n != 1 || bytes != 150 {
		t.Fatalf("usage = %d rows, %d bytes, %v; want one row of 150", n, bytes, err)
	}
	want := winner
	want.PreviousRelease = "r1"
	if got, err := s.OfflineDownloadReceipt(ctx, viewer, "receipt"); err != nil || got != want {
		t.Fatalf("receipt = %+v, %v; want %+v", got, err, want)
	}
}

// A pinned receipt and one admitted before receipts carried their day keep
// exact replay only.
func TestOfflineDownloadRebindNeedsUnpinnedDatedReceipt(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	s, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	viewer := &core.User{ID: 2}
	title := core.MovieKey(101)
	if _, err := s.AdmitOfflineDownload(ctx, viewer, title, "pinned", core.OfflineDownloadBinding{Release: "r1", VersionID: "v1", ETag: `"e1"`}, "", 100); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO safety_offline_download_grants(user_id,receipt,release_id,version_id,etag) VALUES(?,?,?,?,?)`, viewer.ID, "legacy", "r1", "", `"e1"`); err != nil {
		t.Fatal(err)
	}
	for _, receipt := range []string{"pinned", "legacy"} {
		old, err := s.OfflineDownloadReceipt(ctx, viewer, receipt)
		if err != nil {
			t.Fatal(err)
		}
		next := old
		next.Release, next.ETag = "r2", `"e2"`
		if _, err := s.AdmitOfflineDownload(ctx, viewer, title, receipt, next, `"e1"`, 100); !errors.Is(err, core.ErrSourceChanged) {
			t.Fatalf("%s rebind err = %v, want ErrSourceChanged", receipt, err)
		}
		if d, err := s.AdmitOfflineDownload(ctx, viewer, title, receipt, old, "", 100); err != nil || !d.Allowed {
			t.Fatalf("%s replay = %+v, %v", receipt, d, err)
		}
	}
}

// A receipt rebinds once. The replaced release stays on it, also when the
// rebind moved it to a later quota period, and a second rebind loses without
// touching usage. A replay of the current file still succeeds.
func TestOfflineDownloadRebindsOnce(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	s, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 25, 22, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	s.SetDownloadDefaults(func() core.DownloadAllowance {
		return core.DownloadAllowance{LimitUnit: "gb", LimitAmount: 1, LimitPeriod: "day"}
	})
	viewer := &core.User{ID: 2}
	title := core.MovieKey(101)
	usage := func() string {
		t.Helper()
		var n int
		var bytes, offline int64
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(bytes),0), COALESCE(SUM(offline_bytes),0) FROM safety_download_usage WHERE user_id=?`, viewer.ID).Scan(&n, &bytes, &offline); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%d rows %d/%d", n, bytes, offline)
	}
	receipt := func() core.OfflineDownloadBinding {
		t.Helper()
		b, err := s.OfflineDownloadReceipt(ctx, viewer, "receipt")
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if d, err := s.AdmitOfflineDownload(ctx, viewer, title, "receipt", core.OfflineDownloadBinding{Release: "r1", ETag: `"e1"`}, "", 100); err != nil || !d.Allowed {
		t.Fatalf("first grant = %+v, %v", d, err)
	}
	// The rebind lands after UTC midnight and grows, so it moves to today.
	now = time.Date(2026, 11, 26, 0, 30, 0, 0, time.UTC)
	old := receipt()
	next := old
	next.Release, next.ETag = "r2", `"e2"`
	if d, err := s.AdmitOfflineDownload(ctx, viewer, title, "receipt", next, old.ETag, 200); err != nil || !d.Allowed {
		t.Fatalf("rebind = %+v, %v", d, err)
	}
	rebound, before := receipt(), usage()
	for _, at := range []time.Time{now, time.Date(2026, 11, 27, 1, 0, 0, 0, time.UTC)} {
		now = at
		again := rebound
		again.Release, again.ETag = "r3", `"e3"`
		if _, err := s.AdmitOfflineDownload(ctx, viewer, title, "receipt", again, rebound.ETag, 300); !errors.Is(err, core.ErrSourceChanged) {
			t.Fatalf("second rebind at %s err = %v, want ErrSourceChanged", at, err)
		}
		if got := receipt(); got != rebound {
			t.Fatalf("second rebind at %s changed the receipt to %+v", at, got)
		}
		if got := usage(); got != before {
			t.Fatalf("second rebind at %s changed usage from %s to %s", at, before, got)
		}
	}
	if want := (core.OfflineDownloadBinding{Release: "r2", ETag: `"e2"`, Day: "2026-11-26", PreviousRelease: "r1"}); rebound != want {
		t.Fatalf("rebound receipt = %+v, want %+v", rebound, want)
	}
	// A replay of the current file, with or without its history read back.
	replay := rebound
	replay.PreviousRelease = ""
	for _, b := range []core.OfflineDownloadBinding{rebound, replay} {
		if d, err := s.AdmitOfflineDownload(ctx, viewer, title, "receipt", b, "", 200); err != nil || !d.Allowed {
			t.Fatalf("replay %+v = %+v, %v", b, d, err)
		}
	}
	if got := usage(); got != before {
		t.Fatalf("replay changed usage from %s to %s", before, got)
	}
}

// A receipt records that it answered with its release's own handle, from the
// admission or a later replay, and keeps that through its rebind: replays
// after the rebind answer for the replacement and change nothing.
func TestOfflineDownloadRecordsTheIssuedHandle(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	s, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) }
	viewer := &core.User{ID: 2}
	title := core.MovieKey(101)
	admit := func(receipt string, b core.OfflineDownloadBinding, expected string) core.OfflineDownloadBinding {
		t.Helper()
		if d, err := s.AdmitOfflineDownload(ctx, viewer, title, receipt, b, expected, 100); err != nil || !d.Allowed {
			t.Fatalf("%s admit %+v = %+v, %v", receipt, b, d, err)
		}
		got, err := s.OfflineDownloadReceipt(ctx, viewer, receipt)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	for _, tc := range []struct {
		name                     string
		first, replay, afterward bool
	}{
		{"issued by the admission", true, false, true},
		{"issued by a replay", false, true, true},
		{"never issued", false, false, false},
	} {
		got := admit(tc.name, core.OfflineDownloadBinding{Release: "r1", ETag: `"e1"`, HandleIssued: tc.first}, "")
		replay := got
		replay.HandleIssued = tc.replay
		got = admit(tc.name, replay, "")
		if got.HandleIssued != tc.afterward {
			t.Fatalf("%s: receipt before the rebind = %+v", tc.name, got)
		}
		next := got
		next.Release, next.ETag, next.HandleIssued = "r2", `"e2"`, !tc.afterward
		got = admit(tc.name, next, `"e1"`)
		if got.PreviousRelease != "r1" || got.HandleIssued != tc.afterward {
			t.Fatalf("%s: rebound receipt = %+v", tc.name, got)
		}
		replay = got
		replay.HandleIssued = true
		if got = admit(tc.name, replay, ""); got.HandleIssued != tc.afterward {
			t.Fatalf("%s: receipt after a replay of the replacement = %+v", tc.name, got)
		}
	}
}

// A rebind whose receipt update matches no row rolls the usage it raised
// back. A trigger makes the update a no-op on SQLite.
func TestOfflineDownloadRebindMissRollsBackUsage(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("the no-op update uses a SQLite trigger")
	}
	s, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) }
	s.SetDownloadDefaults(func() core.DownloadAllowance {
		return core.DownloadAllowance{LimitUnit: "gb", LimitAmount: 1, LimitPeriod: "day"}
	})
	viewer := &core.User{ID: 2}
	title := core.MovieKey(101)
	if d, err := s.AdmitOfflineDownload(ctx, viewer, title, "receipt", core.OfflineDownloadBinding{Release: "r1", ETag: `"e1"`}, "", 100); err != nil || !d.Allowed {
		t.Fatalf("first grant = %+v, %v", d, err)
	}
	old, err := s.OfflineDownloadReceipt(ctx, viewer, "receipt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER skip_grant_update BEFORE UPDATE ON safety_offline_download_grants BEGIN SELECT RAISE(IGNORE); END`); err != nil {
		t.Fatal(err)
	}
	next := old
	next.Release, next.ETag = "r2", `"e2"`
	if _, err := s.AdmitOfflineDownload(ctx, viewer, title, "receipt", next, old.ETag, 150); !errors.Is(err, core.ErrSourceChanged) {
		t.Fatalf("missed rebind err = %v, want ErrSourceChanged", err)
	}
	var bytes, offline int64
	if err := db.QueryRowContext(ctx, `SELECT bytes, offline_bytes FROM safety_download_usage WHERE user_id=? AND item_key=?`, viewer.ID, int64(title)).Scan(&bytes, &offline); err != nil || bytes != 100 || offline != 100 {
		t.Fatalf("usage = %d/%d, %v; want 100/100 rolled back", bytes, offline, err)
	}
	if got, err := s.OfflineDownloadReceipt(ctx, viewer, "receipt"); err != nil || got != old {
		t.Fatalf("receipt = %+v, %v; want %+v", got, err, old)
	}
}

// Receipts stored before safety/6 have no rebind history. A dated Auto
// receipt can still rebind once after the upgrade; an undated or pinned one
// keeps exact replay only.
func TestOfflineDownloadReceiptHistoryUpgrade(t *testing.T) {
	release5 := map[string]int{"safety": 5}
	legacy := func(t *testing.T, db *sql.DB) {
		t.Helper()
		for _, row := range [][]any{
			{"auto", "r1", "", `"e1"`, "2026-11-25"},
			{"undated", "r1", "", `"e1"`, ""},
			{"pinned", "r1", "v1", `"e1"`, "2026-11-25"},
		} {
			if _, err := db.Exec(`INSERT INTO safety_offline_download_grants(user_id,receipt,release_id,version_id,etag,day) VALUES(2,?,?,?,?,?)`, row...); err != nil {
				t.Fatal(err)
			}
		}
	}
	check := func(t *testing.T, db *sql.DB) {
		t.Helper()
		ctx := context.Background()
		s, err := New(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		s.now = func() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) }
		viewer := &core.User{ID: 2}
		title := core.MovieKey(101)
		for _, name := range []string{"auto", "undated", "pinned"} {
			old, err := s.OfflineDownloadReceipt(ctx, viewer, name)
			if err != nil || old.ETag != `"e1"` || old.PreviousRelease != "" || old.HandleIssued {
				t.Fatalf("%s receipt after upgrade = %+v, %v", name, old, err)
			}
			next := old
			next.Release, next.ETag = "r2", `"e2"`
			_, err = s.AdmitOfflineDownload(ctx, viewer, title, name, next, old.ETag, 100)
			if name != "auto" {
				if !errors.Is(err, core.ErrSourceChanged) {
					t.Fatalf("%s rebind err = %v, want ErrSourceChanged", name, err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("legacy auto rebind err = %v", err)
			}
			rebound, err := s.OfflineDownloadReceipt(ctx, viewer, name)
			if err != nil || rebound.Release != "r2" || rebound.PreviousRelease != "r1" {
				t.Fatalf("legacy auto receipt after its rebind = %+v, %v", rebound, err)
			}
			again := rebound
			again.Release, again.ETag = "r3", `"e3"`
			if _, err := s.AdmitOfflineDownload(ctx, viewer, title, name, again, rebound.ETag, 100); !errors.Is(err, core.ErrSourceChanged) {
				t.Fatalf("legacy auto second rebind err = %v, want ErrSourceChanged", err)
			}
		}
	}
	t.Run("sqlite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "ether.db")
		old, err := store.OpenPath(store.WithMigrationCeiling(context.Background(), release5), path)
		if err != nil {
			t.Fatal(err)
		}
		legacy(t, old)
		old.Close()
		db, err := store.OpenPath(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		check(t, db)
	})
	t.Run("postgres", func(t *testing.T) {
		url := os.Getenv(store.TestPostgresEnv)
		if url == "" {
			t.Skip(store.TestPostgresEnv + " not set")
		}
		db, err := store.OpenTestPostgres(store.WithMigrationCeiling(context.Background(), release5), url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		legacy(t, db)
		if err := store.Migrate(context.Background(), db); err != nil {
			t.Fatal("upgrade:", err)
		}
		check(t, db)
	})
}
