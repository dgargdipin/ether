package resolver

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// A picked version (a configured slot such as "Same-quality version 1") has
// no warm-up of its own: the detail page warms Auto's pick. Its Play then
// spends a Usenet grab and health check on the slot's release before the
// open. PrecheckVersions runs that same candidate check ahead of Play, and
// the picked slot's Play reuses it for its leading candidate, exactly as it
// reuses the check discovery started for a cold slot (startSlotCheckLocked).
//
// The pre-check is speculative: it never marks the release verified or
// records a shared Usenet verdict, so ranking, Auto's pick and every menu
// stay as they were. Only an explicit non-Auto slot's Play reads it, it is
// taken once, and an unhealthy or unfinished answer is never trusted: Play
// then runs its own check.
const (
	// maxVersionPrechecks bounds the releases one detail page pre-checks.
	maxVersionPrechecks = 2
	// versionPrecheckTTL bounds how long a passed pre-check stands in for
	// Play's own check. The verified cache trusts a pass for hours.
	versionPrecheckTTL = 10 * time.Minute
	// maxVersionPrechecksPerTitle bounds the grabs one title spends ahead
	// of Play: a detail page's slots plus one more picked version.
	maxVersionPrechecksPerTitle = maxVersionPrechecks + 1
	// maxVersionPrecheckEntries bounds the table across titles and viewers.
	maxVersionPrecheckEntries = 64
	// versionPrecheckSearchStart is how long a pre-check waits for the
	// detail page's release search to start before it gives up.
	versionPrecheckSearchStart = 3 * time.Second
	// versionPrecheckSearchWait bounds a pre-check's whole wait for the
	// title's release search, including a search that starts after a
	// partial answer (the detail page's own refill).
	versionPrecheckSearchWait = 30 * time.Second
	// maxVersionPrecheckSearchRounds bounds the searches one pre-check
	// follows: the first answer, then the next search of the title.
	maxVersionPrecheckSearchRounds = 3
)

type versionPrecheckKey struct {
	title   core.RatingKey
	release string
}

type versionPrecheck struct {
	rel           core.Release
	check         *candidateCheck
	at            time.Time
	logCompletion func()
}

type versionPrecheckState struct {
	mu      sync.Mutex
	entries map[versionPrecheckKey]*versionPrecheck
}

// PrecheckVersions starts the candidate check for the releases filling req's
// non-Auto version slots, so a later Play of one of them does not wait for
// it. selector limits the work to one pick: a slot selector, or a concrete
// release (a Jellyfin or Emby version handle names the release its Play
// opens, and that release alone is checked, never the slot's current
// filling). offer, when set, is the release the viewer's menu showed for that
// pick. Only Usenet releases whose health is not already known are checked,
// at most limit of them (capped at maxVersionPrechecks). It never starts an
// indexer search: it waits for the search the detail page started, then uses
// its final answer (precheckVersionSlots). It returns the number of checks started and does not
// wait for them. A pick it does not check is logged with the reason.
func (s *Service) PrecheckVersions(ctx context.Context, req core.ResolveRequest, selector string, offer core.Release, limit int) int {
	if s == nil || s.health == nil || req.Title == nil || req.Title.Key.IsPluginKey() || ctx.Err() != nil {
		return 0
	}
	if kind := req.Title.Key.Kind(); kind != core.KindMovie && kind != core.KindEpisode {
		return 0
	}
	if selector != "" && core.IsAutoVersionSelector(selector) {
		return 0
	}
	if s.resolverCfg().OptimisticStart || s.usenetBackingOff() {
		// Optimistic start admits a pick without a prior check; a backing
		// off Usenet would not be asked by Play either.
		return 0
	}
	limit = min(max(limit, 1), maxVersionPrechecks)
	title := req.Title.Key
	var targets []core.Release
	consider := func(rel core.Release) {
		if reason := s.precheckSkip(ctx, rel); reason != "" {
			s.logger().Info("picked version warm skipped", "title_key", title, "release_ref", logredact.Fingerprint(rel.ID), "reason", reason)
			return
		}
		targets = append(targets, rel)
	}
	switch {
	case selector != "" && !core.IsExplicitVersionSlotSelector(selector):
		// The handle names its release: the menu's record of it, or the
		// resolver's own record of that release for this title.
		rel := offer
		if rel.ID != selector {
			rel = core.Release{}
			if found, key, ok := s.LookupReleaseMeta(selector); ok && key == title {
				rel = found
			}
		}
		if rel.ID == "" {
			s.logger().Info("picked version warm skipped", "title_key", title, "release_ref", logredact.Fingerprint(selector), "reason", "unknown_release")
			break
		}
		consider(rel)
	case offer.ID != "" && !core.IsExplicitVersionSlotSelector(offer.ID):
		consider(offer)
	default:
		final, err := s.precheckVersionSlots(ctx, req, selector)
		if err != nil || ctx.Err() != nil {
			return 0
		}
		filled := 0
		for _, v := range final {
			if len(targets) >= limit {
				break
			}
			if !filledVersionSlot(v, selector) {
				continue
			}
			filled++
			consider(v.Release)
		}
		if filled == 0 {
			s.logger().Info("picked version warm skipped", "title_key", title, "reason", "no_filled_slot", "slots", len(final))
		}
	}
	n := 0
	for _, rel := range targets {
		if s.startVersionPrecheck(req.Title, rel) {
			n++
		}
	}
	return n
}

// precheckVersionSlots returns req's version slots from the title's release
// search. It never starts a search. A running search is followed to its end,
// as before. When the answer it gives is partial and leaves the pick's slot
// empty (a Play that handed off early and was canceled, or no answer yet),
// it waits for the title's next search, such as the detail page's own
// refill, and reads that one: at most maxVersionPrecheckSearchRounds
// searches within versionPrecheckSearchWait. Callers run it in the
// background; no page or Play waits on it.
func (s *Service) precheckVersionSlots(ctx context.Context, req core.ResolveRequest, selector string) ([]core.ReleaseVariant, error) {
	key := searchCacheKey(s.titleSearchRequest(req.Title))
	complete := func() bool {
		entry, ok := s.searchEntry(key)
		return ok && entry.completeForVersionSlots()
	}
	filled := func(vs []core.ReleaseVariant) int {
		n := 0
		for _, v := range vs {
			if filledVersionSlot(v, selector) {
				n++
			}
		}
		return n
	}
	begin := time.Now()
	waited := !complete()
	waitCtx, cancel := context.WithTimeout(ctx, versionPrecheckSearchWait)
	defer cancel()
	var final []core.ReleaseVariant
	rounds := 0
	for rounds < maxVersionPrecheckSearchRounds {
		rounds++
		started := make(chan struct{})
		timer := time.AfterFunc(versionPrecheckSearchStart, func() { close(started) })
		err := s.WatchVersionSlots(waitCtx, req, core.MaxVariants, started, func(vs []core.ReleaseVariant) {
			final = vs
		})
		timer.Stop()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil || filled(final) > 0 || complete() {
			break // err: the wait's bound passed; use what the search gave
		}
		if rounds > 1 && s.activeLiveSearch(key) == nil {
			break // no other search started for the title
		}
	}
	if waited {
		s.logger().Info("picked version warm waited for search", "title_key", req.Title.Key,
			"waited_ms", time.Since(begin).Milliseconds(), "searches", rounds, "complete", complete(),
			"slots", len(final), "filled", filled(final))
	}
	return final, nil
}

// filledVersionSlot reports a non-Auto slot that a release fills and that
// selector ("" for any) names.
func filledVersionSlot(v core.ReleaseVariant, selector string) bool {
	if v.Auto || core.IsAutoVersionSelector(v.ID) || v.Availability == core.VersionUnavailable {
		return false
	}
	if selector != "" && v.ID != selector && v.Release.ID != selector {
		return false
	}
	return v.Release.ID != "" && !strings.HasPrefix(v.Release.ID, core.VersionSelectorPrefix)
}

// precheckable reports whether rel is a concrete Usenet release whose Play
// would run a health check that is not already answered.
func (s *Service) precheckable(ctx context.Context, rel core.Release) bool {
	return s.precheckSkip(ctx, rel) == ""
}

// precheckSkip names why rel is not pre-checked, or "" when it is.
func (s *Service) precheckSkip(ctx context.Context, rel core.Release) string {
	switch {
	case rel.ID == "" || strings.HasPrefix(rel.ID, core.VersionSelectorPrefix):
		return "no_release"
	case protocolOf(rel) != core.ProtocolUsenet:
		return "not_usenet"
	case rel.OpensOnDemand():
		return "on_demand"
	case s.isBadRelease(rel):
		return "bad_release"
	case s.recentlyFailedRelease(rel):
		return "recently_failed"
	case s.recentlyVerifiedKeys(ctx, s.allVerificationKeys(rel)):
		// A verified release is answered by the verified cache at Play.
		return "verified"
	}
	return ""
}

func (s *Service) startVersionPrecheck(title *core.Title, rel core.Release) bool {
	key := versionPrecheckKey{title: title.Key, release: rel.ID}
	now := time.Now()
	st := &s.versionPrechecks
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.entries == nil {
		st.entries = make(map[versionPrecheckKey]*versionPrecheck)
	}
	for k, e := range st.entries {
		if now.Sub(e.at) >= versionPrecheckTTL {
			e.check.cancel()
			delete(st.entries, k)
		}
	}
	if st.entries[key] != nil {
		return false
	}
	perTitle := 0
	for k := range st.entries {
		if k.title == title.Key {
			perTitle++
		}
	}
	if perTitle >= maxVersionPrechecksPerTitle {
		return false
	}
	if len(st.entries) >= maxVersionPrecheckEntries {
		var oldest versionPrecheckKey
		var at time.Time
		for k, e := range st.entries {
			if at.IsZero() || e.at.Before(at) {
				oldest, at = k, e.at
			}
		}
		st.entries[oldest].check.cancel()
		delete(st.entries, oldest)
	}
	s.bgMu.Lock()
	if s.bgClosed {
		s.bgMu.Unlock()
		return false
	}
	s.bgWG.Add(1)
	s.bgMu.Unlock()
	ctx := core.WithIndexerPurpose(core.WithSpeculativeGrabs(core.WithUnattendedSearch(s.bgCtx)), core.IndexerPurposeWarmup)
	ctx = context.WithValue(ctx, observationTitleKey{}, title)
	ctx = context.WithValue(ctx, speculativeHealthKey{}, true)
	var owner candidateChecks // the table owns it; cancelled on expiry, eviction or Close
	check := owner.start(ctx, s, rel)
	ref := logredact.Fingerprint(rel.ID)
	logCompletion := sync.OnceFunc(func() {
		s.logger().Info("picked version warm completed", "title_key", title.Key, "release_ref", ref, "warm", "check",
			"duration_ms", check.finished.Sub(now).Milliseconds(), "outcome", precheckOutcome(check.result))
	})
	st.entries[key] = &versionPrecheck{rel: rel, check: check, at: now, logCompletion: logCompletion}
	s.logger().Info("picked version warm started", "title_key", title.Key, "release_ref", ref, "warm", "check")
	go func() {
		defer s.bgWG.Done()
		<-check.done
		logCompletion()
	}()
	return true
}

func (s *Service) clearVersionPrechecks() {
	st := &s.versionPrechecks
	st.mu.Lock()
	defer st.mu.Unlock()
	for k, e := range st.entries {
		e.check.cancel()
		delete(st.entries, k)
	}
}

// precheckOutcome names a check's answer for logs: healthy, unhealthy or the
// error's kind.
func precheckOutcome(v validation) string {
	switch {
	case v.err != nil:
		return logredact.ErrorKind(v.err)
	case v.healthy:
		return "healthy"
	default:
		return "unhealthy"
	}
}

// takeVersionPrecheck hands over a completed, healthy check. Play checks
// independently if the background check has not finished.
func (s *Service) takeVersionPrecheck(title core.RatingKey, rel core.Release) *candidateCheck {
	st := &s.versionPrechecks
	st.mu.Lock()
	defer st.mu.Unlock()
	key := versionPrecheckKey{title: title, release: rel.ID}
	e := st.entries[key]
	if e == nil {
		return nil
	}
	if time.Since(e.at) >= versionPrecheckTTL || !sameReleaseSource(e.rel, rel) {
		return nil
	}
	delete(st.entries, key)
	select {
	case <-e.check.done:
		// Play can observe the result before the background logger wakes up.
		e.logCompletion()
		if !e.check.result.healthy || e.check.result.err != nil {
			s.logger().Info("picked version warm not reused", "title_key", title, "release_ref", logredact.Fingerprint(rel.ID),
				"age_ms", time.Since(e.at).Milliseconds(), "outcome", precheckOutcome(e.check.result))
			return nil
		}
	default:
		e.check.cancel()
		return nil
	}
	saved := e.check.result.fetchDuration + e.check.result.healthDuration
	s.logger().Info("picked version warm reused", "title_key", title, "release_ref", logredact.Fingerprint(rel.ID), "warm", "check",
		"age_ms", time.Since(e.at).Milliseconds(), "finished", true, "saved_ms", saved.Milliseconds())
	return e.check
}

// sameReleaseSource reports whether a and b fetch the same payload.
func sameReleaseSource(a, b core.Release) bool {
	return a.ID == b.ID && a.Protocol == b.Protocol && a.NZBURL == b.NZBURL && a.Size == b.Size
}

// adoptVersionPrecheck lets a picked slot's leading candidate reuse its
// pre-check when nothing else is checking it yet. The candidate, its order
// and every later check are unchanged.
func (s *Service) adoptVersionPrecheck(title core.RatingKey, cands []candidate) {
	if len(cands) > 0 {
		s.adoptVersionPrecheckAt(title, &cands[0])
	}
}

// adoptPickedReleasePrecheck is adoptVersionPrecheck for the viewer's own
// pick of a listed release: Jellyfin and Emby open a picked version as the
// exact release its menu showed, so that release is the preferred
// candidate, not a slot's lead. Only that candidate may reuse the check.
func (s *Service) adoptPickedReleasePrecheck(title core.RatingKey, cands []candidate, release string) {
	if i := slices.IndexFunc(cands, func(c candidate) bool { return c.rel.ID == release }); i >= 0 {
		s.adoptVersionPrecheckAt(title, &cands[i])
	}
}

func (s *Service) adoptVersionPrecheckAt(title core.RatingKey, c *candidate) {
	if c.prepared == nil {
		c.prepared = s.takeVersionPrecheck(title, c.rel)
	}
}
