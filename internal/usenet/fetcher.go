// Package usenet is Ether's Usenet layer: an NNTP client, per-provider
// connection pools with priority scheduling and circuit breakers, and a
// multi-provider fetcher that implements core.ArticleFetcher with
// primary-first ordering and backfill from block accounts.
package usenet

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"github.com/braedonsaunders/ether/internal/yenc"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Defaults for Options.
const (
	DefaultConnections       = 8
	DefaultBodyPipelineDepth = 4
	DefaultMinIdle           = 2
	DefaultPrefetchFraction  = 0.25
	DefaultIdleTimeout       = 90 * time.Second
	DefaultKeepAlive         = 30 * time.Second
	DefaultMissTTL           = 2 * time.Minute
	DefaultMissCacheSize     = 100_000
	DefaultRetries           = 2
	DefaultBackoffMin        = time.Second
	DefaultBackoffMax        = 2 * time.Minute
	DefaultFailThreshold     = 2
	DefaultAuthRetryMin      = 15 * time.Minute
	DefaultAuthRetryMax      = 6 * time.Hour
)

// Options tune the fetcher. Zero values take the defaults above.
type Options struct {
	// BodyPipelineDepth bounds queued BODY commands per socket (default 4,
	// maximum 16). One disables pipelining. Readahead normally uses at most two,
	// with a reserved live connection; explicit short bursts can borrow idle
	// capacity and use this depth. Prefetch, recovery probes and single-connection readahead
	// use one. Speculative batches stop growing when live work waits.
	BodyPipelineDepth int
	Logger            *slog.Logger
	// PrefetchFraction is the share of each provider's connections that
	// PriorityPrefetch requests may hold at once (at least one).
	PrefetchFraction float64
	// DialTimeout bounds connect + TLS + greeting + login.
	DialTimeout time.Duration
	// CommandTimeout bounds one command, including reading an article body.
	CommandTimeout time.Duration
	// IdleReadTimeout bounds stalled command/body reads; default 5 seconds.
	IdleReadTimeout time.Duration
	// MinIdle keeps this many primary (non-backfill) connections per
	// provider warm at all times: established in the background, held
	// past IdleTimeout and DATE-pinged so Play never pays a cold dial.
	// 0 = DefaultMinIdle; negative disables. A provider's own
	// config.UsenetProvider.MinIdle overrides it.
	MinIdle int
	// Balanced puts every primary (non-backfill) provider in one tier,
	// whatever its Priority, so they share load (config.Usenet.LoadMode).
	Balanced bool
	// IdleTimeout closes excess connections unused for this long.
	IdleTimeout time.Duration
	// KeepAlive pings (DATE) connections idle for this long so servers do not
	// drop them; negative disables pings.
	KeepAlive time.Duration
	// MissTTL is how long a 430 from a provider is remembered per article;
	// negative disables the miss cache.
	MissTTL       time.Duration
	MissCacheSize int
	// Retries is how many extra attempts a provider gets, each on another
	// connection, after transient (network/protocol) errors.
	Retries int
	// Circuit breaker: after FailThreshold consecutive failed connects a
	// provider is skipped for BackoffMin, doubling up to BackoffMax.
	BackoffMin    time.Duration
	BackoffMax    time.Duration
	FailThreshold int
	// AuthRetryMin/Max: a provider that rejected the credentials (481/482)
	// is re-probed with one login after AuthRetryMin, doubling per failed
	// probe up to AuthRetryMax, so transient auth outages self-heal.
	AuthRetryMin time.Duration
	AuthRetryMax time.Duration
	// TLSConfig is the base TLS client configuration (custom roots, e.g. in
	// tests). Nil uses the system roots.
	TLSConfig *tls.Config
	// DialContext overrides the network dialer.
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	// UseGroup issues GROUP (first of the segment's groups) before BODY. Most
	// providers serve BODY <message-id> without it.
	UseGroup bool
	// MaxArticleSize caps a decoded article; 0 = yenc.DefaultMaxSize.
	MaxArticleSize int64
	// TraceProtocol emits raw NNTP status lines at debug level.
	TraceProtocol bool
	// OnStateChange is notified when provider pools or circuit-breaker states change.
	OnStateChange func()
	// Events receives non-blocking provider.* domain events when set.
	Events *events.Bus

	// limits paces connection-limit learning and handshake backoff
	// (defaults in limit.go; tests shorten them).
	limits limitTiming
}

func (o *Options) withDefaults() {
	if o.BodyPipelineDepth <= 0 {
		o.BodyPipelineDepth = DefaultBodyPipelineDepth
	}
	o.BodyPipelineDepth = min(o.BodyPipelineDepth, 16)
	if o.MinIdle == 0 {
		o.MinIdle = DefaultMinIdle
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.PrefetchFraction <= 0 || o.PrefetchFraction > 1 {
		o.PrefetchFraction = DefaultPrefetchFraction
	}
	if o.DialTimeout <= 0 {
		o.DialTimeout = DefaultDialTimeout
	}
	if o.CommandTimeout <= 0 {
		o.CommandTimeout = DefaultCommandTimeout
	}
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = DefaultIdleTimeout
	}
	if o.KeepAlive == 0 {
		o.KeepAlive = DefaultKeepAlive
	}
	if o.MissTTL == 0 {
		o.MissTTL = DefaultMissTTL
	}
	if o.MissCacheSize <= 0 {
		o.MissCacheSize = DefaultMissCacheSize
	}
	if o.Retries < 0 {
		o.Retries = 0
	} else if o.Retries == 0 {
		o.Retries = DefaultRetries
	}
	if o.BackoffMin <= 0 {
		o.BackoffMin = DefaultBackoffMin
	}
	if o.BackoffMax < o.BackoffMin {
		o.BackoffMax = max(DefaultBackoffMax, o.BackoffMin)
	}
	if o.FailThreshold <= 0 {
		o.FailThreshold = DefaultFailThreshold
	}
	o.limits.withDefaults()
	if o.AuthRetryMin <= 0 {
		o.AuthRetryMin = DefaultAuthRetryMin
	}
	if o.AuthRetryMax < o.AuthRetryMin {
		o.AuthRetryMax = max(DefaultAuthRetryMax, o.AuthRetryMin)
	}
	if o.MaxArticleSize <= 0 {
		o.MaxArticleSize = yenc.DefaultMaxSize
	}
}

// Fetcher implements core.ArticleFetcher over the owner's providers.
//
// Ordering: non-backfill providers are tried in ascending Priority; providers
// sharing a Priority form a tier and share load (the least busy is tried
// first). In balanced mode every non-backfill provider is one tier. Backfill
// (block) providers are tried after the primaries. Transient errors are retried on
// fresh connections and then on the next provider. A live fetch that stalls
// is raced by one duplicate on spare capacity (see hedge.go).
type Fetcher struct {
	o   Options
	log *slog.Logger

	// updateMu orders UpdateConfig calls, so the settings applied to the
	// pools (outside mu) are those of the call stored last.
	updateMu sync.Mutex

	bodyLogSeq atomic.Uint64

	mu      sync.RWMutex
	pools   []*pool // every enabled provider, in config order
	scope   string  // ProviderScope of pools
	sockets socketBudget
	retired []*pool   // removed pools with article windows still finishing
	tiers   [][]*pool // try order
	changed chan struct{}
	closed  bool
	// share maps a provider's configured connections to this node's part
	// of them (clustered); nil uses every configured connection.
	share   func(configured int) int
	gen     atomic.Uint64
	dialGen uint64 // bumped when the outbound dialer must drop warm connections
	rr      atomic.Uint64
	// minIdle is the fetcher-wide warm floor (already defaulted);
	// UpdateConfig changes it live.
	minIdle int
	// balanced merges the primaries into one tier (Options.Balanced);
	// UpdateConfig changes it live.
	balanced bool

	misses *missCache
	// live tracks live BODY fetches for head-of-line hedging (hedge.go).
	live *liveHedger
}

var _ core.ArticleFetcher = (*Fetcher)(nil)

// New builds a fetcher for providers. Connections are dialled lazily,
// except each primary provider's MinIdle warm floor, which the pool
// janitors establish (and keep) in the background.
func New(providers []config.UsenetProvider, opts Options) *Fetcher {
	opts.withDefaults()
	f := &Fetcher{
		o:       opts,
		log:     opts.Logger,
		changed: make(chan struct{}),
		misses:  newMissCache(opts.MissTTL, opts.MissCacheSize, time.Now),
		live:    newLiveHedger(),
	}
	f.minIdle = opts.MinIdle
	f.balanced = opts.Balanced
	f.Update(providers)
	return f
}

// Redial drops warm connections so the next dial uses the current
// outbound proxy. Existing pools compare equal by provider settings, so
// a proxy change would otherwise keep sockets opened on the old route.
func (f *Fetcher) Redial() {
	if f == nil {
		return
	}
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.dialGen++
	cfgs := make([]config.UsenetProvider, len(f.pools))
	for i, p := range f.pools {
		cfgs[i] = p.cfg
	}
	retired := f.replacePoolsLocked(cfgs)
	f.mu.Unlock()
	f.finishUpdate(retired, len(cfgs))
}

// UpdateConfig applies an edited Usenet config: the provider list (see
// Update), the load mode, the MinIdle warm floor and the prefetch share of
// each provider's connections, live and without a restart.
// MinIdle 0 takes the default; negative disables the floor.
func (f *Fetcher) UpdateConfig(u config.Usenet) {
	f.updateMu.Lock()
	defer f.updateMu.Unlock()
	n := u.MinIdle
	if n == 0 {
		n = DefaultMinIdle
	}
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	floorChanged := f.minIdle != n
	f.minIdle = n
	f.balanced = u.Balanced()
	// Pools created below read it through their *Options.
	fraction := u.PrefetchFraction()
	f.o.PrefetchFraction = fraction
	retired := f.replacePoolsLocked(u.Providers)
	pools := f.pools
	if floorChanged {
		for _, p := range pools {
			p.setGlobalMinIdle(n)
		}
	}
	f.mu.Unlock()
	// Outside f.mu like SetConnectionShare: pool resizes take pool locks.
	for _, p := range pools {
		p.setPrefetchFraction(fraction)
	}
	if floorChanged {
		for _, p := range pools {
			p.maintainFloor()
		}
	}
	f.finishUpdate(retired, len(pools))
}

// Update swaps in a new provider list. Providers whose settings are
// unchanged keep their pool, connections, statistics and circuit-breaker
// state; changed providers get a fresh pool (which also clears an
// authentication lockout); removed or disabled ones are closed gracefully:
// queued requests move on to other providers and busy connections close
// when their current article finishes.
func (f *Fetcher) Update(providers []config.UsenetProvider) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	retired := f.replacePoolsLocked(providers)
	enabled := len(f.pools)
	f.mu.Unlock()
	f.finishUpdate(retired, enabled)
}

// replacePoolsLocked publishes the pools and tiers together with their load
// mode. Retired pools are closed after releasing mu.
func (f *Fetcher) replacePoolsLocked(providers []config.UsenetProvider) []*pool {
	old := f.pools
	var next, created []*pool
	reused := make(map[*pool]bool)
	for _, cfg := range providers {
		if !usable(cfg) {
			continue
		}
		var p *pool
		for _, op := range old {
			if sameIgnoringBackbone(op.cfg, cfg) && op.dialGen == f.dialGen && !reused[op] {
				p = op
				p.setBackbone(cfg.Backbone)
				break
			}
		}
		if p == nil {
			key := cmp.Or(cfg.ID, cfg.Host) + "#" + strconv.FormatUint(f.gen.Add(1), 10)
			p = newPool(key, cfg, &f.o, f.log, f.minIdle, &f.sockets)
			created = append(created, p)
			p.dialGen = f.dialGen
			p.setShare(shareFor(f.share, p.size))
		}
		reused[p] = true
		next = append(next, p)
	}
	// Retain only draining pools so Close can cancel windows surviving an
	// earlier provider reload. Completed generations need no retained state.
	draining := f.retired[:0]
	for _, p := range f.retired {
		if p.hasBodyWork() {
			draining = append(draining, p)
		}
	}
	clear(f.retired[len(draining):])
	f.retired = draining
	var retired []*pool
	for _, p := range old {
		if !reused[p] {
			p.cancel() // Stop new socket admissions before starting replacements.
			retired = append(retired, p)
		}
	}
	f.retired = append(f.retired, retired...)
	for _, p := range created {
		// A replacement starts with the ghosts of the pools on its account
		// that came before it: the server may still count their closed
		// sockets.
		p.inheritGhosts(old, f.retired)
		p.startJanitor()
	}
	f.pools = next
	stores := make([]config.UsenetProvider, len(next))
	for i, p := range next { // the live backbone: a reused pool keeps its old cfg
		stores[i] = config.UsenetProvider{Enabled: true, Host: p.cfg.Host, Backbone: p.backbone()}
	}
	f.scope = ProviderScope(stores)
	f.tiers = buildTiers(next, f.balanced)
	if f.changed != nil {
		close(f.changed)
		f.changed = make(chan struct{})
	}
	return retired
}

func (f *Fetcher) finishUpdate(retired []*pool, enabled int) {
	for _, p := range retired {
		p.closeMode(false)
	}
	if debuggate.Enabled(context.Background(), f.log) {
		f.log.Debug("usenet: providers updated", "enabled", enabled)
	}
	if f.o.OnStateChange != nil {
		f.o.OnStateChange()
	}
}

// buildTiers groups pools in try order. In balanced mode Priority only
// seeds rotation among the primaries; it still orders backfill tiers.
func buildTiers(pools []*pool, balanced bool) [][]*pool {
	sorted := slices.Clone(pools)
	slices.SortStableFunc(sorted, func(a, b *pool) int {
		if a.cfg.Backfill != b.cfg.Backfill {
			if a.cfg.Backfill {
				return 1
			}
			return -1
		}
		return cmp.Compare(a.cfg.Priority, b.cfg.Priority)
	})
	var tiers [][]*pool
	for i, p := range sorted {
		if i > 0 {
			q := sorted[i-1]
			if samePoolTier(q, p, balanced) {
				tiers[len(tiers)-1] = append(tiers[len(tiers)-1], p)
				continue
			}
		}
		tiers = append(tiers, []*pool{p})
	}
	return tiers
}

// order returns the providers in strict tier order, least loaded first
// within a tier (then soonest expected delivery; exact ties rotate so equal
// providers share work). Providers with elevated STAT->BODY failure rates carry
// reduced healthWeight so healthier peers in the tier take precedence.
// Requests use route, which may spill past a saturated tier.
func (f *Fetcher) order() []*pool {
	pools, _ := f.orderSnapshot()
	return pools
}

// orderSnapshot pairs the order with the load mode that produced its tiers.
func (f *Fetcher) orderSnapshot() ([]*pool, bool) {
	f.mu.RLock()
	tiers, balanced := f.tiers, f.balanced
	f.mu.RUnlock()
	var out []*pool
	rot := int(f.rr.Add(1))
	for _, tier := range tiers {
		if len(tier) == 1 {
			out = append(out, tier[0])
			continue
		}
		t := make([]*pool, len(tier))
		for i := range tier {
			t[i] = tier[(i+rot)%len(tier)]
		}
		type load struct{ share, delivery float64 }
		loads := make(map[*pool]load, len(t))
		for _, p := range t {
			s := p.sem.stats()
			w := s.Waiting[0] + s.Waiting[1] + s.Waiting[2]
			p.bodyMu.Lock()
			for _, q := range p.bodyQueue {
				w += len(q)
			}
			p.bodyMu.Unlock()
			weight := p.statTrust.healthWeight()
			loads[p] = load{
				share:    (float64(s.InUse+w)/float64(s.Size) + (1.0 - weight)) / weight,
				delivery: (float64(s.InUse+w+1) * float64(p.avgFetch())) / weight,
			}
		}
		// Least loaded first; equally loaded providers go to the one that
		// should deliver soonest (work ahead of this request times its
		// measured fetch time), and exact ties keep the rotation.
		slices.SortStableFunc(t, func(a, b *pool) int {
			return cmp.Or(cmp.Compare(loads[a].share, loads[b].share), cmp.Compare(loads[a].delivery, loads[b].delivery))
		})
		out = append(out, t...)
	}
	return out, balanced
}

// Body returns the decoded payload of one article.
func (f *Fetcher) Body(ctx context.Context, messageID string, groups []string, prio core.Priority) ([]byte, error) {
	data, _, err := f.BodyPart(ctx, messageID, groups, prio)
	return data, err
}

// BodyPart returns the decoded payload and its yEnc part header. It returns
// an error wrapping core.ErrArticleMissing only when every provider able to
// answer said 430. Providers locked out after an authentication failure
// cannot answer and are not counted; providers in connection backoff are.
func (f *Fetcher) BodyPart(ctx context.Context, messageID string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	part, err := f.fetchPart(ctx, messageID, groups, prio, nil)
	if err != nil {
		return nil, core.ArticlePart{}, err
	}
	return part.Data, articlePart(part), nil
}

// BodyPartProgress implements core.ProgressiveArticleFetcher.
func (f *Fetcher) BodyPartProgress(ctx context.Context, messageID string, groups []string, prio core.Priority, progress *core.ArticleProgress) ([]byte, core.ArticlePart, error) {
	if progress != nil && progress.Prefix == nil {
		progress = nil
	}
	part, err := f.fetchPart(ctx, messageID, groups, prio, progress)
	if err != nil {
		return nil, core.ArticlePart{}, err
	}
	ap := articlePart(part)
	ap.CRCChecked = checkedArticleCRC(part)
	return part.Data, ap, nil
}

func (f *Fetcher) fetchPart(ctx context.Context, messageID string, groups []string, prio core.Priority, progress *core.ArticleProgress) (*yenc.Part, error) {
	id, err := normalizeMessageID(messageID)
	if err != nil {
		return nil, err
	}
	if clampPriority(prio) == core.PriorityLive && !core.IsBackgroundCheck(ctx) {
		return f.bodyLive(ctx, id, groups, progress)
	}
	return f.bodyChain(ctx, id, groups, prio, nil, nil, nil)
}

func articlePart(part *yenc.Part) core.ArticlePart {
	h := part.Header
	ap := core.ArticlePart{Name: h.Name, FileSize: h.Size, Part: h.Part, Total: h.Total, Begin: h.Begin, End: h.End}
	if ap.Part == 0 && h.Multipart {
		ap.Part = part.Trailer.Part
	}
	if ap.Part == 0 && !h.Multipart {
		ap.Part, ap.Total = 1, max(h.Total, 1)
	}
	return ap
}

// The decoder already verified any CRC that applies. Check whether it had one.
func checkedArticleCRC(part *yenc.Part) bool {
	h, t := part.Header, part.Trailer
	return t.HasPartCRC || t.HasCRC && (!h.Multipart || h.Begin == 1 && h.End == h.Size)
}

var errArticleSlotMismatch = errors.New("article does not match requested slot")

func validateArticleSlot(ctx context.Context, part *yenc.Part) error {
	if validate := core.ArticleValidator(ctx); validate != nil {
		if err := validate(part.Data, articlePart(part)); err != nil {
			return fmt.Errorf("%w: %w", errArticleSlotMismatch, err)
		}
	}
	return nil
}

// poolWaitKey carries a *time.Duration in the context of a body fetch. The
// body wait writes the time its flight spent waiting for a connection into it
// when the flight completes, so the fetch log can report pool wait.
type poolWaitKey struct{}

// hedgedKey carries the telemetry-only flag for a live fetch.
type hedgedKey struct{}

// bodyOutcome classifies a body fetch's error for the debug log.
func bodyOutcome(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, ErrNoSuchArticle):
		return "no-such-article"
	case logredact.ErrorKind(err) == "timeout":
		return "timeout"
	default:
		return "other"
	}
}

// logBodyFetch is called only when debug logging is enabled.
func (f *Fetcher) logBodyFetch(p *pool, prio core.Priority, part *yenc.Part, byteField string, bytes int64, duration, poolWait time.Duration, hedged bool, err error) {
	n := f.bodyLogSeq.Add(1)
	if n%50 != 1 && duration < 500*time.Millisecond {
		return
	}
	var decoded int
	if part != nil {
		decoded = len(part.Data)
	}
	f.log.Debug("usenet: body fetched",
		"provider", cmp.Or(p.cfg.Name, p.cfg.ID),
		"prio", prio,
		byteField, bytes,
		"decoded_bytes", decoded,
		"duration", duration,
		"pool_wait", poolWait,
		"hedged", hedged,
		"outcome", bodyOutcome(err),
		"sample_seq", n,
	)
}

// bodyChain fetches one article through the ordinary coalesced provider
// chain. serving, when set, tracks the provider currently being asked.
func (f *Fetcher) bodyChain(ctx context.Context, id string, groups []string, prio core.Priority, serving *atomic.Pointer[bodyServing], progress *core.ArticleProgress, startup *hedgeRace) (*yenc.Part, error) {
	var part *yenc.Part
	rprio := routePriority(ctx, prio)
	req := routeReq{prio: rprio}
	metered := core.MeteredUsenetBody(ctx)
	if !metered {
		req.joinable = func(p *pool) bool { return p.joinableLimited(id, groups, rprio, articleDecodeLimit(ctx)) }
	}
	req.race = func(ctx context.Context, rest []*pool, known []string) raceOutcome {
		out := f.startupBodyRace(ctx, id, groups, prio, rest, known, startup)
		if out.winner != nil {
			part = out.part
		}
		return out
	}
	err := f.each(ctx, id, "fetch-body", req, func(ctx context.Context, p *pool) error {
		if startup != nil && (p.cfg.Backfill || p.cfg.Metered) {
			if err := startup.beforePaid(ctx); err != nil {
				return err
			}
		}
		if core.IsBackgroundCheck(ctx) {
			prio = core.PriorityPrefetch
		}
		if metered {
			if serving != nil {
				serving.Store(&bodyServing{pool: p, promoted: ctx.Value(throughputPromotionKey{}) == true})
			}
			var err error
			part, err = p.meteredBody(ctx, id, groups, prio)
			if err != nil {
				return err
			}
			return validateArticleSlot(ctx, part)
		}
		settle, e := p.reserveBackgroundBody(ctx)
		if e != nil {
			return e
		}
		var wire int64
		defer func() { settle(wire) }()
		if serving != nil {
			serving.Store(&bodyServing{pool: p, promoted: ctx.Value(throughputPromotionKey{}) == true})
		}
		debug := debuggate.Enabled(ctx, f.log)
		var start time.Time
		var poolWait *time.Duration
		bctx := ctx
		var waitSpan trace.Span
		if telemetry.Enabled() {
			bctx, waitSpan = startBodyTrace(ctx, prio, "usenet.body.wait", telemetryProvider(p))
		}
		if debug || waitSpan != nil {
			poolWait = new(time.Duration)
			bctx = context.WithValue(bctx, poolWaitKey{}, poolWait)
		}
		if prio == core.PriorityLive || debug {
			start = time.Now()
		}
		part, wire, e = p.body(bctx, id, groups, prio, progress)
		p.reportPlaybackTimeout(ctx, e)
		if e == nil {
			e = validateArticleSlot(ctx, part)
		}
		if waitSpan != nil {
			hedged, _ := ctx.Value(hedgedKey{}).(*atomic.Bool)
			waitSpan.SetAttributes(
				attribute.Bool("usenet.hedged", hedged != nil && hedged.Load()),
				attribute.Int64("usenet.pool_wait_ms", poolWait.Milliseconds()),
			)
			finishBodyTrace(waitSpan, bodyTraceOutcome(ctx, e))
		}
		if e == nil && prio == core.PriorityLive {
			p.noteLiveFetch(time.Since(start))
		}
		if debug {
			f.logBodyFetch(p, prio, part, "settlement_bytes", wire, time.Since(start), *poolWait, false, e)
		}
		return e
	})
	return part, err
}

// meteredBody uses the same provider pool and priorities as the check. Own
// the connection until this BODY finishes so no adjacent pipeline reply can
// spend the probe's allowance or be interrupted by its byte limit.
func (p *pool) meteredBody(ctx context.Context, id string, groups []string, prio core.Priority) (*yenc.Part, error) {
	var part *yenc.Part
	var waitStart time.Time
	if telemetry.Enabled() {
		waitStart = time.Now()
	}
	err := p.withConn(ctx, prio, false, 2, func(ctx context.Context, c *Conn) (err error) {
		var poolWait time.Duration
		if !waitStart.IsZero() {
			poolWait = time.Since(waitStart)
			defer func() { waitStart = time.Now() }()
		}
		if p.o.UseGroup && len(groups) > 0 && !slices.Contains(groups, c.CurrentGroup()) {
			if err := c.Group(ctx, groups[0]); err != nil && !errors.Is(err, ErrNoSuchGroup) {
				return err
			}
		}
		return p.readMeteredBody(ctx, c, func() (err error) {
			wire := newBodyWire(c)
			span := beginBodySpan(ctx, p, prio, false)
			defer func() { span.end(ctx, &wire, part, poolWait, err) }()
			limit := articleDecodeLimit(ctx)
			part, err = c.BodyDecode(ctx, id, &yenc.DecodeOptions{MaxSize: articleDecodeSize(p.o.MaxArticleSize, limit)})
			return articleDecodeError(err, p.o.MaxArticleSize, limit)
		})
	})
	if err == nil {
		p.brk.success()
	}
	return part, err
}

// readMeteredBody meters a single BODY command on an exclusively held
// connection. Only the last chunk can have unused capacity to return.
func (p *pool) readMeteredBody(ctx context.Context, c *Conn, read func() error) error {
	const chunk = 256 << 10
	settle, err := core.ReserveBackground(ctx, "bytes", "usenet", chunk)
	if err != nil {
		return err
	}
	before := c.wireBytes()
	c.bodyStarted = false
	var spendErr error
	defer func() {
		c.wireConn.readLimit = nil
		if c.bodyStarted {
			settle(c.wireBytes() - before)
		} else {
			settle(0)
		}
	}()
	c.wireConn.readLimit = func(want int) (int, error) {
		left := chunk - (c.wireBytes() - before)
		if left == 0 {
			settle(chunk)
			var next func(int64)
			next, spendErr = core.ReserveBackground(ctx, "bytes", "usenet", chunk)
			if spendErr != nil {
				return 0, spendErr
			}
			settle, before, left = next, c.wireBytes(), chunk
		}
		return min(want, int(left)), nil
	}
	if !p.sem.startBackgroundCommand(c.prefetchYield, false) {
		return errPlaybackCheckDeferred
	}
	err = read()
	if spendErr != nil {
		_ = c.Close()
		return spendErr
	}
	return err
}

// readCheckBody keeps the legacy reservation for callers that don't request
// incremental accounting. Connection acquisition and GROUP precede the charge.
func (p *pool) readCheckBody(ctx context.Context, c *Conn, read func() error) error {
	if core.MeteredUsenetBody(ctx) {
		return p.readMeteredBody(ctx, c, read)
	}
	settle, err := p.reserveBackgroundBody(ctx)
	if err != nil {
		return err
	}
	before := c.wireBytes()
	c.bodyStarted = false
	defer func() {
		if c.bodyStarted {
			settle(c.wireBytes() - before)
		} else {
			settle(0)
		}
	}()
	if !p.sem.startBackgroundCommand(c.prefetchYield, false) {
		return errPlaybackCheckDeferred
	}
	return read()
}

// Stat reports whether any provider has the article. A foreground health
// check runs at live priority; a background check (availability, optimistic
// post-start) runs at prefetch. It returns (false, nil) when
// every provider able to answer said 430, and an error when that could not
// be established. Providers whose STAT has been failing real downloads must
// pass a BODY header check before a 223 is accepted.
func (f *Fetcher) Stat(ctx context.Context, messageID string) (bool, error) {
	id, err := normalizeMessageID(messageID)
	if err != nil {
		return false, err
	}
	prio := commandPriority(ctx)
	err = f.each(ctx, id, "stat", routeReq{prio: prio, health: true}, func(ctx context.Context, p *pool) error {
		ok, e := p.stat(ctx, id)
		if e != nil {
			return e
		}
		if !ok {
			return ErrNoSuchArticle
		}
		if p.statTrust.isUntrusted() {
			verr := p.verifyBodyHeader(ctx, id, nil, prio)
			if errors.Is(verr, ErrNoSuchArticle) || errors.Is(verr, ErrCorrupt) {
				return ErrNoSuchArticle
			}
			return verr
		}
		return nil
	})
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, core.ErrArticleMissing):
		return false, nil
	}
	return false, err
}

// liveStatFanout is the most connections one live or readahead STAT check
// spreads over, plus connections idle right now on a provider that is not
// streaming (stat_run.go). Each worker sends shallow batches so serial
// providers can answer several batches concurrently.
const liveStatFanout = 16

// StatStream checks a set of articles with pipelined STAT, reporting each
// article to fn as soon as its fate is decided: present=true the moment any
// STAT-trusted provider answers 223 (or an untrusted provider's 223 passes BODY
// verification), and present=false once every provider that could answer said
// 430 (primary tiers first, then backfill). Results flow per pipelined batch as
// they arrive instead of waiting for the slowest batch, so a caller that only
// needs the first confirmed miss (a health check) can stop early: fn returning
// false cancels all outstanding work and StatStream returns nil.
//
// An article is never reported missing on the strength of provider errors:
// if some provider failed to answer for it, it stays undecided and
// StatStream returns the first such error after reporting everything that
// was decided. fn is called from one goroutine at a time, with ids exactly
// as the caller passed them.
func (f *Fetcher) StatStream(ctx context.Context, messageIDs []string, fn func(id string, present bool) bool) error {
	if len(messageIDs) == 0 {
		return nil
	}
	if fn == nil {
		return errors.New("usenet: StatStream without a result function")
	}
	pend := make(map[string]*statPending, len(messageIDs))
	var order []string // normalized ids, first-seen order
	for _, id := range messageIDs {
		normalized, err := normalizeMessageID(id)
		if err != nil {
			return err
		}
		if _, ok := pend[normalized]; !ok {
			pend[normalized] = &statPending{caller: id}
			order = append(order, normalized)
		}
	}
	if core.PlaybackUsenetCheckSlot(ctx) != nil {
		var firstErr error
		for _, id := range order {
			present, err := f.Stat(ctx, id)
			if err != nil {
				if errors.Is(err, core.ErrBudgetExhausted) || ctx.Err() != nil {
					return err
				}
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if !fn(pend[id].caller, present) {
				return nil
			}
		}
		return firstErr
	}
	prio := commandPriority(ctx)
	slotPrio := statSlotPriority(prio)
	ordered, balanced := f.orderSnapshot()
	all, spill := routePools(ctx, routeReq{prio: prio, health: true}, nil, ordered, balanced)
	evidence := core.ReleaseEvidenceFrom(ctx)
	completeMiss := func(id string, st *statPending) {
		if evidence != nil && st.directMisses == len(all) {
			evidence.NoteAbsent(id, evidencePoolHosts(all))
		}
	}
	if len(all) == 0 {
		return ErrNoProviders
	}
	// Providers locked out by an authentication failure cannot answer and
	// are not counted, as in eachOnce: otherwise one bad login would leave
	// every missing article undecided.
	var pools []*pool
	var firstErr error
	var cooldown core.EarliestSourceCooldown
	for _, p := range all {
		if err := p.brk.accountCooldown(); err != nil {
			cooldown.Add(err)
			continue
		}
		if err := p.brk.allow(); errors.Is(err, ErrProviderDisabled) {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", providerLabel(p.cfg), err)
			}
			continue
		}
		pools = append(pools, p)
	}
	paused := cooldown.Failure()
	if len(pools) == 0 {
		if paused != nil {
			return paused
		}
		return fmt.Errorf("%w: %w", ErrNoProviders, firstErr)
	}
	if paused != nil && firstErr == nil {
		firstErr = paused
	}
	sampleTrace := core.StatTraceFrom(ctx)
	defer func() {
		if len(pend) > 0 && firstErr != nil && !errors.Is(firstErr, ctxErr(ctx)) {
			sampleTrace.Update(func(s *core.StatTraceStats) { s.Undecided = true })
		}
	}()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Equal-priority providers (one tier) pool their connections: a tier's
	// articles are spread over all its providers and checked in parallel.
	var tiers [][]*pool
	untrusted := make(map[*pool]bool, len(pools))
	for i, p := range pools {
		untrusted[p] = p.statTrust.isUntrusted()
		if i > 0 && samePoolTier(pools[i-1], p, balanced) && untrusted[pools[i-1]] == untrusted[p] {
			tiers[len(tiers)-1] = append(tiers[len(tiers)-1], p)
			continue
		}
		tiers = append(tiers, []*pool{p})
	}
	// eligible reports whether p may still be asked about an article: not
	// asked yet, and its backbone has not already answered 430 (same store,
	// same answer).
	eligible := func(st *statPending, p *pool) bool {
		if slices.Contains(st.asked, p.key) {
			return false
		}
		b := p.backbone()
		return b == "" || !slices.Contains(st.backbones, b)
	}
	eligibleIn := func(st *statPending, ps []*pool) bool {
		for _, p := range ps {
			if eligible(st, p) {
				return true
			}
		}
		return false
	}
	// statWorkers is how many connections one pass over n ids uses on p.
	statWorkers := func(p *pool, n int) int {
		if n <= 0 {
			return 0
		}
		if prio == core.PriorityPrefetch {
			pipeLimit := statDepth(core.PriorityPrefetch, p.statLimiter.limit(), false)
			connBudget := min(p.target()-1, p.sem.stats().PrefetchMax)
			return max(1, min(prefetchStatFanout, connBudget, (n+pipeLimit-1)/pipeLimit))
		}
		// Live and readahead checks fan out over the provider's connections,
		// keeping one free for body reads of streams in flight.
		return max(1, min(liveStatFanout, p.target()-1, n))
	}
	finalMiss := func(st *statPending) bool {
		return paused == nil && !st.uncertain && !eligibleIn(st, pools)
	}
	trace := core.StatTraceFrom(ctx)
	if trace != nil {
		started := time.Now()
		_, moved := demoteBeyondRetention(postAge(core.PostedAtFrom(ctx)), ordered)
		defer trace.Update(func(s *core.StatTraceStats) {
			s.Wall = time.Since(started)
			s.RetentionDemoted = max(s.RetentionDemoted, moved)
		})
	}
	// Workers of a finished pass may still be answering a straggler batch
	// that a re-send already answered; they end with ctx.
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	live := prio != core.PriorityPrefetch
	for _, tier := range tiers {
		for len(pend) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			// Spread the articles still open in this tier over its providers,
			// preferring providers that can start now and then balancing
			// assigned IDs against their worker capacities. A retry round
			// sends a 430 only to peers on a different backbone.
			passes := make([]*poolPass, len(tier))
			capacity := make([]int, len(tier))
			ready := make([]bool, len(tier))
			for i, p := range tier {
				passes[i] = &poolPass{p: p}
				capacity[i] = statWorkers(p, len(pend))
				ready[i] = p.spare(slotPrio, time.Time{}) > 0
			}
			assigned := 0
			for _, id := range order {
				st, ok := pend[id]
				if !ok {
					continue
				}
				best := -1
				for i, p := range tier {
					if !eligible(st, p) {
						continue
					}
					if best < 0 || (ready[i] && !ready[best]) ||
						(ready[i] == ready[best] && len(passes[i].ids)*capacity[best] < len(passes[best].ids)*capacity[i]) {
						best = i
					}
				}
				if best < 0 {
					continue
				}
				passes[best].ids = append(passes[best].ids, id)
				st.asked = append(st.asked, tier[best].key)
				assigned++
			}
			if assigned == 0 {
				break
			}
			var active []*poolPass
			for _, ps := range passes {
				if len(ps.ids) > 0 {
					active = append(active, ps)
				}
			}
			// Each provider's ids go into one shared queue its workers pull
			// shallow batches from (stat_run.go). Viewer-facing passes add
			// workers for connections idle right now beyond the usual
			// fan-out, spreading the ids evenly over all of them.
			passStart := time.Now()
			requests := make(chan statReq)
			replies := make(chan statReply)
			done := make(chan struct{})
			runs := make([]*statRun, 0, len(active))
			worker := 0
			for _, ps := range active {
				p := ps.p
				n := len(ps.ids)
				base := statWorkers(p, n)
				depth := statDepth(prio, p.statLimiter.limit(), live && p.statPipe.together())
				if depth == 1 {
					depth = statSequentialBatchSize
					if !live {
						depth = prefetchStatPipelineLimit
					}
				}
				extra := 0
				if live {
					extra = min(p.statIdleConns(), (n+depth-1)/depth, p.target()-1) - base
					if extra > 0 && !p.statCanBorrow(slotPrio, true) {
						extra = 0
					}
					extra = max(extra, 0)
				}
				pull := min(depth, (n+base+extra-1)/(base+extra))
				if untrusted[p] {
					ps.claimed = make(map[string]bool)
				}
				run := newStatRun(ps, pull, live, passStart)
				runs = append(runs, run)
				for i := range base + extra {
					workers.Add(1)
					go func(id int, extra bool) {
						defer workers.Done()
						statWorker(ctx, run, id, extra, slotPrio, requests, replies, done)
					}(worker, i >= base)
					worker++
				}
			}
			// dispatch hands parked workers of r new batches, or releases
			// them once r is finished.
			dispatch := func(r *statRun) {
				for len(r.parked) > 0 {
					w := r.next(time.Now())
					if w == nil {
						if r.finished() {
							for _, resp := range r.parked {
								resp <- nil
							}
							r.parked = nil
						}
						return
					}
					r.parked[0] <- w
					r.parked = r.parked[1:]
				}
			}
			var passResent, passWon int
			var passWait time.Duration
			stopped := false
			// handle applies one batch's answers; fn returning false sets
			// stopped.
			handle := func(rep statReply) {
				r, w := rep.run, rep.w
				ps := r.ps
				p := ps.p
				r.inflight = slices.DeleteFunc(r.inflight, func(x *statWork) bool { return x == w })
				for _, id := range w.ids {
					r.copies[id]--
				}
				switch {
				case errors.Is(rep.err, errStatNoSpare):
					// Not sent. A batch goes back to the front of the
					// queue; a re-send is tried again shortly.
					if w.hedge {
						r.noRoom(w, time.Now())
					} else {
						var back []string
						for _, id := range w.ids {
							if !r.answered[id] && !r.queued[id] {
								back = append(back, id)
								r.queued[id] = true
							}
						}
						r.queue = append(back, r.queue...)
					}
				case rep.err != nil:
					r.senders[rep.worker] = true
					if firstErr == nil {
						firstErr = rep.err
					}
					if !errors.Is(rep.err, ErrProviderDisabled) && !errors.Is(rep.err, ErrAuthFailed) {
						// A provider error means a negative from another
						// provider cannot prove global absence for these
						// articles, unless another copy of the batch is
						// answered (settle).
						for _, id := range w.ids {
							if !r.answered[id] {
								r.errored[id] = true
							}
						}
					}
				default:
					r.senders[rep.worker] = true
					r.last = time.Now()
					r.lats = append(r.lats, rep.took)
					if w.hedge {
						passResent += len(w.ids)
						passWait = max(passWait, w.waited)
					}
					if p == spill {
						p.spillovers.Add(1)
						spill = nil // one spill per pass, however many batches
					}
					backbone := p.backbone()
					for _, id := range w.ids {
						ok, answered := rep.values[id]
						if !answered || r.answered[id] {
							continue
						}
						r.answered[id] = true
						if w.hedge {
							passWon++
						}
						st, still := pend[id]
						if !still || stopped {
							continue
						}
						if !ok {
							st.missed = true
							st.directMisses++
							f.noteMissing(id, p)
							if backbone != "" {
								st.backbones = append(st.backbones, backbone)
							}
							// A 430 is final once no provider in this or a
							// later tier is left to ask (and no earlier
							// provider failed to answer): report it now
							// rather than waiting for the slowest batch.
							if finalMiss(st) {
								delete(pend, id)
								completeMiss(id, st)
								if !fn(st.caller, false) {
									stopped = true
								}
							}
							continue
						}
						if ps.claimed != nil {
							ps.claimed[id] = true
							continue
						}
						delete(pend, id)
						if !fn(st.caller, true) {
							stopped = true
						}
					}
				}
				for _, id := range w.ids {
					if r.settle(id) {
						if st, ok := pend[id]; ok {
							st.uncertain = true
						}
					}
				}
			}
			finished := func() bool {
				for _, r := range runs {
					if !r.finished() {
						return false
					}
				}
				return true
			}
			for !stopped && !finished() {
				// Wake for the earliest straggler re-send an idle worker
				// could take.
				var wake <-chan time.Time
				var timer *time.Timer
				var at time.Time
				for _, r := range runs {
					if len(r.parked) == 0 {
						continue
					}
					if t := r.wakeAt(); !t.IsZero() && (at.IsZero() || t.Before(at)) {
						at = t
					}
				}
				if !at.IsZero() {
					timer = time.NewTimer(max(time.Until(at), 0))
					wake = timer.C
				}
				select {
				case <-ctx.Done():
					stopped = true
				case req := <-requests:
					r := req.run
					switch w := r.next(time.Now()); {
					case w != nil:
						req.resp <- w
					case r.finished():
						req.resp <- nil
					default:
						r.parked = append(r.parked, req.resp)
					}
				case rep := <-replies:
					handle(rep)
					if !stopped {
						dispatch(rep.run)
					}
				case <-wake:
					for _, r := range runs {
						dispatch(r)
					}
				}
				if timer != nil {
					timer.Stop()
				}
			}
			close(done)
			if trace != nil {
				conns, depth := 0, 0
				for _, r := range runs {
					conns += len(r.senders)
					if len(r.senders) > 0 {
						depth = max(depth, r.pull)
					}
				}
				trace.Update(func(s *core.StatTraceStats) {
					s.Conns = max(s.Conns, conns)
					s.Depth = max(s.Depth, depth)
					s.Resent += passResent
					s.ResentWon += passWon
					s.ResentWait = max(s.ResentWait, passWait)
				})
			}
			// Keep observations from completed batches even when the pass
			// was interrupted before the remaining workers could reply.
			if err := ctx.Err(); err != nil {
				return err
			}
			if stopped {
				cancel()
				return nil
			}
			for _, ps := range active {
				if len(ps.claimed) == 0 {
					continue
				}
				claimed := make([]string, 0, len(ps.claimed))
				for _, id := range order {
					if ps.claimed[id] {
						if _, still := pend[id]; still {
							claimed = append(claimed, id)
						}
					}
				}
				if f.verifyUntrustedStatClaims(ctx, ps.p, claimed, finalMiss, &firstErr, pend, fn) {
					cancel()
					return nil
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	undecided := false
	for _, id := range order {
		st, still := pend[id]
		if !still {
			continue
		}
		if st.missed && finalMiss(st) {
			completeMiss(id, st)
			if !fn(st.caller, false) {
				return nil
			}
		} else {
			undecided = true
		}
	}
	if undecided {
		if firstErr != nil {
			return firstErr
		}
		return ErrNoProviders
	}
	return nil
}

// StatMany checks a set of articles while pipelining commands over available
// connections within a provider tier. Missing articles are retried through
// the provider chain, preserving block-account backfill.
// Results are keyed by the message-ids exactly as given. If an error leaves
// any articles undecided, those IDs are absent from the result.
func (f *Fetcher) StatMany(ctx context.Context, messageIDs []string) (map[string]bool, error) {
	result := make(map[string]bool, len(messageIDs))
	if len(messageIDs) == 0 {
		return result, nil
	}
	seen := make(map[string]bool, len(messageIDs))
	err := f.StatStream(ctx, messageIDs, func(id string, present bool) bool {
		if normalized, nerr := normalizeMessageID(id); nerr == nil {
			seen[normalized] = present
		}
		return true
	})
	for _, id := range messageIDs {
		normalized, nerr := normalizeMessageID(id)
		if nerr != nil {
			return nil, nerr
		}
		if present, checked := seen[normalized]; checked {
			result[id] = present
		}
	}
	return result, err
}

// WarmPlayConnection uses one available slot on the first serving tier.
func (f *Fetcher) WarmPlayConnection(ctx context.Context) error {
	f.mu.RLock()
	var primary []*pool
	if len(f.tiers) > 0 {
		primary = f.tiers[0]
	}
	f.mu.RUnlock()
	for _, p := range primary {
		if p.brk.idleAllowed() != nil || !p.warmMu.TryLock() {
			continue
		}
		defer p.warmMu.Unlock()
		return p.warmLocked(ctx, 1, true)
	}
	return nil
}

// Warm dials, negotiates TLS, and authenticates idle connections before a
// playback request needs them. perProvider is clamped to each provider pool.
func (f *Fetcher) Warm(ctx context.Context, perProvider int) error {
	if perProvider < 1 {
		return nil
	}
	f.mu.RLock()
	pools := append([]*pool(nil), f.pools...)
	f.mu.RUnlock()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var first error
	for _, p := range pools {
		wg.Add(1)
		go func(p *pool) {
			defer wg.Done()
			if err := p.warm(ctx, perProvider); err != nil {
				mu.Lock()
				if first == nil {
					first = fmt.Errorf("usenet: warm %s: %w", providerLabel(p.cfg), err)
				}
				mu.Unlock()
			}
		}(p)
	}
	wg.Wait()
	return first
}

// each runs op against providers in order until one succeeds, and turns the
// collected failures into the right error.
func (f *Fetcher) each(ctx context.Context, id, kind string, req routeReq, op func(context.Context, *pool) error) error {
	var swapped bool
	err := f.eachOnce(ctx, id, kind, req, op, &swapped)
	if swapped && err != nil && !errors.Is(err, core.ErrArticleMissing) && ctxErr(ctx) == nil {
		// A pool was replaced by Update while we were using it: go again
		// over the current providers.
		err = f.eachOnce(ctx, id, kind, req, op, &swapped)
	}
	// Only after every provider was tried may a BODY wait for recovery. Healthy
	// backfill remains immediate; missing/corrupt/auth failures never enter this
	// loop. One fixed budget spans all probes, so a broken provider cannot turn
	// retries into an unbounded wave. STAT/health probes keep their fast failure.
	if kind == "fetch-body" && errors.Is(err, ErrProviderBackoff) && core.SourceRetryAt(err).IsZero() && ctxErr(ctx) == nil {
		recovery, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		lastBackoff := err
		for pass := 0; pass < 8 && errors.Is(err, ErrProviderBackoff) && recovery.Err() == nil; pass++ {
			lastBackoff = err
			knownMissing := f.misses.get(id)
			var candidate *pool
			var soonest time.Duration
			for _, p := range f.order() {
				if (p.cfg.Backfill && unmeteredPrefetch(ctx, kind)) || slices.Contains(knownMissing, p.key) {
					continue
				}
				if delay, ok := p.brk.recoveryDelay(); ok && (candidate == nil || delay < soonest) {
					candidate, soonest = p, delay
				}
			}
			if candidate == nil {
				if debuggate.Enabled(ctx, f.log) {
					f.log.Debug("usenet: breaker recovery unavailable", "pass", pass+1)
				}
				break
			}
			if debuggate.Enabled(ctx, f.log) {
				f.log.Debug("usenet: breaker recovery wait",
					"pass", pass+1,
					"delay", soonest,
				)
			}
			if candidate.brk.waitReady(recovery) != nil {
				break
			}
			err = f.eachOnce(recovery, id, kind, req, op, &swapped)
		}
		if ctxErr(ctx) != nil {
			return ctxErr(ctx)
		}
		if recovery.Err() != nil && errors.Is(err, context.DeadlineExceeded) {
			return lastBackoff
		}
	}
	return err
}

// Only cache-fill BODY requests exclude block accounts entirely. A
// viewer's missing-article fallback and standalone health checks keep their
// existing provider chain.
func unmeteredPrefetch(ctx context.Context, kind string) bool {
	return (kind == "body" || kind == "fetch-body") && core.IsUsenetCacheFill(ctx)
}

// eachOnce is one pass over the providers, in route order for req. It sets
// *swapped when a pool turned out to be closed by a concurrent Update.
func (f *Fetcher) eachOnce(ctx context.Context, id, kind string, req routeReq, op func(context.Context, *pool) error, swapped *bool) error {
	known := f.misses.get(id)
	var hint *core.ProviderMissHint
	if kind == "fetch-body" && !core.IsBackgroundCheck(ctx) {
		hint = core.ProviderMissHintFrom(ctx)
	}
	ordered, balanced := f.orderSnapshot()
	routeOrder := ordered
	var paid []*pool
	if kind == "fetch-body" && core.IsStartupArticle(ctx) {
		unmetered := make([]*pool, 0, len(ordered))
		for _, p := range ordered {
			if p.cfg.Backfill || p.cfg.Metered {
				paid = append(paid, p)
			} else {
				unmetered = append(unmetered, p)
			}
		}
		routeOrder = unmetered
		paid, _ = demoteBeyondRetention(postAge(core.PostedAtFrom(ctx)), paid)
		paid = demoteMissed(hint, paid, balanced)
	}
	pools, spill := routePools(ctx, req, known, routeOrder, balanced)
	pools = append(pools, paid...)
	blockExcluded := false
	if unmeteredPrefetch(ctx, kind) {
		pools = slices.DeleteFunc(slices.Clone(pools), func(p *pool) bool {
			if p.cfg.Backfill && !slices.Contains(known, p.key) {
				blockExcluded = true
			}
			return p.cfg.Backfill
		})
	}
	if len(pools) == 0 {
		return ErrNoProviders
	}
	// Retention routing (retention.go): the post's age teaches each
	// provider's retention, and providers past it were moved back by route.
	var age time.Duration
	var lacking, asked []*pool
	if hint != nil {
		age = postAge(hint.PostedAt())
		for _, p := range pools {
			if p.retention.lacks(age) {
				lacking = append(lacking, p)
			}
		}
	}
	evidence := core.ReleaseEvidenceFrom(ctx)
	directMisses := 0
	var cooldown core.EarliestSourceCooldown
	var (
		answered, missing int
		lastErr, corrupt  error
		// lastMissing is the last provider's "no such article" reply, kept
		// so the final missing error preserves the original NNTP code
		// (430 vs the 451 takedown some providers answer): both map to
		// ErrNoSuchArticle for the retry/failover decision, but the code
		// must stay observable in errors/logs/health reasons.
		lastMissing error
		prevReason  string
	)
	debug := debuggate.Enabled(ctx, f.log)
	// After a refusal, opening articles can race spare unmetered connections.
	raceable := req.race != nil && startupRaceWanted(ctx, kind)
	refusals := 0
	race := func(from int) (served bool, err error) {
		raceable = false
		out := req.race(ctx, pools[from:], known)
		for _, m := range out.missing {
			// The same bookkeeping as a "no" in the loop below. The loop
			// counts these providers when it skips them as known.
			q := m.p
			directMisses++
			lastMissing = m.err
			// A provider skipped for capacity or policy did not answer
			// this race. Leave it eligible for the ordinary loop.
			f.misses.add(id, q.key)
			known = append(known, q.key)
			if hint != nil {
				hint.Miss(q.key)
				if age > 0 && hint.WholeFileMiss(q.key) {
					q.retention.noteWholeMiss(age)
				}
			}
		}
		w := out.winner
		if w == nil {
			if cerr := ctxErr(ctx); cerr != nil {
				core.StatTraceFrom(ctx).Update(func(s *core.StatTraceStats) { s.Undecided = true })
				return false, cerr
			}
			return false, nil
		}
		evidence.NoteHost(w.cfg.Host)
		if hint != nil {
			hint.Hit(w.key)
			w.retention.noteHit(age)
		}
		return true, nil
	}
	if raceable {
		for _, p := range pools {
			if slices.Contains(known, p.key) {
				refusals++
			}
		}
		if refusals >= startupRaceAfter {
			if served, err := race(0); served || err != nil {
				return err
			}
		}
	}
	var claim func()
providers:
	for i := 0; i < len(pools); i++ {
		p := pools[i]
		releaseClaim := claim
		claim = nil
		if slices.Contains(known, p.key) {
			if releaseClaim != nil {
				releaseClaim()
			}
			answered++
			missing++
			continue
		}
		if err := p.brk.accountCooldown(); err != nil {
			if releaseClaim != nil {
				releaseClaim()
			}
			cooldown.Add(err)
			continue
		}
		if err := p.brk.allow(); errors.Is(err, ErrProviderDisabled) {
			if releaseClaim != nil {
				releaseClaim()
			}
			lastErr = fmt.Errorf("%s: %w", providerLabel(p.cfg), err)
			if debug {
				prevReason = "disabled"
			}
			continue
		}
		if prevReason != "" {
			f.log.Debug("usenet: provider failover", "kind", kind, "reason", prevReason)
			prevReason = ""
		}
		answered++
		if lacking != nil {
			asked = append(asked, p)
		}
		attemptCtx := ctx
		if p == spill && (p.cfg.Backfill || p.cfg.Metered) {
			attemptCtx = context.WithValue(ctx, throughputPromotionKey{}, true)
		}
		if releaseClaim != nil {
			attemptCtx = context.WithValue(attemptCtx, bodySpillClaimKey{}, releaseClaim)
		}
		backup := -1
		var releaseBackup func()
		if kind == "fetch-body" && req.joinable != nil && !p.cfg.Backfill &&
			slices.ContainsFunc(pools[i+1:], func(q *pool) bool {
				return !q.cfg.Backfill && q.cfg.Priority > p.cfg.Priority
			}) {
			attemptCtx = context.WithValue(attemptCtx, bodyCapacitySpillKey{}, func(undo bool) bool {
				if undo {
					if releaseBackup != nil {
						releaseBackup()
						backup, releaseBackup = -1, nil
					}
					return false
				}
				if releaseBackup == nil {
					backup, releaseBackup = claimBodySpill(ctx, p, req.prio, pools[i+1:], known)
				}
				return backup >= 0
			})
		}
	attempts:
		for attempt := 0; attempt <= f.o.Retries; attempt++ {
			err := op(attemptCtx, p)
			if releaseClaim != nil {
				releaseClaim()
			}
			cerr := ctxErr(ctx)
			if releaseBackup != nil && (err != errBodyCapacitySpill || cerr != nil) {
				releaseBackup()
				releaseBackup = nil
			}
			if err == nil {
				if kind == "body" || kind == "fetch-body" {
					evidence.NoteHost(p.cfg.Host)
				}
				if hint != nil {
					hint.Hit(p.key)
					p.retention.noteHit(age)
					if lacking != nil {
						hint.NoteRetentionRouting(retentionAvoided(ordered, lacking, asked, known, p))
					}
				}
				if p == spill {
					p.spillovers.Add(1)
				}
				if (kind == "body" || kind == "fetch-body") && p.cfg.Backfill && missing > 0 {
					p.backfillSaves.Add(1)
				}
				return nil
			}
			if cerr != nil {
				if lastErr != nil || corrupt != nil || cooldown.Failure() != nil ||
					lastMissing != nil && !errors.Is(lastMissing, ErrNoSuchArticle) {
					core.StatTraceFrom(ctx).Update(func(s *core.StatTraceStats) { s.Undecided = true })
				}
				return cerr
			}
			switch {
			case err == errBodyCapacitySpill:
				// Keep the primary in the fallback chain if the backup fails.
				answered--
				if lacking != nil {
					asked = asked[:len(asked)-1]
				}
				spill = pools[i+1+backup]
				claim = releaseBackup
				pools = slices.Concat(pools[:i], promotePool(pools[i:], backup+1))
				if debug {
					prevReason = "connection_limit"
				}
				i--
				continue providers
			case errors.Is(err, errSpeculativePause):
				lastErr = fmt.Errorf("%s: %w", providerLabel(p.cfg), err)
				break attempts
			case errors.Is(err, core.ErrBudgetExhausted), errors.Is(err, ErrArticleDecodeLimit):
				return err
			case errors.Is(err, errArticleSlotMismatch):
				// Identity is specific to the calling NZB's slot. Do not
				// memoize this as a provider-wide miss for the message ID.
				missing++
				lastMissing = err
				if debug {
					prevReason = "slot_mismatch"
				}
				break attempts
			case errors.Is(err, ErrNoSuchArticle):
				directMisses++
				missing++
				lastMissing = err
				same := f.noteMissing(id, p)
				// The rest of this pass skips p's backbone siblings too.
				known = append(known, same...)
				if hint != nil {
					hint.Miss(p.key)
					for _, k := range same {
						hint.Miss(k)
					}
					if age > 0 && hint.WholeFileMiss(p.key) {
						p.retention.noteWholeMiss(age)
					}
				}
				if debug {
					prevReason = "missing"
				}
				if refusals++; raceable && refusals >= startupRaceAfter {
					if served, err := race(i + 1); served || err != nil {
						return err
					}
				}
				break attempts
			case errors.Is(err, ErrInvalidMessageID):
				return err
			case errors.Is(err, ErrCorrupt):
				corrupt = fmt.Errorf("%s: %w", providerLabel(p.cfg), err)
				if debug {
					prevReason = "corrupt"
				}
				break attempts
			case errors.Is(err, ErrProviderDisabled), errors.Is(err, ErrAuthFailed):
				// Locked out mid-request (bad credentials): cannot answer.
				answered--
				lastErr = fmt.Errorf("%s: %w", providerLabel(p.cfg), err)
				if debug {
					prevReason = "auth_disabled"
				}
				break attempts
			case errors.Is(err, ErrPoolClosed):
				*swapped = true
				lastErr = fmt.Errorf("%s: %w", providerLabel(p.cfg), err)
				if debug {
					prevReason = "pool_closed"
				}
				break attempts
			case errors.Is(err, ErrProviderBackoff):
				if !core.SourceRetryAt(err).IsZero() {
					cooldown.Add(err)
					answered--
					break attempts
				}
				lastErr = fmt.Errorf("%s: %w", providerLabel(p.cfg), err)
				if debug {
					prevReason = "backoff"
				}
				break attempts
			default:
				lastErr = fmt.Errorf("%s: %w", providerLabel(p.cfg), err)
				if isTimeoutError(err) {
					if debug {
						prevReason = "timeout"
					}
					break attempts
				}
				// This failure may have just opened the breaker. Observe that
				// here: the next attempt can outlive a short backoff and send
				// another command whose error is not backoff, which ends the
				// fixed recovery budget early.
				if aerr := p.brk.allow(); errors.Is(aerr, ErrProviderBackoff) {
					lastErr = fmt.Errorf("%s: %w", providerLabel(p.cfg), aerr)
					if debug {
						prevReason = "backoff"
					}
					break attempts
				}
				if debug {
					f.log.Debug("usenet: transient error; retrying", "attempt", attempt+1, "outcome", logredact.ErrorKind(err))
					prevReason = "error"
				}
			}
		}
	}
	if paused := cooldown.Failure(); paused != nil && answered == missing && corrupt == nil {
		return paused
	}
	switch {

	case answered > 0 && missing == answered:
		if blockExcluded {
			return fmt.Errorf("%s: %w", id, core.ErrUnmeteredArticleUnavailable)
		}
		miss := fmt.Errorf("%s: %w", id, core.ErrArticleMissing)
		if lastMissing != nil {
			// Keep the original NNTP reply available through errors.As.
			miss = fmt.Errorf("%s: %w: %w", id, core.ErrArticleMissing, lastMissing)
		}
		if evidence != nil && directMisses == len(pools) {
			hosts := evidencePoolHosts(pools)
			evidence.NoteAbsent(id, hosts)
			miss = core.WithConfirmedArticleAbsence(miss, hosts)
		}
		return miss
	case answered == 0:
		return fmt.Errorf("%w: %w", ErrNoProviders, lastErr)
	case corrupt != nil && lastErr == nil:
		return corrupt
	case corrupt != nil:
		return errors.Join(corrupt, lastErr)
	}
	return lastErr
}

// HasUsableProvider reports whether at least one enabled Usenet provider is
// not locked out after an authentication failure.
func (f *Fetcher) HasUsableProvider() bool {
	if f == nil {
		return false
	}
	f.mu.RLock()
	pools := f.pools
	f.mu.RUnlock()
	for _, p := range pools {
		if !errors.Is(p.brk.allow(), ErrProviderDisabled) {
			return true
		}
	}
	return false
}

// Stats returns a snapshot per enabled provider, in configuration order.
func (f *Fetcher) Stats() []ProviderStats {
	f.mu.RLock()
	pools := f.pools
	f.mu.RUnlock()
	out := make([]ProviderStats, 0, len(pools))
	for _, p := range pools {
		out = append(out, p.stats())
	}
	return out
}

// MaxConnections is the sum of all enabled primary providers' connection
// limits on this node: the configured counts, or this node's shares of
// them when SetConnectionShare divides them among cluster nodes.
func (f *Fetcher) MaxConnections() int {
	f.mu.RLock()
	defer f.mu.RUnlock()
	n := 0
	for _, p := range f.pools {
		if !p.cfg.Backfill {
			n += p.target()
		}
	}
	return n
}

// ReadAheadConnections reports how many PriorityReadahead fetches usable
// non-backfill providers can serve concurrently on this node. Each top-tier
// primary pool contributes its live semaphore size (reflecting cluster shares
// and learned server caps) minus its reserved live slot (at least one on a
// single-socket pool); lower-priority primary tiers contribute up to half their
// slots while no live viewer uses them, matching spill.go's quiet spillover
// rule. Backfill (block) accounts and unreachable/disabled pools contribute 0.
func (f *Fetcher) ReadAheadConnections() int {
	conns, _ := f.readAheadCapacity(false, false)
	return conns
}

// ReadAheadSlots is ReadAheadConnections counting each head-tier pool's
// read-ahead connections twice when a second pipelined BODY pays there (see
// pool.pipelinePays): a single active reader may then queue that many fetches.
func (f *Fetcher) ReadAheadSlots() int {
	_, slots := f.readAheadCapacity(true, false)
	return slots
}

// PlaybackAssistConnections includes spare-capable regular backup pools in
// the active reader's existing concurrency budget. Admission is still per pool.
func (f *Fetcher) PlaybackAssistConnections() int {
	conns, _ := f.readAheadCapacity(false, true)
	return conns
}

func (f *Fetcher) readAheadCapacity(includePipeline, assisted bool) (conns, slots int) {
	if f == nil {
		return 0, 0
	}
	f.mu.RLock()
	tiers := f.tiers
	f.mu.RUnlock()
	headTier := -1
	for rank, tier := range tiers {
		for _, p := range tier {
			if p.cfg.Backfill || !p.serves() {
				continue
			}
			ss := p.sem.stats()
			if ss.Size <= 0 {
				continue
			}
			if headTier < 0 {
				headTier = rank
			}
			if rank == headTier || assisted {
				if ss.Size >= 2 {
					n := ss.Size - 1
					conns += n
					if includePipeline && f.PipelineDepth() >= 2 && p.pipelinePays() {
						n *= 2
					}
					slots += n
				} else {
					conns++
					slots++
				}
				continue
			}
			if ss.Live == 0 && ss.Waiting[core.PriorityLive] == 0 {
				conns += ss.Size / 2
				slots += ss.Size / 2
			}
		}
	}
	return conns, slots
}

// PrefetchConnections reports how many PriorityPrefetch connections usable
// top-tier primary providers can serve concurrently on this node. Each
// top-tier primary pool contributes its semaphore's current prefetch limit
// after applying the configured background share, cluster shares, and learned
// server caps.
// Lower-priority backup tiers are excluded because validation STAT passes
// always hit the primary tier first. Backfill (block) accounts and
// unreachable/disabled pools contribute 0.
func (f *Fetcher) PrefetchConnections() int {
	if f == nil {
		return 0
	}
	f.mu.RLock()
	tiers := f.tiers
	f.mu.RUnlock()
	headTier := -1
	total := 0
	for rank, tier := range tiers {
		for _, p := range tier {
			if p.cfg.Backfill || !p.serves() {
				continue
			}
			ss := p.sem.stats()
			if ss.Size <= 0 {
				continue
			}
			if headTier < 0 {
				headTier = rank
			}
			if rank == headTier {
				total += ss.PrefetchMax
			}
		}
		if headTier >= 0 {
			break
		}
	}
	return total
}

// readAheadGateSamples, readAheadGateOpen and readAheadGateClose decide
// when a second pipelined read-ahead BODY pays on a provider: the command
// round trip must be a large share of a whole article fetch, or the second
// reply only waits behind the first transfer.
// The gate opens above readAheadGateOpen and closes below readAheadGateClose,
// so a ratio near the middle does not toggle it; links measured so far sit
// far from both (about 0.09 bandwidth-bound, about 0.6 at 80 ms with fast
// sockets). Only samples from the last readAheadGateIdle count, and all
// readAheadGateSamples must be that recent: older ones say nothing about the
// current path.
const (
	readAheadGateSamples = 16
	readAheadGateOpen    = 0.30
	readAheadGateClose   = 0.20
	readAheadGateIdle    = time.Minute
)

// soloSample is the first reply of one BODY batch.
type soloSample struct {
	at         time.Time
	rtt, fetch time.Duration
}

// addSoloLocked records the first reply of a BODY batch. latMu must be held.
func (p *pool) addSoloLocked(rtt, fetch time.Duration) {
	p.addSoloAtLocked(time.Now(), rtt, fetch)
}

func (p *pool) addSoloAtLocked(at time.Time, rtt, fetch time.Duration) {
	p.solo[p.soloNext] = soloSample{at: at, rtt: rtt, fetch: fetch}
	p.soloNext = (p.soloNext + 1) % len(p.solo)
}

// pipelinePays reports whether a second pipelined read-ahead BODY pays on
// this provider: its recent round trip is a large share of an article fetch.
func (p *pool) pipelinePays() bool {
	p.latMu.Lock()
	defer p.latMu.Unlock()
	since := time.Now().Add(-readAheadGateIdle)
	var rtt, fetch time.Duration
	for _, s := range p.solo {
		if !s.at.After(since) {
			p.pipeOpen = false
			return false
		}
		rtt += s.rtt
		fetch += s.fetch
	}
	if fetch <= 0 {
		p.pipeOpen = false
		return false
	}
	ratio := float64(rtt) / float64(fetch)
	if p.pipeOpen {
		p.pipeOpen = ratio >= readAheadGateClose
	} else {
		p.pipeOpen = ratio > readAheadGateOpen
	}
	return p.pipeOpen
}

// PipelineDepth is the normal read-ahead BODY depth ceiling per connection.
// Background fetches use one; repair bursts may use the configured larger depth.
// This is a policy diagnostic, not current socket occupancy.
func (f *Fetcher) PipelineDepth() int { return min(f.o.BodyPipelineDepth, 2) }

// SetConnectionShare divides provider connection limits among cluster
// nodes: share receives a provider's configured connection count (the
// account-wide limit) and returns this node's part of it, clamped to
// 1..configured. Nil restores the configured counts (a standalone server).
// Pools resize in place and gracefully (see pool.setShare); providers
// added later by Update get their share as they are created. Call it again
// whenever membership changes.
func (f *Fetcher) SetConnectionShare(share func(configured int) int) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.share = share
	pools := slices.Clone(f.pools)
	f.mu.Unlock()
	for _, p := range pools {
		p.setShare(shareFor(share, p.size))
	}
}

func shareFor(share func(int) int, configured int) int {
	if share == nil {
		return 0
	}
	return min(max(share(configured), 1), configured)
}

// Close closes every pool. Further requests fail with ErrNoProviders.
func (f *Fetcher) Close() error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil
	}
	f.closed = true
	if f.changed != nil {
		close(f.changed)
		f.changed = nil
	}
	pools := append(slices.Clone(f.pools), f.retired...)
	f.pools, f.tiers, f.retired = nil, nil, nil
	f.mu.Unlock()
	for _, p := range pools {
		p.close()
	}
	return nil
}

// checkBodyDrainMax is the largest announced part size whose remainder
// CheckBodyPart drains to keep the connection reusable. Bigger articles
// are abandoned by closing the connection instead: draining ~1 MiB would
// delay the health verdict on the Play critical path, while the redial
// happens off that path (the warm-floor janitor replaces the connection
// in the background). BenchmarkCheckBody measures both strategies.
var checkBodyDrainMax int64 = 128 << 10

// CheckBody verifies actual BODY availability without downloading a full
// article. See CheckBodyPart.
func (f *Fetcher) CheckBody(ctx context.Context, messageID string, groups []string, prio core.Priority) error {
	return f.CheckBodyPart(ctx, messageID, groups, prio, core.ArticlePart{})
}

// CheckBodyPart verifies that BODY really serves the expected yEnc part:
// providers often answer 223 to STAT while BODY returns a 451/430 DMCA
// takedown. It reads only the =ybegin/=ypart header lines (bounded, so a
// malicious unterminated line cannot consume memory), checks them against
// want where want is known (zero fields are unchecked), and then either
// drains the remainder to keep the connection reusable during playback.
// Other header checks drain small remainders and close connections with
// larger unread articles. It returns an error
// wrapping core.ErrArticleMissing when every provider answered 430/451,
// and ErrCorrupt when a provider served something that is not the
// expected yEnc part.
func (f *Fetcher) CheckBodyPart(ctx context.Context, messageID string, groups []string, prio core.Priority, want core.ArticlePart) error {
	id, err := normalizeMessageID(messageID)
	if err != nil {
		return err
	}
	return f.each(ctx, id, "body", routeReq{prio: routePriority(ctx, prio)}, func(ctx context.Context, p *pool) error {
		return p.checkBodyHeader(ctx, id, groups, prio, want)
	})
}

// probeBodyHeader validates the yEnc header at the start of an open BODY
// response and leaves the connection either drained (reusable) or closed.
func probeBodyHeader(c *Conn, reader *BodyReader, maxPart int64, want core.ArticlePart, keepWarm bool) error {
	hdr, err := readYencHeader(c)
	if err == nil {
		err = validateYencHeader(hdr, maxPart, want)
	}
	if err == nil && (keepWarm || hdr.PartSize() <= checkBodyDrainMax) {
		return drainBodyBounded(c, reader, maxEncodedBody(hdr.PartSize()))
	}
	_ = c.Close()
	reader.finish(nil)
	return err
}

// maxEncodedBody bounds the wire size of a BODY reply carrying a decoded
// part of n bytes: yEnc at most doubles it, plus headers and line endings.
func maxEncodedBody(n int64) int64 { return 2*n + (64 << 10) }

// reserveBackgroundBody admits one background BODY read against the daily
// byte allowance before it goes out. The cost is unknown until the reply
// arrives, so it reserves the worst case for the provider's largest article;
// the returned settle hands back what the read did not move. Foreground
// reads are not metered.
func (p *pool) reserveBackgroundBody(ctx context.Context) (settle func(used int64), err error) {
	if !core.IsBackgroundCheck(ctx) {
		return func(int64) {}, nil
	}
	return core.ReserveBackground(ctx, "bytes", "usenet", maxEncodedBody(p.o.MaxArticleSize))
}

// readBoundedLine reads one CRLF line straight from the connection buffer,
// dot-unstuffed, reporting the "." terminator. A line longer than the
// buffer is an error rather than an unbounded allocation.
func readBoundedLine(c *Conn) (line []byte, terminator bool, err error) {
	raw, err := c.r.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		return nil, false, fmt.Errorf("%w: overlong line in BODY probe", ErrCorrupt)
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, false, err
	}
	line = bytes.TrimRight(raw, "\r\n")
	if len(line) == 1 && line[0] == '.' {
		return nil, true, nil
	}
	if len(line) > 0 && line[0] == '.' {
		line = line[1:]
	}
	return line, false, nil
}

func nextLineIsYencPart(c *Conn) bool {
	const prefix = "=ypart "
	next, _ := c.r.Peek(len(prefix))
	return bytes.Equal(next, []byte(prefix))
}

// readYencHeader scans to the =ybegin line (skipping a bounded preamble)
// and parses the following =ypart line of multipart posts.
func readYencHeader(c *Conn) (yenc.Header, error) {
	var hdr yenc.Header
	for i := 0; i < 32; i++ {
		line, term, err := readBoundedLine(c)
		if err != nil {
			return hdr, err
		}
		if term {
			return hdr, fmt.Errorf("%w: empty article body", ErrCorrupt)
		}
		if !bytes.HasPrefix(line, []byte("=ybegin ")) {
			continue
		}
		hdr, err = yenc.ParseBegin(line)
		if err != nil {
			return hdr, fmt.Errorf("%w: %w", ErrCorrupt, err)
		}
		if hdr.Part <= 0 && !nextLineIsYencPart(c) {
			return hdr, nil
		}
		line, term, err = readBoundedLine(c)
		if err != nil {
			return hdr, err
		}
		if term || !bytes.HasPrefix(line, []byte("=ypart ")) {
			return hdr, fmt.Errorf("%w: multipart article without =ypart", ErrCorrupt)
		}
		if err := yenc.ParsePart(line, &hdr); err != nil {
			return hdr, fmt.Errorf("%w: %w", ErrCorrupt, err)
		}
		return hdr, nil
	}
	return hdr, fmt.Errorf("%w: no =ybegin header", ErrCorrupt)
}

func validateYencHeader(hdr yenc.Header, maxPart int64, want core.ArticlePart) error {
	if hdr.PartSize() < 0 || (maxPart > 0 && hdr.PartSize() > maxPart) {
		return fmt.Errorf("%w: part size %d out of range", ErrCorrupt, hdr.PartSize())
	}
	part := hdr.Part
	if part == 0 && !hdr.Multipart {
		part = 1 // single-part post
	}
	switch {
	case want.Part > 0 && part > 0 && part != want.Part:
		return fmt.Errorf("%w: yEnc part %d, want %d", ErrCorrupt, part, want.Part)
	case want.Total > 0 && hdr.Total > 0 && hdr.Total != want.Total:
		return fmt.Errorf("%w: yEnc total %d, want %d", ErrCorrupt, hdr.Total, want.Total)
	case want.FileSize > 0 && hdr.Size != want.FileSize:
		return fmt.Errorf("%w: yEnc file size %d, want %d", ErrCorrupt, hdr.Size, want.FileSize)
	case want.Begin > 0 && hdr.Begin != want.Begin:
		return fmt.Errorf("%w: yEnc begin %d, want %d", ErrCorrupt, hdr.Begin, want.Begin)
	case want.End > 0 && hdr.End != want.End:
		return fmt.Errorf("%w: yEnc end %d, want %d", ErrCorrupt, hdr.End, want.End)
	}
	return nil
}

// drainBodyBounded reads a BODY remainder to its terminator, line by line,
// giving up (by closing the connection, without failing the probe) when
// the remainder is far larger than announced or a line overruns the
// buffer. A transport error mid-body fails the probe: the article is not
// fully there.
func drainBodyBounded(c *Conn, reader *BodyReader, maxBytes int64) error {
	var n int64
	for {
		raw, err := c.r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			_ = c.Close()
			reader.finish(nil)
			return nil
		}
		if err != nil {
			reader.finish(err)
			return reader.ioErr
		}
		n += int64(len(raw))
		if n > maxBytes {
			_ = c.Close()
			reader.finish(nil)
			return nil
		}
		if line := bytes.TrimRight(raw, "\r\n"); len(line) == 1 && line[0] == '.' {
			reader.finish(nil)
			return reader.ioErr
		}
	}
}

// OwnsArticleRetries signals that Fetcher enforces its own per-provider budget.
func (*Fetcher) OwnsArticleRetries() {}

func evidencePoolHosts(pools []*pool) []string {
	hosts := make([]string, 0, len(pools))
	for _, p := range pools {
		host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(p.cfg.Host)), ".")
		if host != "" {
			hosts = append(hosts, host)
		}
	}
	slices.Sort(hosts)
	return slices.Compact(hosts)
}
