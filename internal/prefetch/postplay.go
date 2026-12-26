package prefetch

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/markers"
)

// Post-play pre-buffering (roadmap item #30): when a movie or a
// season/series finale enters its last minutes, the personalized hook
// queue is computed once and its first playable pick is warmed through
// core.Prewarmer when the playback manager offers it, otherwise by
// resolving and pulling the opening bytes like next-episode prefetch,
// so the 10-second post-play countdown launches instantly. Ordinary
// episodes keep the existing next-episode path (Up Next), and the two
// can warm different titles at a season boundary; continuation retains its
// own preparation budget so a recommendation cannot suppress the next episode.
//
// The trigger point is the earlier of duration−3m and the credits marker
// start (the first non-final credits marker when stingers split the
// credits, else the final one), probed once per session when playback
// first comes within postplayProbeWindow of the end.

// MarkerSource is the markers service API (internal/markers.Service
// satisfies it, as does plex.MarkerProvider).
type MarkerSource interface {
	Markers(ctx context.Context, key core.RatingKey, info core.MediaInfo) ([]markers.Marker, error)
}

const (
	// postplayProbeWindow: start caring this far from the end (credits
	// with stingers can begin well before the last 3 minutes).
	postplayProbeWindow = 12 * time.Minute
	// postplayTail is the default trigger: the last 3 minutes.
	postplayTail = 3 * time.Minute
	// postplaySessionTTL bounds stale per-session state.
	postplaySessionTTL  = 6 * time.Hour
	postplayMaxSessions = 256
)

type ppPhase uint8

const (
	ppNeedsProbe ppPhase = iota
	ppProbing
	ppReady
	ppWarming
	ppFinished
)

const (
	postplayRetryMin = 5 * time.Second
	postplayRetryMax = time.Minute
)

var (
	errPostPlayDeferred = errors.New("post-play no longer eligible")
	errPostPlayBudget   = errors.New("post-play prewarm budget unavailable")
)

// ppSession is one viewer's playback generation of one title. Timeline,
// retry, and phase fields are guarded by Prefetcher.ppMu.
type ppSession struct {
	id         string
	generation uint64
	ctx        context.Context
	cancel     context.CancelFunc
	user       core.User
	key        core.RatingKey

	at       time.Time
	offset   time.Duration
	duration time.Duration
	phase    ppPhase
	credits  time.Duration // negative when there is no credits marker
	retryAt  time.Time
	backoff  time.Duration
}

func (s *ppSession) atTrigger() bool {
	trigger := max(0, s.duration-postplayTail)
	if s.credits >= 0 {
		trigger = min(trigger, s.credits)
	}
	return s.offset > 0 && s.offset >= trigger
}

func (p *Prefetcher) postplayEnabled() bool {
	if p.deps.PostPlay == nil {
		return false
	}
	cfg := p.config()
	return !cfg.DisableSpeculation && cfg.Mode != "off" && cfg.SpeculativeWarming != "off" &&
		(p.deps.PostPlayEnabled == nil || p.deps.PostPlayEnabled())
}

// onTimelinePostPlay is the timeline half of the hook: cheap checks only,
// all real work goes through the job queue. It never blocks.
func (p *Prefetcher) onTimelinePostPlay(user *core.User, key core.RatingKey, offset, duration time.Duration) {
	if user == nil || duration <= 0 || offset < 0 || !p.postplayEnabled() {
		return
	}
	if k := key.Kind(); k != core.KindMovie && k != core.KindEpisode {
		return
	}
	id := fmt.Sprintf("%d:%d", user.ID, key)
	p.ppMu.Lock()
	defer p.ppMu.Unlock()
	now := p.now()
	s := p.postPlaySessionLocked(id, now)
	if s == nil {
		if offset == 0 || duration-offset > postplayProbeWindow {
			return
		}
		if len(p.ppSessions) >= postplayMaxSessions {
			p.prunePostPlayLocked(now)
		}
		p.ppGeneration++
		ctx, cancel := context.WithCancel(p.ctx)
		s = &ppSession{id: id, generation: p.ppGeneration, ctx: ctx, cancel: cancel, user: *user, key: key, credits: -1}
		p.ppSessions[id] = s
	}
	s.at, s.offset, s.duration = now, offset, duration
	p.queuePostPlayLocked(s, now)
}

// queuePostPlayLocked owns admission and deduplication for a generation.
// A rejected enqueue leaves the session eligible on its next timeline update.
func (p *Prefetcher) queuePostPlayLocked(s *ppSession, now time.Time) {
	if now.Before(s.retryAt) {
		return
	}
	var kind string
	var phase ppPhase
	switch {
	case s.phase == ppNeedsProbe && s.offset > 0 && s.duration-s.offset <= postplayProbeWindow:
		kind, phase = "postplay_probe", ppProbing
	case s.phase == ppReady && s.atTrigger():
		kind, phase = "postplay", ppWarming
	default:
		return
	}
	if p.enqueue(job{
		id:       fmt.Sprintf("%s:%d", kind, s.generation),
		kind:     kind,
		postplay: s,
		titleKey: s.key,
		run:      func(ctx context.Context) error { return p.runPostPlay(ctx, s, phase) },
	}) {
		s.phase = phase
	}
}

func (p *Prefetcher) runPostPlay(ctx context.Context, s *ppSession, phase ppPhase) error {
	next := ppReady
	var err error
	var credits time.Duration
	if phase == ppProbing {
		next = ppNeedsProbe
		var eligible bool
		eligible, credits, err = p.probePostPlay(ctx, s)
		if err == nil {
			next = ppFinished
			if eligible {
				next = ppReady
			}
		}
	} else {
		err = p.firePostPlay(ctx, s)
		if err == nil {
			next = ppFinished
		}
	}
	enabled := p.postplayEnabled()
	p.ppMu.Lock()
	defer p.ppMu.Unlock()
	now := p.now()
	if p.postPlaySessionLocked(s.id, now) != s {
		suppressPostPlayCompletion(ctx)
		return nil
	}
	s.phase = next
	switch err {
	case nil:
		s.retryAt, s.backoff = time.Time{}, 0
		if phase == ppProbing && next == ppReady {
			s.credits = credits
			if enabled {
				p.queuePostPlayLocked(s, now)
			}
		}
	case errPostPlayDeferred:
		suppressPostPlayCompletion(ctx)
		return nil
	default:
		// Retries need a fresh qualifying ping. Cap the delay so a short
		// budget refusal can recover before the current title ends.
		s.backoff = min(postplayRetryMax, max(postplayRetryMin, 2*s.backoff))
		s.retryAt = now.Add(s.backoff)
		if err == errPostPlayBudget {
			suppressPostPlayCompletion(ctx)
			return nil
		}
	}
	return err
}

func suppressPostPlayCompletion(ctx context.Context) {
	if out := outcomeFromContext(ctx); out != nil {
		out.titleName = ""
		out.read = core.PrefetchResult{}
	}
}

func (p *Prefetcher) dropPostPlaySession(userID int64, key core.RatingKey) {
	p.ppMu.Lock()
	p.invalidatePostPlayLocked(fmt.Sprintf("%d:%d", userID, key))
	p.ppMu.Unlock()
}

// invalidatePostPlayLocked retires this generation and cancels work already
// running for it. Queued work checks the generation when a worker picks it up.
func (p *Prefetcher) invalidatePostPlayLocked(id string) {
	if s := p.ppSessions[id]; s != nil {
		delete(p.ppSessions, id)
		s.cancel()
	}
}

func (p *Prefetcher) postPlaySessionLocked(id string, now time.Time) *ppSession {
	s := p.ppSessions[id]
	if s != nil && now.Sub(s.at) >= postplaySessionTTL {
		p.invalidatePostPlayLocked(id)
		return nil
	}
	return s
}

func (p *Prefetcher) postPlayDuration(ctx context.Context, s *ppSession, requireTrigger bool) time.Duration {
	if ctx.Err() != nil || !p.postplayEnabled() {
		return 0
	}
	p.ppMu.Lock()
	defer p.ppMu.Unlock()
	if p.postPlaySessionLocked(s.id, p.now()) != s || (requireTrigger && !s.atTrigger()) {
		return 0
	}
	return s.duration
}

func (p *Prefetcher) prunePostPlayLocked(now time.Time) {
	for id := range p.ppSessions {
		p.postPlaySessionLocked(id, now)
	}
	// Still full (sessions that never sent "stopped" within the TTL):
	// forget the least recently updated so the map stays bounded.
	for len(p.ppSessions) >= postplayMaxSessions {
		var oldest string
		var at time.Time
		for id, s := range p.ppSessions {
			if oldest == "" || s.at.Before(at) {
				oldest, at = id, s.at
			}
		}
		p.invalidatePostPlayLocked(oldest)
	}
}

// probePostPlay determines eligibility and captures the credits offset.
// The tail trigger is always calculated from the latest timeline duration.
func (p *Prefetcher) probePostPlay(ctx context.Context, s *ppSession) (bool, time.Duration, error) {
	duration := p.postPlayDuration(ctx, s, false)
	if duration == 0 {
		return false, -1, errPostPlayDeferred
	}
	if s.key.Kind() == core.KindEpisode {
		finale, err := p.isFinale(ctx, s.key)
		if err != nil || !finale {
			return false, -1, err
		}
	}
	credits, ok := p.creditsStart(ctx, s.key, duration)
	if err := ctx.Err(); err != nil {
		return false, -1, err
	}
	if !ok {
		credits = -1
	}
	return true, credits, nil
}

// isFinale reports whether an episode ends its season or series: no next
// episode at all, or the next one opens a new season.
func (p *Prefetcher) isFinale(ctx context.Context, key core.RatingKey) (bool, error) {
	next, err := p.deps.Catalog.NextEpisode(ctx, key)
	if errors.Is(err, core.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("next episode of %s: %w", key, err)
	}
	if next == nil {
		return true, nil
	}
	return next.Key.Season() != key.Season(), nil
}

// creditsStart is where pre-buffering should begin according to the
// markers service: the first non-final credits marker when stingers
// split the credits into several ranges, else the (final) credits start.
// Shared with tests as a pure function over marker lists.
func (p *Prefetcher) creditsStart(ctx context.Context, key core.RatingKey, duration time.Duration) (time.Duration, bool) {
	if p.deps.Markers == nil || duration <= 0 {
		return 0, false
	}
	ms, err := p.deps.Markers.Markers(ctx, key, core.MediaInfo{Duration: duration})
	if err != nil {
		p.log.Debug("postplay: markers lookup failed", "key", key, "err", err)
		return 0, false
	}
	return creditsTrigger(ms, duration)
}

// creditsTrigger picks the trigger offset from a marker list.
func creditsTrigger(ms []markers.Marker, duration time.Duration) (time.Duration, bool) {
	var firstNonFinal, final int64 = -1, -1
	for _, m := range ms {
		if m.Type != "credits" || m.StartMS < 0 || m.StartMS >= duration.Milliseconds() {
			continue
		}
		if m.Final {
			if final < 0 || m.StartMS < final {
				final = m.StartMS
			}
		} else if firstNonFinal < 0 || m.StartMS < firstNonFinal {
			firstNonFinal = m.StartMS
		}
	}
	switch {
	case firstNonFinal >= 0:
		return time.Duration(firstNonFinal) * time.Millisecond, true
	case final >= 0:
		return time.Duration(final) * time.Millisecond, true
	}
	return 0, false
}

// firePostPlay computes the hook queue (cached by the engine, so the
// endpoint serves the same #1) and warms its first playable pick.
func (p *Prefetcher) firePostPlay(ctx context.Context, s *ppSession) error {
	viewer, key := s.user, s.key
	user := &viewer
	var caps core.ClientCaps
	var hasDevice bool
	if p.deps.Hints != nil {
		caps, _, hasDevice = p.deps.Hints.ClientCaps(user.ID, key)
	}
	caps.NoDeviceFit = !hasDevice
	now := p.now()
	hc := core.NewHubContext(now, caps.Product, caps.Platform, caps.Device)
	if p.postPlayDuration(ctx, s, true) == 0 {
		return errPostPlayDeferred
	}
	load := p.deps.PostPlay.PostPlay
	if builder, ok := p.deps.PostPlay.(interface {
		BuildPostPlay(context.Context, *core.User, core.RatingKey, core.HubContext, int) ([]core.PostPlayPick, error)
	}); ok {
		load = builder.BuildPostPlay
	}
	picks, err := load(ctx, user, key, hc, 12)
	if err != nil {
		return fmt.Errorf("postplay picks for %s: %w", key, err)
	}
	for i := range picks {
		pick := &picks[i]
		playable, err := p.playablePick(ctx, user, &pick.Title)
		if err != nil {
			return err
		}
		if playable != nil {
			if p.postPlayDuration(ctx, s, true) == 0 {
				return errPostPlayDeferred
			}
			return p.warmPostPlayPick(ctx, s, user, key, caps, playable, pick.Reason)
		}
	}
	return nil
}

func (p *Prefetcher) warmPostPlayPick(ctx context.Context, s *ppSession, user *core.User, key core.RatingKey, caps core.ClientCaps, playable *core.Title, reason string) error {
	p.setCurrent(ctx, playable.Key, episodeLabel(playable), core.CacheCausePostPlay)
	log := p.log.With("user", user.ID, "after", key, "pick", playable.Key, "reason", reason)
	if p.deps.Prewarmer != nil {
		admission := p.scheduleWarm(ctx, user, playable.Key, caps, core.PrewarmOptions{
			Reason: core.PrewarmPostPlay, PrefetchBytes: p.opts.PostPlayBytes, DuringPlayback: true,
		})
		if admission == core.PrewarmDeferred {
			return errPostPlayBudget
		}
		return nil
	}
	// Fallback while no Prewarmer is wired: resolve + pull opening bytes,
	// exactly like next-episode prefetch.
	length := p.opts.PostPlayBytes
	if p.deps.Hints != nil {
		if rp, err := p.deps.Hints.ResumeFor(ctx, user, playable.Key, caps); err == nil && rp != nil {
			if p.postPlayDuration(ctx, s, true) == 0 {
				return errPostPlayDeferred
			}
			log.Info("pre-buffering post-play pick (stored release)")
			p.noteCause(rp.ReleaseID(), core.CacheCausePostPlay, episodeLabel(playable))
			warmed := clampLen(0, length, rp.Size)
			return p.readWarm(ctx, func(ctx context.Context) error {
				return p.deps.Engine.Prefetch(ctx, rp.ReleaseID(), rp.NZB, 0, warmed)
			})
		}
	}
	if p.postPlayDuration(ctx, s, true) == 0 {
		return errPostPlayDeferred
	}
	// Nobody waits on a post-play pre-buffer: fallback queries go one at a time.
	res, err := p.deps.Resolver.Resolve(core.WithIndexerPurpose(core.WithUnattendedSearch(ctx), core.IndexerPurposeWarmup), core.ResolveRequest{Title: playable, Client: caps, User: user})
	if errors.Is(err, core.ErrNotAvailable) {
		log.Debug("post-play pick not available")
		return nil
	}
	if err != nil {
		return fmt.Errorf("resolve post-play pick %s: %w", playable.Key, err)
	}
	if p.postPlayDuration(ctx, s, true) == 0 {
		return errPostPlayDeferred
	}
	if p.deps.Hints != nil {
		if err := p.deps.Hints.Remember(ctx, user, playable.Key, caps, res); err != nil {
			log.Warn("remember post-play release failed", "err", err)
		}
	}
	if p.postPlayDuration(ctx, s, true) == 0 {
		return errPostPlayDeferred
	}
	log.Info("pre-buffering post-play pick", "release", res.Release.Name, "bytes", length)
	p.noteCause(res.Release.ID, core.CacheCausePostPlay, episodeLabel(playable))
	warmed := clampLen(0, length, res.Release.Size)
	return p.readWarm(ctx, func(ctx context.Context) error {
		return p.deps.Engine.Prefetch(ctx, res.Release.ID, res.NZB, 0, warmed)
	})
}

// playablePick turns a pick into the title Play would start: a movie
// itself, or a show's most recent resume or first unwatched episode.
func (p *Prefetcher) playablePick(ctx context.Context, user *core.User, t *core.Title) (*core.Title, error) {
	switch t.Type {
	case core.TypeMovie, core.TypeEpisode:
		return t, nil
	case core.TypeShow:
		if p.deps.State == nil {
			return nil, nil
		}
		eps, err := p.deps.Catalog.Grandchildren(ctx, t.Key)
		if err != nil {
			return nil, fmt.Errorf("episodes of %s: %w", t.Key, err)
		}
		var eligible []*core.Title
		var keys []core.RatingKey
		now := p.now()
		for i := range eps {
			ep := &eps[i]
			if ep.Season > 0 && !ep.Released.After(now) {
				eligible = append(eligible, ep)
				keys = append(keys, ep.Key)
			}
		}
		if len(keys) == 0 {
			return nil, nil
		}
		statuses, err := p.deps.State.GetMany(ctx, user.ID, keys)
		if err != nil {
			return nil, fmt.Errorf("watch state for %s: %w", t.Key, err)
		}
		var resume, unwatched *core.Title
		var resumeState core.WatchStatus
		for _, ep := range eligible {
			ws := statuses[ep.Key]
			ws.Key = ep.Key
			if ws.MoreRecentResume(resumeState) {
				resume, resumeState = ep, ws
			}
			if unwatched == nil && !ws.ContinueFinished() {
				unwatched = ep
			}
		}
		if resume != nil {
			return resume, nil
		}
		return unwatched, nil
	}
	return nil, nil
}
