package newznab

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
	"golang.org/x/text/unicode/norm"
)

const (
	defaultMaxNZBBytes  = 50 << 20
	defaultSearchLimit  = 100
	defaultHTTPTimeout  = 30 * time.Second
	prowlarrHTTPTimeout = 60 * time.Second
	defaultCacheTTL     = 6 * time.Hour
	// capsRetry spaces caps requests after a failure. Every caps request
	// spends a daily API hit, and searches work (ungated) without caps.
	capsRetry = time.Hour
	// nzbFlightTimeout caps one shared NZB fetch. The fetch runs apart
	// from any one caller's cancellation so a cancelled caller cannot fail
	// the others, and is cancelled when the last caller leaves; this bound
	// keeps an indexer that never answers from pinning it.
	nzbFlightTimeout = 90 * time.Second
)

var errCapsUnavailable = errors.New("newznab: capabilities unavailable; retrying later")

// redactURLError drops the request URL from a *url.Error: indexer URLs
// carry the API key, and callers log and surface these errors.
func redactURLError(err error) error {
	return logredact.TransportError(err, "newznab", nil)
}

// Options tunes a Client or Manager. Zero values get sensible defaults.
type Options struct {
	HTTPClient       *http.Client
	RequestTimeout   time.Duration // optional default per-request HTTP timeout; 0 = defaultHTTPTimeout (or prowlarrHTTPTimeout for Prowlarr)
	Logger           *slog.Logger
	SearchCacheTTL   time.Duration // <0 disables cache, 0 = default 6h
	Vault            vault.Store
	PluginReferences vault.Sealer
	LegacyNZBDir     func() string // non-empty only while migrating
	PublicIndexer    func(context.Context, config.Indexer) bool
	MaxNZBBytes      int64
	Now              func() time.Time // injected clock (tests)
	MaxParallel      int              // Manager fan-out; 0 dispatches every configured indexer
	MaxPerHost       int              // per-origin concurrency cap; 0 = DefaultMaxPerHost, <0 = unlimited
	HostLimiter      *HostLimiter     // optional shared per-origin concurrency limiter
	// ClientIdentity is the owner's policy for the client Ether presents to
	// indexers; the zero value keeps the Ether identity.
	ClientIdentity config.ClientIdentity
	// ProwlarrURL is the configured Prowlarr instance URL, if any, so
	// Prowlarr-backed indexers report the prowlarr route.
	ProwlarrURL string
	// Backend builds the search backend for an indexer whose Kind is not
	// Newznab (built-in sites, internal/cardigann). Nil disables them.
	Backend func(config.Indexer) (Backend, error)
	// UnguardedTransportForTests replaces the SSRF-guarded transport with an
	// in-memory one, so tests in other packages can run a real Client under
	// testing/synctest (virtual time cannot advance while a socket is in
	// use). Production code never sets it.
	UnguardedTransportForTests http.RoundTripper
	// testDB shares the configured account's limits with one-off tests.
	testDB      *sql.DB
	onEvent     func(Event)
	cacheWriter *searchCacheWriter
	keepers     *rejectedKeepers
	// Events receives non-blocking indexer.* domain events when set.
	Events *events.Bus
}

// Backend searches a site that is not a Newznab API, such as a built-in
// site run from an owner-installed definition. The Client keeps budgets,
// the result cache and events around it: a backend calls reserve with
// "hit" or "grab" before each request that counts against a daily budget.
type Backend interface {
	Search(ctx context.Context, req core.SearchRequest, reserve func(context.Context, string) error) ([]core.Release, error)
	FetchNZB(ctx context.Context, r core.Release, reserve func(context.Context, string) error) ([]byte, error)
	ResolveTorrent(ctx context.Context, r core.Release, reserve func(context.Context, string) error) (core.Release, error)
}

// CategoryBackend is a Backend that answers some category searches: an
// installed source plugin that declared them (#792). Every other add-on
// and Stremio source refuses a category search, the honest answer for a
// source that is asked by title id only (#478).
type CategoryBackend interface {
	AnswersCategories(ctx context.Context, cats []int) (bool, error)
}

// BackgroundCategoryBackend opts a category backend into unattended searches.
type BackgroundCategoryBackend interface {
	AllowsBackgroundCategorySearch(ctx context.Context) bool
}

// ErrCategoryUnsupported reports a definitive category capability mismatch.
var ErrCategoryUnsupported = errors.New("does not support category searches")

// RecentBackend is a Backend that can list a site's latest releases, the
// release feed of a site with no Newznab API.
type RecentBackend interface {
	Recent(ctx context.Context, reserve func(context.Context, string) error) ([]core.Release, error)
}

// SeasonBackend is a Backend that answers the searches of a console season
// lookup (core.SeasonLookup) from one season lookup: a source plugin that
// declared ether.contributes.source.season. ReadsSeason reports a search
// that reads that answer; the backend makes the one real request through
// GuardSeasonRequest.
type SeasonBackend interface {
	AnswersSeason(ctx context.Context) bool
	ReadsSeason(ctx context.Context, req core.SearchRequest) bool
}

type seasonGuardKey struct{}

// GuardSeasonRequest runs a season lookup's one real request (do) behind the
// source's pause and ramp-up check and counts it, for the search that makes
// it, with the answer's result count do returns. The searches that only read
// its answer skip that check and are not counted themselves.
func GuardSeasonRequest(ctx context.Context, do func(context.Context) (int, error)) error {
	if guard, ok := ctx.Value(seasonGuardKey{}).(func(context.Context, func(context.Context) (int, error)) error); ok {
		return guard(ctx, do)
	}
	_, err := do(ctx)
	return err
}

// ErrSharedFailure marks a request whose answer was another request's
// failed lookup (a row of a season lookup). That request already counted
// the failure and any rate-limit pause, so this one leaves both alone.
var ErrSharedFailure = errors.New("the shared lookup this request reads failed")

// SharedFailure is err, read by a request that shares it: it has err's
// message and causes, and is also ErrSharedFailure.
func SharedFailure(err error) error { return sharedFailure{err} }

type sharedFailure struct{ err error }

func (e sharedFailure) Error() string   { return e.err.Error() }
func (e sharedFailure) Unwrap() []error { return []error{ErrSharedFailure, e.err} }

// Client is one configured Newznab indexer. It implements core.Indexer.
type Client struct {
	cfg config.Indexer
	db  *sql.DB
	// guarded fetches through safefetch: destinations are resolved,
	// validated and rewritten to the validated IP once per request,
	// direto ou via proxy do dono (see trustedCtx for the exception).
	guarded       *http.Client
	customHTTP    bool
	nzbTimeout    time.Duration
	log           *slog.Logger
	cacheTTL      time.Duration
	vault         vault.Store
	legacyDir     func() string
	publicIndexer func(context.Context, config.Indexer) bool
	maxNZB        int64
	reqTimeout    time.Duration
	now           func() time.Time
	backends      func(config.Indexer) (Backend, error)
	hosts         *HostLimiter

	searchModeMu    sync.Mutex
	searchMode      searchCatState
	budgetMu        sync.Mutex
	mem             memBudget
	memAPIUsage     quotaUsage
	memGrabUsage    quotaUsage
	memIdentity     map[identityDayKey]int64
	identityMu      sync.Mutex
	identityPending map[queuedIdentityKey]int64
	usagePending    map[requestUsageKey]int64
	usageJobs       []func(context.Context) error
	usageClosed     bool
	usageCancel     context.CancelFunc
	identityDone    chan struct{}
	rate            rateLimitState
	apiLimit        apiLimitState

	queryFlights searchFlights
	// backendFlights share a built-in site's, add-on's or Stremio source's
	// title searches the way queryFlights share Newznab wire queries.
	backendFlights searchFlights
	cacheMu        sync.RWMutex
	memCache       map[string]memCacheEntry
	keepEmpty      map[string]time.Time // guarded by cacheMu
	cacheWriter    *searchCacheWriter
	torrents       torrentDescriptorCache
	br             breaker
	backgroundBR   breaker
	// newznabPath is set once /api answered 404 and {base}/api/newznab
	// worked: some indexers serve Newznab there, which Radarr and
	// Sonarr reach through their API Path field.
	newznabPath atomic.Bool

	capsMu               sync.Mutex
	caps                 *Caps
	capsAt               time.Time
	capsEP               string    // capsEndpoint the cached caps came from
	capsFailAt           time.Time // last failed foreground caps request
	capsBackgroundFailAt time.Time

	// nzbFlights coalesces concurrent FetchNZB calls per release id, so
	// racing warm-up, playback and validation spend one grab.
	nzbFlightMu      sync.Mutex
	nzbFlights       map[string]*nzbFlight
	nzbRefusals      map[string]time.Time
	nzbStoreFailures map[string]storeFailure
	rejected         rejectedKeeper
	keepers          *rejectedKeepers // shared by the clients of one manager

	cfgMu            sync.RWMutex
	quotaGeneration  uint64 // guarded by cfgMu
	prowlarrURL      string
	eventMu          sync.RWMutex
	onEvent          func(Event)
	events           *events.Bus
	budgetEventMu    sync.Mutex
	budgetWarnDay    map[string]string
	budgetExhaustDay map[string]string

	// Resolved identity policy for this indexer, refreshed on every config reload.
	idMu   sync.RWMutex
	id     config.Identity
	policy config.ClientIdentity
}

// nzbFlight is one shared in-flight NZB fetch. done is closed after body
// and err are set. waiters counts callers that joined it (tests); readers
// counts those still to take the result. Both are guarded by nzbFlightMu.
type nzbFlight struct {
	key        string
	done       chan struct{}
	body       []byte
	err        error
	cached     bool
	keep       bool // a plugin caller needs the grab persisted even if it leaves
	background bool // started by a background check (smaller grab share)
	// sent is set once the fetch has a connection to the indexer, that is,
	// past the pacer and host gates where a background fetch can queue.
	sent atomic.Bool
	// superseded marks a background fetch a foreground caller replaced
	// while it still queued; guarded by nzbFlightMu.
	superseded bool
	waiters    int
	readers    int
	cancel     context.CancelFunc // stops the fetch once no caller waits
}

var _ core.Indexer = (*Client)(nil)

// New builds a Client for one indexer. db may be nil (budgets and cache
// then live in memory).
func New(cfg config.Indexer, db *sql.DB, opts Options) *Client {
	c := &Client{cfg: cfg, db: db, prowlarrURL: strings.TrimSpace(opts.ProwlarrURL), reqTimeout: opts.RequestTimeout, customHTTP: opts.HTTPClient != nil, onEvent: opts.onEvent, events: opts.Events, vault: opts.Vault, legacyDir: opts.LegacyNZBDir, publicIndexer: opts.PublicIndexer, backends: opts.Backend}
	c.keepers = opts.keepers
	if c.keepers == nil {
		c.keepers = &rejectedKeepers{}
	}
	if db != nil {
		c.cacheWriter = opts.cacheWriter
		if c.cacheWriter == nil {
			c.cacheWriter = &searchCacheWriter{db: db, keepers: c.keepers}
		}
	}
	c.backgroundBR.threshold = backgroundBreakerThreshold
	c.queryFlights.followAdmitted = true
	c.queryFlights.log = c.flightLog("query")
	c.backendFlights.followAdmitted = true
	c.backendFlights.log = c.flightLog("source")
	hc := opts.HTTPClient
	if hc == nil {
		hc = egress.Client(egress.CapIndexers, c.requestTimeout())
		c.nzbTimeout = nzbFlightTimeout
	} else {
		c.nzbTimeout = hc.Timeout
	}
	c.guarded = (&safefetch.Guard{}).Client(hc)
	if opts.UnguardedTransportForTests != nil {
		c.guarded.Transport = opts.UnguardedTransportForTests
	}
	c.log = opts.Logger
	if c.log == nil {
		c.log = slog.Default()
	}
	c.now = opts.Now
	if c.now == nil {
		c.now = time.Now
	}
	switch {
	case opts.SearchCacheTTL < 0:
		c.cacheTTL = 0
	case opts.SearchCacheTTL == 0:
		c.cacheTTL = defaultCacheTTL
	default:
		c.cacheTTL = opts.SearchCacheTTL
	}
	c.maxNZB = opts.MaxNZBBytes
	if c.maxNZB <= 0 {
		c.maxNZB = defaultMaxNZBBytes
	}
	c.hosts = opts.HostLimiter
	if c.hosts == nil {
		c.hosts = NewHostLimiter(opts.MaxPerHost)
	}
	c.SetClientIdentity(opts.ClientIdentity)
	return c
}

// IsProwlarrIndexer reports whether cfg was imported from Prowlarr and
// therefore proxies searches through a Prowlarr instance to an upstream
// indexer.
func IsProwlarrIndexer(cfg config.Indexer) bool {
	return cfg.IsProwlarr()
}

// clampedTimeoutDuration converts TimeoutSeconds to a bounded time.Duration,
// capping at config.MaxIndexerTimeoutSeconds so huge values cannot overflow
// time.Duration to zero and disable request deadlines.
func clampedTimeoutDuration(sec int) time.Duration {
	if sec <= 0 {
		return 0
	}
	if sec > config.MaxIndexerTimeoutSeconds {
		sec = config.MaxIndexerTimeoutSeconds
	}
	return time.Duration(sec) * time.Second
}

// requestTimeout returns the per-request HTTP timeout ceiling for this
// indexer. Precedence: per-indexer config TimeoutSeconds > Options.RequestTimeout
// > prowlarrHTTPTimeout (for Prowlarr-proxied indexers) > defaultHTTPTimeout.
func (c *Client) requestTimeout() time.Duration {
	cfg := c.Config()
	if d := clampedTimeoutDuration(cfg.TimeoutSeconds); d > 0 {
		return d
	}
	if c.reqTimeout > 0 {
		return c.reqTimeout
	}
	if c.isProwlarr() {
		return prowlarrHTTPTimeout
	}
	return defaultHTTPTimeout
}

// withSearchBudget gives one Newznab/Torznab search a shared deadline for
// caps, primary and fallback requests. A sooner caller deadline wins.
func (c *Client) withSearchBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.Config().UsesBackend() {
		return ctx, func() {}
	}
	bctx, cancel := context.WithTimeoutCause(ctx, c.requestTimeout(), errSearchCeiling)
	return context.WithValue(bctx, searchBudgetKey{}, &searchBudget{}), cancel
}

type searchBudgetKey struct{}

// searchBudget remembers whether this search's budget expiry has already been
// charged to the breaker, so one deadline is one failure however many requests
// (caps, a burst of queries) it cut off.
type searchBudget struct {
	charged   atomic.Bool
	localWait atomic.Int64 // nanoseconds spent in pacer and host queues
}

// noteLocalWait adds d, time a request of ctx's search spent queueing
// locally, to the search's budget.
func noteLocalWait(ctx context.Context, d time.Duration) {
	if b, ok := ctx.Value(searchBudgetKey{}).(*searchBudget); ok && d > 0 {
		b.localWait.Add(int64(d))
	}
}

// localWaitSpent reports whether ctx's search spent at least half of
// ceiling queueing locally.
func localWaitSpent(ctx context.Context, ceiling time.Duration) bool {
	b, ok := ctx.Value(searchBudgetKey{}).(*searchBudget)
	return ok && ceiling > 0 && time.Duration(b.localWait.Load()) >= ceiling/2
}

// chargeBudgetExpiry reports whether a failure caused by ctx's own search
// budget expiring should count against the breaker. The first request cut off
// by the expiry counts; the rest of that search settle neutral. Any other
// failure counts as usual.
func chargeBudgetExpiry(ctx context.Context) bool {
	b, ok := ctx.Value(searchBudgetKey{}).(*searchBudget)
	if !ok || !errors.Is(context.Cause(ctx), errSearchCeiling) {
		return true
	}
	return b.charged.CompareAndSwap(false, true)
}

// searchClient returns a shallow copy of c.guarded whose Timeout reflects the
// live per-request timeout when it is shorter than the context deadline.
func (c *Client) searchClient(ctx context.Context) *http.Client {
	hc := *c.guarded
	cfg := c.Config()
	if !c.customHTTP || cfg.TimeoutSeconds > 0 || hc.Timeout == 0 {
		hc.Timeout = c.requestTimeout()
	}
	// net/http starts a separate Request.Cancel timer for wrapped transports
	// even when the request context has an earlier deadline. If that timer
	// runs before the context deadline callback, caps can fail while the
	// search still looks live and the breaker never sees the budget expiry.
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= hc.Timeout {
		hc.Timeout = 0
	}
	return &hc
}

func (c *Client) setOnEvent(fn func(Event)) {
	c.eventMu.Lock()
	c.onEvent = fn
	c.eventMu.Unlock()
}

func (c *Client) emit(e Event) {
	c.eventMu.RLock()
	fn := c.onEvent
	c.eventMu.RUnlock()
	if fn == nil {
		return
	}
	if e.Indexer == "" {
		e.Indexer = c.Name()
	}
	if e.At.IsZero() {
		e.At = c.now()
	}
	fn(e)
}

func searchEventKind(ctx context.Context) string {
	if core.IndexerPurpose(ctx) == core.IndexerPurposeFeed {
		return "feed"
	}
	return "search"
}

func averageReleaseAge(results []core.Release, now time.Time) time.Duration {
	var age time.Duration
	var dated int
	for _, r := range results {
		if !r.PubDate.IsZero() && now.After(r.PubDate) {
			age += now.Sub(r.PubDate)
			dated++
		}
	}
	if dated > 0 {
		age /= time.Duration(dated)
	}
	return age
}

func (c *Client) emitGrab(ctx context.Context, started time.Time, reserved bool, err error, logWarn bool) {
	if err != nil && (errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled) {
		return
	}
	cooldown := !core.SourceRetryAt(err).IsZero()
	if cooldown && !reserved {
		return
	}
	if !reserved && (errors.Is(err, core.ErrReleaseRejected) || errors.Is(err, core.ErrForegroundOnly)) {
		return
	}
	localBudget := !reserved && errors.Is(err, core.ErrBudgetExhausted)
	hostBusy := errors.Is(err, core.ErrIndexerHostBusy)
	err = logredact.SourceError(err)
	if err != nil && logWarn && !localBudget && !cooldown {
		c.log.Warn("indexer NZB fetch failed", "outcome", logredact.ErrorKind(err))
	}
	if hostBusy {
		return
	}
	var dur time.Duration
	if !localBudget {
		dur = time.Since(started)
	}
	c.emit(Event{
		Kind:            "grab",
		Purpose:         usagePurpose(ctx),
		Success:         err == nil,
		BudgetExhausted: localBudget,
		SpeculativeHeld: localBudget && errors.Is(err, errSpeculativeShare),
		RateLimited:     reserved && errors.Is(err, core.ErrBudgetExhausted),
		Duration:        dur,
	})
	if err != nil && !localBudget && !cooldown {
		c.emitRequestFailed("grab", err, dur)
	}
}

// Config returns the indexer's current config.
func (c *Client) Config() config.Indexer {
	c.cfgMu.RLock()
	defer c.cfgMu.RUnlock()
	return c.cfg
}

// UpdateConfig swaps the indexer config (called on config reload).
func (c *Client) UpdateConfig(cfg config.Indexer) {
	c.cfgMu.Lock()
	changed := c.cfg.URL != cfg.URL || c.cfg.APIKey != cfg.APIKey
	if changed || indexerIDFor(c.cfg) != indexerIDFor(cfg) {
		c.quotaGeneration++
	}
	c.cfg = cfg
	c.cfgMu.Unlock()
	c.idMu.Lock()
	c.id = c.policy.ResolveIndexer(cfg, config.RequestSearch, cfg.URL)
	c.idMu.Unlock()
	if changed {
		// A corrected URL or key deserves a fresh caps attempt, and the
		// old endpoint's caps no longer describe this indexer.
		c.newznabPath.Store(false)
		c.capsMu.Lock()
		c.capsFailAt, c.capsBackgroundFailAt = time.Time{}, time.Time{}
		c.caps, c.capsAt, c.capsEP = nil, time.Time{}, ""
		c.capsMu.Unlock()
		c.searchModeMu.Lock()
		c.searchMode = searchCatState{}
		c.searchModeMu.Unlock()
	}
}

// SetCacheTTL changes the result-cache TTL (called on config reload).
// A negative value disables the cache.
func (c *Client) SetCacheTTL(d time.Duration) {
	c.cfgMu.Lock()
	defer c.cfgMu.Unlock()
	if d < 0 {
		c.cacheTTL = 0
	} else {
		c.cacheTTL = d
	}
}

// SetClientIdentity stores the server-wide request identity rules and
// refreshes this indexer's resolved search/caps identity.
func (c *Client) SetClientIdentity(p config.ClientIdentity) {
	ix := c.Config()
	c.idMu.Lock()
	defer c.idMu.Unlock()
	c.policy = p
	c.id = p.ResolveIndexer(ix, config.RequestSearch, ix.URL)
}

// clientIdentity returns the resolved search/caps identity for this indexer.
func (c *Client) clientIdentity() config.Identity {
	c.idMu.RLock()
	defer c.idMu.RUnlock()
	if len(c.id.Ordered) == 0 && c.id.UserAgent == "" {
		// Built without SetClientIdentity (tests): resolve on the fly.
		ix := c.Config()
		return c.policy.ResolveIndexer(ix, config.RequestSearch, ix.URL)
	}
	return c.id
}

// identityFor resolves the request identity for a specific operation,
// destination URL (such as a feed-supplied NZB or .torrent URL on another
// host), and known media type.
func (c *Client) identityFor(kind config.RequestKind, rawURL string, media config.IdentityMediaType) config.Identity {
	ix := c.Config()
	c.idMu.RLock()
	policy := c.policy
	c.idMu.RUnlock()
	return policy.ResolveIndexerMedia(ix, kind, rawURL, media)
}

func (c *Client) searchIdentityFor(req core.SearchRequest) config.Identity {
	return c.identityFor(config.RequestSearch, c.Config().URL, config.IdentityMediaTypeForSearch(req))
}

func (c *Client) releaseMediaType(r core.Release) config.IdentityMediaType {
	cfg := c.Config()
	return config.IdentityMediaTypeForRelease(r, cfg.MovieCategories, cfg.TVCategories)
}

// Name implements core.Indexer.
func (c *Client) Name() string {
	return indexerName(c.Config())
}

func indexerName(cfg config.Indexer) string {
	if cfg.Name != "" {
		return cfg.Name
	}
	if cfg.ID != "" {
		return cfg.ID
	}
	if u, err := url.Parse(cfg.URL); err == nil && u.Host != "" {
		return u.Host
	}
	return cfg.URL
}

// zileanTorznabBase turns an owner-entered Zilean base URL into the base
// of its Torznab API. Zilean serves Torznab anonymously at
// {base}/torznab/api, so the owner only pastes the instance address
// (e.g. http://zilean:8181). An address that already names the endpoint
// (…/torznab or …/torznab/api) is left as the endpoint so editing an
// existing entry never doubles the path.
func zileanTorznabBase(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	for {
		lower := strings.ToLower(base)
		switch {
		case strings.HasSuffix(lower, "/torznab/api"):
			base = base[:len(base)-len("/torznab/api")]
		case strings.HasSuffix(lower, "/api"):
			base = base[:len(base)-len("/api")]
		case strings.HasSuffix(lower, "/torznab"):
			base = base[:len(base)-len("/torznab")]
		default:
			return base + "/torznab"
		}
	}
}

// explicitEndpoint reports whether the owner's URL already names the API
// endpoint: it ends in /api, or in /newznab (an /api/newznab/ endpoint, entered
// the way Radarr's API Path field takes it).
func explicitEndpoint(path string) bool {
	lower := strings.ToLower(strings.TrimRight(path, "/"))
	return strings.HasSuffix(lower, "/api") || strings.HasSuffix(lower, "/newznab")
}

// endpointPathFor turns the owner's URL path into the API endpoint: unchanged
// when it already names one, otherwise /api, or /api/newznab once that is
// what this indexer answered on.
func endpointPathFor(path string, useNewznab bool) string {
	if explicitEndpoint(path) {
		return path
	}
	if useNewznab {
		return path + "/api/newznab"
	}
	return path + "/api"
}

// canFallbackNewznabPath reports whether a bare-host /api 404 error may be
// retried once against {base}/api/newznab. Unlike a CompareAndSwap gate, any
// concurrent request that raced on /api retries safely and only persists
// newznabPath after /api/newznab succeeds.
func (c *Client) canFallbackNewznabPath(err error, usedNewznab bool) bool {
	if usedNewznab {
		return false
	}
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != http.StatusNotFound {
		return false
	}
	cfg := c.Config()
	if cfg.IsZilean() {
		return false
	}
	if u, perr := url.Parse(strings.TrimSpace(cfg.URL)); perr == nil && explicitEndpoint(u.Path) {
		return false
	}
	return true
}

// rememberNewznabPath flips the in-memory /api/newznab flag and persists it
// into the cached Caps row so restarts reuse /api/newznab without hitting 404.
func (c *Client) rememberNewznabPath(ctx context.Context) {
	c.newznabPath.Store(true)
	ep := c.capsEndpoint()
	var updated *Caps
	c.capsMu.Lock()
	if c.caps != nil && c.capsEP == ep && !c.caps.NewznabPath {
		cp := *c.caps
		cp.NewznabPath = true
		c.caps = &cp
		updated = &cp
	}
	c.capsMu.Unlock()
	if updated != nil {
		c.capsToDB(ctx, updated, ep)
	}
}

func (c *Client) apiURLFor(params url.Values, id config.Identity) (string, error) {
	return c.apiURLForPath(params, id, c.newznabPath.Load())
}

func (c *Client) apiURLForPath(params url.Values, id config.Identity, useNewznab bool) (string, error) {
	cfg := c.Config()
	raw := strings.TrimSpace(cfg.URL)
	if raw == "" {
		return "", fmt.Errorf("newznab: indexer %q has no URL", c.Name())
	}
	if cfg.IsZilean() {
		// Zilean's Torznab API is appended to the owner's base URL; the
		// rest of the Torznab client (search, caps, grab) is unchanged.
		raw = zileanTorznabBase(raw)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		base := endpointPathFor(strings.TrimRight(raw, "/"), useNewznab)
		q := url.Values{}
		for k, vs := range params {
			q[k] = vs
		}
		if cfg.APIKey != "" && q.Get("apikey") == "" {
			q.Set("apikey", cfg.APIKey)
		}
		return base + "?" + id.ApplyParams(q), nil
	}
	u.Path = endpointPathFor(strings.TrimRight(u.Path, "/"), useNewznab)
	q := u.Query()
	q.Del("t")
	for k, vs := range params {
		q[k] = vs
	}
	if cfg.APIKey != "" && q.Get("apikey") == "" {
		q.Set("apikey", cfg.APIKey)
	}
	u.RawQuery = id.ApplyParams(q)
	return u.String(), nil
}

// identityOrigin returns the origin to which non-User-Agent headers of id are
// confined. Rules targeting a host or download type apply to the matched
// request's own origin; indexer and search rules stay confined to the
// configured indexer origin so a feed-supplied link on another host never
// receives indexer credentials.
func (c *Client) identityOrigin(reqURL string, id config.Identity) string {
	switch id.RuleTarget {
	case config.TargetHost, config.TargetNZBDownloads, config.TargetTorrentDownloads:
		return reqURL
	default:
		return c.Config().URL
	}
}

// applyIdentity writes the resolved client identity on one request.
func (c *Client) applyIdentity(req *http.Request, id config.Identity) {
	req.Header.Set("User-Agent", id.UserAgent)
	if !safefetch.SameOrigin(c.identityOrigin(req.URL.String(), id), req.URL.String()) {
		return
	}
	ordered := id.Ordered
	if len(ordered) == 0 {
		for k, v := range id.Headers {
			req.Header.Set(k, v)
		}
		return
	}
	for _, h := range ordered {
		switch {
		case strings.EqualFold(h.Name, "User-Agent"):
			req.Header.Set("User-Agent", h.Value)
		case strings.EqualFold(h.Name, "Connection"):
			if strings.EqualFold(h.Value, "close") {
				req.Close = true
			}
		default:
			req.Header.Set(h.Name, h.Value)
		}
	}
}

// send performs req with non-User-Agent headers confined to the matched origin:
// net/http copies non-sensitive headers onto a redirect, including one that
// leaves the origin.
func (c *Client) send(client *http.Client, req *http.Request, id config.Identity, kind string) (*http.Response, bool, error) {
	initialURL := req.URL.String()
	origin := c.identityOrigin(initialURL, id)
	redirected := false
	hc := *client
	inner := hc.CheckRedirect
	hc.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if !safefetch.SameOrigin(initialURL, next.URL.String()) {
			redirected = true
		}
		c.dropForeignIdentityHeaders(next, origin, id)
		if inner != nil {
			return inner(next, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	resp, sent, err := c.budgetedDo(&hc, req, kind)
	if sent {
		ctx := req.Context()
		c.recordIdentityRequest(ctx, id, identityRequestType(ctx), c.classifyRoute(initialURL, redirected))
	}
	return resp, sent, err
}

type searchReservedLogKey struct{}

func (c *Client) budgetedDo(hc *http.Client, req *http.Request, kind string) (*http.Response, bool, error) {
	ctx := req.Context()
	if hc.Timeout <= 0 {
		bounded := *hc
		bounded.Timeout = defaultBudgetLeaseTimeout
		hc = &bounded
	}
	var finish func(bool) error
	var err error
	flight, _ := ctx.Value(searchAdmittedKey{}).(*searchFlight)
	var stageStarted time.Time
	if flight != nil {
		stageStarted = time.Now()
	}
	if keepFlight(ctx) && kind == "hit" {
		finish, err = c.keepDispatch(ctx, req.URL.String())
	} else {
		finish, err = c.reserveRequest(ctx, kind, hc.Timeout)
		if err == nil && keepFlight(ctx) {
			if err = c.waitForPacer(ctx, c.paceKey(req.URL.String())); err != nil {
				_ = finish(false)
			}
		}
	}
	if flight != nil {
		flight.budgetTime.Add(int64(time.Since(stageStarted)))
	}
	if err != nil {
		return nil, false, err
	}
	if reserved, _ := ctx.Value(searchReservedLogKey{}).(*bool); reserved != nil {
		*reserved = true
	}
	if _, _, caps := capsRequest(ctx); kind == "hit" && !caps {
		noteSearchAdmitted(ctx)
	}
	var wrote atomic.Bool
	trace := &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				wrote.Store(true)
			}
		},
	}
	if flight != nil {
		stageStarted = time.Now()
	}
	resp, err := hc.Do(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
	if flight != nil {
		now := time.Now()
		flight.headerTime.Add(int64(now.Sub(stageStarted)))
		stageStarted = now
	}
	sent := resp != nil || wrote.Load()
	settleErr := finish(sent)
	if flight != nil {
		flight.settlementTime.Add(int64(time.Since(stageStarted)))
	}
	if settleErr != nil {
		if resp != nil && store.IsWriteContention(settleErr) {
			// The charge was reserved before sending. A late accounting
			// update cannot invalidate a response the indexer already sent.
			return resp, sent, err
		}
		if err == nil {
			resp.Body.Close()
			return nil, sent, settleErr
		}
		return nil, sent, errors.Join(settleErr, redactURLError(err))
	}
	return resp, sent, err
}

// dropForeignIdentityHeaders clears non-User-Agent identity headers from a
// redirect that leaves origin.
func (c *Client) dropForeignIdentityHeaders(next *http.Request, origin string, id config.Identity) {
	if safefetch.SameOrigin(origin, next.URL.String()) {
		return
	}
	for k := range id.Headers {
		next.Header.Del(k)
	}
	for _, h := range id.Ordered {
		if !strings.EqualFold(h.Name, "User-Agent") {
			next.Header.Del(h.Name)
		}
	}
}

// decodeBody undoes a Content-Encoding the transport left in place because
// the request identity set Accept-Encoding itself.
func decodeBody(resp *http.Response) (io.ReadCloser, error) {
	if resp.Uncompressed {
		return resp.Body, nil
	}
	switch strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))) {
	case "", "identity":
		return resp.Body, nil
	case "gzip":
		zr, err := gzip.NewReader(resp.Body)
		if err != nil {
			return nil, err
		}
		return zr, nil
	case "deflate":
		return flate.NewReader(resp.Body), nil
	default:
		return nil, fmt.Errorf("newznab: indexer replied with Content-Encoding %q Ether cannot read; adjust the Accept-Encoding header in the request identity", resp.Header.Get("Content-Encoding"))
	}
}

// trustedCtx selects the safefetch policy for one fetch explicitly:
// the trusted-origin policy only when rawURL targets exactly the
// indexer origin the owner configured (a LAN indexer is legitimate);
// every other URL — an absolute NZB URL from a feed, a download link on
// another host — is fetched with the public policy from the start.
// Redirects are re-routed per hop by safefetch, so a redirect away
// from the indexer also lands in the public pool. When the owner
// configured no usable base URL (direct internal calls in tests), the
// fetch URL's own origin takes its place.
func (c *Client) trustedCtx(ctx context.Context, rawURL string) context.Context {
	trusted := c.Config().URL
	if u, err := url.Parse(trusted); err != nil || u.Host == "" {
		trusted = rawURL
	}
	return safefetch.WithTrustedOriginFor(ctx, trusted, rawURL)
}

// get performs a GET and returns the body, mapping HTTP failures to
// typed API errors. Responses are size-limited.
func (c *Client) get(ctx context.Context, client *http.Client, rawURL string, limit int64, id config.Identity, kind string) ([]byte, bool, error) {
	ctx = c.withQuotaEndpoint(ctx)
	hctx, releaseHost, err := c.acquireHost(ctx, rawURL)
	if err != nil {
		return nil, false, err
	}
	defer releaseHost()
	req, err := http.NewRequestWithContext(c.trustedCtx(hctx, rawURL), http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, false, redactURLError(err)
	}
	c.applyIdentity(req, id)
	began := c.now()
	resp, sent, err := c.send(client, req, id, kind)
	if err != nil {
		// url.Error embeds the request URL, which carries the indexer API
		// key; callers log and surface this error.
		var ue *url.Error
		if errors.As(err, &ue) {
			return nil, sent, fmt.Errorf("newznab: request to %q failed: %w", c.Name(), ue.Err)
		}
		return nil, sent, err
	}
	defer resp.Body.Close()
	recordHTTPStatus(hctx, resp.StatusCode)
	retryAfter, applyHint := c.responseRateHeaders(hctx, resp)
	if rateLimitedHTTP(resp, c.now()) {
		return nil, sent, c.throttleResponse(hctx, resp, retryAfter)
	}
	decoded, derr := decodeBody(resp)
	if derr != nil {
		return nil, sent, derr
	}
	var observe func(string, time.Time, bool)
	if kind == "grab" && resp.StatusCode == http.StatusOK {
		observe = core.NZBSegmentObserver(ctx)
	}
	body, err := nzb.ReadWithOpeningObserver(io.LimitReader(decoded, limit+1), observe)
	if err != nil {
		return nil, sent, err
	}
	if int64(len(body)) > limit {
		return nil, sent, fmt.Errorf("newznab: response exceeds %d bytes", limit)
	}
	c.noteResponseLimits(hctx, req, resp, body)
	// Error documents can arrive with HTTP 200 or with a failure status.
	hasErrorDocument := bytes.Contains(bytes.ToLower(body[:min(len(body), 4096)]), []byte("error"))
	if resp.StatusCode != http.StatusOK || hasErrorDocument {
		_, parseErr := parseFeed(body, c.Name())
		var api *APIError
		if resp.StatusCode != http.StatusOK || errors.As(parseErr, &api) {
			return nil, sent, c.responseRefusal(hctx, resp, retryAfter, parseErr)
		}
	}
	applyHint()
	c.throttleRecovered(hctx, began)
	return body, sent, nil
}

// searchIdentity fingerprints every indexer setting that changes what a
// search returns.
func searchIdentity(cfg config.Indexer) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%s\x00%v\x00%v", cfg.URL, cfg.APIKey, cfg.Protocol, cfg.Kind, cfg.Definition, cfg.MovieCategories, cfg.TVCategories)
	for _, m := range []map[string]string{cfg.Settings, cfg.SecretSettings} {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(h, "\x00%s=%s", k, m[k])
		}
		h.Write([]byte{1})
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// capsEndpoint fingerprints the URL and API key caps are fetched from.
func (c *Client) capsEndpoint() string {
	return capsEndpointFor(c.Config())
}

func capsEndpointFor(cfg config.Indexer) string {
	sum := sha256.Sum256([]byte(cfg.URL + "\x00" + cfg.APIKey))
	return hex.EncodeToString(sum[:12])
}

// cachedCaps reads only caps already fetched for the current endpoint.
func (c *Client) cachedCaps(ctx context.Context) *Caps {
	ep := c.capsEndpoint()
	c.capsMu.Lock()
	if c.caps != nil && c.capsEP == ep && c.now().Sub(c.capsAt) < 24*time.Hour {
		caps := c.caps
		c.capsMu.Unlock()
		return caps
	}
	c.capsMu.Unlock()
	caps, _ := c.capsFromDB(ctx, ep)
	return caps
}

// Caps returns the indexer's capabilities, cached for 24h per endpoint
// (URL and API key): an indexer edited to point elsewhere fetches anew,
// and a response from the old endpoint still in flight is not kept.
func (c *Client) Caps(ctx context.Context) (*Caps, error) {
	if core.WarmingUsesKnownSources(ctx) {
		if caps := c.cachedCaps(ctx); caps != nil {
			return caps, nil
		}
		return nil, core.ErrForegroundOnly
	}
	if lookup := core.SeasonLookupFrom(ctx); lookup != nil && c.isProwlarr() {
		// All episodes in this drawer use the same capabilities. On a cold
		// cache ask Prowlarr once, before starting per-episode requests.
		value, err := lookup.Answer(ctx, "newznab-caps:"+c.indexerID()+":"+c.capsEndpoint(), func() (any, error) {
			return c.capsForEndpoint(ctx)
		})
		if err != nil {
			return nil, err
		}
		return value.(*Caps), nil
	}
	return c.capsForEndpoint(ctx)
}

func (c *Client) capsForEndpoint(ctx context.Context) (*Caps, error) {
	ep := c.capsEndpoint()
	background := backgroundFlight(ctx)
	c.capsMu.Lock()
	if c.caps != nil && c.capsEP == ep && c.now().Sub(c.capsAt) < 24*time.Hour {
		defer c.capsMu.Unlock()
		return c.caps, nil
	}
	failedAt := c.capsFailAt
	if background && c.capsBackgroundFailAt.After(failedAt) {
		failedAt = c.capsBackgroundFailAt
	}
	if !failedAt.IsZero() && c.now().Sub(failedAt) < capsRetry {
		c.capsMu.Unlock()
		return nil, errCapsUnavailable
	}
	c.capsMu.Unlock()
	if caps, ok := c.capsFromDB(ctx, ep); ok {
		if caps.NewznabPath {
			c.newznabPath.Store(true)
		}
		c.capsMu.Lock()
		if c.capsEndpoint() == ep {
			c.caps, c.capsAt, c.capsEP = caps, c.now(), ep
		}
		c.capsMu.Unlock()
		return caps, nil
	}
	caps, err := c.fetchCaps(ctx)
	c.capsMu.Lock()
	current := c.capsEndpoint() == ep // the config did not change meanwhile
	if err != nil {
		// An invalid document can be a short maintenance response. Keep
		// background backoff but let the next foreground request retry.
		backoff := background || !errors.Is(err, errInvalidCaps)
		if current && backoff && !callerLeft(ctx) && !errors.Is(err, core.ErrBudgetExhausted) && !errors.Is(err, core.ErrIndexerHostBusy) {
			if background {
				c.capsBackgroundFailAt = c.now()
			} else {
				c.capsFailAt = c.now()
			}
		}
		c.capsMu.Unlock()
		return nil, err
	}
	if current {
		c.caps, c.capsAt, c.capsEP = caps, c.now(), ep
		c.capsFailAt, c.capsBackgroundFailAt = time.Time{}, time.Time{}
	}
	c.capsMu.Unlock()
	if current {
		c.capsToDB(ctx, caps, ep)
	}
	return caps, nil
}

func (c *Client) fetchCaps(ctx context.Context) (*Caps, error) {
	endpoint := c.capsEndpoint()
	ctx = c.withQuotaEndpoint(ctx)
	id := c.clientIdentity()
	usedNewznab := c.newznabPath.Load()
	u, err := c.apiURLForPath(url.Values{"t": {"caps"}}, id, usedNewznab)
	if err != nil {
		return nil, err
	}
	hctx := ctx
	if !keepFlight(ctx) {
		var releaseHost func()
		hctx, releaseHost, err = c.acquireHost(ctx, u)
		if err != nil {
			return nil, err
		}
		defer releaseHost()
	}
	pctx := capsPurpose(hctx)
	body, _, err := c.get(pctx, c.searchClient(pctx), u, 5<<20, id, "hit")
	if err != nil && c.canFallbackNewznabPath(err, usedNewznab) {
		alt, aerr := c.apiURLForPath(url.Values{"t": {"caps"}}, id, true)
		if aerr != nil {
			return nil, aerr
		}
		if body, _, err = c.get(pctx, c.searchClient(pctx), alt, 5<<20, id, "hit"); err == nil {
			usedNewznab = true
		}
	}
	if err != nil {
		return nil, err
	}
	caps, err := parseCaps(body)
	if err != nil {
		return nil, err
	}
	if usedNewznab && c.capsEndpoint() == endpoint {
		c.newznabPath.Store(true)
	}
	caps.NewznabPath = usedNewznab
	return caps, nil
}

func cacheKey(c *Client, req core.SearchRequest) string {
	h := sha1.New()
	fmt.Fprintf(h, "aliases:%v|only:%t|", core.EpisodeAliases(req), req.ReleaseAliasesOnly)
	if req.EpisodeCrosswalk != nil {
		fmt.Fprintf(h, "crosswalk:%+v|", req.EpisodeCrosswalk)
	}
	if req.AltEpisode > 0 {
		fmt.Fprintf(h, "alt:%d:%d|", req.AltSeason, req.AltEpisode)
	}
	// Cached releases include parsed audio-language facts. Earlier names
	// with regional tags were persisted as unknown language; refresh them
	// instead of applying corrected ranking only after their TTL expires.
	// v2: title boundaries and year-like titles parse correctly.
	// v3: cam variants, groups, UHD-sourced 1080p, title words before
	// the episode marker and remaster years parse correctly.
	// v4: subtitle-only tags (VOSTFR), Latino/Brazilian variants, Dual
	// Audio and anime absolute episode numbers; Stremio addons keep HTTP
	// and Usenet streams and read flag languages.
	// v5: anime BD/BDMux source tags and three-letter audio languages.
	// v6: anime absolute numbers followed by language/edition tags ("- 750 - ENG UNCUT 1080p").
	// v7: Usenet poster and upload date preserved for cross-indexer content identity.
	// v8: Brazilian/Portuguese release language variants (PT.BR, PTBR, Dublado/Legendado, slash/plus delimiters).
	// v9: discard misses accepted from invalid feeds and separate typed lookup keys.
	// v10: Newznab "language" attributes as indexer-stated audio languages.
	// v11: cinema-copy tags and R6 screeners use the existing pre-release policy.
	fmt.Fprint(h, "release-parse-v11|")
	if mode := c.currentSearchCatMode(); mode != searchCatDefault {
		fmt.Fprintf(h, "catmode:%d|", mode)
	}
	if cfg := c.Config(); cfg.OwnLibrary {
		fmt.Fprintf(h, "own-library:%s|", req.CategoryKey)
	}
	if req.Category != "" {
		fmt.Fprintf(h, "category:%s|", req.Category)
		if req.Lookup != nil && c.Config().IsAddon() {
			// Only plugin sources read a typed lookup; other indexers
			// search the text alone and keep sharing its cache entry.
			// SourceLookup is a type and a string map. JSON preserves their
			// boundaries and sorts field names for a stable cache key.
			encoded, _ := json.Marshal(req.Lookup)
			fmt.Fprintf(h, "lookup:%q|", encoded)
		}
	}
	if req.Type == core.TypeEpisode && req.Season == 0 && (c.Config().IsStremio() || c.Config().IsAddon()) {
		// Previously these routes cached empty answers without asking season 0.
		fmt.Fprintf(h, "special-title-map-v1:%s|", req.EpisodeTitle)
	}
	if c.Config().IsBuiltin() && (req.Type == core.TypeEpisode || req.Type == core.TypeShow || req.Season > 0) {
		// Built-in TV keywords no longer require the series premiere year.
		// Do not reuse persisted empty answers from that narrower search.
		fmt.Fprint(h, "tv-keywords-v2|")
	}
	if !c.Config().UsesBackend() && !c.Config().IsTorrent() && isTVRequest(req) && req.Season > 0 && req.Episode > 0 {
		// Usenet episode searches now fall back to season-pack queries when
		// episode-specific queries miss; do not reuse persisted empty answers.
		fmt.Fprint(h, "usenet-season-pack-v1|")
	}
	// The indexer's search identity: an edited URL, key, category list or
	// built-in site setting must not be answered from the old config's
	// results (in memory, or persisted for a fresh client).
	cfg := c.Config()
	fmt.Fprintf(h, "routed:%s|", searchIdentity(cfg))
	if cfg.IsBuiltin() {
		fmt.Fprint(h, "builtin-attempts-v1|")
	} else if !cfg.UsesBackend() && isTVRequest(req) && req.Season == 0 && req.Episode > 0 {
		fmt.Fprint(h, "numbered-specials-v1|")
	}
	if !cfg.UsesBackend() && len(cfg.MovieCategories) > 0 && len(cfg.TVCategories) > 0 {
		// Both category lists can now specialize a source with mixed caps.
		fmt.Fprint(h, "anime-category-routing-v1|")
	}
	// The client identity decides outbound headers and parameter overrides: a
	// cached answer fetched under one identity must not serve another.
	fmt.Fprintf(h, "client-id-v2:%s|", c.searchIdentityFor(req).Fingerprint())
	fmt.Fprintf(h, "%s|%s|%d|%s|%d|%s|%d|%d|%d",
		c.indexerID(), req.Type, req.IDs.TMDB, req.IDs.IMDB, req.IDs.TVDB,
		strings.ToLower(strings.TrimSpace(req.Title)), req.Year, req.Season, req.Episode)
	if req.ManualQuery != "" {
		fmt.Fprintf(h, "|manual:%q", req.ManualQuery)
	}
	order := req.EffectiveEpisodeOrder()
	if order.Source == core.MetadataTVDB {
		fmt.Fprintf(h, "|tvdb:%s:%s", order.Kind, req.Released.UTC().Format(time.DateOnly))
	} else if order.Source != core.MetadataTMDB || order.Kind != core.OrderAired {
		fmt.Fprintf(h, "|order:%s:%s", order.Source, order.Kind)
	}
	if req.Daily && req.CanSearchByAirDate() {
		fmt.Fprintf(h, "|daily-and-numbered:%s", req.Released.UTC().Format(time.DateOnly))
	}
	if date := rescueBroadcastDate(req); !date.IsZero() {
		fmt.Fprintf(h, "|broadcast-date:%s", date.Format(time.DateOnly))
	}
	if orig := strings.ToLower(strings.TrimSpace(req.OriginalTitle)); orig != "" && orig != strings.ToLower(strings.TrimSpace(req.Title)) {
		fmt.Fprintf(h, "|%s", orig)
	}
	if eng := strings.ToLower(strings.TrimSpace(req.EnglishTitle)); eng != "" && eng != strings.ToLower(strings.TrimSpace(req.Title)) && eng != strings.ToLower(strings.TrimSpace(req.OriginalTitle)) {
		fmt.Fprintf(h, "|eng:%s", eng)
	}
	for _, sub := range subtitleQueryAliases(req) {
		fmt.Fprintf(h, "|sub:%s", strings.ToLower(sub))
	}
	// Anime requests search more (absolute numbers, kitsu ids); keys of
	// every other request stay as they were.
	if req.Anime {
		fmt.Fprintf(h, "|anime:%d", req.AbsoluteEpisode)
		if tokens := releaseparse.AnimeSearchEpisodeTokens(req); len(tokens) > 0 &&
			(len(tokens) > 1 || tokens[0] != fmt.Sprintf("%02d", releaseparse.AnimeSearchEpisode(req))) {
			fmt.Fprintf(h, "|absolute-token:%s", strings.Join(tokens, ","))
		}
		if req.Cour > 0 && req.CourEpisode > 0 {
			fmt.Fprintf(h, "|cour:%d:%d", req.Cour, req.CourEpisode)
		}
		if req.CourTVDBSeason > 0 && req.CourTVDBEpisode > 0 {
			fmt.Fprintf(h, "|courtvdb:%d:%d", req.CourTVDBSeason, req.CourTVDBEpisode)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func joinCats(cats []int) string {
	parts := make([]string, len(cats))
	for i, n := range cats {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ",")
}

func subtitleQueryAliases(req core.SearchRequest) []string {
	var out []string
	seen := map[string]bool{}
	addFrom := func(s string) {
		if s == "" {
			return
		}
		for _, a := range releaseparse.SubtitleAliases(s, req.AlternativeTitles) {
			k := strings.ToLower(strings.TrimSpace(a))
			if k == "" || seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, a)
		}
	}
	addFrom(req.Title)
	addFrom(req.OriginalTitle)
	addFrom(req.EnglishTitle)
	return out
}

// queryTitles returns the distinct search titles to try for req: Title
// first, then OriginalTitle and EnglishTitle (when distinct), then structural
// aliases and subtitle halves confirmed by AlternativeTitles.
func queryTitles(req core.SearchRequest) []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		k := strings.ToLower(s)
		if seen[k] {
			return
		}
		seen[k] = true
		out = append(out, s)
	}
	// Indexers match release names, which never carry punctuation such as
	// colons, and often drop diacritics. Like Sonarr and Radarr, search the
	// cleaned title; an accented title is also searched unaccented.
	addClean := func(s string) {
		c := cleanSearchTitle(s)
		add(c)
		if f := foldSearchTitle(c); f != c {
			add(f)
		}
	}
	addClean(req.Title)
	if req.OriginalTitle != "" && !releaseparse.TitlesMatch(req.OriginalTitle, req.Title) {
		addClean(req.OriginalTitle)
	}
	if req.EnglishTitle != "" && !releaseparse.TitlesMatch(req.EnglishTitle, req.Title) &&
		(req.OriginalTitle == "" || !releaseparse.TitlesMatch(req.EnglishTitle, req.OriginalTitle)) {
		addClean(req.EnglishTitle)
	}
	for _, a := range releaseparse.TitleAliases(req.Title) {
		addClean(a)
	}
	if req.OriginalTitle != "" {
		for _, a := range releaseparse.TitleAliases(req.OriginalTitle) {
			addClean(a)
		}
	}
	if req.EnglishTitle != "" {
		for _, a := range releaseparse.TitleAliases(req.EnglishTitle) {
			addClean(a)
		}
	}
	for _, a := range subtitleQueryAliases(req) {
		addClean(a)
	}
	return out
}

// cleanSearchTitle drops the punctuation release names never contain
// (colons, quotes, brackets, commas…) and collapses spaces; hyphens inside a
// word stay ("Spider-Man"), hyphens at a word's edge go, since many indexers
// read a leading "-" as "exclude this word" ("Re:ZERO -Starting Life in
// Another World-" → "Re ZERO Starting Life in Another World"). Apostrophes
// are removed without a gap ("Ocean's" → "Oceans"); "&" is kept.
func cleanSearchTitle(s string) string {
	cleaned := cleanSearchPunct(s)
	var out []string
	for _, w := range strings.Fields(cleaned) {
		if w = strings.Trim(w, "-"); w != "" {
			out = append(out, w)
		}
	}
	if len(out) == 0 {
		return cleaned // a title of hyphens only ("-") is kept as it was
	}
	return strings.Join(out, " ")
}

func cleanSearchPunct(s string) string {
	var b strings.Builder
	space := false
	for _, r := range composeKanaMarks(s) {
		switch {
		case r == '\'' || r == '’' || r == '‘' || r == '`':
			continue
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '&' || r == '-':
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(r)
		default:
			space = true
		}
	}
	return b.String()
}

// composeKanaMarks joins a kana and a following combining voiced or
// semi-voiced mark (U+3099, U+309A) into one letter ("カ" + U+3099 → "ガ"),
// so the punctuation cleanup does not take the mark for a separator. Nothing
// else is normalised.
func composeKanaMarks(s string) string {
	if !strings.ContainsRune(s, '\u3099') && !strings.ContainsRune(s, '\u309A') {
		return s
	}
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if n := len(out); n > 0 && (r == '\u3099' || r == '\u309A') && unicode.In(out[n-1], unicode.Hiragana, unicode.Katakana) {
			if c := []rune(norm.NFC.String(string([]rune{out[n-1], r}))); len(c) == 1 {
				out[n-1] = c[0]
				continue
			}
		}
		out = append(out, r)
	}
	return string(out)
}

// FoldSearchTitle removes diacritics ("Anéis" → "Aneis", "Ёлки" → "Елки").
// The kana voiced marks stay: they change the word (ド is not ト), so
// "メイドインアビス" must not become "メイトインアヒス".
func FoldSearchTitle(s string) string {
	return foldSearchTitle(s)
}

func foldSearchTitle(s string) string {
	var b strings.Builder
	kanaBase := false
	for _, r := range norm.NFD.String(s) {
		if unicode.Is(unicode.Mn, r) {
			if !kanaBase || (r != '\u3099' && r != '\u309A') {
				continue
			}
		} else {
			kanaBase = unicode.In(r, unicode.Hiragana, unicode.Katakana)
		}
		b.WriteRune(r)
	}
	return norm.NFC.String(b.String())
}

// isTVRequest reports whether a search asks about a show rather than a movie.
func isTVRequest(req core.SearchRequest) bool {
	return req.Type == core.TypeEpisode || req.Season > 0 || req.Type == core.TypeShow
}

func interleaveAttempts(lists [][]url.Values) []url.Values {
	var out []url.Values
	seen := map[string]bool{}
	for i := 0; ; i++ {
		any := false
		for _, list := range lists {
			if i < len(list) {
				any = true
				enc := list[i].Encode()
				if !seen[enc] {
					seen[enc] = true
					out = append(out, list[i])
				}
			}
		}
		if !any {
			break
		}
	}
	return out
}

func (c *Client) searchAttemptsSplit(req core.SearchRequest, caps *Caps) (primary, packs []url.Values) {
	if req.Category != "" || req.Type != core.TypeEpisode || req.ManualQuery != "" {
		return c.numberedSearchAttemptsSplit(req, caps)
	}
	var epLists, packLists [][]url.Values
	for _, n := range core.EpisodeSearchNumbers(req) {
		numbered := req
		if n.Season != req.Season || n.Episode != req.Episode {
			numbered = core.AliasSearchRequest(req, n)
		}
		if req.EpisodeCrosswalk != nil {
			// An anime-specific TVDB ID adaptation would otherwise replace
			// the displayed numbers on the second primary query.
			numbered.CourTVDBSeason, numbered.CourTVDBEpisode = 0, 0
			numbered.EpisodeCrosswalk = req.EpisodeCrosswalk
		}
		ep, pk := c.numberedSearchAttemptsSplit(numbered, caps)
		epLists = append(epLists, ep)
		packLists = append(packLists, pk)
	}
	return interleaveAttempts(epLists), interleaveAttempts(packLists)
}

// searchAttempts builds the ordered fallback queries for a request.
func (c *Client) searchAttempts(req core.SearchRequest, caps *Caps) []url.Values {
	primary, packs := c.searchAttemptsSplit(req, caps)
	if len(packs) == 0 {
		return primary
	}
	seen := make(map[string]bool, len(primary))
	for _, p := range primary {
		seen[p.Encode()] = true
	}
	out := slices.Clone(primary)
	for _, p := range packs {
		enc := p.Encode()
		if !seen[enc] {
			seen[enc] = true
			out = append(out, p)
		}
	}
	return out
}

// uniqueSearchAttempts compares the actual request URLs after category routing
// and identity parameters are applied. Equal text in search and tvsearch still
// represents two distinct requests.
func (c *Client) uniqueSearchAttempts(attempts []url.Values, id config.Identity) []url.Values {
	seen := make(map[string]bool, len(attempts))
	useNewznab := c.newznabPath.Load()
	return slices.DeleteFunc(attempts, func(params url.Values) bool {
		wire, err := c.apiURLForPath(params, id, useNewznab)
		if err != nil {
			return false
		}
		duplicate := seen[wire]
		seen[wire] = true
		return duplicate
	})
}

func ordinalSeason(n int) string {
	suffix := "th"
	if n%100 < 11 || n%100 > 13 {
		switch n % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return fmt.Sprintf("%d%s Season", n, suffix)
}

func (c *Client) numberedSearchAttemptsSplit(req core.SearchRequest, caps *Caps) (primary, packs []url.Values) {
	if caps != nil {
		disabled := func(v url.Values) bool { return !caps.allowsMode(v.Get("t")) }
		defer func() {
			primary = slices.DeleteFunc(primary, disabled)
			packs = slices.DeleteFunc(packs, disabled)
		}()
	}
	cfg := c.Config()
	if req.Category != "" {
		if !caps.allowsMode("search") {
			return nil, nil
		}
		cats, err := core.SearchCategories(req.Category)
		if err != nil {
			return nil, nil
		}
		v := url.Values{"extended": {"1"}, "limit": {strconv.Itoa(caps.maxResults(defaultSearchLimit))}, "t": {"search"}, "cat": {joinCats(cats)}}
		if q := strings.TrimSpace(req.Title); q != "" {
			v.Set("q", q)
		}
		return []url.Values{v}, nil
	}
	isTV := isTVRequest(req)
	catMode := c.currentSearchCatMode()
	base := func() url.Values {
		v := url.Values{"extended": {"1"}, "limit": {strconv.Itoa(caps.maxResults(defaultSearchLimit))}}
		applyDefaultSearchCats(v, cfg, caps, isTV, catMode)
		return v
	}
	if req.ManualQuery != "" {
		if !caps.allowsMode("search") {
			return nil, nil
		}
		v := base()
		v.Set("t", "search")
		v.Set("q", req.ManualQuery)
		return []url.Values{v}, nil
	}
	imdb := strings.TrimPrefix(req.IDs.IMDB, "tt")
	titles := queryTitles(req)
	var attempts []url.Values
	if isTV {
		tvdbOrder := req.EpisodeSource == core.MetadataTVDB
		mkWith := func(idKey, idVal string, season, episode int) url.Values {
			v := base()
			v.Set("t", "tvsearch")
			if idKey != "" {
				v.Set(idKey, idVal)
			}
			if season > 0 || (season == 0 && episode > 0) {
				v.Set("season", strconv.Itoa(season))
			}
			if episode > 0 {
				v.Set("ep", strconv.Itoa(episode))
			}
			return v
		}
		mk := func(idKey, idVal string) url.Values {
			return mkWith(idKey, idVal, req.Season, req.Episode)
		}
		if req.IDs.TVDB > 0 && caps.allowsTVParam("tvdbid") {
			tvdbSeason, tvdbEp := req.Season, req.Episode
			if req.CourTVDBSeason > 0 && req.Episode > 0 && req.CourTVDBEpisode > 0 {
				tvdbSeason, tvdbEp = req.CourTVDBSeason, req.CourTVDBEpisode
			} else if req.CourTVDBSeason > 0 && req.Episode == 0 {
				tvdbSeason = req.CourTVDBSeason
			}
			attempts = append(attempts, mkWith("tvdbid", strconv.FormatInt(req.IDs.TVDB, 10), tvdbSeason, tvdbEp))
		}
		if !tvdbOrder && req.IDs.TMDB > 0 && caps.allowsTVParam("tmdbid") {
			attempts = append(attempts, mk("tmdbid", strconv.FormatInt(req.IDs.TMDB, 10)))
		}
		if !tvdbOrder && imdb != "" && caps.allowsTVParam("imdbid") {
			attempts = append(attempts, mk("imdbid", imdb))
		}
		addTVDBDateQueries := func() {
			if !tvdbOrder || req.Episode <= 0 || req.Released.IsZero() {
				return
			}
			date := req.Released.UTC().Format("2006.01.02")
			for _, title := range titles {
				v := base()
				v.Set("t", "search")
				v.Set("q", title+" "+date)
				attempts = append(attempts, v)
			}
		}
		if !req.Daily && req.EpisodeCrosswalk == nil {
			addTVDBDateQueries()
		}
		for _, title := range titles {
			q := title
			switch {
			case req.Season >= 0 && req.Episode > 0:
				q = fmt.Sprintf("%s S%02dE%02d", title, req.Season, req.Episode)
			case req.Season > 0:
				q = fmt.Sprintf("%s S%02d", title, req.Season)
			}
			v := mk("", "")
			v.Set("q", q)
			attempts = append(attempts, v)
			v2 := base()
			v2.Set("t", "search")
			v2.Set("q", q)
			attempts = append(attempts, v2)
		}
		if req.Daily || req.EpisodeCrosswalk != nil {
			addTVDBDateQueries()
		}
		// Long TMDB anime seasons often map to separate TVDB seasons in
		// Fribb/anime-lists ("S03E01", "3rd Season - 01"); search those before
		// bare absolute numbers so season-1 batches do not short-circuit.
		if req.CourTVDBSeason > 0 && req.CourTVDBEpisode > 0 && req.Episode > 0 {
			for _, title := range titles {
				if req.CourTVDBSeason != req.Season || req.CourTVDBEpisode != req.Episode {
					q := fmt.Sprintf("%s S%02dE%02d", title, req.CourTVDBSeason, req.CourTVDBEpisode)
					v := mkWith("", "", req.CourTVDBSeason, req.CourTVDBEpisode)
					v.Set("q", q)
					attempts = append(attempts, v)
					v2 := base()
					v2.Set("t", "search")
					v2.Set("q", q)
					attempts = append(attempts, v2)
				}
				vOrd := base()
				vOrd.Set("t", "search")
				vOrd.Set("q", fmt.Sprintf("%s %s - %02d", title, ordinalSeason(req.CourTVDBSeason), req.CourTVDBEpisode))
				attempts = append(attempts, vOrd)
			}
		}
		// Anime releases are numbered from the series start ("Show - 1071")
		// and indexers rarely map them to seasons: search the absolute
		// number too. Identity checks still require the title and number.
		for _, token := range releaseparse.AnimeSearchEpisodeTokens(req) {
			for _, title := range titles {
				v := base()
				v.Set("t", "search")
				v.Set("q", title+" "+token)
				attempts = append(attempts, v)
			}
		}
		// Multi-cour anime seasons ("Show S01 Part 2 - 01") reset episode
		// numbers per cour; search the mapped cour and relative episode too.
		if req.Cour > 0 && req.CourEpisode > 0 && req.Season > 0 {
			for _, title := range titles {
				for _, q := range []string{
					fmt.Sprintf("%s S%02d Part %d %02d", title, req.Season, req.Cour, req.CourEpisode),
					fmt.Sprintf("%s Part %d %02d", title, req.Cour, req.CourEpisode),
				} {
					v := base()
					v.Set("t", "search")
					v.Set("q", q)
					attempts = append(attempts, v)
				}
			}
		}
		// Season-pack fallback: TV shows on both torrent and Usenet indexers
		// often exist only as full-season packs, which episode-specific queries
		// (ep=N / SxxExx) miss. Usenet runs targeted ID and "Sxx" queries;
		// Torznab also adds "tvsearch", "Season N" and "Complete" queries.
		if req.Season > 0 {
			mkSeasonWith := func(idKey, idVal string, season int) url.Values {
				v := base()
				v.Set("t", "tvsearch")
				if idKey != "" {
					v.Set(idKey, idVal)
				}
				v.Set("season", strconv.Itoa(season))
				return v
			}
			mkSeason := func(idKey, idVal string) url.Values {
				return mkSeasonWith(idKey, idVal, req.Season)
			}
			if req.Episode > 0 {
				if req.IDs.TVDB > 0 && caps.allowsTVParam("tvdbid") {
					tvdbSeason := req.Season
					if req.CourTVDBSeason > 0 {
						tvdbSeason = req.CourTVDBSeason
					}
					packs = append(packs, mkSeasonWith("tvdbid", strconv.FormatInt(req.IDs.TVDB, 10), tvdbSeason))
				}
				if !tvdbOrder && req.IDs.TMDB > 0 && caps.allowsTVParam("tmdbid") {
					packs = append(packs, mkSeason("tmdbid", strconv.FormatInt(req.IDs.TMDB, 10)))
				}
				if !tvdbOrder && imdb != "" && caps.allowsTVParam("imdbid") {
					packs = append(packs, mkSeason("imdbid", imdb))
				}
				if req.CourTVDBSeason > 0 && req.CourTVDBSeason != req.Season {
					for _, title := range titles {
						q := fmt.Sprintf("%s S%02d", title, req.CourTVDBSeason)
						if cfg.IsTorrent() {
							v := mkSeasonWith("", "", req.CourTVDBSeason)
							v.Set("q", q)
							packs = append(packs, v)
							for _, sq := range []string{
								q,
								fmt.Sprintf("%s %s", title, ordinalSeason(req.CourTVDBSeason)),
								fmt.Sprintf("%s Season %d", title, req.CourTVDBSeason),
							} {
								v2 := base()
								v2.Set("t", "search")
								v2.Set("q", sq)
								packs = append(packs, v2)
							}
						} else {
							v2 := base()
							v2.Set("t", "search")
							v2.Set("q", q)
							packs = append(packs, v2)
						}
					}
				}
				for _, title := range titles {
					q := fmt.Sprintf("%s S%02d", title, req.Season)
					if cfg.IsTorrent() {
						v := mkSeason("", "")
						v.Set("q", q)
						packs = append(packs, v)
					}
					v2 := base()
					v2.Set("t", "search")
					v2.Set("q", q)
					packs = append(packs, v2)
				}
			}
			if cfg.IsTorrent() {
				for _, title := range titles {
					v := base()
					v.Set("t", "search")
					v.Set("q", fmt.Sprintf("%s Season %d", title, req.Season))
					packs = append(packs, v)
					vc := base()
					vc.Set("t", "search")
					vc.Set("q", title+" Complete")
					packs = append(packs, vc)
				}
			}
		}
		return attempts, packs
	}
	if imdb != "" && caps.allowsMovieParam("imdbid") {
		v := base()
		v.Set("t", "movie")
		v.Set("imdbid", imdb)
		attempts = append(attempts, v)
	}
	if req.IDs.TMDB > 0 && caps.allowsMovieParam("tmdbid") {
		v := base()
		v.Set("t", "movie")
		v.Set("tmdbid", strconv.FormatInt(req.IDs.TMDB, 10))
		attempts = append(attempts, v)
	}
	for _, title := range titles {
		q := title
		if req.Year > 0 {
			q = fmt.Sprintf("%s %d", title, req.Year)
		}
		v := base()
		v.Set("t", "search")
		v.Set("q", q)
		attempts = append(attempts, v)
	}
	return attempts, nil
}

func stampMissingCategory(results []core.Release, media config.IdentityMediaType) {
	cat := config.DefaultCategoryForIdentityMedia(media)
	if cat == 0 {
		return
	}
	for i := range results {
		if results[i].Category == 0 {
			results[i].Category = cat
		}
	}
}

type freshSearchKey struct{}

type httpStatusKey struct{}

func (c *Client) trackHTTPStatus(ctx context.Context) (context.Context, *int) {
	if !debuggate.Enabled(ctx, c.logger()) {
		return ctx, nil
	}
	status := new(int)
	return context.WithValue(ctx, httpStatusKey{}, status), status
}

func recordHTTPStatus(ctx context.Context, status int) {
	if dst, ok := ctx.Value(httpStatusKey{}).(*int); ok && dst != nil {
		*dst = status
	}
}

// flightLog records, per indexer, how a viewer's Play query was answered:
// "joined in-flight request", "reused fresh result" or "own request".
func (c *Client) flightLog(kind string) func(string, ...any) {
	return func(msg string, attrs ...any) {
		// A fingerprint tells sources apart without naming them.
		c.logger().Info("indexer "+kind+" "+msg, append([]any{"indexer", logredact.Fingerprint(c.indexerID())}, attrs...)...)
	}
}

func (c *Client) logger() *slog.Logger {
	if c != nil && c.log != nil {
		return c.log
	}
	return slog.Default()
}

// safeSearchLogAttrs reports query shape without logging query values.
func safeSearchLogAttrs(params url.Values) []any {
	mode := params.Get("t")
	switch mode {
	case "search", "movie", "tvsearch":
	default:
		mode = "other"
	}
	return []any{"t", mode, "query_fields", len(params)}
}

func safeRequestLogAttrs(req core.SearchRequest) []any {
	return []any{"tmdbid", req.IDs.TMDB, "tvdbid", req.IDs.TVDB, "season", req.Season, "ep", req.Episode}
}

func budgetSkipReason(err error) string {
	switch {
	case errors.Is(err, ErrIndexerPaused):
		return "paused"
	case errors.Is(err, errSpeculativeShare):
		return "speculative_share"
	case errors.Is(err, core.ErrBudgetExhausted):
		return "budget_exhausted"
	case errors.Is(err, core.ErrIndexerHostBusy):
		return "host_busy"
	case errors.Is(err, core.ErrForegroundOnly):
		return "foreground_only"
	default:
		return ""
	}
}

// A serial fallback reached after a failed query cannot seed the
// playback cache, even under the individual query key.
type failedCascadeKey struct{}

// doSearch caches each exact wire query across title, rescue and plugin paths.
func (c *Client) doSearch(ctx context.Context, params url.Values, id config.Identity, media config.IdentityMediaType) (results []core.Release, err error) {
	if core.SearchIsRescue(ctx) {
		started := time.Now()
		defer func() {
			c.noteQuery(ctx, params.Get("t"), params.Get("q"), params, len(results), err, time.Since(started))
		}()
	}
	if !hasTitleQuery(params) {
		if core.IndexerPurpose(ctx) != core.IndexerPurposeFeed {
			return nil, fmt.Errorf("newznab: search request has no usable identifiers")
		}
		// Availability paginates a changing feed using its saved boundary.
		return c.requestSearch(ctx, params, id, media)
	}
	if core.IndexerPurpose(ctx) == core.IndexerPurposeTest {
		return c.requestSearch(ctx, params, id, media)
	}
	hash := sha256.New()
	fmt.Fprintf(hash, "%s|%s|%s|%v|%s", c.indexerID(), searchIdentity(c.Config()), id.Fingerprint(), media, params.Encode())
	key := "query:v2:" + hex.EncodeToString(hash.Sum(nil))
	emit, _ := ctx.Value(searchArrivalKey{}).(func([]core.Release))
	flight := key
	fresh := ctx.Value(freshSearchKey{}) != nil
	if fresh {
		flight += "|fresh"
	}
	return c.queryFlights.run(ctx, flight, emit, func(ctx context.Context) ([]core.Release, error) {
		if !fresh {
			if cached, ok := c.cacheGet(ctx, key); ok {
				core.NotePrivate(ctx, cached)
				if debuggate.Enabled(ctx, c.logger()) {
					c.logger().Debug("newznab query cache hit", append([]any{"purpose", usagePurpose(ctx), "results", len(cached)}, safeSearchLogAttrs(params)...)...)
				}
				if emit != nil && len(cached) > 0 {
					emit(slices.Clone(cached))
				}
				return cached, nil
			}
		}
		rs, err := c.requestSearch(ctx, params, id, media)
		// Every copy a query returned, before any de-duplication, also
		// from an answer that then failed.
		core.NotePrivate(ctx, rs)
		if err == nil && ctx.Value(failedCascadeKey{}) == nil {
			c.cachePut(context.WithoutCancel(ctx), key, rs)
		}
		return rs, err
	})
}

func (c *Client) requestSearch(ctx context.Context, params url.Values, id config.Identity, media config.IdentityMediaType) ([]core.Release, error) {
	ctx = c.withQuotaEndpoint(ctx)
	if err := c.searchPaused(ctx); err != nil {
		if debuggate.Enabled(ctx, c.logger()) {
			c.logger().Debug("newznab search skipped", append([]any{"purpose", usagePurpose(ctx), "reason", "paused"}, safeSearchLogAttrs(params)...)...)
		}
		return nil, err
	}
	usedNewznab := c.newznabPath.Load()
	u, err := c.apiURLForPath(params, id, usedNewznab)
	if err != nil {
		return nil, err
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return nil, redactURLError(err)
	}
	if !hasTitleQuery(parsed.Query()) && core.IndexerPurpose(ctx) != core.IndexerPurposeFeed {
		return nil, fmt.Errorf("newznab: search request has no usable identifiers")
	}
	// A background search the budget will refuse must not queue for a
	// pacer turn first, only to be refused after the wait.
	if err := c.backgroundBudgetRefusal(ctx, "hit"); err != nil {
		c.emit(Event{
			Kind:            searchEventKind(ctx),
			Purpose:         usagePurpose(ctx),
			BudgetExhausted: true,
			SpeculativeHeld: errors.Is(err, errSpeculativeShare),
			At:              c.now(),
		})
		if debuggate.Enabled(ctx, c.logger()) {
			c.logger().Debug("newznab search skipped", append([]any{"purpose", usagePurpose(ctx), "reason", budgetSkipReason(err)}, safeSearchLogAttrs(params)...)...)
		}
		return nil, err
	}
	if lookup := core.SeasonLookupFrom(ctx); lookup != nil && c.isProwlarr() {
		// Prowlarr already paces requests to each indexer. Queue a drawer's
		// requests for the same indexer here, before claiming an origin slot
		// or starting an HTTP timeout, without holding up other indexers.
		release, err := lookup.Turn(ctx, "newznab:"+c.indexerID())
		if err != nil {
			return nil, err
		}
		defer release()
	}
	started := time.Now()
	admitted := false
	reserved := false
	gctx, httpStatus := c.trackHTTPStatus(ctx)
	if httpStatus != nil {
		gctx = context.WithValue(gctx, searchReservedLogKey{}, &reserved)
	}
	attempt := func(u string) ([]core.Release, error) {
		return c.guardSearch(gctx, u, true, c.requestTimeout(), func(ctx context.Context) ([]core.Release, error) {
			admitted = true
			started = time.Now()
			if emit, ok := ctx.Value(searchArrivalKey{}).(func([]core.Release)); ok {
				wrappedEmit := emit
				if config.DefaultCategoryForIdentityMedia(media) != 0 {
					wrappedEmit = func(rs []core.Release) {
						stampMissingCategory(rs, media)
						emit(rs)
					}
				}
				rs, serr := c.getSearchStream(ctx, u, wrappedEmit, id)
				if serr != nil && !keepFlight(ctx) && c.canFallbackNewznabPath(serr, usedNewznab) {
					// {base}/api answered 404: retry once on {base}/api/newznab.
					alt, aerr := c.apiURLForPath(params, id, true)
					if aerr != nil {
						return nil, aerr
					}
					if rs, serr = c.getSearchStream(ctx, alt, wrappedEmit, id); serr == nil {
						c.rememberNewznabPath(ctx)
					}
				}
				return rs, serr
			}
			body, _, err := c.get(ctx, c.searchClient(ctx), u, 20<<20, id, "hit")
			if err != nil && !keepFlight(ctx) && c.canFallbackNewznabPath(err, usedNewznab) {
				// {base}/api answered 404: retry once on {base}/api/newznab.
				alt, aerr := c.apiURLForPath(params, id, true)
				if aerr != nil {
					return nil, aerr
				}
				if body, _, err = c.get(ctx, c.searchClient(ctx), alt, 20<<20, id, "hit"); err == nil {
					c.rememberNewznabPath(ctx)
				}
			}
			if err != nil {
				return nil, err
			}
			return parseFeed(body, c.Name())
		})
	}
	results, err := attempt(u)
	// Each Keep fallback must release the prior guard before pacing again.
	if err != nil && keepFlight(ctx) && c.canFallbackNewznabPath(err, usedNewznab) {
		alt, aerr := c.apiURLForPath(params, id, true)
		if aerr != nil {
			return nil, aerr
		}
		if results, err = attempt(alt); err == nil {
			c.rememberNewznabPath(ctx)
		}
	}
	if err == nil && c.Config().IsTorrent() {
		// A Torznab indexer's results are torrents even when an item
		// carries only a .torrent download link.
		for i := range results {
			results[i].Protocol = core.ProtocolTorrent
		}
	}
	if err == nil {
		stampMissingCategory(results, media)
	}
	core.NotePrivate(ctx, results)
	out := c.feedReleases(results)
	if admitted && !(err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, ErrIndexerPaused))) {
		localBudget := errors.Is(err, errLocalBudget)
		now := c.now()
		var dur, age time.Duration
		if !localBudget {
			dur = time.Since(started)
			age = averageReleaseAge(out, now)
		}
		c.emit(Event{
			Kind:            searchEventKind(ctx),
			Purpose:         usagePurpose(ctx),
			Success:         err == nil,
			Empty:           err == nil && len(out) == 0,
			BudgetExhausted: localBudget,
			SpeculativeHeld: localBudget && errors.Is(err, errSpeculativeShare),
			RateLimited:     !localBudget && errors.Is(err, core.ErrBudgetExhausted),
			Results:         len(out),
			Duration:        dur,
			AverageAge:      age,
			At:              now,
		})
	}
	if !core.SearchIsRescue(ctx) {
		c.noteQuery(ctx, params.Get("t"), params.Get("q"), params, len(out), err, time.Since(started))
	}
	if httpStatus != nil {
		logAttrs := []any{
			"purpose", usagePurpose(ctx),
			"admitted", admitted,
			"reserved", reserved,
			"results", len(out),
			"duration_ms", time.Since(started).Milliseconds(),
		}
		if *httpStatus > 0 {
			logAttrs = append(logAttrs, "http_status", *httpStatus)
		}
		if err != nil {
			if reason := budgetSkipReason(err); reason != "" {
				logAttrs = append(logAttrs, "skip_reason", reason)
			} else if !admitted {
				logAttrs = append(logAttrs, "skip_reason", "breaker_or_host")
			}
			logAttrs = append(logAttrs, "outcome", logredact.ErrorKind(err))
		}
		logAttrs = append(logAttrs, safeSearchLogAttrs(params)...)
		c.logger().Debug("newznab search request", logAttrs...)
	}
	return out, err
}

// Search implements core.Indexer.
// primaryMissKey suffixes the cache key of a primary query that found
// nothing for speculative work, which never asks the fallbacks.
const primaryMissKey = "|primary-miss"

func (c *Client) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	defer core.MeasureWait(ctx, "indexer.search_calls")()
	// Its own record of private copies, stored with its cached results.
	ctx, _ = core.WithPrivateHashes(ctx)
	ctx, cancelBudget := c.withSearchBudget(ctx)
	defer cancelBudget()
	cfg := c.Config()
	if cfg.OwnLibrary && indexerRequestSkipReason(ctx, req, cfg, c.indexerID()) != "" {
		return nil, nil
	}
	if keepFlight(ctx) && cfg.UsesBackend() {
		if b, err := c.backend(); err == nil {
			if policy, ok := b.(interface{ SkipKeep(context.Context) bool }); ok && policy.SkipKeep(ctx) {
				return nil, nil
			}
		}
	}
	if override := cfg.KindCategories[req.CategoryKey]; req.CategoryKey != "" && len(override) > 0 {
		req.Category = joinCats(override)
	}
	cats, err := core.SearchCategories(req.Category)
	if err != nil {
		return nil, err
	}
	if !isAnimeSearch(req) && (namedAnimeSource(cfg) || (!cfg.UsesBackend() && animeOnly(cfg, c.cachedCaps(ctx)))) {
		return nil, nil
	}
	if err := c.checkSearchCategory(ctx, cfg, req.Category, cats); err != nil {
		if debuggate.Enabled(ctx, c.logger()) {
			c.logger().Debug("newznab search skipped", "reason", "unsupported_category")
		}
		return nil, fmt.Errorf("indexer %q: %w", c.Name(), err)
	}
	if !cfg.Enabled {
		if debuggate.Enabled(ctx, c.logger()) {
			c.logger().Debug("newznab search skipped", "reason", "disabled")
		}
		return nil, fmt.Errorf("indexer %q is disabled", c.Name())
	}
	if core.TorrentOnlySearch(ctx) && !cfg.IsTorrent() {
		return nil, nil
	}
	identity := searchIdentity(cfg)
	catState := c.loadSearchCatState(ctx, identity)
	usesDefaultCat := !cfg.UsesBackend() && c.usesDefaultSearchCats(cfg, req)
	key := cacheKey(c, req)
	ctx = withCacheAge(ctx, req.Released)
	if req.Category != "" && strings.TrimSpace(req.Title) == "" && (!cfg.UsesBackend() || req.Lookup == nil) {
		return c.cachedCategoryListing(ctx, cats)
	}
	speculative := core.SpeculativeIndexerWork(ctx) && !core.CompleteDetailSearch(ctx) || core.IsBackgroundCheck(ctx)
	cacheOnly := core.CachedIndexerSearch(ctx)
	if req.Fresh && !cacheOnly {
		ctx = context.WithValue(ctx, freshSearchKey{}, true)
	} else {
		if cached, ok := c.cacheGet(ctx, key); ok {
			if debuggate.Enabled(ctx, c.logger()) {
				c.logger().Debug("newznab search cache hit", append([]any{"purpose", usagePurpose(ctx), "results", len(cached)}, safeRequestLogAttrs(req)...)...)
			}
			c.emit(Event{Kind: "cache", Purpose: usagePurpose(ctx), Success: true, Cached: true, Results: len(cached)})
			c.noteQuery(ctx, "cache", req.Title, nil, len(cached), nil, 0)
			if cfg.IsAddon() || cfg.IsStremio() {
				cached = slices.Clone(cached)
				setAddonStreamRefs(cached, req)
			}
			return cached, nil
		}
		if speculative {
			// A primary query that already missed for speculative work.
			if cached, ok := c.cacheGet(ctx, key+primaryMissKey); ok {
				if cacheOnly {
					// The earlier probe covered only the primary query.
					core.NoteSearchIncomplete(ctx)
				}
				if debuggate.Enabled(ctx, c.logger()) {
					c.logger().Debug("newznab search cache hit", append([]any{"purpose", usagePurpose(ctx), "primary_miss", true, "results", len(cached)}, safeRequestLogAttrs(req)...)...)
				}
				c.emit(Event{Kind: "cache", Purpose: usagePurpose(ctx), Success: true, Cached: true, Results: len(cached)})
				return cached, nil
			}
		}
	}
	// Check shared positive answers first, even when a previous Keep pass
	// exhausted this title's fallbacks. Play never consults these misses.
	if keepFlight(ctx) && !req.Fresh {
		c.cacheMu.RLock()
		until := c.keepEmpty[key]
		c.cacheMu.RUnlock()
		if c.now().Before(until) {
			return nil, nil
		}
	}
	unattendedAddon := cfg.IsAddon() && core.UnattendedIndexerSearch(ctx)
	backgroundCategory := cacheOnly && unattendedAddon && req.Category != "" &&
		!core.ExplicitCachedIndexerSearch(ctx) && c.allowsBackgroundCategorySearch(ctx)
	if liveSearchRefused(ctx, cacheOnly && !backgroundCategory) {
		if debuggate.Enabled(ctx, c.logger()) {
			c.logger().Debug("newznab search skipped", append([]any{"purpose", usagePurpose(ctx), "reason", "foreground_only"}, safeRequestLogAttrs(req)...)...)
		}
		if unattendedAddon {
			return nil, ErrBackgroundSourcePluginSearch
		}
		return nil, core.ErrForegroundOnly
	}
	if backgroundCategory {
		// A plugin may return a narrower answer for unattended work. Keep it
		// available to repeat background searches without replacing a foreground answer.
		key += "|background-category:" + core.IndexerPurpose(ctx)
		if cached, ok := c.cacheGet(ctx, key); ok {
			c.emit(Event{Kind: "cache", Purpose: usagePurpose(ctx), Success: true, Cached: true, Results: len(cached)})
			c.noteQuery(ctx, "cache", req.Title, nil, len(cached), nil, 0)
			return cached, nil
		}
		ctx = context.WithValue(ctx, backgroundCategoryHitKey{}, c)
	}
	// Exhausted limits prohibit new requests, not reuse of already fetched
	// results and NZBs. The manager must reach this cache before this check.
	// A search that reads a season lookup's answer leaves these checks to
	// the lookup's one real request.
	seasonRow := c.readsSeason(ctx, req)
	if !seasonRow {
		if until, exhausted := c.searchExhausted(ctx); exhausted {
			if debuggate.Enabled(ctx, c.logger()) {
				c.logger().Debug("newznab search skipped", append([]any{"purpose", usagePurpose(ctx), "reason", "budget_exhausted"}, safeRequestLogAttrs(req)...)...)
			}
			c.emit(Event{Kind: "search", Purpose: usagePurpose(ctx), BudgetExhausted: true})
			cause := c.accountCooldown(ctx)
			if cause == nil {
				cause = fmt.Errorf("indexer %q: %w: %w", c.Name(), errLocalBudget, core.ErrBudgetExhausted)
			}
			return nil, &searchGapError{until: until, err: cause}
		}
		if err := c.searchPaused(ctx); err != nil {
			if debuggate.Enabled(ctx, c.logger()) {
				c.logger().Debug("newznab search skipped", append([]any{"purpose", usagePurpose(ctx), "reason", "rate_limit_or_paused"}, safeRequestLogAttrs(req)...)...)
			}
			return nil, err
		}
	}
	if c.Config().UsesBackend() {
		started := debuggate.Start(ctx, c.logger())
		results, incomplete, err := c.sharedBackendSearch(ctx, req, key, seasonRow)
		if !started.IsZero() {
			c.logger().Debug("newznab backend search", append([]any{"purpose", usagePurpose(ctx), "results", len(results), "incomplete", incomplete, "duration_ms", time.Since(started).Milliseconds(), "outcome", logredact.ErrorKind(err)}, safeRequestLogAttrs(req)...)...)
		}
		if err != nil {
			return nil, err
		}
		if ctx.Err() != nil {
			return (AttemptResult{Releases: results}).Finish(ctx)
		}
		// Episode rows read from a season answer only cover the drawer.
		// Remote category plugins also receive the search purpose.
		categoryPurpose := keepFlight(ctx) && cfg.IsAddon() && req.Category != ""
		if !incomplete && !categoryPurpose && !(seasonRow && req.Episode > 0) {
			c.cachePut(ctx, key, results)
		}
		return results, nil
	}
	media := config.IdentityMediaTypeForSearch(req)
	id := c.identityFor(config.RequestSearch, cfg.URL, media)
	capsStarted := time.Now()
	br := c.searchBreaker(ctx)
	caps, capsErr := c.Caps(ctx) // best effort; failures just mean no param gating
	if errors.Is(capsErr, core.ErrIndexerHostBusy) {
		return nil, capsErr
	}
	if capsErr != nil && ctx.Err() != nil {
		return nil, c.noteCapsTimeout(ctx, br, capsErr, capsStarted)
	}
	cats = routedCategories(cfg, caps, req)
	if len(cats) == 0 {
		return nil, nil
	}
	attempts := c.primarySearchAttempts(req, caps, catState.mode)
	primaryCount := 1 + len(dailySearchAttempts(req, caps))
	if req.EpisodeCrosswalk != nil && req.Category == "" {
		primaryCount += len(core.EpisodeAliases(req))
	}
	usesDefaultCat = usesDefaultCat && !animeOnly(cfg, caps)
	routeSearchAttempts(attempts, cats, usesDefaultCat, catState.mode)
	attempts = c.uniqueSearchAttempts(attempts, id)
	if len(attempts) == 0 {
		return nil, fmt.Errorf("newznab: search request has no usable identifiers")
	}
	searchCtx := ctx
	unfiltered := attempts[0].Get("cat") == ""
	if unfiltered {
		if emit, ok := ctx.Value(searchArrivalKey{}).(func([]core.Release)); ok {
			searchCtx = context.WithValue(ctx, searchArrivalKey{}, func(rs []core.Release) {
				if kept := filterVideoReleases(rs); len(kept) > 0 {
					emit(kept)
				}
			})
		}
	}
	confirmCatMode := func() {
		if usesDefaultCat && !catState.verified {
			catState.verified = true
			catState.checked = c.now()
			c.saveSearchCatState(ctx, catState)
		}
	}
	var firstErr error
	var results []core.Release
	seen := make(map[string]bool)
	primaryCount = min(primaryCount, len(attempts))
	// Daily playback can need a date keyword, a numbered lookup, and a
	// date-parameter lookup. On uncapped direct indexers these independent
	// queries can share one round-trip window. Keep paced sources serial.
	type primaryResult struct {
		rows []core.Release
		err  error
	}
	var dailyResults []primaryResult
	if req.Daily && core.IndexerPurpose(ctx) == core.IndexerPurposePlayback &&
		!speculative && !backgroundFlight(ctx) && !c.isProwlarr() && c.DailyAPILimit() == 0 &&
		primaryCount > 1 && primaryCount <= br.burstLimit(3) {
		dailyResults = make([]primaryResult, primaryCount)
		var wg sync.WaitGroup
		for i, attempt := range attempts[:primaryCount] {
			wg.Go(func() {
				dailyResults[i].rows, dailyResults[i].err = c.doSearch(searchCtx, attempt, id, media)
			})
		}
		wg.Wait()
	}
	var dailyTerminalErr error
	for i, attempt := range attempts[:primaryCount] {
		var rows []core.Release
		var err error
		if dailyResults == nil {
			rows, err = c.doSearch(searchCtx, attempt, id, media)
		} else {
			rows, err = dailyResults[i].rows, dailyResults[i].err
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			if debuggate.Enabled(ctx, c.log) {
				c.log.Debug("newznab search attempt failed", "outcome", logredact.ErrorKind(err))
			}
			if errors.Is(err, core.ErrBudgetExhausted) || errors.Is(err, core.ErrIndexerHostBusy) || transientFailure(err) {
				if dailyResults != nil {
					// Read the other completed queries before returning a
					// partial answer. A failed query still precludes fallbacks.
					if dailyTerminalErr == nil {
						dailyTerminalErr = err
					}
					continue
				}
				if len(results) == 0 {
					return nil, err
				}
				break
			}
			continue
		}
		if unfiltered {
			rows = filterVideoReleases(rows)
		}
		for _, row := range rows {
			key := row.ID
			if row.InfoHash != "" {
				key = row.InfoHash
			}
			if i == 0 || key == "" || !seen[key] {
				seen[key] = true
				results = append(results, row)
			}
		}
	}
	if len(results) > 0 {
		confirmCatMode()
		if firstErr == nil {
			c.cachePut(ctx, key, results)
		}
		return (AttemptResult{Releases: results, Err: firstErr}).Finish(ctx)
	}
	if dailyTerminalErr != nil {
		return nil, dailyTerminalErr
	}
	if speculative {
		// Speculative work (warm-ups, detail discovery, watchlist, cache
		// fill, availability) asks the targeted primary query only. The
		// fallback queries (other ids, keyword and alias searches, season
		// packs) cost a request each and are kept for a viewer's Play, whose
		// rescue also runs them when nothing found here plays. The miss is
		// remembered for speculative work only: Play still runs fallbacks.
		if firstErr == nil {
			c.cachePut(ctx, key+primaryMissKey, nil)
		}
		return nil, firstErr
	}
	rest := attempts[primaryCount:]
	canProbeCats := usesDefaultCat && !catState.verified && catState.mode == searchCatDefault &&
		len(capsSubcategories(caps, isTVRequest(req))) > 0
	fallbacks, _ := ctx.Value(searchFallbackKey{}).(searchFallbacks)
	if (len(rest) > 0 || canProbeCats) && fallbacks.appliesTo(c) {
		var done func()
		searchCtx, done = fallbacks.context(searchCtx)
		defer done()
	}
	if len(rest) > 0 {
		// When the primary attempt misses on an uncapped indexer, fan out the
		// fallback queries (alternate IDs, keyword search, OriginalTitle/aliases,
		// season packs) in bounded parallel bursts so obscure titles resolve in
		// a single round-trip instead of N serial timeouts. A capped indexer
		// or background request tries them one at a time. Prowlarr can
		// pace upstream requests even when Ether has no daily limit.
		prowlarrPlayback := (core.IndexerPurpose(ctx) == core.IndexerPurposePlayback || fallbacks.prowlarrOnly) && c.isProwlarr()
		// Keep sends serially, but must finish the same group of queries
		// before publishing an answer under the playback title key.
		keepBatch := keepFlight(ctx) && !c.isProwlarr()
		if (!backgroundFlight(ctx) || keepBatch) && !prowlarrPlayback && c.DailyAPILimit() == 0 && firstErr == nil {
			const maxBurstWidth = 4
			for base := 0; base < len(rest); {
				if err := searchCtx.Err(); err != nil {
					return nil, err
				}
				width := c.br.burstLimit(maxBurstWidth)
				end := min(base+width, len(rest))
				batch := rest[base:end]
				base = end
				type outSlot struct {
					res []core.Release
					err error
				}
				slots := make([]outSlot, len(batch))
				var wg sync.WaitGroup
				for i, p := range batch {
					query := func() {
						res, derr := c.doSearch(searchCtx, p, id, media)
						if derr == nil && unfiltered {
							res = filterVideoReleases(res)
						}
						slots[i].res, slots[i].err = res, derr
					}
					if keepBatch {
						query()
					} else {
						wg.Go(query)
					}
				}
				wg.Wait()
				var merged []core.Release
				seen := map[string]bool{}
				var budgetErr error
				down := false
				for _, s := range slots {
					if s.err != nil {
						if errors.Is(s.err, core.ErrBudgetExhausted) && budgetErr == nil {
							budgetErr = s.err
						} else if firstErr == nil {
							firstErr = s.err
						}
						down = down || transientFailure(s.err)
						continue
					}
					for _, r := range s.res {
						k := r.ID
						if r.InfoHash != "" {
							k = r.InfoHash
						}
						if !seen[k] {
							seen[k] = true
							merged = append(merged, r)
						}
					}
				}
				if len(merged) > 0 {
					confirmCatMode()
					if searchCtx.Err() == nil && (!keepBatch || firstErr == nil && budgetErr == nil) {
						c.cachePut(ctx, key, merged)
					} else if searchCtx.Err() != nil || firstErr != nil || !core.NoteKeepMiss(ctx, budgetErr) {
						core.NoteSearchIncomplete(ctx)
					}
					return merged, nil
				}
				if budgetErr != nil {
					return nil, budgetErr
				}
				if down {
					return nil, firstErr
				}
			}
		} else {
			for _, params := range rest {
				if err := searchCtx.Err(); err != nil {
					return nil, err
				}
				attemptCtx := searchCtx
				if keepFlight(ctx) && firstErr != nil {
					attemptCtx = context.WithValue(searchCtx, failedCascadeKey{}, true)
				}
				results, err := c.doSearch(attemptCtx, params, id, media)
				if err == nil && unfiltered {
					results = filterVideoReleases(results)
				}
				if err != nil {
					if errors.Is(err, core.ErrBudgetExhausted) || errors.Is(err, core.ErrIndexerHostBusy) {
						return nil, err
					}
					if firstErr == nil {
						firstErr = err
					}
					if debuggate.Enabled(ctx, c.log) {
						c.log.Debug("newznab search attempt failed", "outcome", logredact.ErrorKind(err))
					}
					if transientFailure(err) {
						return nil, err
					}
					continue
				}
				if len(results) > 0 {
					confirmCatMode()
					// A failed earlier query can change both the stopping
					// point and the result set when playback tries again.
					if keepFlight(ctx) && firstErr != nil {
						return (AttemptResult{Releases: results, Err: firstErr}).Finish(ctx)
					}
					c.cachePut(ctx, key, results)
					return results, nil
				}
			}
		}
	}
	if firstErr == nil && canProbeCats && !c.now().Before(catState.probeBackoffUntil) {
		probed, mode, perr := c.probeBroaderSearchCats(searchCtx, req, caps, attempts, id, media, identity)
		if perr != nil {
			if errors.Is(perr, core.ErrBudgetExhausted) || errors.Is(perr, core.ErrIndexerHostBusy) || transientFailure(perr) {
				return nil, perr
			}
			firstErr = perr
		} else if len(probed) > 0 {
			if mode != searchCatDefault {
				key = cacheKey(c, req)
			}
			c.cachePut(ctx, key, probed)
			return probed, nil
		}
	}
	if firstErr != nil {
		return nil, firstErr
	}
	if err := searchCtx.Err(); err != nil {
		return nil, err
	}
	c.cachePut(ctx, key, nil)
	if keepFlight(ctx) && capsErr == nil && !core.SearchCoverageFrom(ctx).Incomplete() {
		now := c.now()
		c.cacheMu.Lock()
		if c.keepEmpty == nil {
			c.keepEmpty = make(map[string]time.Time)
		}
		if len(c.keepEmpty) >= 4096 {
			for k, until := range c.keepEmpty {
				if !now.Before(until) {
					delete(c.keepEmpty, k)
				}
			}
		}
		if len(c.keepEmpty) < 4096 {
			c.keepEmpty[key] = now.Add(6 * time.Hour)
		}
		c.cacheMu.Unlock()
	}
	return nil, nil
}

// rescueAttempts builds broader keyword, alias, season-pack and miniseries
// queries for a second-pass rescue when the primary search returned only
// dead/unhealthy or non-matching releases.
func (c *Client) rescueAttempts(req core.SearchRequest, caps *Caps, packsFirst bool) []url.Values {
	cfg := c.Config()
	isTV := isTVRequest(req)
	catMode := c.currentSearchCatMode()
	base := func() url.Values {
		v := url.Values{"extended": {"1"}, "limit": {strconv.Itoa(caps.maxResults(defaultSearchLimit))}}
		applyDefaultSearchCats(v, cfg, caps, isTV, catMode)
		return v
	}
	primary, packs := c.searchAttemptsSplit(req, caps)
	alreadyFirst := ""
	skipFirst := len(primary) > 0 && (!req.Daily || packsFirst || len(dailySearchAttempts(req, caps)) == 0)
	if skipFirst {
		alreadyFirst = primary[0].Encode()
	}
	seen := map[string]bool{}
	if alreadyFirst != "" {
		seen[alreadyFirst] = true
	}
	var out []url.Values
	add := func(v url.Values) {
		if !caps.allowsMode(v.Get("t")) {
			return
		}
		enc := v.Encode()
		if enc == "" || seen[enc] {
			return
		}
		seen[enc] = true
		out = append(out, v)
	}
	if packsFirst {
		for _, p := range packs {
			add(p)
		}
	}
	if skipFirst {
		primary = primary[1:]
	}
	for _, p := range primary {
		add(p)
	}
	titles := queryTitles(req)
	altTitles := rescueAlternativeTitles(req, titles)
	nonLatinOriginal := hasNonLatinRune(req.OriginalTitle)
	if isTV {
		// Prioritize distinct alternative/English titles (e.g. "I Live Alone"
		// when TMDB's primary English title is "Home Alone") with explicit
		// episode/bare-episode/air-date queries before falling back to broad
		// season-pack queries.
		if req.Season > 0 && req.Episode > 0 {
			animeTokens := releaseparse.AnimeSearchEpisodeTokens(req)
			for _, alt := range altTitles {
				vSE := base()
				vSE.Set("t", "search")
				vSE.Set("q", fmt.Sprintf("%s S%02dE%02d", alt, req.Season, req.Episode))
				add(vSE)
				for _, token := range animeTokens {
					vAbs := base()
					vAbs.Set("t", "search")
					vAbs.Set("q", alt+" "+token)
					add(vAbs)
				}
				if req.Season == 1 || req.Episode >= 100 || nonLatinOriginal {
					vEp := base()
					vEp.Set("t", "search")
					vEp.Set("q", fmt.Sprintf("%s E%02d", alt, req.Episode))
					add(vEp)
				}
			}
			// Bare E### and broadcast air-date queries for long-running /
			// Asian variety shows that omit Sxx (e.g. "I Live Alone E674",
			// "나 혼자 산다 E674", "I Live Alone 241115").
			if req.Season == 1 || req.Episode >= 100 || nonLatinOriginal {
				for _, title := range titles {
					if req.Episode > 20 || nonLatinOriginal {
						vEp := base()
						vEp.Set("t", "search")
						vEp.Set("q", fmt.Sprintf("%s E%02d", title, req.Episode))
						add(vEp)
					}
				}
			}
			if date := rescueBroadcastDate(req); !date.IsZero() {
				// Every title's broadcast-style YYMMDD date before any
				// YYYY.MM.DD form, so the capped rescue reaches the date
				// form Korean releases use for each title.
				for _, layout := range []string{"060102", "2006.01.02"} {
					formatted := date.Format(layout)
					for _, title := range append(slices.Clone(altTitles), titles...) {
						v := base()
						v.Set("t", "search")
						v.Set("q", fmt.Sprintf("%s %s", title, formatted))
						add(v)
					}
				}
			}
		}
		for _, p := range packs {
			add(p)
		}
		for _, title := range titles {
			if req.Season > 0 && req.Episode > 0 {
				// Season pack queries (mapped TVDB season first, then S01 / Season 1 / Complete).
				if req.CourTVDBSeason > 0 && req.CourTVDBSeason != req.Season {
					for _, sq := range []string{
						fmt.Sprintf("%s S%02d", title, req.CourTVDBSeason),
						fmt.Sprintf("%s %s", title, ordinalSeason(req.CourTVDBSeason)),
						fmt.Sprintf("%s Season %d", title, req.CourTVDBSeason),
					} {
						vTVDB := base()
						vTVDB.Set("t", "search")
						vTVDB.Set("q", sq)
						add(vTVDB)
					}
				}
				vS := base()
				vS.Set("t", "search")
				vS.Set("q", fmt.Sprintf("%s S%02d", title, req.Season))
				add(vS)
				vSeason := base()
				vSeason.Set("t", "search")
				vSeason.Set("q", fmt.Sprintf("%s Season %d", title, req.Season))
				add(vSeason)
				if req.Season == 1 && req.Episode <= 20 {
					vPart := base()
					vPart.Set("t", "search")
					vPart.Set("q", fmt.Sprintf("%s Part %d", title, req.Episode))
					add(vPart)
					vEp := base()
					vEp.Set("t", "search")
					vEp.Set("q", fmt.Sprintf("%s E%02d", title, req.Episode))
					add(vEp)
				}
			}
			vComp := base()
			vComp.Set("t", "search")
			vComp.Set("q", title+" Complete")
			add(vComp)
		}
		return out
	}
	// Movies: also try bare title without year for uploads whose indexed
	// release name omitted the year or used a festival release year.
	for _, title := range append(slices.Clone(titles), altTitles...) {
		v := base()
		v.Set("t", "search")
		v.Set("q", title)
		add(v)
	}
	return out
}

func (c *Client) primarySearchAttempts(req core.SearchRequest, caps *Caps, mode searchCatMode) []url.Values {
	if req.Daily {
		if daily := dailySearchAttempts(req, caps); len(daily) > 0 {
			for _, query := range daily {
				applyDefaultSearchCats(query, c.Config(), caps, true, mode)
			}
			slices.Reverse(daily)
			numbered := c.searchAttempts(req, caps)
			if req.EpisodeCrosswalk != nil {
				n := min(len(core.EpisodeSearchNumbers(req)), len(numbered))
				return slices.Concat(numbered[:n], daily, numbered[n:])
			}
			if len(numbered) > 0 {
				// Give the two representations the first hits when the
				// indexer has only a little budget left.
				daily = slices.Insert(daily, 1, numbered[0])
				numbered = numbered[1:]
			}
			return append(daily, numbered...)
		}
	}
	return c.searchAttempts(req, caps)
}

// dailySearchAttempts builds the supported date queries for a date-identified show.
func dailySearchAttempts(req core.SearchRequest, caps *Caps) []url.Values {
	if !req.Daily || !req.CanSearchByAirDate() {
		return nil
	}
	titles := queryTitles(req)
	date := req.Released.UTC()
	base := func(mode string) url.Values {
		return url.Values{"t": {mode}, "extended": {"1"}, "limit": {strconv.Itoa(caps.maxResults(defaultSearchLimit))}}
	}
	var out []url.Values
	if caps.allowsTVParam("season") && caps.allowsTVParam("ep") {
		v := base("tvsearch")
		switch {
		case req.IDs.TVDB > 0 && caps.allowsTVParam("tvdbid"):
			v.Set("tvdbid", strconv.FormatInt(req.IDs.TVDB, 10))
		case req.IDs.TMDB > 0 && caps.allowsTVParam("tmdbid"):
			v.Set("tmdbid", strconv.FormatInt(req.IDs.TMDB, 10))
		case req.IDs.IMDB != "" && caps.allowsTVParam("imdbid"):
			v.Set("imdbid", strings.TrimPrefix(req.IDs.IMDB, "tt"))
		case len(titles) > 0 && caps.allowsTVParam("q"):
			v.Set("q", titles[0])
		}
		if v.Get("tvdbid") != "" || v.Get("tmdbid") != "" || v.Get("imdbid") != "" || v.Get("q") != "" {
			v.Set("season", date.Format("2006"))
			v.Set("ep", date.Format("01/02"))
			out = append(out, v)
		}
	}
	if len(titles) > 0 && caps.allowsMode("search") {
		v := base("search")
		v.Set("q", titles[0]+" "+date.Format("2006.01.02"))
		out = append(out, v)
	}
	return out
}

// rescueBroadcastDate is the date used by the wire queries and their cache key.
func rescueBroadcastDate(req core.SearchRequest) time.Time {
	if isTVRequest(req) && req.Season > 0 && req.Episode > 0 &&
		(req.Daily || req.EpisodeSource == core.MetadataTVDB || hasNonLatinRune(req.OriginalTitle) || (req.Season == 1 && req.Episode > 20)) {
		return req.Released.UTC()
	}
	return time.Time{}
}

// rescueAttemptLimit bounds Play's second-pass queries per indexer. Weekly
// and daily broadcast shows numbered by bare episode or air date (long single
// seasons, non-Latin originals) need each title's episode and date forms on
// top of the retried primary queries, so they get a few more.
func rescueAttemptLimit(req core.SearchRequest) int {
	if isTVRequest(req) && req.Season > 0 && req.Episode > 0 && !req.Released.IsZero() &&
		(hasNonLatinRune(req.OriginalTitle) || (req.Season == 1 && req.Episode > 20)) {
		return 12
	}
	return 8
}

func hasNonLatinRune(s string) bool {
	for _, r := range s {
		if r >= 128 && !unicode.In(r, unicode.Latin) {
			return true
		}
	}
	return false
}

// rescueAlternativeTitles picks up to 2 distinct, clean alternative/English
// titles not already covered by queryTitles (preferring Latin/ASCII aliases
// for foreign-script shows, such as "I Live Alone" for "나 혼자 산다" / "Home Alone").
func rescueAlternativeTitles(req core.SearchRequest, existing []string) []string {
	var latin, other []string
	seen := map[string]bool{}
	for _, e := range existing {
		seen[strings.ToLower(cleanSearchTitle(e))] = true
	}
	addCand := func(raw string) {
		c := cleanSearchTitle(raw)
		if c == "" || len([]rune(c)) < 3 || len([]rune(c)) > 64 {
			return
		}
		k := strings.ToLower(c)
		if seen[k] {
			return
		}
		for _, e := range existing {
			if releaseparse.TitlesMatch(c, e) {
				return
			}
		}
		seen[k] = true
		if hasNonLatinRune(c) {
			other = append(other, c)
		} else {
			latin = append(latin, c)
		}
	}
	addCand(req.EnglishTitle)
	for _, alt := range req.AlternativeTitles {
		addCand(alt)
	}
	out := append(latin, other...)
	if len(out) > 2 {
		out = out[:2]
	}
	return out
}

// SearchRescue runs broader keyword, alias, OriginalTitle, miniseries and
// season-pack queries when the primary Search results had no playable
// candidate. Results are cached under a separate rescue key and respect
// the indexer's daily budget and rate-limit state.
func (c *Client) SearchRescue(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	if req.ManualQuery != "" {
		return nil, nil
	}
	ctx, _ = core.WithPrivateHashes(ctx)
	// Rescue is its own call with its own budget: one fixed deadline across
	// its caps and every query, the same ceiling Search uses.
	ctx, cancelBudget := c.withSearchBudget(ctx)
	defer cancelBudget()
	if cfg := c.Config(); !cfg.Enabled {
		return nil, fmt.Errorf("indexer %q is disabled", c.Name())
	}
	if !rescueAllowed(ctx, lane.SiteRescueClient) {
		// Rescue is Play's second pass; speculative work never fans out.
		return nil, nil
	}
	cfg := c.Config()
	if !isAnimeSearch(req) && (namedAnimeSource(cfg) || (!cfg.UsesBackend() && animeOnly(cfg, c.cachedCaps(ctx)))) {
		return nil, nil
	}
	catState := c.loadSearchCatState(ctx, searchIdentity(cfg))
	packsFirst := core.SeasonLookupFrom(ctx) != nil
	key := cacheKey(c, req) + "|rescue"
	stremioFilmNZB := req.UsenetOnly && req.Type == core.TypeMovie && cfg.IsStremio()
	if stremioFilmNZB {
		// Ordinary film rescues never queried the add-on.
		key += "|stremio-nzb"
	}
	if packsFirst {
		key += "|packs-first"
	}
	// A cached rescue can only answer for the alternate-title queries it tried.
	if aliases := rescueAlternativeTitles(req, queryTitles(req)); len(aliases) > 0 {
		key += fmt.Sprintf(":%q", aliases)
	}
	ctx = withCacheAge(core.WithSearchRescue(ctx), req.Released)
	if req.Fresh {
		ctx = context.WithValue(ctx, freshSearchKey{}, true)
	} else if cached, ok := c.cacheGet(ctx, key); ok {
		if debuggate.Enabled(ctx, c.logger()) {
			c.logger().Debug("newznab rescue cache hit", append([]any{"purpose", usagePurpose(ctx), "results", len(cached)}, safeRequestLogAttrs(req)...)...)
		}
		c.emit(Event{Kind: "cache", Purpose: usagePurpose(ctx), Success: true, Cached: true, Results: len(cached)})
		c.noteQuery(ctx, "cache", req.Title, nil, len(cached), nil, 0)
		return cached, nil
	}
	// The drawer's pack search reads a season lookup's answer like its
	// episode rows (Search).
	pack := req
	pack.Episode = 0
	seasonRow := c.readsSeason(ctx, pack)
	if !seasonRow {
		if until, exhausted := c.searchExhausted(ctx); exhausted {
			if debuggate.Enabled(ctx, c.logger()) {
				c.logger().Debug("newznab rescue skipped", append([]any{"purpose", usagePurpose(ctx), "reason", "budget_exhausted"}, safeRequestLogAttrs(req)...)...)
			}
			c.emit(Event{Kind: "search", Purpose: usagePurpose(ctx), BudgetExhausted: true})
			cause := c.accountCooldown(ctx)
			if cause == nil {
				cause = fmt.Errorf("indexer %q: %w: %w", c.Name(), errLocalBudget, core.ErrBudgetExhausted)
			}
			return nil, &searchGapError{until: until, err: cause}
		}
		if err := c.searchPaused(ctx); err != nil {
			if debuggate.Enabled(ctx, c.logger()) {
				c.logger().Debug("newznab rescue skipped", append([]any{"purpose", usagePurpose(ctx), "reason", "rate_limit_or_paused"}, safeRequestLogAttrs(req)...)...)
			}
			return nil, err
		}
	}
	if cfg := c.Config(); cfg.UsesBackend() {
		// Built-in sites and addons: if Episode > 0, rescue via season-level
		// search; built-in sites also via OriginalTitle/aliases (an addon
		// searches by identifier, so another title asks the same question).
		var merged []core.Release
		seen := map[string]bool{}
		incomplete := false
		var firstErr error
		appendUnique := func(rs []core.Release) {
			for _, r := range rs {
				k := r.ID
				if r.InfoHash != "" {
					k = r.InfoHash
				}
				if !seen[k] {
					seen[k] = true
					merged = append(merged, r)
				}
			}
		}
		run := func(r core.SearchRequest) error {
			rs, inc, err := c.backendSearch(ctx, r)
			if inc {
				incomplete = true
			}
			if err != nil {
				if ctx.Err() != nil {
					return err
				}
				incomplete = true
				if !core.NoteKeepMiss(ctx, err) {
					core.NoteSearchIncomplete(ctx)
				}
				if firstErr == nil {
					firstErr = err
				}
				return nil
			}
			appendUnique(rs)
			return nil
		}
		if stremioFilmNZB {
			// URL add-ons can return NZBs and have no alternate-title query.
			if err := run(req); err != nil {
				return merged, err
			}
		}
		if cfg.IsBuiltin() && !packsFirst && !req.Daily && req.CanSearchByAirDate() {
			// Try the broadcast date when the initial search had no date hint.
			fallback := req
			fallback.Daily = true
			if err := run(fallback); err != nil {
				return merged, err
			}
		}
		if !cfg.IsStremio() && !cfg.IsAddon() {
			if req.OriginalTitle != "" && !releaseparse.TitlesMatch(req.OriginalTitle, req.Title) {
				alt := req
				alt.Title, alt.OriginalTitle = req.OriginalTitle, ""
				if err := run(alt); err != nil {
					return merged, err
				}
			}
			for _, altTitle := range rescueAlternativeTitles(req, queryTitles(req))[:min(1, len(rescueAlternativeTitles(req, queryTitles(req))))] {
				alt := req
				alt.Title, alt.OriginalTitle = altTitle, ""
				if err := run(alt); err != nil {
					return merged, err
				}
			}
		}
		if req.Season > 0 && req.Episode > 0 {
			if req.CourTVDBSeason > 0 && req.CourTVDBSeason != req.Season {
				tvdbPack := req
				tvdbPack.Season, tvdbPack.Episode = req.CourTVDBSeason, 0
				if err := run(tvdbPack); err != nil {
					return merged, err
				}
			}
			numbers := []core.EpisodeNumber{{Season: req.Season, Episode: req.Episode}}
			if cfg.IsBuiltin() && req.EpisodeCrosswalk != nil {
				numbers = core.EpisodeSearchNumbers(req)
			}
			for _, n := range numbers {
				packReq := core.AliasSearchRequest(req, n)
				if n.Season == req.Season && n.Episode == req.Episode {
					packReq = req
				}
				packReq.Episode = 0
				if err := run(packReq); err != nil {
					return merged, err
				}
			}
		}
		if len(merged) == 0 && firstErr != nil {
			return nil, firstErr
		}
		if !incomplete {
			c.cachePut(ctx, key, merged)
		}
		return merged, nil
	}
	media := config.IdentityMediaTypeForSearch(req)
	id := c.identityFor(config.RequestSearch, c.Config().URL, media)
	capsStarted := time.Now()
	caps, capsErr := c.Caps(ctx)
	if errors.Is(capsErr, core.ErrIndexerHostBusy) {
		return nil, capsErr
	}
	if capsErr != nil && ctx.Err() != nil {
		return nil, c.noteCapsTimeout(ctx, c.searchBreaker(ctx), capsErr, capsStarted)
	}
	cats := routedCategories(cfg, caps, req)
	if len(cats) == 0 {
		return nil, nil
	}
	usesDefaultCat := c.usesDefaultSearchCats(cfg, req) && !animeOnly(cfg, caps)
	attempts := c.rescueAttempts(req, caps, packsFirst)
	var daily []url.Values
	if req.Daily && !packsFirst {
		daily = dailySearchAttempts(req, caps)
		// A structured primary response can contain unrelated rows.
		// Try the text date before the structured form in rescue.
		slices.Reverse(daily)
		for _, query := range daily {
			applyDefaultSearchCats(query, cfg, caps, true, catState.mode)
		}
		attempts = append(daily, attempts...)
	}
	routeSearchAttempts(attempts, cats, usesDefaultCat, catState.mode)
	attempts = c.uniqueSearchAttempts(attempts, id)
	unfiltered := len(attempts) > 0 && attempts[0].Get("cat") == ""
	if len(attempts) == 0 {
		return nil, nil
	}
	if limit := rescueAttemptLimit(req) + len(daily); len(attempts) > limit {
		attempts = attempts[:limit]
	}
	var outcome AttemptResult
	seen := map[string]bool{}
	run := func(p url.Values) AttemptResult {
		res, err := c.doSearch(ctx, p, id, media)
		if unfiltered {
			res = filterVideoReleases(res)
		}
		return AttemptResult{Releases: res, Err: err}
	}
	// A capped indexer's rescue goes one query at a time.
	burst := (!backgroundFlight(ctx) || keepFlight(ctx)) && c.DailyAPILimit() == 0
	var numberedRows bool
	for base := 0; base < len(attempts) && ctx.Err() == nil; {
		width := 1
		if burst {
			width = c.br.burstLimit(len(attempts))
		}
		end := min(base+width, len(attempts))
		batch := attempts[base:end]
		base = end
		results := make([]AttemptResult, len(batch))
		if len(batch) == 1 || keepFlight(ctx) {
			for i, p := range batch {
				results[i] = run(p)
			}
		} else {
			var wg sync.WaitGroup
			for i, p := range batch {
				wg.Go(func() {
					results[i] = run(p)
				})
			}
			wg.Wait()
		}
		stop := false
		for i, result := range results {
			if end-len(results)+i >= len(daily) && len(result.Releases) > 0 {
				numberedRows = true
			}
			if result.Err != nil {
				if outcome.Err == nil {
					outcome.Err = result.Err
				}
				stop = stop || errors.Is(result.Err, core.ErrBudgetExhausted) ||
					transientFailure(result.Err) || (!burst && errors.Is(result.Err, core.ErrIndexerHostBusy))
			}
			for _, r := range result.Releases {
				key := r.ID
				if r.InfoHash != "" {
					key = r.InfoHash
				}
				if !seen[key] {
					seen[key] = true
					outcome.Releases = append(outcome.Releases, r)
				}
			}
		}
		if stop || (!burst && numberedRows) {
			break
		}
	}
	results, err := outcome.Finish(ctx)
	if err == nil && outcome.Err == nil && ctx.Err() == nil {
		c.cachePut(ctx, key, results)
	}
	return results, err
}

func nzbFlightKey(r core.Release) string {
	if strings.HasPrefix(r.GUID, PluginSearchNZBRoutePrefix) {
		return r.GUID
	}
	if r.Target != nil && r.Target.PackID != "" {
		return r.Target.PackID
	}
	return r.ID
}

// FetchNZB implements core.Indexer. Every call returns a slice of its own,
// which the caller may keep or modify.
func (c *Client) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	body, _, err := c.fetchNZBReporting(ctx, r)
	return body, err
}

// fetchNZBReporting is FetchNZB, also reporting whether this call asked
// the indexer: false for an NZB read from the vault or one taken from
// another caller's download. Only the indexer's own downloads are grabs.
func (c *Client) fetchNZBReporting(ctx context.Context, r core.Release) ([]byte, bool, error) {
	if r.ExecutablePayload || releaseparse.HasExecutableName(r) {
		return nil, false, core.ErrNotMediaFile
	}
	if !c.Config().Enabled {
		return nil, false, core.ErrNotAvailable
	}
	if r.IndexerID != "" && r.IndexerID != c.indexerID() {
		return nil, false, fmt.Errorf("newznab: release belongs to another originating indexer")
	}
	if r.Protocol == core.ProtocolTorrent {
		return nil, false, fmt.Errorf("newznab: %q is a torrent release; it streams through a debrid provider", r.Name)
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	defer vault.Hold(c.vault, c.nzbHoldIDs(r)...)()
	if core.WarmingUsesKnownSources(ctx) && !core.NextEpisodeDownload(ctx) {
		body, err := c.keptNZB(ctx, r)
		if body != nil {
			c.emit(Event{Kind: "cache", Purpose: usagePurpose(ctx), Success: true, Cached: true})
		} else if err == nil {
			if debuggate.Enabled(ctx, c.logger()) {
				c.logger().DebugContext(ctx, "indexer download skipped", "purpose", usagePurpose(ctx), "reason", warmingIndexerSkipReason)
			}
			err = core.ErrForegroundOnly
		}
		return body, false, err
	}
	if err := c.activeCooldown(); err != nil {
		if body, keptErr := c.keptNZB(ctx, r); body != nil || keptErr != nil {
			if body != nil {
				c.emit(Event{Kind: "cache", Purpose: usagePurpose(ctx), Success: true, Cached: true})
			}
			return body, false, keptErr
		}
		c.reportThrottleImpact(ctx, core.SourceRetryAt(err))
		return nil, false, err
	}
	flightKey := nzbFlightKey(r)
	if flightKey == "" {
		started := time.Now()
		body, reserved, err := c.recordedFetchNZB(ctx, r)
		c.emitGrab(ctx, started, reserved, err, true)
		return body, true, err
	}
	for {
		f, leader := c.joinNZBFlight(ctx, flightKey, r)
		select {
		case <-f.done:
		case <-ctx.Done():
			// An abandoned plugin grab can still reach the vault for its retry.
			c.leaveNZB(f.key, f)
			return nil, leader, ctx.Err()
		}
		body := c.takeNZB(f)
		if c.supersededNZB(f) {
			if ctx.Err() != nil {
				return nil, leader, ctx.Err()
			}
			continue // a foreground caller took this fetch over
		}
		// A foreground caller can retry after a background grab loses
		// admission or runs out of its reduced grab share.
		if !leader && f.background {
			foreground := !backgroundFlight(ctx)
			backgroundRefused := foreground && (errors.Is(f.err, core.ErrBudgetExhausted) || errors.Is(f.err, core.ErrIndexerHostBusy))
			grabAllowed := (foreground || core.SpeculativeGrabsAllowed(ctx)) && errors.Is(f.err, core.ErrForegroundOnly)
			if backgroundRefused || grabAllowed {
				continue
			}
		}
		if f.err != nil {
			return nil, leader, f.err
		}
		if !leader {
			c.emit(Event{Kind: "cache", Purpose: usagePurpose(ctx), Success: true, Cached: true})
		}
		return body, leader && !f.cached, nil
	}
}

// supersededNZB reports whether f failed after a foreground caller
// replaced it before it was sent. Its error then comes from the cancel,
// not the indexer, so its callers fetch again.
func (c *Client) supersededNZB(f *nzbFlight) bool {
	c.nzbFlightMu.Lock()
	defer c.nzbFlightMu.Unlock()
	return f.superseded && f.err != nil
}

// takeNZB gives one caller of f, after f.done, its own copy of the
// fetched body. Copies are made under the lock, and only the last caller
// to take one gets the original, so a caller may modify what it got: no
// other caller is still reading it. A lone caller (the usual case) pays no
// copy.
func (c *Client) takeNZB(f *nzbFlight) []byte {
	c.nzbFlightMu.Lock()
	defer c.nzbFlightMu.Unlock()
	f.readers--
	if f.readers > 0 {
		return bytes.Clone(f.body)
	}
	return f.body
}

// leaveNZB gives up a caller's turn without reading the body, which may
// still be in flight. The last caller to leave an unfinished fetch cancels
// it and forgets it, so a later caller starts a fetch of its own.
func (c *Client) leaveNZB(id string, f *nzbFlight) {
	c.nzbFlightMu.Lock()
	defer c.nzbFlightMu.Unlock()
	f.readers--
	if f.readers > 0 || f.keep {
		return
	}
	select {
	case <-f.done:
		return
	default:
	}
	if c.nzbFlights[id] == f {
		delete(c.nzbFlights, id)
	}
	f.cancel()
}

// joinNZBFlight attaches to the in-flight fetch for the pack or release ID, or starts one.
// The shared fetch keeps ctx's values (budget class, trust) but not its
// cancellation. Plugin grabs can finish after the last caller leaves.
// Every fetch is bounded by nzbFlightTimeout.
func (c *Client) joinNZBFlight(ctx context.Context, id string, r core.Release) (*nzbFlight, bool) {
	// Plugin documents use one flight across lanes and finish storing even
	// when their last caller leaves.
	pluginDocument := strings.HasPrefix(r.GUID, PluginSearchNZBRoutePrefix)
	if keepFlight(ctx) && !pluginDocument {
		id = "keep\x00" + id
	}
	c.nzbFlightMu.Lock()
	defer c.nzbFlightMu.Unlock()
	if f, ok := c.nzbFlights[id]; ok {
		if pluginDocument || !f.background || backgroundFlight(ctx) || f.sent.Load() {
			f.keep = f.keep || isPluginNZB(ctx)
			f.waiters++
			f.readers++
			return f, false
		}
		// A foreground caller (Play) must not wait behind a background
		// fetch still queued at background priority: the queue can outlast
		// the caller's deadline while nothing is logged. Nothing has been
		// sent yet, so cancel it and fetch at foreground priority; the
		// background callers rejoin the new fetch.
		f.superseded = true
		f.cancel()
		delete(c.nzbFlights, id)
		c.logger().Info("indexer NZB fetch moved to foreground", "release", logredact.Fingerprint(r.ID))
	}
	if c.nzbFlights == nil {
		c.nzbFlights = map[string]*nzbFlight{}
	}
	fctx, cancel := context.WithTimeout(withEvictedRefetchNote(context.WithoutCancel(ctx)), nzbFlightTimeout)
	f := &nzbFlight{key: id, done: make(chan struct{}), background: backgroundFlight(ctx), keep: pluginDocument || isPluginNZB(ctx), waiters: 1, readers: 1, cancel: cancel}
	c.nzbFlights[id] = f
	flightHold := vault.Hold(c.vault, c.nzbHoldIDs(r)...)
	go func() {
		defer flightHold()
		defer func() {
			if p := recover(); p != nil {
				f.err = fmt.Errorf("newznab: fetch NZB panic: %v", p)
			}
			c.nzbFlightMu.Lock()
			if c.nzbFlights[id] == f {
				delete(c.nzbFlights, id)
			}
			c.nzbFlightMu.Unlock()
			close(f.done)
			cancel()
		}()
		// A known vault hit never waits for another indexer grab.
		loadKept := func() bool {
			body, err := c.keptNZB(fctx, r)
			if body == nil && err == nil {
				return false
			}
			f.body, f.cached, f.err = body, body != nil, err
			if body != nil {
				c.emit(Event{Kind: "cache", Purpose: usagePurpose(fctx), Success: true, Cached: true})
			}
			return true
		}
		if loadKept() {
			return
		}
		// Recheck after taking the shared lock. Another node may have
		// saved the release while this caller waited.
		unlock, err := c.lockNZBGrab(fctx, id)
		if err != nil {
			f.err = err
			return
		}
		if unlock != nil {
			defer unlock()
			if loadKept() {
				return
			}
		}
		started := time.Now()
		var reserved bool

		if f.err = c.nzbRefusal(fctx, r); f.err != nil {
			return
		}
		sentCtx := httptrace.WithClientTrace(fctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { f.sent.Store(true) }})
		f.body, reserved, f.err = c.recordedFetchNZB(sentCtx, r)
		c.emitGrab(fctx, started, reserved, f.err, true)
		now := c.now()
		var refusal *GrabRefusal
		if core.SourceRetryAt(f.err).IsZero() {
			refusal = ClassifyGrabRefusal(f.err, now)
			var apiErr *APIError
			if refusal == nil && isPluginNZB(fctx) && errors.As(f.err, &apiErr) && apiErr.Code == http.StatusConflict {
				refusal = &GrabRefusal{RetryAt: now.Add(defaultRateLimitPause)}
			}
		}
		if refusal != nil {
			f.body, f.err = c.keptNZB(fctx, r)
			f.cached = f.body != nil
			if f.body == nil && f.err == nil {
				f.err = refusal
				c.rememberNZBRefusal(fctx, r, refusal.RetryAt)
			}
		}
	}()
	return f, true
}

// recordedFetchNZB is fetchNZB with its download record: a download that
// reached the indexer is recorded after the bytes are in hand.
func (c *Client) recordedFetchNZB(ctx context.Context, r core.Release) ([]byte, bool, error) {
	settle, err := takeNextEpisodeDownload(ctx)
	if err != nil {
		return nil, false, err
	}
	rec := c.startFetchRecord(ctx, r)
	body, reserved, err := c.fetchNZB(withFetchRecord(ctx, rec), r)
	c.finishFetchRecord(rec, err)
	settle(reserved, err)
	return body, reserved, err
}

// takeNextEpisodeDownload claims the one download of a next-episode
// preparation. settle gives it back when the indexer was never asked, so a
// source at its limit does not use it up. Other work is not limited here.
func takeNextEpisodeDownload(ctx context.Context) (settle func(reserved bool, err error), _ error) {
	a := core.NextEpisodeAllowanceFrom(ctx)
	if a == nil {
		return func(bool, error) {}, nil
	}
	if !a.TakeDownload() {
		return nil, core.ErrForegroundOnly
	}
	return func(reserved bool, err error) {
		if err != nil && !reserved {
			a.ReturnDownload()
		}
	}, nil
}

// fetchNZB downloads r's NZB from the indexer, spending one grab, and
// stores it in the vault. The bool reports whether a grab slot was reserved.
func (c *Client) fetchNZB(ctx context.Context, r core.Release) ([]byte, bool, error) {
	if !grabPermitted(ctx) {
		return nil, false, core.ErrForegroundOnly
	}
	ctx = withPaceGrab(ctx)
	if cfg := c.Config(); cfg.UsesBackend() {
		b, err := c.backend()
		if err != nil {
			return nil, false, err
		}
		fetchRel := r
		if fetchRel.NZBURL != "" {
			authURL, aerr := c.resolveAuthenticatedLink(fetchRel.NZBURL)
			if aerr != nil {
				return nil, false, aerr
			}
			fetchRel.NZBURL = authURL
		}
		hctx := c.withCooldownAccount(ctx)
		if cfg.IsStremio() {
			target := fetchRel.NZBURL
			if target == "" {
				target = cfg.URL
			}
			var releaseHost func()
			hctx, releaseHost, err = c.acquireHost(hctx, target)
			if err != nil {
				return nil, false, err
			}
			defer releaseHost()
		}
		reserved := false
		began := c.now()
		body, err := b.FetchNZB(hctx, fetchRel, func(rctx context.Context, kind string) error {
			if err := c.reserve(rctx, kind); err != nil {
				return err
			}
			reserved = true
			fetchRecordFrom(ctx).sent()
			return nil
		})
		if err != nil {
			var limited *RateLimitError
			if errors.As(err, &limited) {
				err = c.recordRateLimit(hctx, limited.RetryAfter, err)
			}
			return nil, reserved, err
		}
		if reserved {
			c.throttleRecovered(hctx, began)
		}
		if err := c.keepPlaybackNZB(ctx, r, body); err != nil {
			if errors.Is(err, core.ErrNotMediaFile) {
				return nil, reserved, err
			}
			if isPluginSearchNZB(r) {
				return nil, reserved, errPluginNZB
			}
		}
		return body, reserved, nil
	}
	// r.NZBURL comes from the indexer's feed, so it is untrusted data:
	// c.get dials it through the safefetch guard. Only a URL that stays
	// on the owner-configured indexer origin (relative links resolve
	// there) may reach a private address; absolute feed URLs to any
	// other host, and redirects away from the indexer, must be public.
	ctx = c.withQuotaEndpoint(ctx)
	var id config.Identity
	media := c.releaseMediaType(r)
	rawURL := r.NZBURL
	var guidParams url.Values
	usedNewznab := false
	if rawURL == "" {
		if r.GUID == "" {
			return nil, false, fmt.Errorf("newznab: release %q has no NZB URL or GUID: %w", r.Name, core.ErrReleaseRejected)
		}
		id = c.identityFor(config.RequestNZBDownload, c.Config().URL, media)
		guidParams = url.Values{"t": {"get"}, "id": {r.GUID}}
		usedNewznab = c.newznabPath.Load()
		u, err := c.apiURLForPath(guidParams, id, usedNewznab)
		if err != nil {
			return nil, false, err
		}
		rawURL = u
	} else {
		var err error
		rawURL, err = c.resolveAuthenticatedLink(rawURL)
		if err != nil {
			return nil, false, err
		}
		id = c.identityFor(config.RequestNZBDownload, rawURL, media)
		rawURL = id.ApplyToURL(rawURL)
	}
	hctx, releaseHost, err := c.acquireHost(ctx, rawURL)
	if err != nil {
		return nil, false, err
	}
	defer releaseHost()
	// Share the guarded transport and redirect policy with searches. The
	// flight context still caps the combined time spent on any fallback.
	hc := *c.guarded
	hc.Timeout = c.nzbTimeout
	gctx := withIdentityRequestType(hctx, RequestTypeNZBGrab)
	body, sent, err := c.get(gctx, &hc, rawURL, c.maxNZB, id, "grab")
	if sent {
		fetchRecordFrom(ctx).sent()
	}
	if err != nil && guidParams != nil && c.canFallbackNewznabPath(err, usedNewznab) {
		alt, aerr := c.apiURLForPath(guidParams, id, true)
		if aerr != nil {
			return nil, sent, aerr
		}
		var fallbackSent bool
		body, fallbackSent, err = c.get(gctx, &hc, alt, c.maxNZB, id, "grab")
		if fallbackSent {
			fetchRecordFrom(ctx).sent()
		}
		sent = sent || fallbackSent
		if err == nil {
			c.rememberNewznabPath(ctx)
		}
	}
	if err != nil {
		return nil, sent, err
	}
	nzb, kind, ok, err := unwrapNZB(body, c.maxNZB)
	if err != nil {
		return nil, true, err
	}
	if !ok {
		fetchRecordFrom(ctx).setOutcome(FetchNotNZB)
		// A Newznab error document (bad API key, grab limit) says why.
		if _, perr := parseFeed(body, c.Name()); perr != nil {
			return nil, true, perr
		}
		return nil, true, fmt.Errorf("newznab: response for %q is not an NZB: the indexer sent %s", r.Name, kind)
	}
	body = nzb
	if err := c.keepPlaybackNZB(ctx, r, body); errors.Is(err, core.ErrNotMediaFile) {
		return nil, true, err
	}
	return body, true, nil
}

// checkSearchCategory checks the category restriction for Stremio and
// add-on rows. Newznab and built-in sources route their own categories.
func (c *Client) checkSearchCategory(ctx context.Context, cfg config.Indexer, category string, cats []int) error {
	if core.WarmingUsesKnownSources(ctx) {
		return nil // reuse cached category answers without asking the source plugin
	}
	if category == "" || (!cfg.IsStremio() && !cfg.IsAddon()) {
		return nil
	}
	if !cfg.IsAddon() || len(cats) == 0 {
		return ErrCategoryUnsupported
	}
	b, err := c.backend()
	if err != nil {
		return err
	}
	if cb, ok := b.(CategoryBackend); ok {
		supported, err := cb.AnswersCategories(ctx, cats)
		if err != nil {
			return err
		}
		if supported {
			return nil
		}
	}
	return ErrCategoryUnsupported
}

func (c *Client) allowsBackgroundCategorySearch(ctx context.Context) bool {
	b, err := c.backend()
	if err != nil {
		return false
	}
	policy, ok := b.(BackgroundCategoryBackend)
	return ok && policy.AllowsBackgroundCategorySearch(ctx)
}

// answersSeason reports an add-on row whose searches inside ctx's season
// lookup share one season answer.
func (c *Client) answersSeason(ctx context.Context) bool {
	if core.SeasonLookupFrom(ctx) == nil || !c.Config().IsAddon() {
		return false
	}
	b, err := c.backend()
	if err != nil {
		return false
	}
	sb, ok := b.(SeasonBackend)
	return ok && sb.AnswersSeason(ctx)
}

// readsSeason reports a search of such a row that reads the season answer
// instead of asking itself.
func (c *Client) readsSeason(ctx context.Context, req core.SearchRequest) bool {
	if !c.answersSeason(ctx) {
		return false
	}
	b, err := c.backend()
	if err != nil {
		return false
	}
	sb, ok := b.(SeasonBackend)
	return ok && sb.ReadsSeason(ctx, req)
}

// backend returns the search backend of a built-in site or addon.
func (c *Client) backend() (Backend, error) {
	if c.backends == nil {
		return nil, fmt.Errorf("indexer %q: built-in sites and addons are not available", c.Name())
	}
	return c.backends(c.Config())
}

// backendSearch runs a built-in indexer's search and stamps the results
// the way Newznab results are stamped. incomplete is true when the backend
// returned a partial answer (some lookups failed, were rate-limited or
// stopped by budget); callers must not cache an incomplete answer and the
// caller's fleet search coverage is marked incomplete.
func (c *Client) backendSearch(ctx context.Context, req core.SearchRequest) ([]core.Release, bool, error) {
	started := time.Now()
	b, err := c.backend()
	if err != nil {
		return nil, false, err
	}
	subCtx, subCov := core.WithSearchCoverage(ctx)
	rels, err := c.stampBackend(subCtx, "search", c.readsSeason(ctx, req), func(ctx context.Context, reserve func(context.Context, string) error) ([]core.Release, error) {
		return b.Search(ctx, req, reserve)
	})
	if cfg := c.Config(); cfg.IsAddon() || cfg.IsStremio() {
		setAddonStreamRefs(rels, req)
	}
	core.NotePrivate(ctx, rels)
	incomplete := subCov.Incomplete()
	if incomplete && !subCov.KeepRefusalsOnly() {
		core.NoteSearchIncomplete(ctx)
	}
	params := url.Values{}
	if req.Season > 0 || req.Episode > 0 {
		params.Set("season", strconv.Itoa(req.Season))
	}
	if req.Episode > 0 {
		params.Set("ep", strconv.Itoa(req.Episode))
	}
	c.noteQuery(ctx, "source", req.Title, params, len(rels), err, time.Since(started))
	return rels, incomplete, err
}

// sharedBackendSearch is backendSearch through backendFlights, so a
// viewer's Play can share a background search of the same source for the
// same request (searchFlights.run). A backend whose answer depends on the
// search's purpose, a season lookup's search and a category listing are
// never shared.
func (c *Client) sharedBackendSearch(ctx context.Context, req core.SearchRequest, key string, seasonRow bool) ([]core.Release, bool, error) {
	if seasonRow || core.SeasonLookupFrom(ctx) != nil || req.Category != "" || c.backendDependsOnPurpose(ctx) {
		return c.backendSearch(ctx, req)
	}
	flight := "source:" + key
	if req.Fresh {
		flight += "|fresh"
	}
	ctx, coverage := core.WithSearchCoverage(ctx)
	rels, err := c.backendFlights.run(ctx, flight, nil, func(ctx context.Context) ([]core.Release, error) {
		rels, _, err := c.backendSearch(ctx, req)
		return rels, err
	})
	if cfg := c.Config(); err == nil && (cfg.IsAddon() || cfg.IsStremio()) {
		// Stream references carry the request that found them.
		rels = slices.Clone(rels)
		setAddonStreamRefs(rels, req)
	}
	return rels, coverage.Incomplete(), err
}

// PurposeAwareBackend is a Backend whose search answer can depend on why
// Ether searched (core.IndexerPurpose), such as a hosted source plugin
// that is told the purpose. Play never takes its answer from a search made
// for another purpose.
type PurposeAwareBackend interface {
	SearchDependsOnPurpose(ctx context.Context) bool
}

func (c *Client) backendDependsOnPurpose(ctx context.Context) bool {
	b, err := c.backend()
	if err != nil {
		return true
	}
	aware, ok := b.(PurposeAwareBackend)
	return ok && aware.SearchDependsOnPurpose(ctx)
}

func setAddonStreamRefs(rels []core.Release, req core.SearchRequest) {
	for i := range rels {
		r := &rels[i]
		if r.StreamURL == "" || r.GUID == "" {
			continue
		}
		ref := core.AddonStreamRef{IndexerID: r.IndexerID, GUIDHash: sha256.Sum256([]byte(r.GUID)), Search: req}
		if r.AddonStream != nil {
			ref.Identity = r.AddonStream.Identity
		}
		r.AddonStream = &ref
	}
}

// backendRecent lists a built-in site's latest releases.
func (c *Client) backendRecent(ctx context.Context) ([]core.Release, error) {
	b, err := c.backend()
	if err != nil {
		return nil, err
	}
	rb, ok := b.(RecentBackend)
	if !ok {
		return nil, fmt.Errorf("recent-release feed is not supported by this source")
	}
	return c.stampBackend(ctx, "feed", false, func(ctx context.Context, reserve func(context.Context, string) error) ([]core.Release, error) {
		return rb.Recent(ctx, reserve)
	})
}

type backendLookupKey struct{}

// FinishBackendLookup settles one serial request before the backend
// combines it with other results or asks for another departure.
func FinishBackendLookup(ctx context.Context, err error) error {
	if finish, ok := ctx.Value(backendLookupKey{}).(func(error) error); ok {
		return finish(err)
	}
	return nil
}

// stampBackend runs a backend request behind the search guard and stamps
// its results the way Newznab results are stamped. A seasonRow search reads
// a season lookup's answer: only the season request it may make itself
// (GuardSeasonRequest) goes behind the guard and is counted.
func (c *Client) stampBackend(ctx context.Context, kind string, seasonRow bool, run func(context.Context, func(context.Context, string) error) ([]core.Release, error)) ([]core.Release, error) {
	started := time.Now()
	admitted := false
	hits := 0
	var refused error
	var reserveMu sync.Mutex
	// Stremio may make several serial lookups. Each reservation marks
	// the boundary between requests, before the next pacing wait.
	stremio := keepFlight(ctx) && c.Config().IsStremio()
	var endLookup func(error, bool) error
	finishLookup := func(err error) error {
		if endLookup == nil {
			return nil
		}
		finish := endLookup
		endLookup = nil
		return finish(err, true)
	}
	reserve := func(rctx context.Context, rkind string) error {
		var err error
		if stremio && rkind == "hit" {
			if endLookup != nil {
				err = endLookup(nil, false)
				endLookup = nil
				if err != nil {
					return err
				}
			}
			endLookup, err = c.keepBackendDeparture(rctx, c.Config().URL)
			if err == nil {
				admitted = true
				started = time.Now()
			}
		} else {
			err = c.reserve(rctx, rkind)
		}
		reserveMu.Lock()
		defer reserveMu.Unlock()
		if err != nil {
			if errors.Is(err, core.ErrBudgetExhausted) && refused == nil {
				refused = err
			}
			return err
		}
		if rkind == "hit" {
			hits++
			noteSearchAdmitted(rctx)
		}
		return nil
	}
	hostURL := ""
	if c.Config().IsStremio() {
		hostURL = c.Config().URL
	}
	prl := &partialRateLimit{}
	ctx = c.withCooldownAccount(ctx)
	runCtx := context.WithValue(ctx, partialRateLimitKey{}, prl)
	guard := func(ctx context.Context, do func(context.Context) ([]core.Release, error)) ([]core.Release, error) {
		if stremio {
			rows, err := do(context.WithValue(ctx, backendLookupKey{}, finishLookup))
			if settle := finishLookup(err); err == nil {
				err = settle
			}
			return rows, err
		}
		return c.guardSearch(ctx, hostURL, false, 0, func(ctx context.Context) ([]core.Release, error) {
			admitted = true
			started = time.Now()
			before := hits
			rows, err := do(ctx)
			if keepFlight(ctx) && hits == before {
				if err == nil {
					return rows, errKeepNotDispatched
				}
				if errors.Is(err, core.ErrBudgetExhausted) {
					refused = err
				}
			}
			return rows, err
		})
	}
	var results []core.Release
	var err error
	limitRecorded := false
	// answered is the season answer's result count, counted for the search
	// that asked for it rather than the releases its own row keeps.
	answered := -1
	if seasonRow {
		results, err = run(context.WithValue(runCtx, seasonGuardKey{}, func(ctx context.Context, do func(context.Context) (int, error)) error {
			// The checks Search skipped for this search, in its order.
			if err := c.accountCooldown(ctx); err != nil {
				return err
			}
			if _, exhausted := c.searchExhausted(ctx); exhausted {
				c.emit(Event{Kind: "search", Purpose: usagePurpose(ctx), BudgetExhausted: true})
				return fmt.Errorf("indexer %q: %w: %w", c.Name(), errLocalBudget, core.ErrBudgetExhausted)
			}
			_, err := guard(ctx, func(ctx context.Context) ([]core.Release, error) {
				n, err := do(ctx)
				if err == nil {
					answered = n
				}
				return nil, err
			})
			var rl *RateLimitError
			if errors.As(err, &rl) {
				// Recorded before the request ends, so the lookup's next
				// season request sees it.
				err = c.recordRateLimit(ctx, rl.RetryAfter, err)
				limitRecorded = true
			}
			return err
		}), reserve)
	} else {
		results, err = guard(runCtx, func(ctx context.Context) ([]core.Release, error) { return run(ctx, reserve) })
	}
	if err != nil {
		var rl *RateLimitError
		if errors.As(err, &rl) && !errors.Is(err, ErrSharedFailure) && !limitRecorded {
			err = c.recordRateLimit(ctx, rl.RetryAfter, err)
		}
	} else if rl := prl.get(); rl != nil {
		_ = c.recordRateLimit(ctx, rl.RetryAfter, rl)
	} else if hits > 0 {
		c.throttleRecovered(ctx, started)
	}
	if err == nil {
		name, id := c.Name(), c.indexerID()
		for i := range results {
			r := &results[i]
			r.Indexer = name
			r.IndexerID = id
			if r.ID == "" {
				r.ID = releaseID(id, r.GUID, r.NZBURL+r.MagnetURL+r.Name)
			}
			if r.Info.Title == "" && r.Name != "" {
				r.Info = releaseparse.Parse(r.Name)
			}
		}
		c.markOnDemand(results)
		c.stampSourceOrder(results)
	}
	if admitted && !(err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, ErrIndexerPaused))) {
		now := c.now()
		dur := time.Since(started)
		age := averageReleaseAge(results, now)
		purpose := usagePurpose(ctx)
		count := len(results)
		if answered >= 0 {
			count = answered
		}
		for i := 0; i < hits; i++ {
			success := err == nil || i < hits-1
			empty := success && count == 0 && i == hits-1
			stepDur := dur / time.Duration(hits)
			var stepAge time.Duration
			var stepRes int
			if i == hits-1 && err == nil {
				stepAge = age
				stepRes = count
			}
			c.emit(Event{
				Kind:        kind,
				Purpose:     purpose,
				Success:     success,
				Empty:       empty,
				RateLimited: !success && errors.Is(err, core.ErrBudgetExhausted) && !errors.Is(err, errLocalBudget),
				Results:     stepRes,
				Duration:    stepDur,
				AverageAge:  stepAge,
				At:          now,
			})
		}
		if refused != nil {
			c.emit(Event{
				Kind:            kind,
				Purpose:         purpose,
				BudgetExhausted: true,
				SpeculativeHeld: errors.Is(refused, errSpeculativeShare),
				At:              now,
			})
		} else if hits == 0 && err != nil {
			c.emit(Event{
				Kind:        kind,
				Purpose:     purpose,
				Success:     false,
				RateLimited: errors.Is(err, core.ErrBudgetExhausted),
				Duration:    dur,
				At:          now,
			})
		}
	}
	if err != nil {
		return nil, err
	}
	return results, nil
}

// Test verifies an indexer config for the setup wizard: caps plus one
// search, with human-readable errors. policy is the client identity the
// probe presents, so the probe matches the traffic the indexer will see.
func Test(ctx context.Context, cfg config.Indexer, policy config.ClientIdentity) error {
	return TestWithOptions(ctx, cfg, Options{ClientIdentity: policy})
}

// TestDetailed runs Test and returns credential-free identity and route details.
func TestDetailed(ctx context.Context, cfg config.Indexer, policy config.ClientIdentity) (TestReport, error) {
	return TestDetailedWithOptions(ctx, cfg, Options{ClientIdentity: policy})
}

// TestWithOptions is Test with injectable transport/clock (tests).
func TestWithOptions(ctx context.Context, cfg config.Indexer, opts Options) error {
	_, err := TestDetailedWithOptions(ctx, cfg, opts)
	return err
}

// TestDetailedWithOptions is TestDetailed with injectable transport/clock.
func TestDetailedWithOptions(ctx context.Context, cfg config.Indexer, opts Options) (TestReport, error) {
	if cfg.URL == "" {
		return TestReport{}, fmt.Errorf("indexer %q: URL is empty", cfg.Name)
	}
	ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposeTest)
	// Test always runs, even for a not-yet-enabled config.
	testCfg := cfg
	testCfg.Enabled = true
	c := New(testCfg, opts.testDB, opts)
	id := c.clientIdentity()
	fallback := TestReport{
		Profile:     sanitizeIdentityProfile(id.Profile),
		RuleID:      id.RuleID,
		UserAgent:   id.UserAgent,
		RequestType: RequestTypeTest,
		Route:       c.classifyRoute(testCfg.URL, false),
	}
	octx, obs := withIdentityObserver(ctx)
	name := cfg.Name
	if name == "" {
		name = c.Name()
	}
	if _, err := c.fetchCaps(octx); err != nil {
		return obs.report(fallback), humanError(name, err)
	}
	params := url.Values{"t": {"search"}, "q": {"test"}, "limit": {"1"}, "extended": {"1"}}
	if _, err := c.doSearch(octx, params, id, config.IdentityMediaAny); err != nil {
		return obs.report(fallback), humanError(name, err)
	}
	return c.testReport(ctx, obs.report(fallback)), nil
}

// TestCaps runs a single t=caps request against cfg using the identity
// resolved from policy, returning the resolved identity and any error.
func TestCaps(ctx context.Context, cfg config.Indexer, policy config.ClientIdentity) (config.Identity, error) {
	return TestCapsWithOptions(ctx, cfg, Options{ClientIdentity: policy})
}

// TestCapsDetailed runs TestCaps and returns credential-free identity, request
// type, and route details.
func TestCapsDetailed(ctx context.Context, cfg config.Indexer, policy config.ClientIdentity) (TestReport, error) {
	return TestCapsDetailedWithOptions(ctx, cfg, Options{ClientIdentity: policy})
}

// TestCapsWithOptions is TestCaps with injectable options (usage tracking/tests).
func TestCapsWithOptions(ctx context.Context, cfg config.Indexer, opts Options) (config.Identity, error) {
	_, id, err := testCapsInternal(ctx, cfg, opts)
	return id, err
}

// TestCapsDetailedWithOptions is TestCapsDetailed with injectable options.
func TestCapsDetailedWithOptions(ctx context.Context, cfg config.Indexer, opts Options) (TestReport, error) {
	rep, _, err := testCapsInternal(ctx, cfg, opts)
	return rep, err
}

func testCapsInternal(ctx context.Context, cfg config.Indexer, opts Options) (TestReport, config.Identity, error) {
	if cfg.URL == "" {
		def := config.DefaultIdentity()
		return TestReport{}, def, fmt.Errorf("indexer %q: URL is empty", cfg.Name)
	}
	ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposeTest)
	testCfg := cfg
	testCfg.Enabled = true
	c := New(testCfg, opts.testDB, opts)
	id := c.clientIdentity()
	fallback := TestReport{
		Profile:     sanitizeIdentityProfile(id.Profile),
		RuleID:      id.RuleID,
		UserAgent:   id.UserAgent,
		RequestType: RequestTypeCaps,
		Route:       c.classifyRoute(testCfg.URL, false),
	}
	octx, obs := withIdentityObserver(ctx)
	name := cfg.Name
	if name == "" {
		name = c.Name()
	}
	if _, err := c.fetchCaps(octx); err != nil {
		return obs.report(fallback), id, humanError(name, err)
	}
	return c.testReport(ctx, obs.report(fallback)), id, nil
}

func (c *Client) testReport(ctx context.Context, report TestReport) TestReport {
	cfg := c.Config()
	if cfg.DailyLimit > 0 && !cfg.UnlimitedDailyLimit {
		now := c.now()
		snap, err := c.budgetSnapshot(ctx, c.quotaEndpoint(), now)
		if err == nil && snap.local.hits+snap.local.grabs >= cfg.DailyLimit {
			report.Note = &core.IndexerTestNote{DailyCapResetAt: nextBudgetDay(now).Unix()}
		}
	}
	return report
}

// touchVaultForRead records a vault hit without letting live playback wait 10s
// on SQLite write contention for an optional counter update.
func touchVaultForRead(ctx context.Context, v vault.Store, key vault.Key) {
	if v == nil || vault.IsUncountedRead(ctx) {
		return
	}
	if core.IsPlaybackDelivery(ctx) {
		tctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		_ = v.Touch(tctx, key, true)
		return
	}
	_ = v.Touch(ctx, key, true)
}

func (c *Client) keptNZB(ctx context.Context, r core.Release) ([]byte, error) {
	if c.vault == nil {
		return nil, nil
	}
	if c.cacheWriter != nil && !isPluginSearchNZB(r) {
		if body := c.cacheWriter.pendingNZB(c.nzbCacheKey(r)); body != nil {
			return body, nil
		}
	}
	read := func(key vault.Key) ([]byte, error) {
		record, err := c.vault.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		if record == nil || len(record.XML) == 0 {
			return nil, vault.ErrPayloadMissing
		}
		if record.NZB.HasExecutablePayload() {
			return nil, core.ErrNotMediaFile
		}
		if c.cacheWriter != nil && c.playbackAccounting(ctx) {
			c.queueUsageJob(func(ctx context.Context) error { return c.vault.Touch(ctx, key, true) })
		} else {
			touchVaultForRead(ctx, c.vault, key)
		}
		return bytes.Clone(record.XML), nil
	}
	lookup := func(source, id string) ([]byte, error) {
		if id == "" {
			return nil, nil
		}
		key, ok, err := c.vault.ByAlias(ctx, source, id)
		if !ok || err != nil {
			return nil, err
		}
		body, err := read(key)
		if errors.Is(err, vault.ErrNotFound) {
			// The quota may have evicted this record after the alias lookup.
			if _, stillKept, lookupErr := c.vault.ByAlias(ctx, source, id); !stillKept && lookupErr == nil {
				return nil, nil
			}
		}
		return body, err
	}
	if documentID := c.pluginSearchNZBIdentity(r); documentID != "" {
		if body, err := lookup(c.indexerID(), documentID); body != nil || err != nil {
			return body, err
		}
		for _, id := range c.nzbIdentities(r) {
			if body, err := lookup(c.indexerID(), id); body != nil || err != nil {
				return body, err
			}
		}
		return lookup(vault.PluginNZBAliasIndexer, documentID)
	}
	baseIDs := nzbReleaseIDs(r)
	if known, ok := c.vault.(vault.AliasOutcomes); ok && !isPluginNZB(ctx) {
		return c.keptByAliases(ctx, known, r, baseIDs, read)
	}
	ids := baseIDs
	if isPluginNZB(ctx) {
		ids = c.nzbIdentities(r)
	}
	for _, id := range ids {
		if body, err := lookup(c.indexerID(), id); body != nil || err != nil {
			return body, err
		}
	}
	if isPluginNZB(ctx) && !isPluginSearchNZB(r) && strings.HasPrefix(r.ContentID, nzb.ContentIDPrefix) {
		if body, err := read(vault.Key(r.ContentID)); !errors.Is(err, vault.ErrNotFound) {
			return body, err
		}
	}
	if names, ok := c.vault.(vault.NZBIdentityLookup); ok && isPluginNZB(ctx) && !isPluginSearchNZB(r) && r.Name != "" && r.Size > 0 {
		key, found, err := names.ByNZBName(ctx, r.Name, r.Size)
		if err != nil {
			return nil, err
		}
		if found {
			body, err := read(key)
			if errors.Is(err, vault.ErrNotFound) {
				if _, stillKept, lookupErr := names.ByNZBName(ctx, r.Name, r.Size); !stillKept && lookupErr == nil {
					return nil, nil
				}
			}
			return body, err
		}
	}
	for _, rid := range baseIDs {
		hash := sha256.Sum256([]byte(c.indexerID() + "\x00" + searchIdentity(c.Config()) + "\x00" + rid))
		id := hex.EncodeToString(hash[:])
		if c.legacyDir != nil {
			if dir := c.legacyDir(); dir != "" {
				if body, err := os.ReadFile(filepath.Join(dir, id+".nzb")); err == nil && len(body) > 0 {
					if err := c.keepNZB(ctx, r, body); errors.Is(err, core.ErrNotMediaFile) {
						return nil, err
					}
					return body, nil
				}
			}
		}
		if body, err := lookup(vault.LegacyAliasIndexer, id); body != nil || err != nil {
			return body, err
		}
	}
	return nil, nil
}

func (c *Client) nzbHoldIDs(r core.Release) []string {
	ids := c.nzbIdentities(r)
	if documentID := c.pluginSearchNZBIdentity(r); documentID != "" {
		ids = append(ids, documentID)
	}
	if key := vault.KeyOf(r); key != "" {
		ids = append(ids, string(key))
	}
	if r.ContentID != "" {
		ids = append(ids, r.ContentID)
	}
	return ids
}

func (c *Client) keepNZB(ctx context.Context, r core.Release, body []byte) error {
	if c.vault == nil {
		return vault.ErrPayloadMissing
	}
	ids := c.nzbIdentities(r)
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := c.putNZB(writeCtx, r, body, ids[1:]); err != nil {
		if errors.Is(err, core.ErrNotMediaFile) {
			return err
		}
		const nzbStoreFailureCap = 4096
		until := c.now().Add(5 * time.Minute)
		c.nzbFlightMu.Lock()
		if c.nzbStoreFailures == nil {
			c.nzbStoreFailures = make(map[string]storeFailure)
		}
		// Reserve space for all aliases together so one failure cannot push
		// the map over its limit or erase every other cooldown.
		for id := range c.nzbStoreFailures {
			if len(c.nzbStoreFailures)+len(ids) <= nzbStoreFailureCap {
				break
			}
			delete(c.nzbStoreFailures, id)
		}
		for _, id := range ids {
			c.nzbStoreFailures[id] = storeFailure{until: until, group: ids[0]}
		}
		c.nzbFlightMu.Unlock()
		c.log.Warn("could not store indexer release in vault", "outcome", "failed")
		return err
	}
	return nil
}

func (c *Client) persistPlaybackNZB(ctx context.Context, r core.Release, body []byte) error {
	return c.putNZB(ctx, r, body, c.nzbIdentities(r)[1:])
}

func (c *Client) putNZB(ctx context.Context, r core.Release, body []byte, aliases []string) error {
	r.IndexerID = c.indexerID()
	private := c.publicIndexer == nil || !c.publicIndexer(ctx, c.Config())
	plugin := c.pluginSearchNZBIdentity(r)
	req := vault.PutRequest{Release: r, Source: r.IndexerID, Private: private, NZB: body, Aliases: aliases, PluginNZBID: plugin}
	key, err := c.vault.Put(ctx, req)
	c.settleFetchRecord(ctx, key, err)
	if plugin == "" && unplayable(err) {
		c.keepRejected(ctx, req)
	}
	return err
}

// kindLabel names how the indexer is searched, for diagnostics that must
// not carry the owner's indexer name.
func kindLabel(cfg config.Indexer) string {
	switch {
	case cfg.IsStremio():
		return "stremio add-on"
	case cfg.IsAddon():
		return "plugin source"
	case cfg.IsBuiltin():
		return "built-in site"
	case cfg.IsZilean():
		return "zilean"
	case cfg.IsTorrent():
		return "torznab"
	}
	return "newznab"
}

// noteQuery adds one indexer request to the resolution's query log.
func (c *Client) noteQuery(ctx context.Context, mode, query string, params url.Values, results int, err error, duration time.Duration) {
	q := core.SearchQuery{Indexer: c.Name(), IndexerKind: kindLabel(c.Config()), Mode: mode, Query: query, Results: results, Duration: duration}
	if params != nil {
		q.Season, q.Episode = params.Get("season"), params.Get("ep")
		var ids []string
		for _, name := range []string{"imdbid", "tmdbid", "tvdbid", "tvmazeid", "rid", "traktid"} {
			if v := params.Get(name); v != "" {
				ids = append(ids, name+"="+v)
			}
		}
		q.IDs = strings.Join(ids, " ")
	}
	if err != nil {
		q.Err = err.Error()
	}
	core.NoteSearchQuery(ctx, q)
}
