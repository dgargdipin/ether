package resolver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/releasehealth"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// openContext builds the context every later stage works under.
func (pass *resolvePass) openContext() passAnswer {
	s := pass.s
	pass.ctx = context.WithValue(pass.ctx, requestBookkeepingKey{}, true)
	pass.callerCtx = pass.ctx
	if pass.route != nil && pass.route.qualityFallback != nil && !pass.route.discoveryDeadline.IsZero() {
		// The optional comparison spends only what remains of the first
		// pass's play-start budget, including validation.
		pass.ctx, pass.cancelDeadline = context.WithDeadline(pass.callerCtx, pass.route.discoveryDeadline)
	}
	pass.ctx = context.WithValue(pass.ctx, autoVersionResolveKey{}, core.IsAutoVersionSelector(pass.req.Prefer))
	if pass.route != nil {
		pass.ctx = context.WithValue(pass.ctx, usenetRoutingKey{}, pass.route)
	}
	if s.releaseHealth != nil {
		pass.ctx = releasehealth.WithLookupBudget(pass.ctx)
	}
	pass.ctx = withAlternateTVDBLookupBudget(pass.ctx)
	pass.streamOnly = pass.req.Prefer == core.MoreVersionsSelector
	if pass.streamOnly {
		pass.ctx = context.WithValue(pass.ctx, streamingVersionKey{}, true)
	}
	if s.vault != nil {
		pass.fingerprint = ProfileFingerprint(pass.profile, wantedAudio(pass.profile, pass.req.User, s.catalogLanguage()))
		pass.choiceFingerprint = pass.fingerprint
		if pass.req.Prefer != "" && !autoVersion(pass.req.Prefer) {
			pass.choiceFingerprint = ""
		}
		pass.savesChoice = true
	}
	pass.ctx = context.WithValue(pass.ctx, speculativeChecksKey{}, new(atomic.Int64))
	pass.started = time.Now()
	// An indexer that was paused or did not answer leaves the search
	// incomplete; nothing found then does not prove the title unavailable.
	pass.ctx, pass.coverage = core.WithSearchCoverage(pass.ctx)
	pass.ctx, pass.queryLog = core.WithSearchLog(pass.ctx)
	// The private copies every search of this resolve saw, so a rescue's
	// cache-hint ask also leaves out those of the primary search.
	pass.ctx, _ = core.WithPrivateHashes(pass.ctx)
	pass.title = pass.req.Title
	if pass.req.Client.Protocol == "vela" && pass.req.PreferredOnly && !core.SpeculativeIndexerWork(pass.ctx) {
		pass.ctx = context.WithValue(pass.ctx, exactVersionCheckKey{}, pass.title.Key)
	}
	pass.exclusions = pass.req.ReleaseExclusions()
	pass.hasFailoverExclude, pass.hasExclude = pass.exclusions.IsFailover(), !pass.exclusions.Empty()
	if pass.hasExclude {
		pass.ctx = context.WithValue(pass.ctx, releaseExclusionsKey{}, pass.exclusions)
	}
	if !pass.hasExclude {
		// This resolve may answer without ranking the whole pool (a feed or
		// library hit, a pin); an older pool's revision must not outlive it.
		s.dropPoolRevision(pass.req.Title.Key)
	}
	return nextStage
}

// startTrace opens the decision trace and records the limits in force.
func (pass *resolvePass) startTrace() passAnswer {
	s := pass.s
	pass.warmKey, pass.shareWarmPick = recentWarmKey(pass.req)
	pass.profileIdentity = pass.profile.SelectionIdentity()
	pass.warming = core.IndexerPurpose(pass.ctx) == core.IndexerPurposeWarmup &&
		!core.IsBackgroundCheck(pass.ctx) && !core.IsBackgroundAnalysis(pass.ctx)
	profSource, profRuleID, limitRuleIDs := pass.decision.ruleDecision(pass.quality)
	// A title with a repeated problem gets its decision trace logged.
	pass.ctx = debuggate.WithScope(pass.ctx, "title:"+pass.title.Key.String())
	pass.trace = Trace{TitleKey: pass.title.Key, ShowKey: pass.title.EpisodeShowKey(), TitleName: consoleTitleName(pass.title), Profile: pass.profile.Name,
		ProfileSource: profSource, ProfileRuleID: profRuleID, LimitRuleIDs: limitRuleIDs,
		preferredRelease: pass.req.Prefer, At: s.now(), Failover: pass.hasFailoverExclude,
		ClientID: pass.req.Client.ClientID, Speculative: pass.warming || core.SpeculativeIndexerWork(pass.ctx) || core.UnattendedIndexerSearch(pass.ctx)}
	if pass.req.User != nil {
		pass.trace.UserID = pass.req.User.ID
	}
	pass.allowScreenEncodeLimit = core.IsAutoVersionSelector(pass.req.Prefer) && !pass.req.Client.Download &&
		pass.req.Client.BroadcastBitrateKbps == 0 && pass.req.PreferVideoCodec == "" && pass.req.Client.PreferredSourceHeight == 0 &&
		pass.decision.effect.choice.source != ProfileFromRule && pass.req.Client.QualityRuleMaxHeight == 0 && pass.req.Client.QualityRuleMaxBitrateKbps == 0
	pass.requestedPreference, pass.preferredOnly = pass.req.Prefer, pass.req.PreferredOnly
	if core.IsAutoVersionSelector(pass.requestedPreference) &&
		!pass.preferredOnly && !pass.req.Client.Download && pass.req.Client.BroadcastBitrateKbps == 0 && pass.req.RecoveryMaxHeight == 0 &&
		core.IndexerPurpose(pass.ctx) != core.IndexerPurposeDetail && !pass.warming && !core.IsPlaybackProbe(pass.ctx) && !core.KeepWork(pass.ctx) &&
		!core.IsSpeculative(pass.ctx) && !core.SpeculativeIndexerWork(pass.ctx) && !core.UnattendedIndexerSearch(pass.ctx) &&
		!core.IsBackgroundCheck(pass.ctx) && !core.IsBackgroundAnalysis(pass.ctx) && !channelAvailabilityCheck(pass.ctx) && !core.DiscNavigation(pass.ctx) {
		pass.autoPickKey = s.slotAutoSelectionKey(pass.ctx, pass.req, pass.profile)
		pass.remembersAuto = true
	}
	pass.trace.Limits = &TraceLimits{ProfileMinHeight: pass.profile.MinHeight, ProfileMaxHeight: pass.profile.MaxHeight, ProfileConfiguredMaxHeight: traceConfiguredMaxHeight(pass.profile), ClientMaxHeight: pass.req.Client.MaxHeight, ClientPreferredSourceHeight: pass.req.Client.PreferredSourceHeight, ClientMaxBitrateKbps: pass.req.Client.MaxBitrateKbps, AllowHDR: pass.profile.AllowHDR, AllowDolbyVision: pass.profile.AllowDolbyVision}
	if pass.trace.Limits.ProfileConfiguredMaxHeight != nil {
		pass.trace.Limits.ProfileConfiguredMinHeight = new(pass.profile.ConfiguredMinHeight)
	}
	switch pass.profile.CeilingSource {
	case "quality rule", "mobile device ceiling", "playback stall recovery":
		pass.trace.Limits.SourceLimitReason = pass.profile.CeilingSource
	default:
		if pass.req.Client.Download && pass.profile.CeilingSource != "" {
			pass.trace.Limits.SourceLimitReason = "offline download profile"
		}
	}
	if pass.req.Client.BroadcastBitrateKbps > 0 {
		pass.trace.Limits.BroadcastBitrateKbps = pass.req.Client.BroadcastBitrateKbps
		pass.trace.Limits.BroadcastSourceMaxHeight = max(releasepolicy.ChannelSourceMaxHeight, pass.req.Client.ChannelPreloadMaxHeight())
	}
	if debuggate.Enabled(pass.ctx, s.logger()) {
		s.logger().Debug("resolver: resolve start",
			"title_key", pass.title.Key,
			"speculative", pass.trace.Speculative,
			"failover", pass.hasFailoverExclude,
			"excluded_ids", len(pass.req.Exclude),
			"set_aside_slow_ids", len(pass.req.SetAsideSlow),
			"excluded_content", len(pass.req.ExcludeReleases),
			"has_preference", pass.req.Prefer != "",
			"preferred_only", pass.req.PreferredOnly,
		)
	}
	pass.tracing = true
	return nextStage
}

// choosePin collects the releases this pass must skip and the owner's pin,
// if it applies.
func (pass *resolvePass) choosePin() passAnswer {
	s := pass.s
	pass.exclude = make(map[string]bool, len(pass.req.Exclude))
	for _, id := range pass.req.Exclude {
		pass.exclude[id] = true
	}
	if pass.route != nil && pass.route.fallback && pass.route.failedPreference != "" {
		pass.exclude[pass.route.failedPreference] = true
		pass.failedPreference = pass.route.failedPreference
	}
	pass.skipIDs = pass.exclude
	if len(pass.req.SetAsideSlow) > 0 {
		pass.skipIDs = make(map[string]bool, len(pass.exclude)+len(pass.req.SetAsideSlow))
		for id := range pass.exclude {
			pass.skipIDs[id] = true
		}
		for _, id := range pass.req.SetAsideSlow {
			pass.skipIDs[id] = true
		}
	}

	if override, ok := s.sourceOverrideFor(pass.req); ok {
		pass.hasOverride = true
		attemptCtx, cancel := pass.ctx, func() {}
		if override.Mode == preferSource {
			attemptCtx, cancel = context.WithTimeout(pass.ctx, 8*time.Second)
		}
		res, err := s.attemptSourceOverride(attemptCtx, override, pass.req, pass.profile, &pass.trace)
		cancel()
		if res != nil {
			pass.trace.PinStatus = "source override used"
			pass.selector, pass.slotRelease = pass.req.Prefer, res.Release.ID
			return answered(res, nil)
		}
		if ctxErr := pass.ctx.Err(); ctxErr != nil {
			return answered(nil, ctxErr)
		}
		if override.Mode == onlySource {
			pass.trace.Err = err.Error()
			return answered(nil, fmt.Errorf("%w: %w", core.ErrSourceOverrideUnavailable, err))
		}
		pass.trace.PinStatus = "preferred source override unavailable"
		pass.trace.Err = ""
	}

	// A preferred pin leads Auto unless it already failed. A strict pin
	// retains its existing precedence relative to saved viewer choices.
	var pinNote string
	pass.pin, pinNote = s.pinForResolve(pass.req)
	if pass.pin != nil && !pass.route.allowsExplicit(pass.pin.Release) {
		pass.pin, pinNote = nil, ""
	}
	if pass.pin == nil && pinNote == pinSkippedByRoutingNote {
		s.notePinSkippedByRouting(pass.ctx, pass.req, pinNote)
	}
	if pass.route != nil && pass.route.fallback && pass.route.pinStatus != "" && pinNote == "" {
		pinNote = pass.route.pinStatus
	}
	if pass.pin != nil {
		core.NotePrivate(pass.ctx, []core.Release{pass.pin.Release}) // a stored pin's privacy counts after a restart
	}
	pass.allowScreenEncodeLimit = pass.allowScreenEncodeLimit && (pass.pin == nil || pass.pin.Fallback)
	pass.trace.PinStatus = pinNote
	if pass.pin != nil && pass.pin.Fallback && (pass.exclude[pass.pin.Release.ID] || pass.exclusions.MatchesContent(pass.pin.Release)) {
		// This playback already tried the preference; do not record a
		// second outcome for it.
		pass.trace.PinStatus = "skipped: preferred release already tried"
		pass.failedPreference = pass.pin.Release.ID
		pass.pin = nil
	}
	return nextStage
}

// tryPin plays the owner's pin.
func (pass *resolvePass) tryPin() passAnswer {
	// The owner's pin leads Auto, including preferred pins before local files.
	// Saved viewer choices remain fallbacks.
	if pass.pin != nil && !pass.pin.Fallback {
		return answered(pass.resolveOwnerPin())
	}
	if pass.pin != nil {
		if res, err, done := pass.preferOwnerPin(); done {
			return answered(res, err)
		}
	}
	if pass.failedPreference != "" {
		pass.exclude[pass.failedPreference] = true
		pass.skipIDs[pass.failedPreference] = true
	}
	return nextStage
}

// tryCachedCopy answers Auto from a cached copy that already fits.
func (pass *resolvePass) tryCachedCopy() passAnswer {
	s := pass.s
	if core.IsAutoVersionSelector(pass.req.Prefer) && !pass.req.PreferredOnly && pass.pin == nil &&
		s.viewerTitleChoiceForResolve(pass.ctx, pass.req, pass.skipIDs) == nil && s.viewerShowChoiceForResolve(pass.req) == nil {
		search := s.cachedSearchRequest(pass.title)
		// A file the owner has plays before any copy Ether fetched earlier.
		mayHaveLocal := s.mayHaveLocalFileFor(pass.ctx, search)
		if mayHaveLocal {
			if answer := pass.tryLocalFile(); answer.done {
				return answer
			}
			pass.localTried = true
		}
		readLocalFiles := func(ctx context.Context) []core.Release {
			if !mayHaveLocal {
				return nil
			}
			return s.localFilesFor(ctx, search)
		}
		if res := s.resolveCachedCopyFit(pass.ctx, pass.req, search, pass.profile, readLocalFiles, &pass.trace); res != nil {
			if pass.req.Prefer != "" {
				pass.selector, pass.slotRelease = pass.req.Prefer, res.Release.ID
			}
			return answered(res, nil)
		}
	}
	return nextStage
}

// tryLocalFile plays a file the owner already has before searching.
func (pass *resolvePass) tryLocalFile() passAnswer {
	if pass.localTried {
		return nextStage
	}
	s := pass.s
	pass.search = s.explicitNumberedRequest(pass.ctx, s.searchRequest(pass.ctx, pass.title))
	mayHaveLocal := !pass.streamOnly && s.mayHaveLocalFileFor(pass.ctx, pass.search)
	needArr := !pass.req.PreferredOnly || pass.req.Prefer == "" || strings.HasPrefix(pass.req.Prefer, "arr:") || strings.HasPrefix(pass.req.Prefer, "local:") || strings.HasPrefix(pass.req.Prefer, core.VersionSelectorPrefix)
	if needArr && mayHaveLocal {
		pass.localFiles = s.localFilesFor(pass.ctx, pass.search)
	}

	pass.preferLocal = core.IsAutoVersionSelector(pass.req.Prefer)
	if pass.preferLocal && mayHaveLocal && localFirstPreparation(pass.ctx) && !pass.req.PreferredOnly && !core.DiscNavigation(pass.ctx) &&
		!channelAvailabilityCheck(pass.ctx) && (pass.route == nil || !pass.route.fallback) {
		res, complete, failedLocal := s.resolveLocalFileFirst(pass.ctx, pass.req, pass.search, pass.profile, pass.localFiles, &pass.trace)
		pass.waitForLocal = !complete
		if res != nil {
			if pass.req.Prefer != "" {
				pass.selector, pass.slotRelease = pass.req.Prefer, res.Release.ID
			}
			return answered(res, nil)
		}
		if pass.ctx.Err() != nil {
			return answered(nil, pass.ctx.Err())
		}
		if len(failedLocal) > 0 {
			pass.req.Exclude = slices.Clone(pass.req.Exclude)
			for _, id := range failedLocal {
				if !pass.exclude[id] {
					pass.exclude[id] = true
					pass.skipIDs[id] = true
					pass.req.Exclude = append(pass.req.Exclude, id)
				}
			}
			pass.localFiles = slices.DeleteFunc(pass.localFiles, func(rel core.Release) bool {
				return pass.skipIDs[rel.ID] || pass.exclusions.MatchesContent(rel)
			})
		}
	}
	return nextStage
}

// tryTitleChoice plays the version the viewer saved for this title when 3D
// is off. With 3D on, trySavedChoices considers it after ranking.
func (pass *resolvePass) tryTitleChoice() passAnswer {
	s := pass.s
	pass.threeD = releaseparse.EffectiveThreeDMode(pass.profile.ThreeDMode, pass.req.Client)
	pass.titleChoice = s.viewerTitleChoiceForResolve(pass.ctx, pass.req, pass.skipIDs)
	if pass.titleChoice != nil && (pass.streamOnly || !pass.route.allowsExplicit(pass.titleChoice.Release) || pass.threeD == core.ThreeDRequire ||
		pass.exclusions.MatchesContent(pass.titleChoice.Release)) {
		pass.titleChoice = nil
	}
	if pass.titleChoice != nil && pass.threeD == core.ThreeDOff {
		sreq := s.numberedRequest(pass.ctx, s.searchRequest(pass.ctx, pass.title), true)
		if s.rememberedChoiceRejectReason(pass.titleChoice.Release, s.withBroadcastEpisodes(pass.ctx, sreq, []core.Release{pass.titleChoice.Release}), pass.exclude) == "" {
			vResults := withRelease(nil, pass.titleChoice.Release)
			vReq := pass.req
			vReq.Prefer, vReq.PreferredOnly = pass.titleChoice.Release.ID, true
			vCtx := pass.ctx
			if pass.route != nil && !pass.route.only {
				vCtx = context.WithValue(pass.ctx, usenetRoutingKey{}, (*usenetRouting)(nil))
			}
			// Keep the Auto profile and its eligibility checks. Vela's
			// playback decisions already clear the SDR viewport for this
			// release, so skip only the soft Auto copy ranking here.
			env := rankEnv{skipAutoCopyPreference: pass.req.Client.Protocol == "vela"}
			if cands, _, rankErr := s.rankCandidatesWith(vCtx, pass.req, sreq, pass.profile, vResults, &pass.trace, "", env); rankErr == nil && len(cands) > 0 {
				if out, vErr := s.resolvePreferred(vCtx, vReq, nil, cands, &pass.trace, 1); vErr == nil && out.resolution != nil {
					if out.optimistic {
						pass.optimisticPick = true
					}
					if autoVersion(pass.req.Prefer) {
						pass.selector, pass.slotRelease = pass.req.Prefer, pass.titleChoice.Release.ID
					}
					pass.choiceReason = "your saved version choice"
					pass.rememberedVersion = true
					pass.addKnownBackups(out.resolution, cands[0])
					return answered(out.resolution, nil)
				}
				pass.choiceFailed = true
			}
		}
	}
	return nextStage
}

// loadShowChoice reads the viewer's saved version for the series and starts
// collecting releases whose health check was inconclusive.
func (pass *resolvePass) loadShowChoice() passAnswer {
	s := pass.s
	pass.showChoice = s.viewerShowChoiceForResolve(pass.req)
	if pass.streamOnly || pass.threeD == core.ThreeDRequire {
		pass.showChoice = nil
	}
	// A saved series version taller than the height this client now declares
	// (a cap it set after that pick) yields to the declared height; a series
	// row only ever records an uncapped pick.
	if pass.showChoice != nil && pass.req.Client.PreferredSourceHeight >= 720 && pass.showChoice.Profile.Height > pass.req.Client.PreferredSourceHeight {
		pass.showChoice = nil
	}

	pass.ctx, pass.inconclusive = withUnverifiedPool(pass.ctx)
	if pass.preferredOnly && !core.IsAutoVersionSelector(pass.requestedPreference) && !core.AutomaticVersion(pass.ctx) && !core.SpeculativeIndexerWork(pass.ctx) {
		pass.ctx = context.WithValue(pass.ctx, manualHealthFallbackKey{}, true)
	}
	return nextStage
}

// loadPrepared picks up a source an earlier request already verified.
func (pass *resolvePass) loadPrepared() passAnswer {
	s := pass.s
	if s.vault != nil {
		key := searchCacheKey(searchRequestFor(pass.title))
		s.mu.Lock()
		if s.searchCache[key].forgotten {
			pass.forgotten = true
			delete(s.searchCache, key)
		}
		s.mu.Unlock()
	}
	pass.prepared = preparedAutoSource(pass.ctx)
	if playbackSearch(pass.ctx) {
		if key, ok := playPickKey(pass.req); ok {
			pass.playPick = s.peekWarmPick(key)
		}
	}
	// Preserve a verified play's exact payload as ranking input even when
	// its profile has changed or another release now ranks ahead of it.
	if pass.prepared == nil && len(pass.playPick.nzb) > 0 && rememberedVersionEligible(pass.req.Client.Protocol, pass.playPick.release) &&
		(pass.playPick.verified && pass.playPick.profile != pass.profileIdentity ||
			pass.playPick.optimistic && s.recentlyVerifiedKeys(pass.ctx, s.allVerificationKeys(pass.playPick.release))) {
		pass.prepared = &core.Resolution{Title: pass.title.Key, Release: pass.playPick.release, NZB: pass.playPick.nzb,
			HealthVerified: true, ProfileIdentity: pass.playPick.profile, ResolvedAt: pass.playPick.resolvedAt}
		pass.ctx = context.WithValue(pass.ctx, preparedAutoKey{}, pass.prepared)
	}
	if pass.prepared != nil && !pass.route.allows(pass.prepared.Release) {
		pass.preparedAlternates = routedReleases(pass.ctx, pass.prepared.Alternates)
		pass.ctx = context.WithValue(pass.ctx, preparedAutoKey{}, (*core.Resolution)(nil))
		pass.prepared = nil
	}
	if pass.prepared != nil {
		core.NotePrivate(pass.ctx, []core.Release{pass.prepared.Release})
		core.NotePrivate(pass.ctx, pass.prepared.Alternates)
	}
	return nextStage
}

// resolveOwnerPin plays the pinned release and nothing else.
func (pass *resolvePass) resolveOwnerPin() (*core.Resolution, error) {
	s := pass.s
	pass.pinID = pass.pin.Release.ID
	pass.trace.Pinned = pass.pinID
	// A stored pin already has the complete source. Do not search, rescue,
	// race other releases or return alternates for automatic failover.
	var pinRelease core.Release
	reason := releasepolicy.MoviePublicationFor(pass.title, s.now()).Reject(pass.pin.Release)
	if reason == "" {
		sreq := s.numberedRequest(pass.ctx, s.searchRequest(pass.ctx, pass.title), true)
		sreq = s.withBroadcastEpisodes(pass.ctx, sreq, []core.Release{pass.pin.Release})
		_, reason = releaseparse.BroadcastMatch(pass.pin.Release, sreq)
		if reason == "" {
			pinRelease = pinPlaybackTarget(pass.pin.Release, sreq)
		}
	}
	if reason != "" {
		pass.trace.PinStatus = "rejected: " + reason
		s.notePinForClient(pass.ctx, pass.title.Key, pass.pinID, PinRejected, reason, clientDisplayName(pass.req.Client))
		failure := &core.PinnedReleaseError{Release: logredact.String(cmp.Or(pass.pin.Release.Name, pass.pinID)), Reason: reason, Cause: core.ErrReleaseIdentity}
		pass.trace.Err = failure.Error()
		return nil, failure
	}
	pass.trace.Candidates = append(pass.trace.Candidates, pinCandidateTrace(pinRelease))
	cands := []candidate{{rel: pinRelease, trace: len(pass.trace.Candidates) - 1, langOK: true}}
	if autoVersion(pass.req.Prefer) {
		pass.selector, pass.slotRelease = pass.req.Prefer, pass.pinID
	}
	pass.req.Prefer, pass.req.PreferredOnly = pass.pinID, true
	pinCtx := pass.ctx
	if pass.route != nil && !pass.route.only {
		pinCtx = context.WithValue(pass.ctx, usenetRoutingKey{}, (*usenetRouting)(nil))
	}
	out, err := s.resolvePreferred(pinCtx, pass.req, pass.pin, cands, &pass.trace, 1)
	if err != nil || out.resolution == nil {
		if pass.ctx.Err() != nil || errors.Is(err, core.ErrForegroundOnly) || errors.Is(err, core.ErrPreparing) {
			return nil, err
		}
		reason := candidateReason(&pass.trace, pass.pinID)
		if err != nil && !errors.Is(err, core.ErrNotAvailable) {
			reason = candidateErrorReason(err)
		}
		switch reason {
		case core.ErrNotAvailable.Error():
			reason = "could not fetch the release file"
		case "health: unhealthy":
			reason = "the provider could not read the file"
		}
		failure := &core.PinnedReleaseError{Release: logredact.String(cmp.Or(pass.pin.Release.Name, pass.pinID)), Reason: logredact.Source(reason), Cause: err}
		pass.trace.Err = failure.Error()
		return nil, failure
	}
	return out.resolution, nil
}

// preferOwnerPin tries a preferred release exactly as resolveOwnerPin
// tries a strict one. done reports an answer: the preference played,
// the request was cancelled, or a warm-up stopped at a source only a
// Play may open. Otherwise the outcome is on the pin and the request
// continues, unchanged, as ordinary Auto that skips the preference.
func (pass *resolvePass) preferOwnerPin() (res *core.Resolution, err error, done bool) {
	origReq, origSelector, origSlot := pass.req, pass.selector, pass.slotRelease
	res, err = pass.resolveOwnerPin()
	if err == nil || pass.ctx.Err() != nil || errors.Is(err, core.ErrForegroundOnly) {
		return res, err, true
	}
	errors.As(err, &pass.pinFailure)
	id := pass.pin.Release.ID
	reason := candidateReason(&pass.trace, id)
	if pass.trace.PinStatus != "" {
		reason = pass.trace.PinStatus
	}
	pass.req, pass.selector, pass.slotRelease = origReq, origSelector, origSlot
	pass.trace.Err, pass.trace.Pinned = "", ""
	pass.trace.PinStatus = "fell back: " + reason
	pass.failedPreference = id
	pass.pin, pass.pinID = nil, ""
	pass.ctx = context.WithValue(pass.ctx, skipPreferenceKey{}, id)
	return nil, nil, false
}
