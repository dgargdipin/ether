// Package prefetch warms the segment cache in the background so the next
// episode and the resume point of in-progress titles start instantly.
//
//   - Next episode: when a timeline update shows an episode past
//     config.Cache.NextEpisodeAt, the next episode is resolved for the same
//     client and its opening PrefetchBytes are pulled.
//   - Keep warm: periodically, a window around each in-progress title's
//     resume point is pulled from the release that last served it.
//
// All work runs on a bounded pool at core.PriorityPrefetch through
// Engine.Prefetch, is deduplicated, and never blocks the caller: OnTimeline
// only enqueues, and a full queue drops work rather than wait.
package prefetch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/schedule"
	"github.com/braedonsaunders/ether/internal/store"
)

// Hints is what prefetch needs from playback; *playback.Manager implements it.
type Hints interface {
	// ResumePoint is the release that last served a user's title.
	ResumePoint(ctx context.Context, userID int64, key core.RatingKey) (*playback.ResumePoint, error)
	// ResumeFor is the stored release a Prepare from this client would open.
	ResumeFor(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps) (*playback.ResumePoint, error)
	// Remember stores a prefetched resolution so playback opens the same release.
	Remember(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps, res *core.Resolution) error
	// ClientCaps returns the caps of the user's session for key (live) or
	// of the user's latest session.
	ClientCaps(userID int64, key core.RatingKey) (caps core.ClientCaps, live bool, ok bool)
}

// Deps are the prefetcher's collaborators. Catalog, Resolver and Engine are
// required; State, Auth and Hints enable keep-warm (and Hints the reuse of
// stored releases).
type Deps struct {
	Catalog  core.Catalog
	Resolver core.Resolver
	Engine   core.Engine
	State    core.State
	Auth     core.Auth
	Hints    Hints
	Logger   *slog.Logger

	// Cache records why background bytes were warmed when it supports
	// provenance (optional).
	Cache core.CacheProvenanceRecorder
	// PostPlay ranks the personalized hook queue (optional; #30). With
	// it set, the end of a movie or season/series finale pre-buffers the
	// first playable pick alongside next-episode prefetch.
	PostPlay core.PostPlayer
	// Prewarmer warms the pick through the playback manager when it
	// implements core.Prewarmer; nil falls back to resolve + Engine.Prefetch.
	Prewarmer core.Prewarmer
	// Markers supplies credits ranges through the markers service API
	// (optional; without it the trigger is duration − 3 minutes).
	Markers MarkerSource
	// Allowed reports whether the viewer may see a title (nil = yes).
	// Nothing is prepared for an episode their rules hide.
	Allowed func(context.Context, *core.User, *core.Title) bool
	// PostPlayEnabled reports the owner's switch (nil = on).
	PostPlayEnabled func() bool
	// Events receives non-blocking cache.prefetch.* events when set.
	Events *events.Bus
	// WarmResumeLink refreshes a remembered file's link without opening it.
	WarmResumeLink func(context.Context, []byte)
	// ResolveNextSilo enables source preparation when the media cache is off.
	ResolveNextSilo func() bool
}

// Options tune the prefetcher. Zero values take the defaults noted.
type Options struct {
	// Concurrency is the global limit of prefetch jobs running at once (default 2).
	Concurrency int
	// QueueSize bounds queued jobs; more are dropped (default 128).
	QueueSize int
	// WarmInterval is how often in-progress resume points are warmed (default 15m).
	WarmInterval time.Duration
	// Without a keyframe index, WarmBehind is pulled before the estimated
	// resume point for rewind-on-resume (default and maximum 4 MiB). Indexed
	// resumes start exactly at their preceding cue. The following 25 seconds
	// of media are capped at 256 MiB and 10% of the cache budget.
	WarmBehind int64
	// InProgressLimit is how many in-progress titles per user are warmed (default 5).
	InProgressLimit int
	// DoneTTL suppresses repeating a finished next-episode job (default 6h).
	DoneTTL time.Duration
	// RetryAfter suppresses retrying a failed job (default 30m).
	RetryAfter time.Duration
	// JobTimeout bounds one job (default 10m).
	JobTimeout time.Duration
	// PostPlayBytes is how much of the selected post-play pick to pre-buffer
	// (default 40 MiB, inside the 32–48 MiB the countdown needs).
	PostPlayBytes int64
	// Now is the clock (tests).
	Now func() time.Time
}

func (p *Prefetcher) noteCause(releaseID, cause, title string) {
	if releaseID == "" || p.deps.Cache == nil {
		return
	}
	p.deps.Cache.RecordProvenance(core.CacheProvenance{ReleaseID: releaseID, Title: title, Cause: cause})
}

func (p *Prefetcher) setCurrent(ctx context.Context, key core.RatingKey, title, cause string) {
	out := outcomeFromContext(ctx)
	if out == nil {
		return
	}
	out.titleKey, out.titleName = key.String(), title
	p.mu.Lock()
	if p.active == nil {
		p.active = make(map[*jobOutcome]*WarmCurrent)
	}
	p.active[out] = &WarmCurrent{Title: title, Cause: cause}
	p.mu.Unlock()
}

func episodeLabel(t *core.Title) string {
	if t.ShowTitle != "" && t.Season > 0 && t.Episode > 0 {
		return fmt.Sprintf("%s · S%02dE%02d · %s", t.ShowTitle, t.Season, t.Episode, t.Title)
	}
	return t.Title
}

func (o *Options) defaults() {
	if o.Concurrency <= 0 {
		o.Concurrency = 2
	}
	if o.QueueSize <= 0 {
		o.QueueSize = 128
	}
	if o.WarmInterval <= 0 {
		o.WarmInterval = 15 * time.Minute
	}
	if o.WarmBehind <= 0 {
		o.WarmBehind = 4 << 20
	}
	if o.InProgressLimit <= 0 {
		o.InProgressLimit = 5
	}
	if o.DoneTTL <= 0 {
		o.DoneTTL = 6 * time.Hour
	}
	if o.RetryAfter <= 0 {
		o.RetryAfter = 30 * time.Minute
	}
	if o.JobTimeout <= 0 {
		o.JobTimeout = 10 * time.Minute
	}
	if o.PostPlayBytes <= 0 {
		o.PostPlayBytes = 40 << 20
	}
	if o.Now == nil {
		o.Now = time.Now
	}
}

// WarmCurrent names the item being warmed and its cache cause.
type WarmCurrent struct {
	Title string `json:"title"`
	Cause string `json:"cause"`
}

// Stats are counters for the admin dashboard.
type Stats struct {
	Queued    int          `json:"queued"`
	Running   int          `json:"running"`
	Completed int64        `json:"completed"`
	Failed    int64        `json:"failed"`
	Dropped   int64        `json:"dropped"`
	Current   *WarmCurrent `json:"current,omitempty"`
}

type jobState int

const (
	stateQueued jobState = iota
	stateRunning
	stateDone
	stateFailed
)

type entry struct {
	state jobState
	at    time.Time
	ttl   time.Duration // how long a done entry suppresses repeats
}

const recheckInterval = time.Minute

type jobOutcome struct {
	job        job
	retryAfter time.Duration
	suppress   bool
	scheduled  bool
	dispatched chan struct{}
	titleKey   string
	titleName  string
	read       core.PrefetchResult
}

type jobOutcomeKey struct{}

func outcomeFromContext(ctx context.Context) *jobOutcome {
	if out, ok := ctx.Value(jobOutcomeKey{}).(*jobOutcome); ok {
		return out
	}
	return nil
}

type job struct {
	id       string // dedupe key
	kind     string // next_episode | resume | keep_warm | postplay
	titleKey core.RatingKey
	ttl      time.Duration
	postplay *ppSession
	run      func(ctx context.Context) error
	settled  func()
}

// Prefetcher is the background prefetch worker pool.
type Prefetcher struct {
	deps Deps
	opts Options
	log  *slog.Logger
	now  func() time.Time

	cfgMu sync.RWMutex
	cfg   config.Cache

	mu     sync.Mutex
	closed bool
	seen   map[string]*entry
	// allowances holds each next episode's indexer allowance.
	allowances map[core.RatingKey]nextAllowance
	running    int
	warming    int
	pending    int // queued + running
	stats      Stats
	active     map[*jobOutcome]*WarmCurrent
	idle       *sync.Cond

	// Post-play sessions (postplay.go), keyed by user and title.
	ppMu         sync.Mutex
	ppGeneration uint64
	ppSessions   map[string]*ppSession

	jobs   chan job
	warmC  chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New starts a Prefetcher with Options.Concurrency workers and the
// keep-warm loop. Call Close to stop it.
func New(deps Deps, cfg config.Cache, opts Options) (*Prefetcher, error) {
	switch {
	case deps.Catalog == nil:
		return nil, errors.New("prefetch: Catalog is required")
	case deps.Resolver == nil:
		return nil, errors.New("prefetch: Resolver is required")
	case deps.Engine == nil:
		return nil, errors.New("prefetch: Engine is required")
	}
	opts.defaults()
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	p := &Prefetcher{
		deps:       deps,
		opts:       opts,
		log:        deps.Logger.With("component", "prefetch"),
		now:        opts.Now,
		cfg:        cfg,
		seen:       map[string]*entry{},
		allowances: map[core.RatingKey]nextAllowance{},
		ppSessions: map[string]*ppSession{},
		jobs:       make(chan job, opts.QueueSize),
		warmC:      make(chan struct{}, 1),
	}
	p.idle = sync.NewCond(&p.mu)
	p.ctx, p.cancel = context.WithCancel(context.Background())
	for i := 0; i < opts.Concurrency; i++ {
		p.wg.Add(1)
		go p.worker()
	}
	p.wg.Add(1)
	go p.warmLoop()
	return p, nil
}

// Close stops the workers; running jobs are cancelled.
func (p *Prefetcher) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.mu.Unlock()
	p.cancel()
	p.wg.Wait()
	p.mu.Lock()
	// Admission is closed and workers have exited. Release measurements
	// for queued work abandoned during shutdown.
	for len(p.jobs) != 0 {
		if j := <-p.jobs; j.settled != nil {
			j.settled()
		}
		p.pending--
	}
	p.idle.Broadcast()
	p.mu.Unlock()
	return nil
}

// SetConfig applies a new cache config snapshot.
func (p *Prefetcher) SetConfig(cfg config.Cache) {
	p.cfgMu.Lock()
	p.cfg = cfg
	p.cfgMu.Unlock()
}

func (p *Prefetcher) config() config.Cache {
	p.cfgMu.RLock()
	defer p.cfgMu.RUnlock()
	return p.cfg
}

// Stats returns current counters.
func (p *Prefetcher) Stats() Stats {
	if p == nil {
		return Stats{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.stats
	s.Running = p.running + p.warming
	s.Queued = len(p.jobs)
	for _, current := range p.active {
		s.Current = current
		break
	}
	return s
}

const (
	resumeLinkJobKind  = "resume_link"
	nextResolveJobKind = "next_episode_resolve"
)

// QueueResumeLink prepares the top Continue Watching card without reserving a
// playback session or touching the media cache.
func (p *Prefetcher) QueueResumeLink(userID int64, key core.RatingKey) {
	if userID <= 0 || p.deps.WarmResumeLink == nil || p.deps.State == nil || p.deps.Hints == nil ||
		(key.Kind() != core.KindMovie && key.Kind() != core.KindEpisode) {
		return
	}
	if cfg := p.config(); cfg.DisableSpeculation || cfg.SpeculativeWarming == "off" {
		return
	}
	p.enqueue(job{
		id:       fmt.Sprintf("%s:%d", resumeLinkJobKind, userID),
		kind:     resumeLinkJobKind,
		titleKey: key,
		ttl:      2 * time.Minute,
		run: func(ctx context.Context) error {
			if p.config().SpeculativeWarming == "off" {
				return nil
			}
			ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			state, err := p.deps.State.Get(ctx, userID, key)
			if err != nil || state.ViewOffset <= 0 {
				return err
			}
			if _, live, _ := p.deps.Hints.ClientCaps(userID, key); live {
				return nil
			}
			point, err := p.deps.Hints.ResumePoint(ctx, userID, key)
			if err == nil && point != nil && len(point.NZB) > 0 {
				p.deps.WarmResumeLink(ctx, point.NZB)
			}
			return err
		},
	})
}

// OnTimeline is called for accepted playback timeline updates. It
// never blocks: past Cache.NextEpisodeAt of an episode it queues the next
// episode's prefetch (once per user and episode).
func (p *Prefetcher) OnTimeline(user *core.User, key core.RatingKey, offset, duration time.Duration, state string) {
	p.OnTimelineContext(context.Background(), user, key, offset, duration, state)
}

// OnTimelineContext credits the reported stop or pause for the resume warming it queues.
func (p *Prefetcher) OnTimelineContext(ctx context.Context, user *core.User, key core.RatingKey, offset, duration time.Duration, state string) {
	if user != nil && state == "stopped" {
		p.dropPostPlaySession(user.ID, key)
	}
	cfg := p.config()
	if cfg.DisableSpeculation {
		return
	}
	if cfg.Mode == "off" {
		if cfg.SpeculativeWarming != "off" && user != nil && user.IsOwner && p.deps.ResolveNextSilo != nil &&
			p.deps.ResolveNextSilo() && p.deps.Hints != nil && nextEpisodeThreshold(cfg, key, offset, duration, state) {
			p.queueNextEpisodeResolve(user, key)
		}
		return
	}
	// Resume warming reuses the played source; permanent failure may replace it.
	if user != nil && offset > 0 && p.deps.Hints != nil && p.config().KeepInProgressWarm && state != "playing" && state != "buffering" && (key.Kind() == core.KindMovie || key.Kind() == core.KindEpisode) {
		u := *user
		stats := store.CarryQueryStats(context.Background(), ctx)
		settled := perftrace.BeginBackgroundWork(ctx)
		if !p.enqueue(job{
			id:       fmt.Sprintf("resume:%d:%d:%d:%s", u.ID, key, offset/(25*time.Second), state),
			kind:     "resume",
			titleKey: key,
			ttl:      25 * time.Second,
			run: func(ctx context.Context) error {
				return p.warmResume(store.CarryQueryStats(ctx, stats), u.ID, key, offset, duration)
			},
			settled: settled,
		}) {
			settled()
		}
	}
	// Post-play hook queue (#30): movies and finales pre-buffer their
	// #1 pick near the end. Runs before the episode-only path below.
	if state != "stopped" {
		p.onTimelinePostPlay(user, key, offset, duration)
	}
	if user == nil || !cfg.PrefetchNextEpisode || cfg.PrefetchBytes <= 0 || !nextEpisodeThreshold(cfg, key, offset, duration, state) {
		return
	}
	u := *user
	p.enqueue(job{
		id:       fmt.Sprintf("next:%d:%d", u.ID, key),
		kind:     "next_episode",
		titleKey: key,
		ttl:      p.opts.DoneTTL,
		run:      func(ctx context.Context) error { return p.nextEpisode(ctx, &u, key) },
	})
}

func nextEpisodeThreshold(cfg config.Cache, key core.RatingKey, position, duration time.Duration, state string) bool {
	if key.Kind() != core.KindEpisode || state != "playing" || duration <= 0 || position <= 0 {
		return false
	}
	at := cfg.NextEpisodeAt
	if at <= 0 || at >= 1 {
		at = 0.8
	}
	return float64(position)/float64(duration) >= at
}

// WarmNow handles the owner’s explicit request to warm resume points.
func (p *Prefetcher) WarmNow() {
	select {
	case p.warmC <- struct{}{}:
	default:
	}
}

// enqueue adds a job unless the same work is queued, running, recently done
// or recently failed. It never blocks; a full queue drops the job.
func (p *Prefetcher) enqueue(j job) bool {
	now := p.now()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return false
	}
	if e := p.seen[j.id]; e != nil {
		switch {
		case e.state == stateQueued || e.state == stateRunning:
			p.mu.Unlock()
			return false
		case e.state == stateDone && now.Sub(e.at) < e.ttl:
			p.mu.Unlock()
			return false
		case e.state == stateFailed && now.Sub(e.at) < p.opts.RetryAfter:
			p.mu.Unlock()
			return false
		}
	}
	select {
	case p.jobs <- j:
		if j.postplay == nil {
			p.seen[j.id] = &entry{state: stateQueued, at: now, ttl: j.ttl}
		}
		p.pending++
		p.mu.Unlock()
		return true
	default:
		p.stats.Dropped++
		p.mu.Unlock()
		p.log.Debug("prefetch queue full; dropping", "job", j.id)
		return false
	}
}

func (p *Prefetcher) worker() {
	defer p.wg.Done()
	for {
		select {
		case <-p.ctx.Done():
			return
		case j := <-p.jobs:
			p.runJob(j)
		}
	}
}

func (p *Prefetcher) jobEnabled(kind string) bool {
	if kind == nextResolveJobKind {
		return true
	}
	cfg := p.config()
	if kind == resumeLinkJobKind {
		return !cfg.DisableSpeculation
	}
	if cfg.DisableSpeculation || cfg.Mode == "off" {
		return false
	}
	switch kind {
	case "next_episode":
		return cfg.PrefetchNextEpisode && cfg.PrefetchBytes > 0
	case "resume", "keep_warm":
		return cfg.KeepInProgressWarm
	case "postplay", "postplay_probe":
		return cfg.SpeculativeWarming != "off" && p.postplayEnabled()
	default:
		return true
	}
}

func (p *Prefetcher) runJob(j job) {
	if j.settled != nil {
		defer j.settled()
	}
	p.mu.Lock()
	p.running++
	if e := p.seen[j.id]; e != nil {
		e.state = stateRunning
	}
	p.mu.Unlock()

	outcome := &jobOutcome{job: j}
	if j.titleKey != 0 {
		outcome.titleKey = j.titleKey.String()
	}
	parent := p.ctx
	if j.postplay != nil {
		parent = j.postplay.ctx
	}
	ctx, cancel := context.WithTimeout(parent, p.opts.JobTimeout)
	var err error
	// Session jobs settle their reservation even if canceled or disabled while queued.
	if j.postplay != nil || (p.jobEnabled(j.kind) && ctx.Err() == nil) {
		err = j.run(context.WithValue(core.WithUnattendedSearch(ctx), jobOutcomeKey{}, outcome))
	}
	cancel()
	if err != nil {
		outcome.read.Err = err
	} else if j.kind == resumeLinkJobKind || j.kind == nextResolveJobKind {
		// Local warm-up jobs report progress in logs, not bytes; retain
		// their job TTL suppression like the original job runner.
		outcome.suppress = true
	}

	p.mu.Lock()
	p.running--
	p.pending--
	if outcome.dispatched != nil {
		p.warming++
	} else {
		p.finishLocked(outcome)
	}
	p.idle.Broadcast()
	p.mu.Unlock()

	p.publishOutcome(outcome)
	if dispatched := outcome.dispatched; dispatched != nil {
		close(dispatched)
	}
}

func (p *Prefetcher) finishLocked(outcome *jobOutcome) {
	j := outcome.job

	delete(p.active, outcome)
	if j.postplay != nil {
		if outcome.read.Err != nil {
			p.stats.Failed++
		} else if outcome.read.BytesRead > 0 {
			p.stats.Completed++
		}
		return
	}
	switch {
	case outcome.read.Err != nil:
		p.seen[j.id] = &entry{state: stateFailed, at: p.now()}
		p.stats.Failed++
	case outcome.read.BytesRead > 0:
		p.seen[j.id] = &entry{state: stateDone, at: p.now(), ttl: j.ttl}
		p.stats.Completed++
	case outcome.retryAfter > 0 && j.ttl > 0:
		p.seen[j.id] = &entry{state: stateDone, at: p.now(), ttl: outcome.retryAfter}
	case outcome.suppress && j.ttl > 0:
		p.seen[j.id] = &entry{state: stateDone, at: p.now(), ttl: j.ttl}
	default:
		delete(p.seen, j.id)
	}
}

func (p *Prefetcher) publishOutcome(outcome *jobOutcome) {
	j := outcome.job
	bus := p.deps.Events
	corr := events.WithCorrelation(events.Correlation{TitleID: outcome.titleKey})
	switch {
	case outcome.scheduled:
		if bus != nil {
			_ = bus.PublishTyped(events.EventCachePrefetchScheduled, events.CachePrefetchScheduledPayload{
				TitleKey: outcome.titleKey, TitleName: outcome.titleName, Kind: j.kind,
			}, corr)
		}
	case outcome.read.Err != nil && p.ctx.Err() == nil:
		p.log.Warn("prefetch job failed", "job", j.id, "err", outcome.read.Err)
		if bus != nil && j.kind != "postplay_probe" {
			_ = bus.PublishTyped(events.EventCachePrefetchFailed, events.CachePrefetchFailedPayload{
				TitleKey: outcome.titleKey, TitleName: outcome.titleName, Kind: j.kind, Error: outcome.read.Err.Error(),
			}, corr)
		}
	case outcome.read.Err == nil && outcome.read.BytesRead > 0:
		if bus != nil {
			_ = bus.PublishTyped(events.EventCachePrefetchCompleted, events.CachePrefetchCompletedPayload{
				TitleKey: outcome.titleKey, TitleName: outcome.titleName, Kind: j.kind,
				BytesWarmed: outcome.read.BytesRead, DurationMS: outcome.read.Elapsed.Milliseconds(),
			}, corr)
		}
	}
}

func (p *Prefetcher) scheduleWarm(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps, opts core.PrewarmOptions) core.PrewarmAdmission {
	out := outcomeFromContext(ctx)
	reporter, reports := p.deps.Prewarmer.(core.ReportingPrewarmer)
	if out == nil || !reports {
		scheduled := p.deps.Prewarmer.Prewarm(ctx, user, key, caps, opts)
		if out != nil {
			out.scheduled = scheduled
			out.retryAfter = recheckInterval
		}
		if scheduled {
			return core.PrewarmScheduled
		}
		return core.PrewarmDeferred
	}

	dispatched := make(chan struct{})
	admission := reporter.PrewarmWithOutcome(ctx, user, key, caps, opts, func(result core.PrefetchResult) {
		// The queue worker publishes admission before this read can settle.
		<-dispatched
		out.scheduled = false
		out.read = result
		if errors.Is(out.read.Err, context.Canceled) || errors.Is(out.read.Err, core.ErrNotAvailable) {
			out.read = core.PrefetchResult{}
		}
		out.retryAfter = recheckInterval
		p.mu.Lock()
		p.warming--
		p.finishLocked(out)
		p.mu.Unlock()
		p.publishOutcome(out)
	})
	switch admission {
	case core.PrewarmScheduled:
		out.scheduled = true
		out.dispatched = dispatched
	case core.PrewarmReady:
		out.suppress = true
	case core.PrewarmDeferred:
		out.retryAfter = recheckInterval
	}
	return admission
}

func (p *Prefetcher) readWarm(ctx context.Context, read func(context.Context) error) error {
	out := outcomeFromContext(ctx)
	if out == nil {
		return read(ctx)
	}
	out.read = core.MeasurePrefetch(ctx, read)
	if out.read.Err == nil && out.read.BytesRead == 0 && !out.suppress {
		out.retryAfter = recheckInterval
	}
	return out.read.Err
}

// nextEpisode resolves the episode after key for the user's client and
// pulls its opening bytes.
func (p *Prefetcher) nextEpisode(ctx context.Context, user *core.User, key core.RatingKey) error {
	next, err := p.deps.Catalog.NextEpisode(ctx, key)
	if errors.Is(err, core.ErrNotFound) {
		if out := outcomeFromContext(ctx); out != nil {
			out.suppress = true // season or series finale
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("next episode of %s: %w", key, err)
	}
	if next == nil || (!next.Released.IsZero() && next.Released.After(p.now())) {
		if out := outcomeFromContext(ctx); out != nil {
			out.retryAfter = recheckInterval
			if next != nil {
				out.retryAfter = max(time.Nanosecond, next.Released.Sub(p.now()))
			}
		}
		return nil
	}
	if p.deps.Allowed != nil && !p.deps.Allowed(ctx, user, next) {
		if out := outcomeFromContext(ctx); out != nil {
			out.suppress = true
		}
		return nil
	}
	p.setCurrent(ctx, next.Key, episodeLabel(next), core.CacheCauseNextEpisode)
	var caps core.ClientCaps
	var hasDevice bool
	if p.deps.Hints != nil {
		caps, _, hasDevice = p.deps.Hints.ClientCaps(user.ID, key)
	}
	caps.NoDeviceFit = !hasDevice
	length := p.config().PrefetchBytes
	log := p.log.With("user", user.ID, "episode", next.Key)
	// Reuse the same opened-source/probe preparation as detail and post-play
	// warming. Merely remembering an NZB still leaves container probing on
	// the critical path when the player advances to this episode.
	if p.deps.Prewarmer != nil {
		ctx = core.WithNextEpisodeAllowance(core.WithNextEpisodePreparation(ctx, key, nil), p.allowance(next.Key))
		p.scheduleWarm(ctx, user, next.Key, caps, core.PrewarmOptions{
			Reason: core.PrewarmNextEpisode, PrefetchBytes: length, DuringPlayback: true,
		})
		return nil
	}

	if p.deps.Hints != nil {
		rp, err := p.deps.Hints.ResumeFor(ctx, user, next.Key, caps)
		if err != nil {
			log.Debug("resume lookup failed", "err", err)
		}
		if rp != nil {
			log.Debug("warming stored release of next episode", "release", rp.Release.Name)
			p.noteCause(rp.ReleaseID(), core.CacheCauseNextEpisode, episodeLabel(next))
			warmed := clampLen(0, length, rp.Size)
			return p.readWarm(ctx, func(ctx context.Context) error {
				err := p.deps.Engine.Prefetch(ctx, rp.ReleaseID(), rp.NZB, 0, warmed)
				if err != nil {
					return p.replaceWarmSource(ctx, user.ID, next.Key, rp.Release, 0, next.Runtime, err)
				}
				return nil
			})
		}
	}

	// Nobody waits on a prefetch: fallback queries go one at a time.
	res, err := p.deps.Resolver.Resolve(core.WithIndexerPurpose(core.WithSpeculativeGrabs(core.WithUnattendedSearch(ctx)), core.IndexerPurposeWarmup), core.ResolveRequest{Title: next, Client: caps, User: user})
	if errors.Is(err, core.ErrNotAvailable) {
		log.Debug("next episode not available")
		if out := outcomeFromContext(ctx); out != nil {
			out.retryAfter = recheckInterval
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("resolve %s: %w", next.Key, err)
	}
	if p.deps.Hints != nil {
		if err := p.deps.Hints.Remember(ctx, user, next.Key, caps, res); err != nil {
			log.Warn("remember next episode release failed", "err", err)
		}
	}
	log.Info("prefetching next episode", "release", res.Release.Name, "bytes", length)
	p.noteCause(res.Release.ID, core.CacheCauseNextEpisode, episodeLabel(next))
	warmed := clampLen(0, length, res.Release.Size)
	return p.readWarm(ctx, func(ctx context.Context) error {
		err := p.deps.Engine.Prefetch(ctx, res.Release.ID, res.NZB, 0, warmed)
		if err != nil {
			return p.replaceWarmSource(ctx, user.ID, next.Key, res.Release, 0, next.Runtime, err)
		}
		return nil
	})
}

type nextAllowance struct {
	*core.NextEpisodeAllowance
	at time.Time
}

// allowance is what preparing episode next may cost at the indexers. It is
// kept for DoneTTL, however often the episode is attempted and from whichever
// device.
func (p *Prefetcher) allowance(next core.RatingKey) *core.NextEpisodeAllowance {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.allowances[next]
	if !ok || p.now().Sub(a.at) >= p.opts.DoneTTL {
		a = nextAllowance{&core.NextEpisodeAllowance{}, p.now()}
		p.allowances[next] = a
	}
	return a.NextEpisodeAllowance
}

// clampLen keeps [off, off+length) inside a file of size bytes (when known).
func clampLen(off, length, size int64) int64 {
	if size > 0 && off+length > size {
		length = size - off
	}
	if length < 0 {
		return 0
	}
	return length
}

func (p *Prefetcher) warmLoop() {
	defer p.wg.Done()
	deadline := schedule.New(p.opts.Now(), p.opts.WarmInterval)
	t := time.NewTimer(min(p.opts.WarmInterval, schedule.MaxWait))
	defer t.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-t.C:
			if left := deadline.Remaining(p.opts.Now()); left > 0 {
				t.Reset(min(left, schedule.MaxWait))
				continue
			}
			p.prune()
			deadline = schedule.New(p.opts.Now(), p.opts.WarmInterval)
			t.Reset(min(p.opts.WarmInterval, schedule.MaxWait))
			continue
		case <-p.warmC:
		}
		if p.ctx.Err() != nil {
			return
		}

		ctx, cancel := context.WithTimeout(p.ctx, time.Minute)
		if err := p.warmPass(ctx); err != nil && p.ctx.Err() == nil {
			p.log.Warn("keep-warm pass failed", "err", err)
		}
		cancel()
	}
}

// warmPass queues a prefetch around the resume point of every in-progress
// title of every user that has a stored release and no live session.
func (p *Prefetcher) warmPass(ctx context.Context) error {
	cfg := p.config()
	if cfg.DisableSpeculation || cfg.Mode == "off" || !cfg.KeepInProgressWarm || p.deps.State == nil || p.deps.Auth == nil || p.deps.Hints == nil {
		return nil
	}
	users, err := p.deps.Auth.Users(ctx)
	if err != nil {
		return fmt.Errorf("users: %w", err)
	}
	for _, u := range users {
		list, err := p.deps.State.InProgress(ctx, u.ID, p.opts.InProgressLimit)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			p.log.Warn("in-progress lookup failed", "user", u.ID, "err", err)
			continue
		}
		// State sorts by last viewing. An older viewing can have a recent update.
		cutoff := p.now().Add(-7 * 24 * time.Hour)
		for _, st := range list {
			if st.ViewOffset <= 0 || maxTime(st.LastViewedAt, st.UpdatedAt).Before(cutoff) {
				continue
			}
			if k := st.Key.Kind(); k != core.KindMovie && k != core.KindEpisode {
				continue
			}
			if _, live, _ := p.deps.Hints.ClientCaps(u.ID, st.Key); live {
				continue // the stream engine's read-ahead has it
			}
			st := st
			userID := u.ID
			p.enqueue(job{
				id:       fmt.Sprintf("warm:%d:%d:%d", userID, st.Key, st.ViewOffset/(25*time.Second)),
				kind:     "keep_warm",
				titleKey: st.Key,
				ttl:      p.opts.WarmInterval / 2,
				run:      func(ctx context.Context) error { return p.warmResume(ctx, userID, st.Key, st.ViewOffset, st.Duration) },
			})
		}
	}
	return nil
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// warmResume only resolves after a stored source proves permanently broken.
// An unstarted title or missing source never spends an indexer request.
func (p *Prefetcher) warmResume(ctx context.Context, userID int64, key core.RatingKey, offset, duration time.Duration) error {
	ctx = core.WithUnattendedMedia(ctx)
	if out := outcomeFromContext(ctx); out != nil {
		out.suppress = true // Retain the normal resume throttle even when no read is needed.
	}
	// A queued job may outlive its timeline state. Playback already owns
	// read-ahead for this title; resume warming must not fetch beside it.
	caps, live, hasDevice := p.deps.Hints.ClientCaps(userID, key)
	if live {
		return nil
	}
	caps.NoDeviceFit = !hasDevice
	rp, err := p.deps.Hints.ResumePoint(ctx, userID, key)
	if err != nil || rp == nil || rp.Size <= 0 || len(rp.NZB) == 0 {
		return err
	}
	// For Auto resumes, skip warming when an eligible preference names a
	// different release, or when the remembered release is the ineligible
	// preference. A remembered non-Auto version slot resumes on its own
	// release, so the preference does not apply.
	if pins, ok := p.deps.Resolver.(interface {
		PreferredRelease(core.ResolveRequest) (string, bool)
	}); ok && !core.IsExplicitVersionSlotSelector(rp.VersionSelector) {
		if id, eligible := pins.PreferredRelease(core.ResolveRequest{Title: &core.Title{Key: key}, User: &core.User{ID: userID}, Client: caps}); id != "" && eligible != (id == rp.Release.ID) {
			return nil
		}
	}
	if rp.Duration > 0 {
		duration = rp.Duration
	}
	if duration <= 0 {
		return nil
	}
	tm := playback.TimeMap{Size: rp.Size, Duration: duration, Points: resumeIndexPoints(rp.Keyframes)}
	// An indexed resume starts at its actual preceding cue, with no extra
	// slack. Without an index, WarmBehind already supplies bounded slack;
	// applying the startup warm estimate too would pad the same range twice.
	start := tm.KeyframeOffsetAt(offset)
	if len(tm.Points) == 0 {
		start = max(int64(0), start-min(p.opts.WarmBehind, int64(4<<20)))
	}
	end := tm.OffsetAt(min(duration, offset+25*time.Second))
	capBytes := int64(256 << 20)
	if budget := p.config().BudgetBytes; budget > 0 {
		capBytes = min(capBytes, budget/10)
	}
	length := clampLen(start, min(max(int64(0), end-start), capBytes), rp.Size)
	if length <= 0 {
		return nil
	}
	p.setCurrent(ctx, key, rp.Release.Name, core.CacheCauseResumeWarm)
	p.noteCause(rp.ReleaseID(), core.CacheCauseResumeWarm, rp.Release.Name)
	return p.readWarm(core.WithReadOrigin(ctx, "prefetch.resume", "in-progress title"), func(ctx context.Context) error {
		err := p.deps.Engine.Prefetch(ctx, rp.ReleaseID(), rp.NZB, start, length)
		if err != nil {
			return p.replaceWarmSource(ctx, userID, key, rp.Release, offset, duration, err)
		}
		return nil
	})
}

func WarmWindowFor(viewOffset time.Duration, tm playback.TimeMap, behind, ahead int64) (start, length int64) {
	off := tm.OffsetAt(viewOffset)
	start = off - behind
	if start < 0 {
		start = 0
	}
	return start, clampLen(start, off-start+ahead, tm.Size)
}

func resumeIndexPoints(points []core.KeyframePoint) []playback.IndexPoint {
	if len(points) == 0 {
		return nil
	}
	out := make([]playback.IndexPoint, len(points))
	for i, p := range points {
		out[i] = playback.IndexPoint{Offset: p.Offset, Time: p.Time}
	}
	return out
}

// prune forgets dedupe entries that no longer suppress anything.
func (p *Prefetcher) prune() {
	now := p.now()
	keep := p.opts.DoneTTL
	if p.opts.RetryAfter > keep {
		keep = p.opts.RetryAfter
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, e := range p.seen {
		if (e.state == stateDone || e.state == stateFailed) && now.Sub(e.at) > max(keep, e.ttl) {
			delete(p.seen, id)
		}
	}
	for key, a := range p.allowances {
		if now.Sub(a.at) >= p.opts.DoneTTL {
			delete(p.allowances, key)
		}
	}
}

var _ Hints = (*playback.Manager)(nil)

func (p *Prefetcher) replaceWarmSource(ctx context.Context, userID int64, key core.RatingKey, old core.Release, offset, duration time.Duration, failure error) error {
	if !(errors.Is(failure, core.ErrArticleMissing) || errors.Is(failure, core.ErrArticleCorrupt) || errors.Is(failure, core.ErrReleaseRejected)) || ctx.Err() != nil {
		return failure
	}
	replacer, ok := p.deps.Hints.(interface {
		ReplaceWarmSource(context.Context, *core.User, core.RatingKey, core.ClientCaps, core.Release, time.Duration, time.Duration, error) error
	})
	if !ok || p.deps.Auth == nil {
		return failure
	}
	users, err := p.deps.Auth.Users(ctx)
	if err != nil {
		return err
	}
	for _, user := range users {
		if user.ID == userID {
			caps, _, hasDevice := p.deps.Hints.ClientCaps(userID, key)
			caps.NoDeviceFit = !hasDevice
			return replacer.ReplaceWarmSource(ctx, &user, key, caps, old, offset, duration, failure)
		}
	}
	return failure
}
