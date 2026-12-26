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

// rescueCandidates runs the slot's rescue without reconsidering releases
// the primary search already saw.
func (s *Service) rescueCandidates(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, seen []core.Release, trace *Trace, pinID, trigger string) ([]candidate, []core.Release, bool, error) {
	return s.rankRescue(ctx, req, search, profile, seen, trace, pinID, trigger, s.discoverRescue(ctx, search, false, nil))
}

type rescueAnswer struct {
	releases []core.Release
	path     string
	elapsed  time.Duration
}

const rescueSkippedPath = "rescue-skipped"

func (a rescueAnswer) shareable() bool {
	return a.path != rescueSkippedPath && a.path != "budget-exhausted"
}

func (s *Service) discoverRescue(ctx context.Context, search core.SearchRequest, freshBudget bool, skipLive func() bool) rescueAnswer {
	started := time.Now()
	if deadline := usenetDiscoveryDeadline(ctx); !deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	} else if freshBudget {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, playStartDeadline)
		defer cancel()
	} else if pool, _ := ctx.Value(unverifiedPoolKey{}).(*unverifiedPool); pool != nil && !pool.playDeadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, pool.playDeadline)
		defer cancel()
	}
	releases, path := s.searchRescueWithPolicy(ctx, search, skipLive)
	return rescueAnswer{releases: releases, path: path, elapsed: time.Since(started)}
}

func (s *Service) rankRescue(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, seen []core.Release, trace *Trace, pinID, trigger string, answer rescueAnswer) ([]candidate, []core.Release, bool, error) {
	trace.RescueTrigger = trigger
	trace.RescueDuration = answer.elapsed
	if answer.path != "" {
		trace.Discovery = append(trace.Discovery, DiscoveryTrace{Path: answer.path, Count: len(answer.releases), Rescue: true})
	}
	extra := novelReleases(seen, answer.releases)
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
func (s *Service) fetchOptimisticUsenet(ctx context.Context, key core.RatingKey, cand candidate, trace *Trace, deferHealth bool) sourceAttemptResult {
	if !reserveSpeculativeCheck(ctx) {
		return describeSourceAttempt(ctx, validation{rel: cand.rel, err: errHealthBudget})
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
	ct.grabAttempted = attempt.grabAttempted
	ct.FetchDuration = attempt.fetchDuration
	if attempt.outcome != attemptReady {
		if ctx.Err() != nil {
			ct.err = ctx.Err()
			attempt.err = ct.err
			return describeSourceAttempt(ctx, attempt.validation)
		}
		ct.Rejected = rejectsCandidate(err)
		ct.Reason = "nzb fetch: " + err.Error()
		if errors.Is(err, core.ErrNotMediaFile) {
			ct.Reason = core.ReasonNotMediaFile
		}
		ct.err = err
		if attempt.permanentGrab() {
			s.recordFailedValidation(ctx, cand.rel, attempt.validation)
		}
		return attempt
	}
	attempt.rel, attempt.extraContentKeys = s.learnGrabbedContent(ctx, key, cand.rel, nzb)
	var rejectErr error
	var reason string
	if key != 0 {
		reason = s.rankRejection(ctx, rankEnv{}, key, attempt.rel)
	}
	switch {
	case s.ExecutableRelease(attempt.rel):
		reason = core.ReasonNotMediaFile
		rejectErr = core.ErrNotMediaFile
		s.rememberExecutableRelease(ctx, attempt.rel)
	case reason != "":
		rejectErr = core.ErrReleaseRejected
	case s.isBadRelease(attempt.rel, attempt.extraContentKeys...):
		rejectErr = core.ErrReleaseRejected
	case !s.recentlyVerifiedKeys(ctx, s.allVerificationKeys(attempt.rel, attempt.extraContentKeys...)) && s.recentlyFailedRelease(attempt.rel, attempt.extraContentKeys...):
		rejectErr = core.ErrArticleMissing
	case s.usenetVerdictRejected(attempt.rel, nzb):
		rejectErr = core.ErrArticleMissing
	}
	if rejectErr != nil {
		ct.Rejected = true
		ct.Reason = reason
		if ct.Reason == "" {
			ct.Reason = candidateErrorReason(rejectErr)
		}
		ct.err = rejectErr
		attempt.err = rejectErr
		return describeSourceAttempt(ctx, attempt.validation)
	}
	if hooks := core.PlexTapCandidateFrom(ctx); hooks.Choose != nil && hooks.Payload != nil {
		hooks.Choose(attempt.rel)
		hooks.Payload(attempt.rel, nzb)
	}
	trace.Winner = attempt.rel.ID
	ct.Reason = "optimistic start: health check pending"
	if !deferHealth {
		s.optimisticCheck(attempt.rel, nzb)
	}
	return attempt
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
			return out, missingPreferredError(ctx, req.Prefer, trace)
		}
		s.log.Info("preferred release not among candidates; using normal ranking", "title", req.Title.Key, "preferred_ref", logredact.Fingerprint(prefer))
		return out, nil
	}
	out.attempted = true
	cand := candidates[index]
	mode := s.explicitPickHealthMode(ctx, s.resolverCfg(), pin, cand.rel)
	deferHealth := s.deferFixedUsenetHealth(ctx, req, pin, cand.rel)
	if (mode == explicitHealthOptimistic || deferHealth) && !cand.fetchedBesideSaved() {
		attempt := s.fetchOptimisticUsenet(ctx, req.Title.Key, cand, trace, deferHealth)
		if attempt.outcome == attemptReady {
			candidates[index].rel = attempt.rel
			nzb := attempt.nzb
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
		fetchErr := attempt.err
		if ctx.Err() != nil || attempt.reason == attemptValidationLimit {
			return out, fetchErr
		}
		if !attempt.permanentGrab() {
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
	if winner < 0 && req.PreferredOnly && errors.Is(trace.Candidates[candidates[index].trace].err, core.ErrLocalRootOffline) {
		return out, core.ErrLocalRootOffline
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
