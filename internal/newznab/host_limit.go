package newznab

import (
	"context"
	"net"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/braedonsaunders/ether/internal/core"
)

// DefaultMaxPerHost bounds concurrent requests to any single indexer origin
// (scheme://host:port), so a shared proxy such as Prowlarr, Jackett or
// FlareSolverr with dozens of configured feeds is not hit with all of them at
// once. Eight keeps a 20-feed Prowlarr search to three short waves, so
// first-play search time barely moves while Prowlarr is never flooded.
const DefaultMaxPerHost = 8

const (
	// pacerSweepThreshold starts sweeping expired unpaced entries once
	// HostLimiter.pacers grows past typical fleet sizes.
	pacerSweepThreshold = 64
	// maxUnpacedPacers caps retained unpaced entries (such as off-origin
	// download hosts) while leaving actively paced feeds intact.
	maxUnpacedPacers = 256
)

// HostLimiter bounds in-flight HTTP requests per origin (scheme://host:port).
// Idle host entries are dropped once their last holder or waiter leaves.
type HostLimiter struct {
	limit  int
	mu     sync.Mutex
	hosts  map[string]*hostGate
	pacers map[string]*pacer
}

type hostGate struct {
	sem        *semaphore.Weighted
	background *semaphore.Weighted
	indexers   map[string]struct{}
	refs       int
}

// NewHostLimiter returns a per-host concurrency limiter. limit == 0 uses
// DefaultMaxPerHost; limit < 0 disables limiting.
func NewHostLimiter(limit int) *HostLimiter {
	if limit == 0 {
		limit = DefaultMaxPerHost
	}
	return &HostLimiter{limit: limit}
}

// pacer shares learned pacing across all clients on a pace key, independently
// of the lifetime of its in-flight concurrency gate.
func (l *HostLimiter) pacer(key string) *pacer {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.pacers == nil {
		l.pacers = make(map[string]*pacer)
	}
	p := l.pacers[key]
	if p == nil {
		now := time.Now()
		if len(l.pacers) >= pacerSweepThreshold {
			l.sweepPacersLocked(now)
		}
		p = &pacer{createdAt: now}
		l.pacers[key] = p
	}
	return p
}

// prunePacers drops pacers whose keys are no longer in keep and have no queued
// waiters, so removed or reconfigured feeds do not linger in HostLimiter.
func (l *HostLimiter) prunePacers(keep map[string]struct{}) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, p := range l.pacers {
		if _, ok := keep[k]; ok {
			continue
		}
		if !p.hasWaiters() {
			delete(l.pacers, k)
		}
	}
}

func (l *HostLimiter) sweepPacersLocked(now time.Time) {
	type candidate struct {
		key  string
		last time.Time
	}
	var unpaced []candidate
	for k, p := range l.pacers {
		last, ok := p.unpaced(now)
		if !ok {
			continue
		}
		if last.IsZero() || now.Sub(last) >= paceQuietPeriod {
			delete(l.pacers, k)
			continue
		}
		unpaced = append(unpaced, candidate{key: k, last: last})
	}
	if len(unpaced) <= maxUnpacedPacers {
		return
	}
	slices.SortFunc(unpaced, func(a, b candidate) int {
		if c := a.last.Compare(b.last); c != 0 {
			return c
		}
		return strings.Compare(a.key, b.key)
	})
	for _, c := range unpaced[:len(unpaced)-maxUnpacedPacers] {
		delete(l.pacers, c.key)
	}
}

// Keep has no host slot, breaker ticket or budget lease while queued.
// After the wait, claim budget before testing spare host capacity.
func (c *Client) keepAdmission(ctx context.Context, rawURL, kind string) (context.Context, func(), error) {
	ctx = c.withCooldownAccount(ctx)
	key := c.paceKey(rawURL)
	if key != "" {
		started := time.Now()
		err := c.hosts.pacer(key).waitTurn(ctx, paceClassFor(ctx), c.paceHeadroom(ctx), true)
		noteLocalWait(ctx, time.Since(started))
		if err != nil {
			return ctx, nil, err
		}
	}
	finish, err := c.reserveRequest(ctx, kind, defaultBudgetLeaseTimeout)
	if err != nil {
		return ctx, nil, err
	}
	hctx, release, err := c.acquireHostPaced(ctx, rawURL, key, true)
	if err != nil {
		if refund := finish(false); refund != nil {
			return ctx, nil, refund
		}
		return ctx, nil, err
	}
	hit := &PendingHit{finish: finish}
	return hit.Context(hctx), sync.OnceFunc(func() {
		release()
		if hit.finish != nil {
			if err := hit.Settle(); err != nil {
				c.logger().Warn("could not settle search reservation", "err", err)
			}
		}
	}), nil
}

// Once admission succeeds the transport owns settlement.
func (c *Client) keepDispatch(ctx context.Context, rawURL string) (func(bool) error, error) {
	hit, _ := ctx.Value(pendingHitKey{}).(*PendingHit)
	if hit == nil || hit.finish == nil {
		return nil, core.ErrIndexerHostBusy
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.activeCooldown(); err != nil {
		return nil, err
	}
	if key := c.paceKey(rawURL); key != "" {
		if err := c.hosts.pacer(key).tryKeepDeparture(ctx); err != nil {
			return nil, err
		}
	}
	finish := hit.finish
	hit.finish = nil
	return finish, nil
}

func (c *Client) keepBackendDeparture(ctx context.Context, rawURL string) (func(error, bool) error, error) {
	if err := c.searchPaused(ctx); err != nil {
		return nil, err
	}
	ctx, release, err := c.keepAdmission(ctx, rawURL, "hit")
	if err != nil {
		return nil, err
	}
	br := c.searchBreaker(ctx)
	tk, err := br.admit(c.now())
	if err != nil {
		release()
		return nil, err
	}
	finish, err := c.keepDispatch(ctx, rawURL)
	if err != nil {
		release()
		br.neutral(tk)
		return nil, err
	}
	start := time.Now()
	return func(err error, answered bool) error {
		release()
		if !answered || ctx.Err() != nil {
			br.neutral(tk)
		} else {
			c.settleBreaker(ctx, br, tk, err, time.Since(start), false)
		}
		return finish(true)
	}, nil
}

// Keep checks its budget before taking a departure. Its transport
// or backend waits at the point of dispatch using a refundable charge.
func (c *Client) paceBeforeHost(ctx context.Context, key string) error {
	if keepFlight(ctx) {
		return nil
	}
	return c.waitForPacer(ctx, key)
}

func (c *Client) waitForPacer(ctx context.Context, key string) error {
	if err := c.activeCooldown(); err != nil && core.IndexerPurpose(ctx) != core.IndexerPurposeTest {
		c.reportThrottleImpact(ctx, core.SourceRetryAt(err))
		return err
	}
	if key == "" {
		return nil
	}
	started := time.Now()
	err := c.hosts.pacer(key).wait(ctx, paceClassFor(ctx), c.paceHeadroom(ctx))
	noteLocalWait(ctx, time.Since(started))
	return err
}

// Acquire claims one slot for rawURL's origin. Background requests for
// distinct indexers queue at the origin ceiling until ctx ends. A second
// background request for the same indexer is refused, including while queued.
// The returned release func is safe to call more than once.
func (l *HostLimiter) Acquire(ctx context.Context, rawURL, indexerID string) (func(), error) {
	if l == nil || l.limit < 0 {
		return func() {}, nil
	}
	key := hostKey(rawURL)
	if key == "" {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	background := backgroundFlight(ctx)
	l.mu.Lock()
	if l.hosts == nil {
		l.hosts = make(map[string]*hostGate)
	}
	g := l.hosts[key]
	if g == nil {
		g = &hostGate{
			sem: semaphore.NewWeighted(int64(l.limit)),
			// Background work alone cannot fill the final Play slot.
			background: semaphore.NewWeighted(int64(max(1, l.limit-1))),
			indexers:   make(map[string]struct{}),
		}
		l.hosts[key] = g
	}
	if background {
		if _, busy := g.indexers[indexerID]; busy {
			l.mu.Unlock()
			return nil, core.ErrIndexerHostBusy
		}
		g.indexers[indexerID] = struct{}{}
	}
	g.refs++
	l.mu.Unlock()

	deref := func() {
		l.mu.Lock()
		if background {
			delete(g.indexers, indexerID)
		}
		g.refs--
		if g.refs == 0 {
			delete(l.hosts, key)
		}
		l.mu.Unlock()
	}

	if background {
		if err := acquireSlot(ctx, g.background, 0); err != nil {
			deref()
			return nil, err
		}
	}
	if err := acquireSlot(ctx, g.sem, 1); err != nil {
		if background {
			g.background.Release(1)
		}
		deref()
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			g.sem.Release(1)
			if background {
				g.background.Release(1)
			}
			deref()
		})
	}, nil
}

// Check the reservation and take a slot atomically, even if a Play
// arrives concurrently. Keep releases the spare before starting work.
func acquireSlot(ctx context.Context, slots *semaphore.Weighted, reserved int64) error {
	if !keepFlight(ctx) {
		return slots.Acquire(ctx, 1)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !slots.TryAcquire(1 + reserved) {
		return core.ErrIndexerHostBusy
	}
	if reserved > 0 {
		slots.Release(reserved)
	}
	return nil
}

func hostKey(rawURL string) string {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return ""
	}
	if len(raw) >= len("stremio://") && strings.EqualFold(raw[:len("stremio://")], "stremio://") {
		raw = "https://" + raw[len("stremio://"):]
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

// paceKey identifies the upstream rate-limit domain for rawURL. Direct
// indexers (no feed path beyond standard API suffixes such as /api,
// /api/v1/api, /api/newznab, or /torznab/api) and Stremio addons collapse to
// hostKey so multiple accounts or configs on the same service share pacing.
// Proxy feeds such as Prowlarr (http://prowlarr:9696/19) or Jackett
// (/api/v2.0/indexers/<id>/results/torznab) retain their configured feed base
// path when rawURL shares that origin, so one throttled upstream feed does not
// pace unrelated feeds on the same proxy and download URLs stay bounded by
// configured feeds.
func paceKey(rawURL, configURL string) string {
	origin := hostKey(rawURL)
	if origin == "" {
		return ""
	}
	if configURL != "" && hostKey(configURL) == origin {
		if fp := feedPacePath(configURL); fp != "" {
			return origin + fp
		}
	}
	return origin
}

func feedPacePath(rawURL string) string {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return ""
	}
	// Stremio install URLs carry user configuration and debrid secrets in
	// their path; always collapse them to the addon host origin.
	if len(raw) >= len("stremio://") && strings.EqualFold(raw[:len("stremio://")], "stremio://") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Path == "" {
		return ""
	}
	p := path.Clean("/" + u.Path)
	p = strings.TrimRight(p, "/")
	if p == "" {
		return ""
	}
	lower := strings.ToLower(p)
	if strings.HasSuffix(lower, "/manifest.json") {
		return ""
	}
	switch {
	case strings.HasSuffix(lower, "/api/v1/api"):
		lower = lower[:len(lower)-len("/api/v1/api")]
	case strings.HasSuffix(lower, "/api/newznab"):
		lower = lower[:len(lower)-len("/api/newznab")]
	case strings.HasSuffix(lower, "/api/torznab"):
		lower = lower[:len(lower)-len("/api/torznab")]
	case strings.HasSuffix(lower, "/api"):
		lower = lower[:len(lower)-len("/api")]
	}
	lower = strings.TrimRight(lower, "/")
	switch lower {
	case "", "/newznab", "/torznab":
		return ""
	}
	return lower
}

func (c *Client) paceKey(rawURL string) string {
	cfg := c.Config()
	if cfg.IsStremio() || cfg.IsAddon() {
		return hostKey(rawURL)
	}
	return paceKey(rawURL, cfg.URL)
}

type heldHostKey struct{}

// heldHost is the host slot a context already holds. turn is true while a
// pacer departure taken for it has not been used by a request yet.
type heldHost struct {
	key     string
	paceKey string
	turn    atomic.Bool
}

// acquireHost paces the request and claims one slot on c.hosts for rawURL,
// unless ctx already holds a slot for the same normalized origin. A request
// under a held slot uses the departure its holder was paced for once; any
// further request on it (a fallback path) is paced again.
func (c *Client) acquireHost(ctx context.Context, rawURL string) (context.Context, func(), error) {
	ctx = c.withCooldownAccount(ctx)
	if err := c.activeCooldown(); err != nil && core.IndexerPurpose(ctx) != core.IndexerPurposeTest {
		c.reportThrottleImpact(ctx, core.SourceRetryAt(err))
		return ctx, nil, err
	}
	key := hostKey(rawURL)
	pKey := c.paceKey(rawURL)
	if held, _ := ctx.Value(heldHostKey{}).(*heldHost); held != nil && key != "" && held.key == key {
		if held.paceKey != pKey {
			if err := c.paceBeforeHost(ctx, pKey); err != nil {
				return ctx, nil, err
			}
			h := &heldHost{key: key, paceKey: pKey}
			return context.WithValue(ctx, heldHostKey{}, h), func() {}, nil
		}
		if !held.turn.CompareAndSwap(true, false) {
			if err := c.paceBeforeHost(ctx, pKey); err != nil {
				return ctx, nil, err
			}
		}
		return ctx, func() {}, nil
	}
	// Standalone Keep HTTP lookups (including caps) admit per request.
	if keepFlight(ctx) && paceClassFor(ctx) != paceGrab {
		return c.keepAdmission(ctx, rawURL, "hit")
	}
	if err := c.paceBeforeHost(ctx, pKey); err != nil {
		return ctx, nil, err
	}
	return c.acquireHostPaced(ctx, rawURL, pKey, true)
}

// acquireHostPaced claims the host slot for a request whose pacer turn was
// already taken. turn reports that the turn is still unused, for the first
// request made under the returned context.
func (c *Client) acquireHostPaced(ctx context.Context, rawURL, pKey string, turn bool) (context.Context, func(), error) {
	ctx = c.withCooldownAccount(ctx)
	key := hostKey(rawURL)
	if key == "" {
		return ctx, func() {}, nil
	}
	if held, _ := ctx.Value(heldHostKey{}).(*heldHost); held != nil && held.key == key {
		if held.paceKey == pKey {
			return ctx, func() {}, nil
		}
		h := &heldHost{key: key, paceKey: pKey}
		h.turn.Store(turn)
		return context.WithValue(ctx, heldHostKey{}, h), func() {}, nil
	}
	release := func() {}
	if c.hosts != nil {
		var err error
		if release, err = c.hosts.Acquire(ctx, rawURL, c.indexerID()); err != nil {
			return ctx, nil, err
		}
	}
	h := &heldHost{key: key, paceKey: pKey}
	h.turn.Store(turn)
	return context.WithValue(ctx, heldHostKey{}, h), release, nil
}
