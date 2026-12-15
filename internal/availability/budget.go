package availability

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// Background release discovery polls feeds and matches them locally. Daily
// allowances reserve space for scheduled head polls and for playback.
// requestKind is what a background indexer request is for.
type requestKind int

const (
	headPoll      requestKind = iota // a feed's scheduled first page
	feedPage                         // a further page closing a gap, or catch-up
	titleSearch                      // a targeted search for one title
	verifyCheck                      // optional source verification
	channelSearch                    // explicit active-channel demand
)

// indexerBucket is the availability_budget resource for one indexer.
func indexerBucket(id string) string { return "indexer:" + id }

func feedPagesBucket(id string) string { return "indexer-feed-pages:" + id }

func (s *Service) budgetContext(ctx context.Context, kind requestKind) context.Context {
	cfg := s.cfg().Availability
	feed := kind != verifyCheck
	// Feed polls are re-tagged as feed by the indexer manager.
	ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposeAvailability)
	if (kind == verifyCheck && s.checksEnabled(cfg)) || (kind == channelSearch && cfg.Verify) {
		ctx = core.WithSpeculativeGrabs(ctx)
	}
	ctx = core.WithForegroundReserve(ctx, cfg.ReservePercent)
	// A single verification may need the indexer's alternate download path.
	// Pace the first grab in that attempt and count every fallback toward
	// the same daily ceiling.
	var grabMu sync.Mutex
	grabAdmitted := false
	return core.WithQuotaBudget(ctx, func(ctx context.Context, resource, source string, n int64) (err error) {
		if n < 0 {
			s.settle(ctx, resource, -n)
			return nil
		}
		live := s.cfg().Availability
		if s.d.Active != nil && s.d.Active() && !feed {
			return context.Canceled
		}
		if (feed && kind != channelSearch && !live.Monitor) || (!feed && !s.checksEnabled(live)) {
			return context.Canceled
		}
		switch resource {
		case "bytes":
			return s.spendBytes(ctx, n, live.CheckBytes)
		case "grab":
			if kind != verifyCheck {
				return s.spendUnused(ctx, "grabs", n, int64(live.Grabs))
			}
			grabMu.Lock()
			defer grabMu.Unlock()
			if grabAdmitted {
				return s.spendUnused(ctx, "grabs", n, int64(live.Grabs))
			}
			_, err := s.spendPaced(ctx, "grabs", n, int64(live.Grabs))
			grabAdmitted = err == nil
			return err
		case "debrid":
			if !live.Debrid {
				return core.ErrBudgetExhausted
			}
		}
		budgets := s.budgets()
		sources := s.d.Feeds.FeedSources()
		receipt := core.BackgroundReceiptFrom(ctx)
		if f, ok := sourceByID(sources, source); ok && resource == "hit" {
			// Stage hand-backs locally until every allowance and the pacing
			// slot admit the request. Plain spends also need rollback.
			var pending core.BackgroundReceipt
			defer func() {
				for _, undo := range pending.TakeUnused() {
					if err != nil {
						undo()
					} else {
						receipt.OnUnused(undo)
					}
				}
			}()
			if f.UnlimitedDailyLimit {
				if kind == verifyCheck || live.CustomBudgets() {
					if err := s.spendTotal(ctx, &pending, kind, budgets, sources, n); err != nil {
						return err
					}
				}
				return s.paceOrRefund(ctx, f.ID)
			}
			limit := int64(budgets.IndexerAllowance(f.DailyLimit))
			var headRoom int64
			if kind != headPoll {
				var err error
				headRoom, err = s.headPollsLeft(ctx, budgets, []core.ReleaseFeed{f})
				if err != nil {
					return err
				}
			}
			if err := s.chargeRequest(ctx, &pending, indexerBucket(f.ID), n, max(0, limit-headRoom)); err != nil {
				return err
			}
			if f.DailyFeedLimit > 0 && core.IndexerPurpose(ctx) == core.IndexerPurposeFeed {
				if err := s.chargeRequest(ctx, &pending, feedPagesBucket(f.ID), n, max(0, int64(f.DailyFeedLimit)-headRoom)); err != nil {
					return err
				}
			}
			if err := s.spendTotal(ctx, &pending, kind, budgets, sources, n); err != nil {
				return err
			}
			return s.paceOrRefund(ctx, f.ID)
		}
		return s.spendTotal(ctx, receipt, kind, budgets, sources, n)
	})
}

// spendTotal admits n requests against the owner's daily total.
func (s *Service) spendTotal(ctx context.Context, receipt *core.BackgroundReceipt, kind requestKind, budgets config.Availability, sources []core.ReleaseFeed, n int64) error {
	if kind == verifyCheck {
		return s.chargeRequest(ctx, receipt, "checkRequests", n, int64(budgets.CheckRequests))
	}
	limit := int64(budgets.FeedRequests)
	if kind != headPoll {
		var feeds []core.ReleaseFeed
		for _, f := range sources {
			if f.Supported && selected(budgets.IndexerIDs, f.ID) && (!f.UnlimitedDailyLimit || budgets.CustomBudgets()) {
				feeds = append(feeds, f)
			}
		}
		left, err := s.headPollsLeft(ctx, budgets, feeds)
		if err != nil {
			return err
		}
		limit -= left
	}
	return s.chargeRequest(ctx, receipt, "feedRequests", n, max(0, limit))
}

// headPollsLeft counts the head polls still scheduled today (UTC) for the
// feeds among sources: what the rest of today's allowance must keep back.
func (s *Service) headPollsLeft(ctx context.Context, budgets config.Availability, sources []core.ReleaseFeed) (int64, error) {
	now := s.now().UTC()
	midnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
	var left int64
	for _, f := range sources {
		if !f.Supported || !selected(budgets.IndexerIDs, f.ID) {
			continue
		}
		st, err := s.feedState(ctx, f)
		if err != nil {
			return 0, err
		}
		at := st.polled
		interval := headPollInterval(f, budgets, st, now)
		next := time.Unix(at, 0).Add(interval)
		if at == 0 || next.Before(now) {
			next = now
		}
		if next.Before(midnight) {
			left += int64((midnight.Sub(next)-1)/interval) + 1
		}
	}
	return left, nil
}

// pollInterval is how often a feed's head is read: the owner's interval,
// stretched so head polls take at most half of the indexer's allowance.
func pollInterval(f core.ReleaseFeed, budgets config.Availability) time.Duration {
	interval := time.Duration(max(5, budgets.PollMinutes)) * time.Minute
	if f.UnlimitedDailyLimit {
		return interval
	}
	polls := budgets.IndexerAllowance(f.DailyLimit) / 2
	if f.DailyFeedLimit > 0 {
		// Head polls use at most half the feed quota, leaving pages for
		// a gap after downtime or a quota pause.
		polls = min(f.DailyFeedLimit/2, polls)
	}
	if polls > 0 {
		interval = max(interval, (24*time.Hour+time.Duration(polls)-1)/time.Duration(polls))
	} else {
		interval = max(interval, 24*time.Hour)
	}
	return interval
}

func headPollInterval(f core.ReleaseFeed, budgets config.Availability, st feedState, now time.Time) time.Duration {
	interval := pollInterval(f, budgets)
	if f.DailyFeedLimit > 0 && (st.lastNew == 0 || now.Sub(time.Unix(st.lastNew, 0)) >= 2*time.Hour) {
		interval = max(interval, time.Hour)
	}
	return interval
}

func sourceByID(sources []core.ReleaseFeed, id string) (core.ReleaseFeed, bool) {
	if id == "" {
		return core.ReleaseFeed{}, false
	}
	for _, f := range sources {
		if f.ID == id {
			return f, true
		}
	}
	return core.ReleaseFeed{}, false
}

// pageRoom reports whether f may spend on a gap page now: its own
// allowance and the owner's total both have room beyond today's remaining
// head polls. A gap waits for the next head poll otherwise, instead of
// asking for a denial every minute.
func (s *Service) pageRoom(ctx context.Context, f core.ReleaseFeed, budgets config.Availability) (bool, error) {
	if f.UnlimitedDailyLimit {
		if !budgets.CustomBudgets() {
			return true, nil
		}
	} else {
		own, err := s.headPollsLeft(ctx, budgets, []core.ReleaseFeed{f})
		if err != nil {
			return false, err
		}
		if s.used(ctx, indexerBucket(f.ID))+own >= int64(budgets.IndexerAllowance(f.DailyLimit)) {
			return false, nil
		}
		if f.DailyFeedLimit > 0 && s.used(ctx, feedPagesBucket(f.ID))+own >= int64(f.DailyFeedLimit) {
			return false, nil
		}
	}
	var feeds []core.ReleaseFeed
	for _, src := range s.d.Feeds.FeedSources() {
		if !src.UnlimitedDailyLimit || budgets.CustomBudgets() {
			feeds = append(feeds, src)
		}
	}
	all, err := s.headPollsLeft(ctx, budgets, feeds)
	if err != nil {
		return false, err
	}
	return s.used(ctx, "feedRequests")+all < int64(budgets.FeedRequests), nil
}

// spendPaced admits the first operation immediately, then spaces subsequent
// operations by their share of a day. Unused slots do not accumulate. The
// shared budget row keeps the spacing across restarts, leaders and midnight.
// It reports the day row it charged.
func (s *Service) spendPaced(ctx context.Context, resource string, n, limit int64) (day string, err error) {
	if n <= 0 {
		return "", nil
	}
	if n > limit {
		return "", core.ErrBudgetExhausted
	}
	now := s.now().UTC()
	const secondsPerDay = int64(24 * time.Hour / time.Second)
	interval := (secondsPerDay-1)/limit + 1
	cutoff := now.Unix() - interval
	res, err := s.db.ExecContext(ctx, `INSERT INTO availability_budget(day,resource,used,ceiling,last_spent)
 SELECT ?,?,?,?,? WHERE NOT EXISTS (
 SELECT 1 FROM availability_budget WHERE day=? AND resource=? AND last_spent>?)
 ON CONFLICT(day,resource) DO UPDATE SET used=availability_budget.used+excluded.used,
 ceiling=CASE WHEN availability_budget.ceiling>=excluded.ceiling THEN availability_budget.ceiling ELSE excluded.ceiling END,
 last_spent=excluded.last_spent
 WHERE availability_budget.used<=? AND availability_budget.last_spent<=?`,
		now.Format("2006-01-02"), resource, n, limit, now.Unix(),
		now.AddDate(0, 0, -1).Format("2006-01-02"), resource, cutoff, limit-n, cutoff)
	if err != nil {
		return "", err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return "", err
	}
	if count == 0 {
		return "", core.ErrBudgetExhausted
	}
	day = now.Format("2006-01-02")
	// A whole-request reservation never sent gets the unit back; the
	// spacing stamp stays.
	s.noteUnused(ctx, day, resource, n)
	return day, nil
}

// used is today's count for an allowance.
func (s *Service) used(ctx context.Context, kind string) int64 {
	var n int64
	_ = s.db.QueryRowContext(ctx, `SELECT used FROM availability_budget WHERE day=? AND resource=?`, s.now().UTC().Format("2006-01-02"), kind).Scan(&n)
	return n
}

// pace waits until the indexer's next background slot (Deps.Pace apart).
func (s *Service) pace(ctx context.Context, id string) error {
	if s.d.Pace <= 0 || ctx.Err() != nil {
		return ctx.Err()
	}
	s.paceMu.Lock()
	if s.paced == nil {
		s.paced = map[string]time.Time{}
	}
	now := time.Now()
	previous := s.paced[id]
	at := previous
	if at.Before(now) {
		at = now
	}
	tail := at.Add(s.d.Pace)
	s.paced[id] = tail
	s.paceMu.Unlock()
	if wait := at.Sub(now); wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-ctx.Done():
		case <-t.C:
		}
	}
	if err := ctx.Err(); err != nil {
		s.paceMu.Lock()
		// Later reservations own their original slots.
		if s.paced[id] == tail {
			if previous.IsZero() {
				delete(s.paced, id)
			} else {
				s.paced[id] = previous
			}
		}
		s.paceMu.Unlock()
		return err
	}
	return nil
}

// paceOrRefund is pace for an admitted request: if the wait is cancelled
// the request is never sent, so what its reservation charged goes back.
func (s *Service) paceOrRefund(ctx context.Context, id string) error {
	if err := s.pace(ctx, id); err != nil {
		for _, undo := range core.BackgroundReceiptFrom(ctx).TakeUnused() {
			undo()
		}
		return err
	}
	return nil
}

// spendBytes charges n bytes and notes the charge on the reservation's
// receipt (core.ReserveBackground), so settle returns unused bytes to the
// day they were charged on.
func (s *Service) spendBytes(ctx context.Context, n, limit int64) error {
	day, err := s.spendDay(ctx, "bytes", n, limit)
	if err == nil {
		core.BackgroundReceiptFrom(ctx).Charged(day, "bytes", n)
	}
	return err
}

// settle returns unused units to the day they were charged. A legacy
// byte settlement without a receipt uses the current day.
func (s *Service) settle(ctx context.Context, resource string, n int64) {
	receipt := core.BackgroundReceiptFrom(ctx)
	if resource != "bytes" {
		for _, undo := range receipt.TakeUnused() {
			undo()
		}
		return
	}
	if receipt == nil {
		s.refund(ctx, "bytes", n)
		return
	}
	if day, units, ok := receipt.Refund("bytes", n); ok {
		s.refundDay(ctx, day, "bytes", units)
	}
}

func (s *Service) spendUnused(ctx context.Context, kind string, n, limit int64) error {
	return s.chargeRequest(ctx, core.BackgroundReceiptFrom(ctx), kind, n, limit)
}

// chargeRequest records how to undo a successful whole-request charge.
func (s *Service) chargeRequest(ctx context.Context, receipt *core.BackgroundReceipt, kind string, n, limit int64) error {
	day, err := s.spendDay(ctx, kind, n, limit)
	if err == nil && day != "" {
		receipt.OnUnused(func() { s.refundDay(ctx, day, kind, n) })
	}
	return err
}

func (s *Service) noteUnused(ctx context.Context, day, kind string, n int64) {
	core.BackgroundReceiptFrom(ctx).OnUnused(func() { s.refundDay(ctx, day, kind, n) })
}

// refund returns n admitted requests that were not made after all.
func (s *Service) refund(ctx context.Context, kind string, n int64) {
	s.refundDay(ctx, s.now().UTC().Format("2006-01-02"), kind, n)
}

// refundDay returns n units to kind's row for day, never below zero. It runs
// even after ctx is cancelled so rollback refunds are not dropped.
func (s *Service) refundDay(ctx context.Context, day, kind string, n int64) {
	if day == "" || n <= 0 {
		return
	}
	if _, err := s.db.ExecContext(context.WithoutCancel(ctx), `UPDATE availability_budget SET used=CASE WHEN used>? THEN used-? ELSE 0 END WHERE day=? AND resource=?`, n, n, day, kind); err != nil {
		s.log.Debug("availability: refund allowance", "resource", kind, "err", err)
	}
}

// ChannelCheckContext admits demand-driven channel checks through the same
// per-indexer allowances and reserved foreground capacity as feed polling.
func (s *Service) ChannelCheckContext(ctx context.Context) context.Context {
	return s.budgetContext(ctx, channelSearch)
}

// PluginUsenetCheckBucket returns the availability_budget resource name for
// one plugin's daily background Usenet check allowance.
func PluginUsenetCheckBucket(pluginID string) string {
	return "plugin_usenet_checks:" + strings.TrimSpace(pluginID)
}

// NextBudgetReset returns the next UTC midnight when daily availability
// allowances reset.
func (s *Service) NextBudgetReset() time.Time {
	now := time.Now().UTC()
	if s != nil {
		now = s.now().UTC()
	}
	return time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
}

// AdmitPluginUsenetCheck reserves one background Usenet candidate check for
// pluginID against config.Availability.PluginUsenetChecks in availability_budget
// and returns a background-budgeted context, an idempotent refund callback,
// and the next UTC midnight reset time. Returns core.ErrBudgetExhausted when
// the plugin's daily allowance is exhausted or set to 0.
func (s *Service) AdmitPluginUsenetCheck(ctx context.Context, pluginID string) (outCtx context.Context, refund func(), resetAt time.Time, err error) {
	resetAt = s.NextBudgetReset()
	if s == nil || s.db == nil {
		return ctx, func() {}, resetAt, nil
	}
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		return nil, nil, resetAt, core.ErrBudgetExhausted
	}
	cfg := s.cfg().Availability
	limit := int64(cfg.PluginUsenetChecks)
	if limit <= 0 {
		return nil, nil, resetAt, core.ErrBudgetExhausted
	}
	bucket := PluginUsenetCheckBucket(pluginID)
	day, err := s.spendDay(ctx, bucket, 1, limit)
	if err != nil {
		return nil, nil, resetAt, err
	}
	var refunded atomic.Bool
	refundFn := func() {
		if refunded.CompareAndSwap(false, true) {
			s.refundDay(context.Background(), day, bucket, 1)
		}
	}
	// Run plugin background NZB fetches and NNTP article checks at background
	// priority while preserving Ether's foreground indexer reserve and daily
	// verification byte ceiling. Plugin background checks are explicitly opted
	// into via manifest permission and PluginUsenetChecks, so they do not
	// require availability.Verify (which governs Ether's own title checks).
	outCtx = core.WithSpeculativeGrabs(core.WithIndexerPurpose(ctx, core.IndexerPurposeAvailability))
	outCtx = core.WithForegroundReserve(outCtx, cfg.ReservePercent)
	outCtx = core.WithBackgroundBudget(outCtx, func(ctx context.Context, resource, _ string, n int64) error {
		if n < 0 {
			s.settle(ctx, resource, -n)
			return nil
		}
		live := s.cfg().Availability
		if resource == "bytes" && live.CheckBytes > 0 {
			return s.spendBytes(ctx, n, live.CheckBytes)
		}
		return nil
	})
	return outCtx, refundFn, resetAt, nil
}
