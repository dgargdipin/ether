package core

import (
	"context"
	"errors"
	"sync"
)

// ErrForegroundOnly reports a speculative check that could not decide a
// source without work only a foreground attempt may do (adding a torrent to
// a debrid account, say). Like ErrBudgetExhausted it is never evidence of
// source absence: a foreground caller tries the source itself.
var ErrForegroundOnly = errors.New("background check cannot decide this source")

type releaseHealthCheckKey struct{}

// WithReleaseHealthCheck identifies a manual release check. Debrid uses it
// to avoid creating copies on other accounts when one already holds the hash.
func WithReleaseHealthCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, releaseHealthCheckKey{}, true)
}

func IsReleaseHealthCheck(ctx context.Context) bool {
	return ctx.Value(releaseHealthCheckKey{}) == true
}

// BackgroundBudget is an optional admission hook for speculative work. Ordinary
// playback has no hook. Implementations must be concurrency safe; denied work
// returns ErrBudgetExhausted and is never evidence of source absence. A
// negative amount (from SettleBackground) returns admitted units the work
// did not use; it is never refused. A spend or settlement made through
// ReserveBackground carries that reservation's BackgroundReceipt in ctx.
type BackgroundBudget func(ctx context.Context, resource, source string, amount int64) error

type backgroundBudgetKey struct{}
type quotaBudgetKey struct{}

type backgroundSpendObserverKey struct{}

// WithBackgroundSpendObserver observes work attributed to one background
// operation, independently of the allowances that admit it.
func WithBackgroundSpendObserver(ctx context.Context, observe func(resource, source string, amount int64)) context.Context {
	return context.WithValue(ctx, backgroundSpendObserverKey{}, observe)
}

func RecordBackgroundSpend(ctx context.Context, resource, source string, amount int64) {
	if observe, ok := ctx.Value(backgroundSpendObserverKey{}).(func(string, string, int64)); ok && amount > 0 {
		observe(resource, source, amount)
	}
}

func WithBackgroundBudget(ctx context.Context, budget BackgroundBudget) context.Context {
	return context.WithValue(context.WithValue(ctx, backgroundBudgetKey{}, budget), quotaBudgetKey{}, false)
}

// WithQuotaBudget is WithBackgroundBudget for a budget that enforces a
// quota and can deny work (the availability allowances), unlike a hook
// that approves everything and only marks work as background.
func WithQuotaBudget(ctx context.Context, budget BackgroundBudget) context.Context {
	return context.WithValue(WithBackgroundBudget(ctx, budget), quotaBudgetKey{}, budget != nil)
}

// HasQuotaBudget reports whether ctx's background budget came from
// WithQuotaBudget and is not nil.
func HasQuotaBudget(ctx context.Context) bool {
	q, _ := ctx.Value(quotaBudgetKey{}).(bool)
	return q
}
func IsBackgroundCheck(ctx context.Context) bool { return ctx.Value(backgroundBudgetKey{}) != nil }

type unattendedMediaKey struct{}

// WithUnattendedMedia marks media work owned by a background job with no
// viewer waiting for the bytes and no play intent for the source.
func WithUnattendedMedia(ctx context.Context) context.Context {
	return context.WithValue(ctx, unattendedMediaKey{}, true)
}

func IsUnattendedMedia(ctx context.Context) bool {
	return ctx.Value(unattendedMediaKey{}) == true
}

type playbackUsenetCheckKey struct{}

// WithPlaybackUsenetCheck shares one NNTP command slot across a check's
// header inspection, health sample and repair work while playback is active.
func WithPlaybackUsenetCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, playbackUsenetCheckKey{}, make(chan struct{}, 1))
}

func PlaybackUsenetCheckSlot(ctx context.Context) chan struct{} {
	slot, _ := ctx.Value(playbackUsenetCheckKey{}).(chan struct{})
	return slot
}

func SpendBackground(ctx context.Context, resource, source string, amount int64) error {
	if b, ok := ctx.Value(backgroundBudgetKey{}).(BackgroundBudget); ok {
		if err := b(ctx, resource, source, amount); err != nil {
			return err
		}
	}
	if resource == "bytes" {
		RecordBackgroundSpend(ctx, resource, source, amount)
	}
	return nil
}

// SettleBackground settles a reservation SpendBackground admitted for
// amounts only known afterwards (NNTP BODY bytes, reserved at the
// provider's maximum article size): the part of reserved that used did not
// consume goes back to the allowance. It runs even when ctx is cancelled.
func SettleBackground(ctx context.Context, resource, source string, reserved, used int64) {
	unused := reserved - max(used, 0)
	if unused <= 0 {
		return
	}
	if b, ok := ctx.Value(backgroundBudgetKey{}).(BackgroundBudget); ok {
		_ = b(context.WithoutCancel(ctx), resource, source, -unused)
	}
}

// ReserveBackground is SpendBackground for one reservation settled once its
// real cost is known (an NNTP BODY read). The spend carries a fresh
// BackgroundReceipt, so a budget can note the day and allowance it charged
// and refund that same charge when settle(used) hands back reserved-used.
// settle runs at most once, and even when ctx is cancelled.
func ReserveBackground(ctx context.Context, resource, source string, reserved int64) (settle func(used int64), err error) {
	b, ok := ctx.Value(backgroundBudgetKey{}).(BackgroundBudget)
	rctx := ctx
	if ok && b != nil {
		rctx = context.WithValue(ctx, backgroundReceiptKey{}, &BackgroundReceipt{})
		if err := b(rctx, resource, source, reserved); err != nil {
			return nil, err
		}
	} else if resource != "bytes" || ctx.Value(backgroundSpendObserverKey{}) == nil {
		return func(int64) {}, nil
	}
	var once sync.Once
	return func(used int64) {
		once.Do(func() {
			SettleBackground(rctx, resource, source, reserved, used)
			if resource == "bytes" {
				RecordBackgroundSpend(ctx, resource, source, min(reserved, used))
			}
		})
	}, nil
}

type backgroundReceiptKey struct{}

// BackgroundReceipt is what one ReserveBackground charged: the allowance
// (bucket), the day it was charged on, and how much is still refundable,
// or for a whole request, how to hand it back.
type BackgroundReceipt struct {
	mu     sync.Mutex
	day    string
	bucket string
	left   int64
	undo   []func()
}

// BackgroundReceiptFrom returns the receipt of the reservation ctx's spend
// or settlement belongs to, or nil outside ReserveBackground.
func BackgroundReceiptFrom(ctx context.Context) *BackgroundReceipt {
	r, _ := ctx.Value(backgroundReceiptKey{}).(*BackgroundReceipt)
	return r
}

// Charged notes that the reservation was charged n units of bucket on day.
// A reservation is one spend, so only the first charge is kept.
func (r *BackgroundReceipt) Charged(day, bucket string, n int64) {
	if r == nil || day == "" || n <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.day == "" {
		r.day, r.bucket, r.left = day, bucket, n
	}
}

// Refund takes up to n units back from the charge on bucket and reports
// the day to return them to. ok is false when no charge on bucket was
// noted.
func (r *BackgroundReceipt) Refund(bucket string, n int64) (day string, units int64, ok bool) {
	if r == nil {
		return "", 0, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.day == "" || r.bucket != bucket {
		return "", 0, false
	}
	units = min(max(n, 0), r.left)
	r.left -= units
	return r.day, units, true
}

// OnUnused notes how to hand back one charge of a reservation made for a
// whole request (an indexer hit or grab, which can charge several
// allowances): settling that reservation with nothing used runs every fn
// noted, once.
func (r *BackgroundReceipt) OnUnused(fn func()) {
	if r == nil || fn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.undo = append(r.undo, fn)
}

// TakeUnused returns and forgets the hand-backs OnUnused noted.
func (r *BackgroundReceipt) TakeUnused() []func() {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	fns := r.undo
	r.undo = nil
	return fns
}

// ReleaseFeed describes an indexer's recent-release discovery capability.
type ReleaseFeed struct {
	Categories []int       `json:"categories,omitempty"` // local filter when a feed ignores category queries
	MediaTypes []MediaType `json:"-"`                    // kinds the configured feed categories cover
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Generation string      `json:"-"`
	Protocol   string      `json:"protocol"`
	Supported  bool        `json:"supported"`
	Reason     string      `json:"reason,omitempty"`
	// LegacyGeneration is populated only when reading upgrade inputs.
	LegacyGeneration      string `json:"-"`
	FirstResultGeneration string `json:"-"`
	// DailyLimit is the indexer's own cap. Zero means unspecified or unlimited.
	DailyLimit          int  `json:"dailyLimit,omitempty"`
	UnlimitedDailyLimit bool `json:"unlimitedDailyLimit,omitempty"`
	// PageMax is the page size reported by caps. Zero means unknown.
	PageMax int `json:"pageMax,omitempty"`
	// SinglePage marks a feed that lists only its latest page (a built-in
	// site's latest releases); it cannot page back to close a gap.
	SinglePage bool `json:"singlePage,omitempty"`
	// DailyFeedLimit bounds the shared quota for query-less pages.
	DailyFeedLimit int  `json:"-"`
	AnimeOnly      bool `json:"-"`
}
type foregroundReserveKey struct{}

func WithForegroundReserve(ctx context.Context, percent int) context.Context {
	return context.WithValue(ctx, foregroundReserveKey{}, percent)
}
func ForegroundReserve(ctx context.Context) int {
	n, _ := ctx.Value(foregroundReserveKey{}).(int)
	return min(100, max(0, n))
}

type meteredUsenetBodyKey struct{}

// WithMeteredUsenetBody requests incremental wire-byte admission for full
// Usenet BODY reads, for probes with a smaller cap than the maximum article.
func WithMeteredUsenetBody(ctx context.Context) context.Context {
	return context.WithValue(ctx, meteredUsenetBodyKey{}, true)
}

func MeteredUsenetBody(ctx context.Context) bool { return ctx.Value(meteredUsenetBodyKey{}) == true }

// InheritBackground carries admission policy into a shared worker whose lifetime
// belongs to the engine, without tying that worker to one waiter's cancellation.
// A quota-bearing budget (WithQuotaBudget) stays one.
func InheritBackground(dst, src context.Context) context.Context {
	if slot := PlaybackUsenetCheckSlot(src); slot != nil {
		dst = context.WithValue(dst, playbackUsenetCheckKey{}, slot)
	}
	if IsUnattendedMedia(src) {
		dst = WithUnattendedMedia(dst)
	}
	if observe, ok := src.Value(backgroundSpendObserverKey{}).(func(string, string, int64)); ok {
		dst = WithBackgroundSpendObserver(dst, observe)
	}
	if b, ok := src.Value(backgroundBudgetKey{}).(BackgroundBudget); ok {
		if HasQuotaBudget(src) {
			dst = WithQuotaBudget(dst, b)
		} else {
			dst = WithBackgroundBudget(dst, b)
		}
		dst = WithForegroundReserve(dst, ForegroundReserve(src))
		if MeteredUsenetBody(src) {
			dst = WithMeteredUsenetBody(dst)
		}
	}
	return dst
}

type indexerSkipKey struct{}

// WithIndexerSkip marks the indexers (by feed source id, core.ReleaseFeed.ID)
// a search should leave out: a background probe skips indexers whose
// release feed has already shown it everything new.
func WithIndexerSkip(ctx context.Context, ids map[string]bool) context.Context {
	if len(ids) == 0 {
		return ctx
	}
	return context.WithValue(ctx, indexerSkipKey{}, ids)
}

// IndexerSkipped reports whether ctx's search leaves out the indexer id.
func IndexerSkipped(ctx context.Context, id string) bool {
	ids, _ := ctx.Value(indexerSkipKey{}).(map[string]bool)
	return ids[id]
}

type indexerStatusObserverKey struct{}

// WithIndexerStatusObserver attaches a callback notified as each enabled
// indexer finishes (or is skipped) during a streaming fan-out (SearchWith).
// Callbacks may run concurrently from multiple indexer goroutines.
func WithIndexerStatusObserver(ctx context.Context, fn func(IndexerSearchStatus)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, indexerStatusObserverKey{}, fn)
}

// HasIndexerStatusObserver reports whether ctx carries an indexer status
// observer attached by WithIndexerStatusObserver.
func HasIndexerStatusObserver(ctx context.Context) bool {
	fn, _ := ctx.Value(indexerStatusObserverKey{}).(func(IndexerSearchStatus))
	return fn != nil
}

// ObserveIndexerStatus reports a single indexer's search status to any
// observer attached to ctx.
func ObserveIndexerStatus(ctx context.Context, st IndexerSearchStatus) {
	if fn, ok := ctx.Value(indexerStatusObserverKey{}).(func(IndexerSearchStatus)); ok && fn != nil {
		fn(st)
	}
}

type torrentOnlySearchKey struct{}

// WithTorrentOnlySearch confines a fleet search to indexers that return
// torrents (Torznab, Stremio addons, torrent built-in sites), leaving Usenet
// Newznab indexers untouched when the caller only inspects torrent results.
func WithTorrentOnlySearch(ctx context.Context) context.Context {
	return context.WithValue(ctx, torrentOnlySearchKey{}, true)
}

// TorrentOnlySearch reports whether ctx's search wants only torrent indexers.
func TorrentOnlySearch(ctx context.Context) bool {
	v, _ := ctx.Value(torrentOnlySearchKey{}).(bool)
	return v
}

type unattendedSearchKey struct{}

// WithUnattendedSearch marks a search nobody is waiting on (a watchlist
// check, a preload, a next-episode prefetch): it is speculative indexer work
// (SpeculativeIndexerWork), which asks only each indexer's primary query and
// never fans out into fallback or rescue queries as Play does.
func WithUnattendedSearch(ctx context.Context) context.Context {
	return context.WithValue(ctx, unattendedSearchKey{}, true)
}

// IsUnattendedSearch reports whether nobody is waiting on ctx's search:
// marked unattended, or speculative work (a warm-up) not yet promoted to
// Play.
func IsUnattendedSearch(ctx context.Context) bool {
	if v, _ := ctx.Value(unattendedSearchKey{}).(bool); v {
		return true
	}
	return IsSpeculative(ctx)
}

// MarkedUnattended reports whether ctx itself was marked
// WithUnattendedSearch, leaving out the speculative work
// IsUnattendedSearch also counts.
func MarkedUnattended(ctx context.Context) bool {
	v, _ := ctx.Value(unattendedSearchKey{}).(bool)
	return v
}

// Background analysis is an internal producer role, never a request identity.
// Copy only this boolean into detached source-index work; no caller values.
type backgroundAnalysisKey struct{}

func WithBackgroundAnalysis(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundAnalysisKey{}, true)
}
func IsBackgroundAnalysis(ctx context.Context) bool {
	v, _ := ctx.Value(backgroundAnalysisKey{}).(bool)
	return v
}

type speculativeGrabsKey struct{}

// WithSpeculativeGrabs allows downloads for a job that the owner enabled,
// such as availability health verification or managed caching.
func WithSpeculativeGrabs(ctx context.Context) context.Context {
	return context.WithValue(ctx, speculativeGrabsKey{}, true)
}

func SpeculativeGrabsAllowed(ctx context.Context) bool {
	ok, _ := ctx.Value(speculativeGrabsKey{}).(bool)
	return ok
}
