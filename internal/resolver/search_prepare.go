package resolver

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

type searchPreparationKey struct{}
type speculativeHealthKey struct{}

// Validate a bounded frontier while discovery is still arriving. Hard profile
// rules and explicit picks remain authoritative; a healthy eligible source can
// finish discovery without waiting for an unrelated slow indexer.
// All workers are cancelled and joined by the Resolve that owns them.
type searchPreparation struct {
	mu              sync.Mutex
	ctx             context.Context
	svc             *Service
	req             core.ResolveRequest
	search          core.SearchRequest
	profile         core.QualityProfile
	preferredID     string
	disabled        bool
	deferValidation bool
	autoSlot        bool
	checks          candidateChecks
	byID            map[string]*candidateCheck
	byIdentity      map[string]*candidateCheck
	identities      map[string]bool
	releases        map[string]core.Release
	all             []core.Release
	seen            map[string]bool
	ranked          []candidate
	first           time.Time
	ordered         time.Time
	closed          bool        // set by close; no check starts after it
	partial         atomic.Bool // set before returning an early Play start
	hedge           *time.Timer // pumps again when a held-back grab may start
	offerReady      func([]core.Release) bool
	offerCount      int
}

// earlyCheckLimit caps speculative checks per Play. Four run at once; a
// failed check frees its slot for the next arrived candidate, so a fast
// indexer's answer is worked through without waiting for slow ones.
const earlyCheckLimit = 32

func newSearchPreparation(ctx context.Context, s *Service, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, pin string, fixed ...bool) *searchPreparation {
	fixedChoice := len(fixed) > 0 && fixed[0]
	autoSlot := req.Prefer == core.KindAutoVersionID
	preferredID := req.Prefer
	explicitSlot := core.IsExplicitVersionSlotSelector(req.Prefer)
	if core.IsAutoVersionSelector(req.Prefer) {
		preferredID = ""
	} else if explicitSlot {
		// A displayed offer already identifies the intended release.
		preferredID = core.PlaybackVersionOffer(ctx, req.Prefer).ID
	}
	unboundSlot := explicitSlot && preferredID == ""
	slot, validSlot := parseVersionSlot(req.Prefer)
	progressiveSlot := unboundSlot && validSlot && playbackSearch(ctx)
	// The progressive search detaches from the caller's admission context.
	// Keep cache-only preparation on that context so it cannot search live.
	p := &searchPreparation{ctx: ctx, svc: s, req: req, search: search, profile: profile,
		preferredID:     preferredID,
		disabled:        core.CachedIndexerSearch(ctx) || fixedChoice || pin != "" || req.PreferredOnly || (unboundSlot && !progressiveSlot) || usesPluginRanking(profile),
		deferValidation: s.resolverCfg().OptimisticStart,
		autoSlot:        autoSlot,
		byID:            map[string]*candidateCheck{},
		byIdentity:      map[string]*candidateCheck{},
		identities:      map[string]bool{},
		releases:        map[string]core.Release{},
		seen:            map[string]bool{}}
	if progressiveSlot && !p.disabled {
		minHeight := slot.placeholderHeight(profile)
		p.offerReady = func(results []core.Release) bool {
			// A cold placeholder has no release ID yet. Let the normal
			// version picker fill that exact slot from the arrived rows,
			// at the displayed resolution. Admission still checks health.
			offers, err := s.versionSlotsWithResults(ctx, req, core.MaxVariants, true, results, true)
			return err == nil && slices.ContainsFunc(offers, func(v core.ReleaseVariant) bool {
				return v.ID == req.Prefer && v.Release.Info.Height >= minHeight &&
					(v.Availability == core.VersionInstant || v.Availability == core.VersionCached)
			})
		}
	}
	return p
}

func discoveryIdentity(rel core.Release) string {
	if rel.Protocol == core.ProtocolUsenet {
		if cid := rel.EffectiveContentID(); cid != "" {
			return "cid|" + cid
		}
	}
	return rel.Protocol + "|" + strings.ToLower(strings.TrimSpace(rel.Name)) + "|" + strconv.FormatInt(rel.Size, 10) + "|" + strings.ToLower(rel.InfoHash)
}

func (p *searchPreparation) arrived(batch []core.Release) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.disabled || p.ctx.Err() != nil {
		return
	}
	batch = expandReleaseFallbacks(batch)
	var added []core.Release
	reorder := false
	for _, r := range batch {
		if releaseparse.IsPlaceholderResult(r.Name) {
			continue
		}
		r = withTarget(r, p.search)
		if p.seen[r.ID] {
			if p.svc.knownCached(r) {
				reorder = true
			}
			continue
		}
		if len(p.all) >= 4000 {
			continue
		}
		p.seen[r.ID] = true
		if r.Info.Height == 0 && r.Info.Title == "" {
			r.Info = releaseparse.Parse(r.Name)
		}
		p.all = append(p.all, r)
		if p.preferredID == "" || r.ID == p.preferredID {
			added = append(added, r)
		}
	}
	if p.first.IsZero() {
		p.first = time.Now()
	}
	if p.offerReady != nil && reorder {
		p.offerCount = 0 // Cache discovery can make an already-seen offer ready.
	}
	if p.offerReady != nil || p.deferValidation {
		return
	}
	if len(added) > 0 {
		ranked, _, err := p.svc.rankCandidatesLocal(p.ctx, p.req, p.search, p.profile, added, nil, "", false)
		if err != nil {
			return
		}
		p.ranked = append(p.ranked, ranked...)
	}
	if len(added) == 0 && !reorder {
		return
	}
	p.ranked = p.svc.orderCandidates(p.ranked, p.req.Title, nil)
	p.ordered = time.Now()
	// Allow concurrent indexers to contribute before spending probe budget.
	// A completed search proceeds directly to normal ranked validation.
	if time.Since(p.first) >= discoveryWindow {
		p.pumpLocked()
	}
}

// startFeed checks the complete feed batch immediately, preserving the
// feed-only fast path without probing it in input order.
func (p *searchPreparation) startFeed() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.disabled {
		p.pumpLocked()
	}
}

// Four in flight, with the next ranked candidate replacing a failed check
// immediately. Reposts do not consume every speculative slot. Checks that
// spend an indexer grab (spendsGrab) run one at a time; a second starts only
// as a hedge once the first has run past healthHedgeDelay, so a healthy
// title normally costs one grab.
func (p *searchPreparation) pumpLocked() {
	if p.deferValidation || channelAvailabilityCheck(p.ctx) || core.PlaybackAudioSearch(p.ctx) != nil {
		return
	}
	background := core.SpeculativeIndexerWork(p.ctx) || core.IsBackgroundCheck(p.ctx)
	if p.closed {
		return
	}
	active, activeGrabs := 0, 0
	var youngestGrab time.Time
	for id, c := range p.byID {
		select {
		case <-c.done:
		default:
			active++
			if spendsGrab(p.releases[id]) {
				activeGrabs++
				if c.started.After(youngestGrab) {
					youngestGrab = c.started
				}
			}
		}
	}
	var hedgeAt time.Time
	limit := earlyCheckLimit
	if core.IsSpeculative(p.ctx) {
		limit = min(limit, speculativeHealthAttempts)
	}
	for _, c := range p.ranked {
		if active >= 4 || len(p.byID) >= limit {
			break
		}
		if c.rel.OpensOnDemand() || (spendsGrab(c.rel) && background && !core.SpeculativeGrabsAllowed(p.ctx)) {
			// Each open makes the add-on fetch the release: ranked
			// validation opens it, alone, if it is reached (ondemand.go).
			continue
		}
		if prior := p.byID[c.rel.ID]; prior != nil {
			select {
			case <-prior.done:
				if prior.result.healthy && prior.result.err == nil {
					return
				}
			default:
			}
			continue
		}
		// Usenet copies sharing content identity or exact name+size share one
		// check. Torrents with the same name can be different swarms, and only
		// one may be cached: the info hash keeps each its own check.
		identity := discoveryIdentity(c.rel)
		if p.identities[identity] {
			continue
		}
		if spendsGrab(c.rel) && activeGrabs > 0 {
			at := youngestGrab.Add(p.svc.healthHedgeDelay(c.rel))
			if activeGrabs >= 2 || time.Now().Before(at) {
				if activeGrabs < 2 && (hedgeAt.IsZero() || at.Before(hedgeAt)) {
					hedgeAt = at
				}
				continue
			}
		}
		p.identities[identity] = true
		p.releases[c.rel.ID] = c.rel
		// A candidate actually attempted during Play spends playback
		// capacity, even when its check overlaps ongoing discovery.
		check := p.checks.start(context.WithValue(p.ctx, speculativeHealthKey{}, true), p.svc, c.rel)
		if !core.IsBackgroundCheck(p.ctx) {
			check.retrySpeculative = func(ctx context.Context) validation { return p.svc.validateOne(ctx, c.rel) }
		}
		p.byID[c.rel.ID] = check
		p.byIdentity[identity] = check
		active++
		if spendsGrab(c.rel) {
			activeGrabs++
			youngestGrab = check.started
		}
		go p.refillAfter(check)
	}
	if p.hedge != nil {
		p.hedge.Stop()
		p.hedge = nil
	}
	if !hedgeAt.IsZero() {
		p.hedge = time.AfterFunc(time.Until(hedgeAt), func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.pumpLocked()
		})
	}
}

// refillAfter starts the next arrived candidate when check ends without a
// healthy result. Before, more checks started only when another indexer
// answered, so a page of failed top candidates waited out the slowest
// indexer's timeout.
func (p *searchPreparation) refillAfter(check *candidateCheck) {
	<-check.done
	if check.result.healthy && check.result.err == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pumpLocked()
}

// discoveryWindow lets concurrently dispatched indexers answer. Play then
// starts on the first healthy profile-passing candidate instead of the
// slowest indexer's HTTP timeout. A require-fallback waits up to
// criticalPathDeadline for a primary-tier hit; remaining indexers keep
// searching in the background for a better version and failover.
const (
	discoveryWindow      = 500 * time.Millisecond
	criticalPathDeadline = 4 * time.Second
	// playStartDeadline bounds how long a viewer's Play waits on indexers that
	// have not answered and on inconclusive Usenet health checks once an NZB
	// is already in hand. After it, Play validates what has arrived (foreground
	// checks may add a torrent to the debrid account) while the stragglers
	// finish into the search cache. Without it one slow indexer or congested
	// Usenet health wave held Play to a 25–30 s timeout, past the client's
	// decision budget.
	playStartDeadline = 5 * time.Second
	// Discovery callbacks reorder immediately. Refresh between callbacks to
	// pick up independent cache and provider status changes.
	discoveryOrderRefresh = 250 * time.Millisecond
)

func (p *searchPreparation) readyResults() []core.Release {
	return p.readyResultsAfter(discoveryWindow)
}

func (p *searchPreparation) readyResultsAfter(window time.Duration) []core.Release {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.disabled || p.first.IsZero() || time.Since(p.first) < window {
		return nil
	}
	if p.offerReady != nil {
		if p.offerCount == len(p.all) {
			return nil
		}
		p.offerCount = len(p.all)
		results := append([]core.Release(nil), p.all...)
		if p.offerReady(results) {
			return results
		}
		return nil
	}
	if len(p.ranked) > 1 && time.Since(p.ordered) >= discoveryOrderRefresh {
		p.ranked = p.svc.orderCandidates(p.ranked, p.req.Title, nil)
		p.ordered = time.Now()
	}
	p.pumpLocked()
	if p.autoSlot {
		// Explicit Auto prepares candidates as they arrive, then picks from
		// the completed search with the regular slot ranking.
		return nil
	}
	margin := p.svc.resolverCfg().SourceScoreMargin
	if margin <= 0 {
		margin = defaultSourceScoreMargin
	}
	lead := -1
	for i, c := range p.ranked {
		f := p.byID[c.rel.ID]
		if f == nil {
			f = p.byIdentity[discoveryIdentity(c.rel)]
		}
		if f == nil {
			if lead < 0 {
				lead = i
			}
			continue
		}
		select {
		case <-f.done:
			if f.result.err != nil || !f.result.healthy {
				continue
			}
			if c.policy.Fallback > 0 && time.Since(p.first) < criticalPathDeadline {
				if lead < 0 {
					lead = i
				}
				continue
			}
			leadUncachedTorrent := lead >= 0 &&
				p.ranked[lead].keys.addonOrder == 0 &&
				c.keys.sourceBand == p.ranked[lead].keys.sourceBand &&
				protocolOf(p.ranked[lead].rel) == core.ProtocolTorrent &&
				!p.svc.knownCached(p.ranked[lead].rel)
			if lead >= 0 && !(leadUncachedTorrent && p.svc.knownCached(c.rel)) && (!equivalentHedge(p.ranked[lead], c, margin) || time.Since(p.first) < rankedSourceGrace) {
				continue
			}
			preference := p.svc.resolverCfg().SourcePreference
			other := preference == PreferDebrid && protocolOf(c.rel) != core.ProtocolTorrent || preference == PreferUsenet && protocolOf(c.rel) != core.ProtocolUsenet
			if other && time.Since(p.first) < rankedSourceGrace {
				continue
			}
			return append([]core.Release(nil), p.all...)
		default:
			if lead < 0 {
				lead = i
			}
		}
	}
	return nil
}

func (p *searchPreparation) searchLive(ctx context.Context, indexer core.StreamingIndexer, req core.SearchRequest, ls *liveSearch) ([]core.Release, bool, error) {
	onArrived := func(batch []core.Release) {
		ls.add(p.svc, batch)
		p.arrived(batch)
	}
	if p.disabled {
		r, e := indexer.SearchWith(ctx, req, onArrived)
		return filterOutPlaceholders(r), false, e
	}
	// Detach from Play cancel so a first healthy hit can start while the
	// remaining indexers finish into the search cache (better versions and
	// failover). Close still cancels and joins via bgCtx/bgWG.
	parent := core.CarryWaitProfile(p.svc.bgCtx, ctx)
	searchCtx, cancel := context.WithCancel(core.CarrySearchGather(core.CarrySearchLog(core.CarrySearchCoverage(core.InheritIndexerPurpose(parent, ctx), ctx), ctx), ctx))
	coverage := core.SearchCoverageFrom(ctx)
	type answer struct {
		releases []core.Release
		err      error
	}
	done := make(chan answer, 1)
	p.svc.bgMu.Lock()
	if p.svc.bgClosed {
		p.svc.bgMu.Unlock()
		cancel()
		p.svc.finishLiveSearch(ls, nil)
		return nil, false, context.Canceled
	}
	p.svc.bgWG.Add(1)
	p.svc.bgMu.Unlock()
	go func() {
		defer p.svc.bgWG.Done()
		defer cancel()
		defer p.svc.finishLiveSearch(ls, nil)
		r, e := indexer.SearchWith(searchCtx, req, onArrived)
		r = filterOutPlaceholders(r)
		// Publish every complete answer before notifying the caller. Completion
		// can race with the early-play ticker: checking partial here could
		// miss an early return chosen just after the check, losing the cache.
		// Normalizing before send also keeps the caller from mutating the
		// same release slice while this worker writes the cache.
		var norm []core.Release
		if e == nil && len(r) > 0 {
			norm = p.svc.normalizeSearchResults(req, append([]core.Release(nil), r...))
			if !coverage.Incomplete() {
				p.svc.storeSearchCachePrivate(searchCtx, req, norm, core.PrivateHashesFrom(searchCtx).Hashes())
			}
		}
		p.svc.finishLiveSearch(ls, norm)
		done <- answer{r, e}
	}()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case a := <-done:
			return a.releases, false, a.err
		case <-ticker.C:
			ready := p.readyResults()
			why := "source discovery finished on playable candidate"
			if p.offerReady != nil {
				why = "source discovery found an eligible disc offer"
				if core.IsExplicitVersionSlotSelector(p.req.Prefer) {
					why = "source discovery found an eligible version"
				}
			}
			if len(ready) == 0 {
				ready = p.overdueResults(ctx)
				why = "source discovery stopped waiting on slow indexers"
			}
			if len(ready) > 0 {
				if ctx.Err() != nil {
					cancel()
					<-done
					return nil, false, ctx.Err()
				}
				p.svc.log.Info(why, "candidates", len(ready), "elapsed", time.Since(p.first))
				p.partial.Store(true)
				// SearchWith keeps running on bgCtx; the worker defers cancel.
				p.svc.keepSearchCancel(cancel)
				return ready, true, nil
			}
		case <-ctx.Done():
			cancel()
			<-done
			return nil, false, ctx.Err()
		}
	}
}

// wait lets source preparation validate candidates as they arrive. The
// refill publishes the completed search cache independently.
func (refill searchRefill) wait(ctx context.Context, req core.SearchRequest, p *searchPreparation, bound <-chan time.Time) ([]core.Release, bool, error) {
	var ticks <-chan time.Time
	if p != nil && !p.disabled {
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		ticks = ticker.C
	}
	var rev uint64
	for {
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-refill.done:
			return nil, true, nil
		case <-bound:
			return nil, false, nil
		case <-ticks:
			ls := refill.live
			ls.mu.Lock()
			if ls.rev != rev && (searchCacheEntry{req: ls.req}).serves(req) {
				rev = ls.rev
				batch := append([]core.Release(nil), ls.all...)
				ls.mu.Unlock()
				if len(batch) > 0 {
					p.arrived(batch)
				}
			} else {
				ls.mu.Unlock()
			}
			if ready := p.readyResults(); len(ready) > 0 {
				p.partial.Store(true)
				return ready, false, nil
			}
		}
	}
}

// overdueResults hands Play everything that has arrived at its discovery
// deadline. A cached primary-tier leader can enter ordinary ranked validation
// sooner. Remaining indexers still finish in the background.
func (p *searchPreparation) overdueResults(ctx context.Context) []core.Release {
	if core.SpeculativeIndexerWork(ctx) || core.IsBackgroundCheck(ctx) {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.disabled || p.autoSlot || p.offerReady != nil || p.first.IsZero() || len(p.all) == 0 {
		return nil
	}
	if core.IsExplicitVersionSlotSelector(p.req.Prefer) {
		// An unhealthy offer needs a complete search for equivalent sources.
		// The healthy-offer fast path is handled by readyResults.
		return nil
	}
	if p.preferredID != "" && !p.seen[p.preferredID] {
		// Keep waiting for an explicit release until an indexer returns it.
		return nil
	}
	elapsed := time.Since(p.first)
	if elapsed < playStartDeadline {
		if elapsed < rankedSourceGrace || len(p.ranked) == 0 {
			return nil
		}
		lead := p.ranked[0]
		if lead.policy.Fallback > 0 || protocolOf(lead.rel) != core.ProtocolTorrent || !p.svc.candidateKnownCached(lead) {
			return nil
		}
	}
	return append([]core.Release(nil), p.all...)
}

// keepSearchCancel marks cancel as owned by the background search so an
// early Play start is not a leaked context.
func (s *Service) keepSearchCancel(context.CancelFunc) {}

func (p *searchPreparation) attach(cs []candidate) {
	p.mu.Lock()
	defer p.mu.Unlock()
	attachOne := func(c *candidate) {
		r := c.rel
		if original, ok := p.releases[r.ID]; ok && original.Name == r.Name && original.Size == r.Size && original.NZBURL == r.NZBURL && original.Protocol == r.Protocol {
			c.prepared = p.byID[r.ID]
		}
	}
	for i := range cs {
		attachOne(&cs[i])
		for j := range cs[i].fallbacks {
			attachOne(&cs[i].fallbacks[j])
		}
	}
}

func (p *searchPreparation) close() {
	p.mu.Lock()
	p.closed = true
	if p.hedge != nil {
		p.hedge.Stop()
	}
	p.mu.Unlock()
	p.checks.close()
}
