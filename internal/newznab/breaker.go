package newznab

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// An indexer that stops answering (hung, down, behind a challenge it cannot
// pass) used to cost every search its full request timeout, once per query.
// The breaker skips it after a few consecutive transport failures, then lets
// one probe request through when the pause ends: failure doubles the pause,
// while success ramps concurrency gradually (1 -> 2 -> 4 -> full) and steps
// trip back-off down across tiers before closing completely. Requests to
// Newznab/Torznab indexers also time out adaptively, at a margin over the
// indexer's own recent p95.
const (
	breakerThreshold           = 3
	backgroundBreakerThreshold = 5
	breakerBasePause           = 2 * time.Minute
	breakerMaxPause            = 30 * time.Minute

	breakerRampStart = 2
	breakerRampMax   = 4

	latencySamples        = 64
	minLatencySamples     = 10
	adaptiveFloor         = 10 * time.Second
	prowlarrAdaptiveFloor = 30 * time.Second
)

// ErrIndexerPaused reports a search skipped because the indexer failed
// repeatedly. It is transient: the indexer is tried again after the pause.
var ErrIndexerPaused = fmt.Errorf("indexer paused after repeated failures: %w", core.ErrSourceUnavailable)

type breakerTicket struct {
	admitted bool
	probe    bool
	epoch    uint64
}

type breaker struct {
	mu        sync.Mutex
	threshold int // consecutive failures before opening; 0 = breakerThreshold
	failures  int // consecutive transient failures
	trips     int // consecutive trips, for the pause back-off
	openUntil time.Time
	outageAt  time.Time
	probing   bool // the one half-open trial request is in flight
	rampLimit int  // >0 while ramping after a probe: max concurrent in-flight requests
	rampOK    int  // consecutive successes completed in the current rampLimit tier
	inFlight  int  // admitted requests currently running
	epoch     uint64

	samples [latencySamples]time.Duration
	n, next int
}

// pausedUntil returns the Unix timestamp until which the breaker skips the
// indexer after repeated failures, or 0 when the breaker is closed.
func (b *breaker) pausedUntil(now time.Time) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.openUntil.IsZero() && now.Before(b.openUntil) {
		return b.openUntil.Unix()
	}
	return 0
}

// blocked reports whether a search must skip the indexer without a request.
func (b *breaker) blocked(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.openUntil.IsZero() {
		return now.Before(b.openUntil) || b.probing || b.inFlight > 0
	}
	return b.rampLimit > 0 && b.inFlight >= b.rampLimit
}

// admit claims a request slot. tk.probe reports the initial half-open probe.
func (b *breaker) admit(now time.Time) (breakerTicket, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.openUntil.IsZero() {
		if now.Before(b.openUntil) || b.probing || b.inFlight > 0 {
			return breakerTicket{}, ErrIndexerPaused
		}
		b.probing = true
		b.inFlight++
		return breakerTicket{admitted: true, probe: true, epoch: b.epoch}, nil
	}
	if b.rampLimit > 0 && b.inFlight >= b.rampLimit {
		return breakerTicket{}, ErrIndexerPaused
	}
	b.inFlight++
	return breakerTicket{admitted: true, epoch: b.epoch}, nil
}

// burstLimit bounds parallel fallback/rescue query batches while the breaker
// is probing or ramping so a single search does not exceed the current tier.
func (b *breaker) burstLimit(maxWidth int) int {
	if maxWidth <= 1 {
		return maxWidth
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.openUntil.IsZero() {
		return 1
	}
	if b.rampLimit > 0 {
		return max(1, min(maxWidth, b.rampLimit-b.inFlight))
	}
	return maxWidth
}

// timeout returns the adaptive request timeout, or 0 to keep the ceiling.
// After any failure, or while probing or ramping, requests get the full
// ceiling so a slow sign-in or cold cache is not cut off prematurely.
func (b *breaker) timeout(ceiling, floor time.Duration) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failures > 0 || !b.openUntil.IsZero() || b.rampLimit > 0 || b.n < minLatencySamples {
		return 0
	}
	if floor <= 0 {
		floor = adaptiveFloor
	}
	s := slices.Clone(b.samples[:b.n])
	slices.Sort(s)
	p95 := s[(len(s)*95+99)/100-1]
	t := max(floor, p95+p95/4)
	if t >= ceiling {
		return 0
	}
	return t
}

// done records a request's outcome. failed reports a transport failure;
// anything else (results, an API error) means the indexer answered and is
// up. sample is the duration of a successful request that counts toward the
// latency profile (0 to skip). It returns the pause when the breaker opens.
func (b *breaker) done(now time.Time, tk breakerTicket, failed bool, sample time.Duration) (opened time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if tk.admitted && b.inFlight > 0 {
		b.inFlight--
	}
	if tk.admitted && tk.epoch != b.epoch {
		return 0
	}
	if tk.probe {
		b.probing = false
	}
	if !failed {
		b.failures = 0
		if sample > 0 {
			b.samples[b.next] = sample
			b.next = (b.next + 1) % latencySamples
			b.n = min(b.n+1, latencySamples)
		}
		switch {
		case tk.probe:
			b.openUntil = time.Time{}
			b.rampLimit = breakerRampStart
			b.rampOK = 0
			b.trips = max(1, b.trips/2)
		case b.rampLimit > 0:
			b.rampOK++
			if b.rampOK >= b.rampLimit {
				if next := b.rampLimit * 2; next <= breakerRampMax {
					b.rampLimit = next
					b.rampOK = 0
					b.trips = max(1, b.trips/2)
				} else {
					b.rampLimit, b.rampOK, b.trips = 0, 0, 0
				}
			}
		default:
			b.openUntil = time.Time{}
			b.trips = 0
		}
		return 0
	}
	b.failures++
	thresh := b.threshold
	if thresh <= 0 {
		thresh = breakerThreshold
	}
	if !tk.probe && b.rampLimit == 0 && (b.failures < thresh || now.Before(b.openUntil)) {
		return 0
	}
	pause := min(breakerMaxPause, breakerBasePause<<min(b.trips, 8))
	b.trips++
	b.rampLimit, b.rampOK, b.probing = 0, 0, false
	b.openUntil = now.Add(pause)
	if b.outageAt.IsZero() {
		b.outageAt = now
	}
	b.epoch++
	return pause
}

func (b *breaker) outageSnapshot(now time.Time) (failures int, started time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failures, b.outageAt
}

func (b *breaker) clearOutage(now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.outageAt.IsZero() {
		return 0
	}
	d := max(time.Duration(0), now.Sub(b.outageAt))
	b.outageAt = time.Time{}
	return d
}

// neutral releases an admitted slot whose request ended without a verdict (the
// caller went away or a local budget refused it).
func (b *breaker) neutral(tk breakerTicket) {
	if !tk.admitted {
		return
	}
	b.mu.Lock()
	if b.inFlight > 0 {
		b.inFlight--
	}
	if tk.probe && tk.epoch == b.epoch {
		b.probing = false
	}
	b.mu.Unlock()
}

// transientFailure reports an error that says the indexer did not answer:
// a timeout, a connection failure, an HTTP 5xx or an unpassable challenge.
// API errors, budget refusals and auth failures are answers.
func transientFailure(err error) bool {
	switch {
	case err == nil, errors.Is(err, core.ErrBudgetExhausted), errors.Is(err, core.ErrIndexerHostBusy), errors.Is(err, core.ErrUnauthorized), errors.Is(err, core.ErrSourceAuth), errors.Is(err, context.Canceled):
		return false
	case errors.Is(err, core.ErrSourceUnavailable), errors.Is(err, context.DeadlineExceeded), errors.Is(err, io.ErrUnexpectedEOF):
		return true
	}
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Code >= 500
	}
	var ne net.Error
	return errors.As(err, &ne)
}

var errSearchCeiling = fmt.Errorf("indexer search ceiling exceeded: %w", context.DeadlineExceeded)

// callerLeft distinguishes the caller's cancellation from an indexer search
// deadline, including a deadline imposed by the manager on detached work.
func callerLeft(ctx context.Context) bool {
	return ctx.Err() != nil && !errors.Is(context.Cause(ctx), errSearchCeiling)
}

func backgroundSearch(ctx context.Context) bool {
	if core.KeepPlay(ctx) {
		return false
	}
	return core.KeptBackground(ctx) || core.SpeculativeIndexerWork(ctx) || core.IsBackgroundCheck(ctx) || core.IsBackgroundAnalysis(ctx) ||
		core.IndexerPurpose(ctx) == core.IndexerPurposeFeed
}

func (c *Client) searchBreaker(ctx context.Context) *breaker {
	if backgroundFlight(ctx) {
		return &c.backgroundBR
	}
	return &c.br
}

// adaptiveFloor returns the minimum adaptive request timeout for this indexer.
// Explicitly configured timeouts are never shortened below their configured
// ceiling, and Prowlarr-proxied indexers keep at least prowlarrAdaptiveFloor
// so fast cached/empty hits do not clamp slower fan-out searches to 10s.
func (c *Client) adaptiveFloor() time.Duration {
	cfg := c.Config()
	if d := clampedTimeoutDuration(cfg.TimeoutSeconds); d > 0 {
		return d
	}
	if c.reqTimeout > 0 {
		return c.reqTimeout
	}
	if IsProwlarrIndexer(cfg) {
		return prowlarrAdaptiveFloor
	}
	return adaptiveFloor
}

var errKeepNotDispatched = errors.New("search skipped before dispatch")

// guardSearch runs one search request through the pacer, the breaker and
// the per-host concurrency limiter. The request takes its pacer turn before
// the breaker admits it, so a paced wait never holds a breaker slot (which
// would starve a probe or ramp tier). Local pacer and host-queue waits are
// excluded from both the adaptive timeout and p95 latency sampling, and a
// search ceiling that expires after the search spent at least half of it
// waiting locally settles neutral rather than counting against the
// indexer. adaptive applies the adaptive timeout under ceiling
// (Newznab/Torznab HTTP requests; a backend's own sessions and challenge
// solving keep their timeouts).
func (c *Client) guardSearch(ctx context.Context, hostURL string, adaptive bool, ceiling time.Duration, do func(context.Context) ([]core.Release, error)) ([]core.Release, error) {
	if err := c.searchPaused(ctx); err != nil {
		return nil, err
	}
	pKey := c.paceKey(hostURL)
	var releaseHost func()
	var err error
	if keepFlight(ctx) && hostURL != "" {
		ctx, releaseHost, err = c.keepAdmission(ctx, hostURL, "hit")
		if err != nil {
			return nil, err
		}
		defer releaseHost()
	} else if err := c.paceBeforeHost(ctx, pKey); err != nil {
		return nil, err
	}
	br := c.searchBreaker(ctx)
	tk, err := br.admit(c.now())
	if err != nil {
		return nil, fmt.Errorf("indexer %q: %w", c.Name(), err)
	}
	settled := false
	defer func() {
		if !settled {
			br.neutral(tk)
		}
	}()
	hostStarted := time.Now()
	hctx := ctx
	if releaseHost == nil {
		hctx, releaseHost, err = c.acquireHostPaced(ctx, hostURL, pKey, true)
	}
	noteLocalWait(ctx, time.Since(hostStarted))
	if err != nil {
		settled = true
		br.neutral(tk)
		return nil, err
	}
	defer releaseHost()
	rctx := hctx
	var limit time.Duration
	if adaptive {
		if limit = br.timeout(ceiling, c.adaptiveFloor()); limit > 0 {
			var cancel context.CancelFunc
			rctx, cancel = context.WithTimeout(hctx, limit)
			defer cancel()
		}
	}
	started := time.Now()
	res, err := do(rctx)
	elapsed := time.Since(started)
	releaseHost()
	if errors.Is(err, errKeepNotDispatched) {
		// The deferred neutral settlement also releases a half-open ticket.
		return res, nil
	}
	var releaseRefusal *GrabRefusal
	if err != nil && (errors.Is(err, core.ErrBudgetExhausted) || errors.Is(err, core.ErrIndexerHostBusy) || errors.As(err, &releaseRefusal) || callerLeft(ctx)) {
		// The caller went away, or a budget or rate-limit pause (which
		// has its own back-off) refused the request: no verdict.
		settled = true
		br.neutral(tk)
		return res, err
	}
	if err != nil && errors.Is(context.Cause(ctx), errSearchCeiling) && localWaitSpent(ctx, ceiling) {
		// Most of the search budget went to local queueing (pacer turns
		// and host slots), not to the indexer: no verdict.
		settled = true
		br.neutral(tk)
		return res, err
	}
	if err != nil && !chargeBudgetExpiry(ctx) {
		// The search's own budget already counted once against the breaker.
		settled = true
		br.neutral(tk)
		return res, err
	}
	if err != nil && limit > 0 && rctx.Err() != nil {
		err = fmt.Errorf("indexer %q: no answer within %s (its usual time is far shorter): %w", c.Name(), limit.Round(time.Second), context.DeadlineExceeded)
	}
	settled = true
	c.settleBreaker(ctx, br, tk, err, elapsed, adaptive)
	return res, err
}

func (c *Client) settleBreaker(ctx context.Context, br *breaker, tk breakerTicket, err error, elapsed time.Duration, adaptive bool) {
	failed := transientFailure(err)
	var sample time.Duration
	if err == nil && adaptive {
		sample = elapsed
	}
	now := c.now()
	if err != nil {
		c.emitRequestFailed(searchEventKind(ctx), err, elapsed)
	}
	pause := br.done(now, tk, failed, sample)
	if br != &c.br {
		return
	}
	if pause > 0 {
		c.log.Warn("indexer paused after repeated failures; will try again automatically", "pause", pause, "outcome", logredact.ErrorKind(err))
		failures, _ := c.br.outageSnapshot(now)
		c.publishDomainEvent(events.EventIndexerServiceOutage, events.IndexerServiceOutagePayload{
			IndexerID:           c.indexerID(),
			IndexerName:         c.Name(),
			Kind:                c.indexerKind(),
			ConsecutiveFailures: failures,
			Error:               classifyIndexerError(err),
		})
	} else if tk.probe && !failed {
		c.log.Info("indexer is answering again")
		outageDur := c.br.clearOutage(now)
		c.publishDomainEvent(events.EventIndexerServiceRecovered, events.IndexerServiceRecoveredPayload{
			IndexerID:        c.indexerID(),
			IndexerName:      c.Name(),
			Kind:             c.indexerKind(),
			OutageDurationMS: outageDur.Milliseconds(),
		})
	}
}

// noteCapsTimeout settles a search deadline that expired during caps, before
// guardSearch. The context cause identifies the timeout even when the
// transport reports cancellation, and caller deadlines stay neutral.
func (c *Client) noteCapsTimeout(ctx context.Context, br *breaker, err error, started time.Time) error {
	cause := context.Cause(ctx)
	if !errors.Is(cause, errSearchCeiling) || errors.Is(err, core.ErrBudgetExhausted) {
		return err
	}
	if !localWaitSpent(ctx, c.requestTimeout()) && chargeBudgetExpiry(ctx) {
		if tk, admitErr := br.admit(c.now()); admitErr == nil {
			c.settleBreaker(ctx, br, tk, cause, time.Since(started), false)
		}
	}
	return cause
}

// searchPaused reports whether the indexer is paused by the breaker, so a
// search can skip it before any caps or budget work. A pause that holds
// every caller until a known time is a gap (searchGapError).
func (c *Client) searchPaused(ctx context.Context) error {
	now := c.now()
	if c.br.blocked(now) || (backgroundFlight(ctx) && c.backgroundBR.blocked(now)) {
		err := fmt.Errorf("indexer %q: %w", c.Name(), ErrIndexerPaused)
		if at := c.br.pausedUntil(now); at > 0 {
			return &searchGapError{until: time.Unix(at, 0), err: err}
		}
		return err
	}
	return nil
}

// backgroundFlight selects the background breaker and host admission.
func backgroundFlight(ctx context.Context) bool {
	return backgroundSearch(ctx) || keepFlight(ctx)
}

// Keep flights stay separate across every departure. Admission for one
// request says nothing about a later fallback's turn at the pacer.
func keepFlight(ctx context.Context) bool {
	return core.KeepWork(ctx)
}
