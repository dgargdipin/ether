package resolver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/vault"
)

type verifyPreparedAutoKey struct{}

func quickAutoSlate(ctx context.Context, candidates []candidate) bool {
	_, auto := equivalentGraceFrom(ctx)
	if !auto || len(candidates) == 0 || candidates[0].fallback || core.PlaybackAudioSearch(ctx).Remaining() >= 0 ||
		core.IsSpeculative(ctx) || core.SpeculativeIndexerWork(ctx) || channelAvailabilityCheck(ctx) ||
		core.DiscNavigation(ctx) {
		return false
	}
	if len(candidates) == 1 && len(candidates[0].fallbacks) == 0 {
		return false
	}
	for _, c := range candidates {
		if needsTorrentDescriptor(c.rel) || slices.ContainsFunc(c.fallbacks, func(f candidate) bool {
			return needsTorrentDescriptor(f.rel)
		}) {
			return true
		}
	}
	return false
}

func needsTorrentDescriptor(rel core.Release) bool {
	return protocolOf(rel) == core.ProtocolTorrent && rel.InfoHash == "" && !rel.OpensOnDemand()
}

// validateAutoSlate gives hashless torrents a short descriptor pass on viewer
// Auto. A slow indexer can yield to a playable alternative while its source
// remains eligible for the ordinary timeout if no alternative passes.
func (s *Service) validateAutoSlate(ctx context.Context, candidates []candidate, trace *Trace, race int) (int, []byte, error) {
	if !quickAutoSlate(ctx, candidates) {
		return s.validateCandidates(ctx, candidates, trace, race)
	}
	ctx = context.WithValue(ctx, verifyPreparedAutoKey{}, true)
	if prepared := preparedAutoSource(ctx); prepared != nil && !prepared.HealthVerified {
		for i := range candidates {
			if preparedMatchesRelease(prepared, candidates[i].rel) {
				candidates[i].prepared = nil
			}
			for j := range candidates[i].fallbacks {
				if preparedMatchesRelease(prepared, candidates[i].fallbacks[j].rel) {
					candidates[i].fallbacks[j].prepared = nil
				}
			}
		}
	}
	index, payload, err := s.validateCandidates(debrid.WithQuickTorrentDescriptors(ctx), candidates, trace, race)
	if ctx.Err() != nil || errors.Is(err, core.ErrPreparing) || errors.Is(err, errOnDemandForeground) {
		return index, payload, err
	}
	var deferred []candidate
	var positions []int
	for i, lead := range candidates {
		for _, c := range append([]candidate{lead}, lead.fallbacks...) {
			ct := &trace.Candidates[c.trace]
			if !errors.Is(ct.err, debrid.ErrTorrentDescriptorDeferred) {
				continue
			}
			ct.Rejected, ct.Reason, ct.err = false, "", nil
			if index >= 0 {
				// Leave descriptors that need longer in the alternate list.
				ct.Attempted = false
				continue
			}
			c.fallbacks, c.prepared = nil, nil
			deferred = append(deferred, c)
			positions = append(positions, i)
		}
	}
	if index >= 0 {
		return index, payload, nil
	}
	if len(deferred) == 0 {
		return index, payload, err
	}
	winner, payload, retryErr := s.validateCandidates(ctx, deferred, trace, race)
	if winner >= 0 {
		i := positions[winner]
		candidates[i] = deferred[winner]
		return i, payload, nil
	}
	return -1, nil, errors.Join(retryErr, err)
}

// rescueCandidates is the single discovery/ranking path for both empty-search
// and failed-health rescues. It never reconsiders already observed releases.
func (s *Service) rescueCandidates(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, seen []core.Release, trace *Trace, pinID, trigger string) ([]candidate, []core.Release, bool, error) {
	started := time.Now()
	rescueCtx := ctx
	if pool, _ := ctx.Value(unverifiedPoolKey{}).(*unverifiedPool); pool != nil && !pool.playDeadline.IsZero() {
		var cancel context.CancelFunc
		rescueCtx, cancel = context.WithDeadline(ctx, pool.playDeadline)
		defer cancel()
	}
	rescued, path := s.searchRescue(rescueCtx, search)
	trace.RescueTrigger = trigger
	trace.RescueDuration = time.Since(started)
	if path != "" {
		trace.Discovery = append(trace.Discovery, DiscoveryTrace{Path: path, Count: len(rescued), Rescue: true})
	}
	extra := novelReleases(seen, rescued)
	if len(extra) == 0 {
		return nil, seen, false, nil
	}
	s.rememberReleases(req.Title, extra)
	s.observeReleaseSearch(ctx, req.Title, extra)
	candidates, rejected, err := s.rankCandidates(ctx, req, search, profile, extra, trace, pinID)
	return candidates, append(seen, extra...), rejected, err
}

func (s *Service) acceptResolution(ctx context.Context, key core.RatingKey, candidates []candidate, index int, nzb []byte, trace *Trace) *core.Resolution {
	if candidates[index].rel.IndexerID != vault.IndexerID {
		s.setAvailability(ctx, int64(key), true, s.searchTTL())
	}
	trace.Winner = candidates[index].rel.ID
	return s.resolution(key, candidates, index, nzb, trace)
}

// fetchOptimisticUsenet fetches an explicit Usenet candidate's NZB, rejects
// payloads that match known-bad, title-rejected, recently-failed, or negative
// Usenet verdicts. A fixed Play queues health after admitting the opening.
func (s *Service) fetchOptimisticUsenet(ctx context.Context, key core.RatingKey, cand candidate, trace *Trace, deferHealth bool) (candidate, []byte, error) {
	if !reserveSpeculativeCheck(ctx) {
		return cand, nil, errHealthBudget
	}
	budget := candidateBudget
	if deferHealth {
		budget = checkBudgetFor(ctx, cand.rel, true)
	}
	fetchCtx, cancel := context.WithTimeout(ctx, budget)
	attempt := s.grabCandidate(fetchCtx, cand.rel)
	cancel()
	nzb, err := attempt.nzb, attempt.err
	ct := &trace.Candidates[cand.trace]
	ct.Attempted = true
	ct.FetchDuration = attempt.fetchDuration
	if err != nil {
		if ctx.Err() != nil {
			ct.err = ctx.Err()
			return cand, nil, ctx.Err()
		}
		ct.Rejected = rejectsCandidate(err)
		ct.Reason = "nzb fetch: " + err.Error()
		ct.err = err
		if permanentGrabFailure(err) {
			s.recordFailedValidation(ctx, cand.rel, attempt)
		}
		return cand, nil, err
	}
	winner := cand
	var extraKeys []string
	winner.rel, extraKeys = s.learnGrabbedContent(ctx, key, winner.rel, nzb)
	var rejectErr error
	switch {
	case key != 0 && s.rejectedFor(key, winner.rel):
		rejectErr = core.ErrReleaseRejected
	case s.isBadRelease(winner.rel, extraKeys...):
		rejectErr = core.ErrReleaseRejected
	case !s.recentlyVerifiedKeys(ctx, s.allVerificationKeys(winner.rel, extraKeys...)) && s.recentlyFailedRelease(winner.rel, extraKeys...):
		rejectErr = core.ErrArticleMissing
	case s.usenetVerdictRejected(winner.rel, nzb):
		rejectErr = core.ErrArticleMissing
	}
	if rejectErr != nil {
		ct.Rejected = true
		ct.Reason = candidateErrorReason(rejectErr)
		ct.err = rejectErr
		return winner, nil, rejectErr
	}
	trace.Winner = winner.rel.ID
	ct.Reason = "optimistic start: health check pending"
	if !deferHealth {
		s.optimisticCheck(winner.rel, nzb)
	}
	return winner, nzb, nil
}

type preferredOutcome struct {
	candidates []candidate
	resolution *core.Resolution
	attempted  bool
	optimistic bool
	transient  error
}

// resolvePreferred handles the explicit viewer choice or owner's pin before
// ordinary source preparation. Transient errors survive only as a fallback if
// the remaining candidates also fail.
func (s *Service) resolvePreferred(ctx context.Context, req core.ResolveRequest, pin *Pin, candidates []candidate, trace *Trace, race int) (preferredOutcome, error) {
	out := preferredOutcome{candidates: candidates}
	pinID := ""
	if pin != nil {
		pinID = pin.Release.ID
	}
	prefer := req.Prefer
	if prefer == "" {
		prefer = pinID
	}
	if prefer == "" {
		return out, nil
	}
	index := -1
	for i := range candidates {
		if candidates[i].rel.ID == prefer {
			index = i
			break
		}
	}
	note := func(status PinStatus, reason, display string) {
		if pin != nil {
			s.notePinForClient(ctx, req.Title.Key, pinID, status, reason, clientDisplayName(req.Client))
			trace.PinStatus = display
		}
	}
	if index < 0 {
		reason := candidateReason(trace, pinID)
		note(PinRejected, reason, "rejected: "+reason)
		if req.PreferredOnly {
			return out, core.ErrNotAvailable
		}
		s.log.Info("preferred release not among candidates; using normal ranking", "title", req.Title.Key, "preferred_ref", logredact.Fingerprint(prefer))
		return out, nil
	}
	out.attempted = true
	cand := candidates[index]
	mode := s.explicitPickHealthMode(ctx, s.resolverCfg(), pin, cand.rel)
	deferHealth := s.deferFixedUsenetHealth(ctx, req, pin, cand.rel)
	if mode == explicitHealthOptimistic || deferHealth {
		winner, nzb, fetchErr := s.fetchOptimisticUsenet(ctx, req.Title.Key, cand, trace, deferHealth)
		if fetchErr == nil {
			candidates[index] = winner
			out.optimistic = true
			deferred := deferHealth && !debrid.IsPayload(nzb)
			if deferred {
				trace.Unverified = true
			}
			res := s.resolution(req.Title.Key, candidates, index, nzb, trace)
			res.DeferredPlaybackHealth = deferred
			if req.PreferredOnly {
				res.Alternates = nil
			}
			out.resolution = res
			return out, nil
		}
		if ctx.Err() != nil || errors.Is(fetchErr, errHealthBudget) {
			return out, fetchErr
		}
		if !permanentFailure(fetchErr) && !permanentGrabFailure(fetchErr) {
			if req.PreferredOnly || len(candidates) == 1 {
				trace.Err = fetchErr.Error()
				return out, fetchErr
			}
			out.transient = fetchErr
		}
		if req.PreferredOnly {
			return out, core.ErrNotAvailable
		}
		s.log.Info("preferred release unavailable; falling back to normal ranking", "title", req.Title.Key, "preferred_ref", logredact.Fingerprint(prefer), "outcome", logredact.ErrorKind(fetchErr))
		out.candidates = append(candidates[:index], candidates[index+1:]...)
		if len(out.candidates) == 0 {
			trace.Err = "preferred release unhealthy and no other candidates"
			return out, fmt.Errorf("%q: %w", req.Title.Title, core.ErrNotAvailable)
		}
		return out, nil
	}
	var inconclusive *unverifiedPool
	if pin != nil {
		ctx = core.WithOwnerPinnedRelease(ctx, pinID)
		ctx, _ = core.WithAudioSearch(ctx, nil)
	}
	if mode == explicitHealthInconclusiveFallback {
		if pin != nil {
			ctx, inconclusive = withUnverifiedPool(ctx)
		} else {
			inconclusive, _ = ctx.Value(unverifiedPoolKey{}).(*unverifiedPool)
		}
	}
	winner, nzb, err := s.validateCandidates(ctx, candidates[index:index+1], trace, race)
	if inconclusive != nil && winner < 0 {
		if res := s.lastResort(ctx, inconclusive, req.Title.Key, candidates[index:index+1], trace); res != nil {
			note(PinHealthy, unverifiedReason, "used unverified")
			out.resolution = res
			return out, nil
		}
	}
	// A confirmed cache miss can be permanent for validation, so its cause
	// lives in the trace even when validateCandidates returns no error.
	if winner < 0 && req.PreferredOnly && pin == nil && playbackSearch(ctx) && !core.AutomaticVersion(ctx) &&
		errors.Is(trace.Candidates[candidates[index].trace].err, core.ErrNotCached) {
		if queued, payload, queueErr, handled := s.uncachedOutcome(ctx, candidates[index:index+1], nil, trace); handled {
			if queued >= 0 {
				out.resolution = s.acceptResolution(ctx, req.Title.Key, candidates, index, payload, trace)
			}
			return out, queueErr
		}
	}
	switch {
	case err != nil:
		note(PinUnavailable, err.Error(), "unavailable: "+err.Error())
		if ctx.Err() != nil || len(candidates) == 1 {
			trace.Err = err.Error()
			return out, err
		}
		out.transient = err
	case winner >= 0:
		note(PinHealthy, "", "used")
		out.resolution = s.acceptResolution(ctx, req.Title.Key, candidates, index, nzb, trace)
		if pin != nil && pin.Fallback {
			out.resolution.PreferenceUsed = pinID
		}
		return out, nil
	default:
		reason := candidateReason(trace, pinID)
		note(PinUnhealthy, reason, "unhealthy: "+reason)
	}
	if req.PreferredOnly {
		return out, core.ErrNotAvailable
	}
	s.log.Info("preferred release unavailable; falling back to normal ranking", "title", req.Title.Key, "preferred_ref", logredact.Fingerprint(prefer), "outcome", logredact.ErrorKind(err))
	out.candidates = append(candidates[:index], candidates[index+1:]...)
	if len(out.candidates) == 0 {
		trace.Err = "preferred release unhealthy and no other candidates"
		return out, fmt.Errorf("%q: %w", req.Title.Title, core.ErrNotAvailable)
	}
	return out, nil
}
