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
	"github.com/braedonsaunders/ether/internal/yenc"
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
		if !cfg.Enabled || cfg.Host == "" {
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
		p.startJanitor()
	}
	f.pools = next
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
	return f.bodyChain(ctx, id, groups, prio, nil, nil)
}

func articlePart(part *yenc.Part) core.ArticlePart {
	h := part.Header
	ap := core.ArticlePart{Name: h.Name, FileSize: h.Size, Part: h.Part, Total: h.Total, Begin: h.Begin, End: h.End}
	if ap.Part == 0 {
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

// bodyChain fetches one article through the ordinary coalesced provider
// chain. serving, when set, tracks the provider currently being asked.
func (f *Fetcher) bodyChain(ctx context.Context, id string, groups []string, prio core.Priority, serving *atomic.Pointer[pool], progress *core.ArticleProgress) (*yenc.Part, error) {
	var part *yenc.Part
	rprio := routePriority(ctx, prio)
	req := routeReq{prio: rprio}
	metered := core.MeteredUsenetBody(ctx)
	if !metered {
		req.joinable = func(p *pool) bool { return p.joinable(id, groups, rprio) }
	}
	err := f.each(ctx, id, "fetch-body", req, func(ctx context.Context, p *pool) error {
		if core.IsBackgroundCheck(ctx) {
			prio = core.PriorityPrefetch
		}
		if metered {
			if serving != nil {
				serving.Store(p)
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
		if serving != nil {
			serving.Store(p)
		}
		start := time.Now()
		var wire int64
		part, wire, e = p.body(ctx, id, groups, prio, progress)
		settle(wire)
		if e == nil {
			e = validateArticleSlot(ctx, part)
		}
		if e == nil {
			debug := debuggate.Enabled(ctx, f.log)
			var d time.Duration
			if prio == core.PriorityLive || debug {
				d = time.Since(start)
			}
			if prio == core.PriorityLive {
				p.noteLiveFetch(d)
			}
			if debug {
				if n := f.bodyLogSeq.Add(1); n%50 == 1 || d >= 500*time.Millisecond {
					f.log.Debug("usenet: body fetched",
						"prio", prio,
						"wire_bytes", wire,
						"decoded_bytes", len(part.Data),
						"duration", d,
						"sample_seq", n,
					)
				}
			}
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
	err := p.withConn(ctx, prio, func(c *Conn) error {
		const chunk = 256 << 10
		if err := core.SpendBackground(ctx, "bytes", "usenet", chunk); err != nil {
			return err
		}
		reserved := int64(chunk)
		before := c.wireBytes()
		var spendErr error
		c.wireConn.readLimit = func(want int) (int, error) {
			left := reserved - (c.wireBytes() - before)
			if left == 0 {
				spendErr = core.SpendBackground(ctx, "bytes", "usenet", chunk)
				if spendErr != nil {
					return 0, spendErr
				}
				reserved += chunk
				left = chunk
			}
			return min(want, int(left)), nil
		}
		defer func() {
			c.wireConn.readLimit = nil
			core.SettleBackground(ctx, "bytes", "usenet", reserved, c.wireBytes()-before)
		}()
		if p.o.UseGroup && len(groups) > 0 && !slices.Contains(groups, c.CurrentGroup()) {
			if err := c.Group(ctx, groups[0]); err != nil && !errors.Is(err, ErrNoSuchGroup) {
				if spendErr != nil {
					_ = c.Close()
					return spendErr
				}
				return err
			}
		}
		var err error
		part, err = c.BodyDecode(ctx, id, &yenc.DecodeOptions{MaxSize: p.o.MaxArticleSize})
		if spendErr != nil {
			_ = c.Close()
			return spendErr
		}
		return err
	})
	if err == nil {
		p.brk.success()
	}
	return part, err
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

// StatStream checks a set of articles with pipelined STAT, reporting each
// article to fn as soon as its fate is decided: present=true the moment any
// STAT-trusted provider answers 223 (or an untrusted provider's 223 passes BODY
// verification), and present=false once every provider that could answer said
// 430 (primary tiers first, then backfill). Results flow per pipelined chunk as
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
	all, spill := f.route(ctx, routeReq{prio: commandPriority(ctx), health: true}, nil)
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
	for _, p := range all {
		if err := p.brk.allow(); errors.Is(err, ErrProviderDisabled) {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", providerLabel(p.cfg), err)
			}
			continue
		}
		pools = append(pools, p)
	}
	if len(pools) == 0 {
		return fmt.Errorf("%w: %w", ErrNoProviders, firstErr)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for poolIdx, p := range pools {
		lastPool := poolIdx == len(pools)-1
		if len(pend) == 0 {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var ids []string
		backbone := p.backbone()
		for _, id := range order {
			if st, ok := pend[id]; ok {
				// Another account on this backbone already answered 430:
				// same store, same answer. It stays pending as missed and
				// is decided with the others after the last provider.
				if backbone != "" && slices.Contains(st.backbones, backbone) {
					continue
				}
				ids = append(ids, id)
			}
		}
		untrusted := p.statTrust.isUntrusted()
		var claimedSet map[string]bool
		if untrusted {
			claimedSet = make(map[string]bool)
		}
		var workers int
		if commandPriority(ctx) == core.PriorityPrefetch {
			pipeLimit := max(1, int(p.statPipeLimit.Load()))
			connBudget := p.target()
			if pm := p.sem.stats().PrefetchMax; pm > 0 {
				connBudget = min(connBudget, pm)
			}
			maxUseful := max(1, (len(ids)+pipeLimit-1)/pipeLimit)
			workers = max(1, min(connBudget, maxUseful, len(ids)))
		} else {
			// Preserve existing 4-way start-up fan-out for live checks.
			workers = max(1, min(4, p.target(), len(ids)))
		}
		chunks := make([][]string, workers)
		for i, id := range ids {
			chunks[i%workers] = append(chunks[i%workers], id)
		}
		type answer struct {
			chunk  []string
			values map[string]bool
			err    error
		}
		answers := make(chan answer, len(chunks))
		launched := 0
		for _, chunk := range chunks {
			if len(chunk) == 0 {
				continue
			}
			launched++
			go func(chunk []string) {
				values, err := p.statMany(ctx, chunk)
				answers <- answer{chunk: chunk, values: values, err: err}
			}(chunk)
		}
		stopped := false
		received := 0
		for ; received < launched && !stopped; received++ {
			a := <-answers
			if a.err != nil {
				if firstErr == nil {
					firstErr = a.err
				}
				if errors.Is(a.err, ErrProviderDisabled) || errors.Is(a.err, ErrAuthFailed) {
					// Locked out mid-request (bad credentials): this
					// provider cannot answer and is not counted.
					continue
				}
				// A provider error means a negative from another provider
				// cannot prove global absence for these articles.
				for _, id := range a.chunk {
					if st, ok := pend[id]; ok {
						st.uncertain = true
					}
				}
				continue
			}
			if p == spill {
				p.spillovers.Add(1)
				spill = nil // one spill per pass, however many chunks
			}
			for id, ok := range a.values {
				st, still := pend[id]
				if !still {
					continue
				}
				if !ok {
					st.missed = true
					st.directMisses++
					f.noteMissing(id, p)
					if backbone != "" {
						st.backbones = append(st.backbones, backbone)
					}
					// On the last provider a 430 is final (unless an
					// earlier provider could not answer): report it now
					// rather than waiting for the slowest chunk.
					if lastPool && !st.uncertain {
						delete(pend, id)
						completeMiss(id, st)
						if !fn(st.caller, false) {
							stopped = true
							break
						}
					}
					continue
				}
				if untrusted {
					claimedSet[id] = true
					continue
				}
				delete(pend, id)
				if !fn(st.caller, true) {
					stopped = true
					break
				}
			}
		}
		if stopped {
			cancel()
			// Workers send into a buffered channel and observe the
			// cancelled context; drain so none outlive the return.
			for ; received < launched; received++ {
				<-answers
			}
			return nil
		}
		if untrusted && len(claimedSet) > 0 {
			claimed := make([]string, 0, len(claimedSet))
			for _, id := range order {
				if claimedSet[id] {
					if _, still := pend[id]; still {
						claimed = append(claimed, id)
					}
				}
			}
			if f.verifyUntrustedStatClaims(ctx, p, claimed, lastPool, &firstErr, pend, fn) {
				cancel()
				return nil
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
		if st.missed && !st.uncertain {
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

// StatMany checks a set of articles while pipelining commands over several
// connections to the first available provider. Missing articles are retried
// through the normal provider chain, preserving block-account backfill.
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
	if kind == "fetch-body" && errors.Is(err, ErrProviderBackoff) && ctxErr(ctx) == nil {
		recovery, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		lastBackoff := err
		for pass := 0; pass < 8 && errors.Is(err, ErrProviderBackoff) && recovery.Err() == nil; pass++ {
			lastBackoff = err
			knownMissing := f.misses.get(id)
			var candidate *pool
			var soonest time.Duration
			for _, p := range f.order() {
				if slices.Contains(knownMissing, p.key) {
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

// eachOnce is one pass over the providers, in route order for req. It sets
// *swapped when a pool turned out to be closed by a concurrent Update.
func (f *Fetcher) eachOnce(ctx context.Context, id, kind string, req routeReq, op func(context.Context, *pool) error, swapped *bool) error {
	known := f.misses.get(id)
	var hint *core.ProviderMissHint
	if kind == "fetch-body" && !core.IsBackgroundCheck(ctx) {
		hint = core.ProviderMissHintFrom(ctx)
	}
	pools, spill := f.route(ctx, req, known)
	if len(pools) == 0 {
		return ErrNoProviders
	}
	evidence := core.ReleaseEvidenceFrom(ctx)
	directMisses := 0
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
	for _, p := range pools {
		if slices.Contains(known, p.key) {
			answered++
			missing++
			continue
		}
		if err := p.brk.allow(); errors.Is(err, ErrProviderDisabled) {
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
	attempts:
		for attempt := 0; attempt <= f.o.Retries; attempt++ {
			err := op(ctx, p)
			if err == nil {
				if kind == "body" || kind == "fetch-body" {
					evidence.NoteHost(p.cfg.Host)
				}
				if hint != nil {
					hint.Hit(p.key)
				}
				if p == spill {
					p.spillovers.Add(1)
				}
				if (kind == "body" || kind == "fetch-body") && p.cfg.Backfill && missing > 0 {
					p.backfillSaves.Add(1)
				}
				return nil
			}
			if cerr := ctxErr(ctx); cerr != nil {
				return cerr
			}
			switch {
			case errors.Is(err, core.ErrBudgetExhausted):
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
				}
				if debug {
					prevReason = "missing"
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
				lastErr = fmt.Errorf("%s: %w", providerLabel(p.cfg), err)
				if debug {
					prevReason = "backoff"
				}
				break attempts
			default:
				lastErr = fmt.Errorf("%s: %w", providerLabel(p.cfg), err)
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() {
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
	switch {

	case answered > 0 && missing == answered:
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
	conns, _ := f.readAheadCapacity(false)
	return conns
}

// ReadAheadSlots is ReadAheadConnections counting each head-tier pool's
// read-ahead connections twice when a second pipelined BODY pays there (see
// pool.pipelinePays): a single active reader may then queue that many fetches.
func (f *Fetcher) ReadAheadSlots() int {
	_, slots := f.readAheadCapacity(true)
	return slots
}

func (f *Fetcher) readAheadCapacity(includePipeline bool) (conns, slots int) {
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
			if rank == headTier {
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
// drains a small remainder so the connection stays reusable or closes the
// connection so unread bytes cannot poison reuse. It returns an error
// wrapping core.ErrArticleMissing when every provider answered 430/451,
// and ErrCorrupt when a provider served something that is not the
// expected yEnc part.
func (f *Fetcher) CheckBodyPart(ctx context.Context, messageID string, groups []string, prio core.Priority, want core.ArticlePart) error {
	id, err := normalizeMessageID(messageID)
	if err != nil {
		return err
	}
	return f.each(ctx, id, "body", routeReq{prio: routePriority(ctx, prio)}, func(ctx context.Context, p *pool) error {
		if core.IsBackgroundCheck(ctx) {
			prio = core.PriorityPrefetch
		}
		settle, err := p.reserveBackgroundBody(ctx)
		if err != nil {
			return err
		}
		var bodyStarted bool
		var used int64
		defer func() { settle(used) }()
		err = p.withConn(ctx, prio, func(c *Conn) error {
			before := c.wireBytes()
			defer func() { used += c.wireBytes() - before }()
			if p.o.UseGroup && len(groups) > 0 && !slices.Contains(groups, c.CurrentGroup()) {
				if err := c.Group(ctx, groups[0]); err != nil && !errors.Is(err, ErrNoSuchGroup) {
					return err
				}
			}
			reader, err := c.Body(ctx, id)
			bodyStarted = c.bodyStarted
			if err == nil {
				var unread int64
				unread, err = probeBodyHeader(c, reader, p.o.MaxArticleSize, want)
				used += unread
			}
			if errors.Is(err, ErrNoSuchArticle) {
				p.bodyMisses.Add(1)
				var pe *ProtocolError
				if errors.As(err, &pe) && pe.Code == 451 {
					p.bodyTakedowns.Add(1)
				}
			}
			return err
		})
		p.statTrust.noteBodyResult(id, err, bodyStarted, ctx)
		if err != nil {
			return err
		}
		p.brk.success()
		return nil
	})
}

// probeBodyHeader validates the yEnc header at the start of an open BODY
// response and leaves the connection either drained (reusable) or closed.
// unread bounds what the provider may still have sent for a body abandoned
// by closing the connection: the worst-case encoding of the announced part,
// or of the largest article when the header was never validated.
func probeBodyHeader(c *Conn, reader *BodyReader, maxPart int64, want core.ArticlePart) (unread int64, err error) {
	hdr, err := readYencHeader(c)
	if err != nil {
		// Not the expected article (or the wire failed): never reuse a
		// connection whose body position is unknown.
		_ = c.Close()
		reader.finish(nil)
		return maxEncodedBody(maxPart), err
	}
	if err := validateYencHeader(hdr, maxPart, want); err != nil {
		_ = c.Close()
		reader.finish(nil)
		return maxEncodedBody(maxPart), err
	}
	if hdr.PartSize() <= checkBodyDrainMax {
		// Small remainder: drain it (bounded by a generous estimate of
		// the encoded size) so this connection serves the next request.
		return 0, drainBodyBounded(c, reader, maxEncodedBody(hdr.PartSize()))
	}
	_ = c.Close()
	reader.finish(nil)
	return maxEncodedBody(hdr.PartSize()), nil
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
	reserved := maxEncodedBody(p.o.MaxArticleSize)
	if err := core.SpendBackground(ctx, "bytes", "usenet", reserved); err != nil {
		return nil, err
	}
	return func(used int64) { core.SettleBackground(ctx, "bytes", "usenet", reserved, used) }, nil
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
		if hdr.Part <= 0 {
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
	if part == 0 {
		part = 1 // single-part post
	}
	switch {
	case want.Part > 0 && part != want.Part:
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
