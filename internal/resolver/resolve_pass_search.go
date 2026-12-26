package resolver

import (
	"context"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// tryLibrary answers from releases Ether has kept for this title.
func (pass *resolvePass) tryLibrary() passAnswer {
	s := pass.s
	pass.hdrAuto = pass.req.Client.Protocol == "vela" && deviceHDRSourcePreference(pass.req.Client, pass.profile) && core.IsAutoVersionSelector(pass.req.Prefer)
	finishLibrary := core.SourceSelectionStage(pass.ctx, "library_sources")
	var hit *core.Resolution
	var libErr error
	pass.library, hit, pass.retryLibrary, libErr = s.libraryCandidates(pass.ctx, pass.req, pass.search, pass.profile, pass.fingerprint, &pass.trace, pass.forgotten || pass.hdrAuto || pass.prepared != nil || pass.preferLocal && (playbackSearch(pass.ctx) || len(pass.localFiles) > 0))
	finishLibrary()
	pass.library = append(pass.library, pass.localFiles...)
	if libErr != nil {
		pass.trace.Err = libErr.Error()
		return answered(nil, libErr)
	}
	if hit != nil && (pass.showChoice == nil || s.profileMatchesRelease(pass.ctx, pass.showChoice.Profile, hit.Release)) {
		pass.rememberedVersion = pass.showChoice != nil
		return answered(hit, nil)
	}
	return nextStage
}

// prepareSearch readies the early checks that run while indexers answer, and
// reads what the feeds already found.
func (pass *resolvePass) prepareSearch() passAnswer {
	s := pass.s
	if core.ExplicitPlay(pass.ctx) && playbackSearch(pass.ctx) && core.IsAutoVersionSelector(pass.req.Prefer) && !pass.req.PreferredOnly &&
		pass.pin == nil && pass.titleChoice == nil && pass.showChoice == nil && !pass.req.Client.Download && !pass.req.Client.OriginalDownload &&
		pass.req.Client.BroadcastBitrateKbps == 0 && !core.IsSpeculative(pass.ctx) && !core.IsBackgroundCheck(pass.ctx) && !core.DiscNavigation(pass.ctx) {
		pass.playChecks = &autoPlayChecks{slots: make(chan struct{}, coldPlayCheckWidth(s.resolverCfg().HealthRace))}
		pass.ctx = context.WithValue(pass.ctx, autoPlayChecksKey{}, pass.playChecks)
	}
	pass.recheckingProbe, _ = pass.ctx.Value(playProbeRecheckKey{}).(bool)
	if !pass.hasOverride && pass.titleChoice == nil && pass.pin == nil && pass.failedPreference == "" && pass.showChoice == nil &&
		!pass.hasExclude && !pass.retryLibrary && !pass.forgotten && pass.prepared == nil {
		if res := s.resolveSiloPrimary(pass.ctx, pass.req, pass.search, pass.profile, &pass.trace); res != nil {
			pass.selector, pass.slotRelease = pass.req.Prefer, res.Release.ID
			return answered(res, nil)
		}
	}
	pass.early = newSearchPreparation(pass.ctx, s, pass.req, pass.search, pass.profile, pass.pinID, pass.waitForLocal)
	pass.profileChanged = pass.prepared != nil && pass.prepared.ProfileIdentity != "" && pass.prepared.ProfileIdentity != pass.profileIdentity
	if pass.profileChanged {
		// Re-rank a fresh slate for the new profile, giving the fleet the
		// startup budget to produce a better match.
		pass.early.refreshingProfile = playbackSearch(pass.ctx) && core.IsAutoVersionSelector(pass.req.Prefer) && !pass.req.PreferredOnly
		pass.early.disabled = pass.early.disabled || !pass.early.refreshingProfile
	}
	pass.early.shareSearch = !pass.profileChanged && !pass.retryLibrary && !pass.forgotten && !pass.hasExclude && !pass.req.PreferredOnly &&
		playbackSearch(pass.ctx) && core.IsAutoVersionSelector(pass.req.Prefer) && !core.DiscNavigation(pass.ctx) &&
		!core.PlaybackAudioSearch(pass.ctx).PrefersVerifiedAudio() && !core.PlaybackAudioSearch(pass.ctx).Exhausted()
	pass.ctx = context.WithValue(pass.ctx, searchPreparationKey{}, pass.early)
	pass.searchFeed = !pass.retryLibrary && !pass.forgotten && s.discovered != nil && pass.pin == nil && pass.showChoice == nil && pass.req.Prefer == "" && !pass.hasExclude
	if pass.searchFeed {
		pass.discovered = filterOutPlaceholders(s.discovered(pass.ctx, pass.title))
		core.NotePrivate(pass.ctx, pass.discovered)
		if len(pass.discovered) > 0 {
			pass.trace.Discovery = append(pass.trace.Discovery, DiscoveryTrace{Path: "feed", Count: len(pass.discovered)})
		}
	}
	return nextStage
}

// tryReadySource answers Auto from a source known to be playable now.
func (pass *resolvePass) tryReadySource() passAnswer {
	s := pass.s
	if !pass.profileChanged && !pass.retryLibrary && !pass.forgotten && pass.pin == nil && pass.showChoice == nil && pass.titleChoice == nil && (!pass.hasExclude || pass.prepared != nil) && !pass.early.disabled && !pass.waitForLocal {
		if res := s.resolveReadyAuto(pass.ctx, pass.req, pass.search, pass.profile, pass.prepared, pass.library, pass.discovered, &pass.trace); res != nil {
			if pass.req.Prefer != "" {
				pass.selector, pass.slotRelease = pass.req.Prefer, res.Release.ID
			}
			if !pass.recheckingProbe {
				s.startSearchRefill(pass.title, pass.search, core.IndexerPurposePlayback)
			}
			return answered(res, nil)
		}
	}

	if !pass.retryLibrary && !pass.forgotten && pass.pin == nil && pass.showChoice == nil && pass.titleChoice == nil && !pass.waitForLocal &&
		playbackSearch(pass.ctx) && pass.preferLocal && !pass.req.PreferredOnly &&
		!pass.req.Client.Download && pass.req.Client.BroadcastBitrateKbps == 0 && !core.DiscNavigation(pass.ctx) && !channelAvailabilityCheck(pass.ctx) {
		if res := s.reuseVerifiedPlay(pass.ctx, pass.req, pass.search, pass.profile, pass.prepared, pass.playPick, pass.library, pass.discovered, &pass.trace); res != nil {
			pass.optimisticPick = pass.playPick.optimistic
			if pass.req.Prefer != "" {
				pass.selector, pass.slotRelease = pass.req.Prefer, res.Release.ID
			}
			return answered(res, nil)
		}
	}
	return nextStage
}

// tryFeed checks releases the feeds found, before any search.
func (pass *resolvePass) tryFeed() passAnswer {
	s := pass.s
	if len(pass.discovered) > 0 && !pass.profileChanged {
		pass.early.arrived(pass.discovered)
		pass.early.startFeed()
		// A locally verified feed answer can avoid a search. A slow feed
		// gets only 100ms head start, then keeps checking alongside search.
		if !playbackSearch(pass.ctx) && !pass.hdrAuto && len(pass.library) == 0 && len(pass.discovered) > 0 && !pass.early.disabled && !pass.early.deferValidation {
			deadline := time.NewTimer(100 * time.Millisecond)
			tick := time.NewTicker(5 * time.Millisecond)
		feedWait:
			for {
				if ready := pass.early.readyResultsAfter(0); len(ready) > 0 {
					candidates, _, rankErr := s.rankCandidatesLocal(pass.ctx, pass.req, pass.search, pass.profile, ready, &pass.trace, "", false)
					if rankErr == nil && len(candidates) > 0 && !candidates[0].fallback && !candidates[0].belowScore && candidates[0].videoPenalty == 0 && candidates[0].audio != audioConverts {
						pass.early.attach(candidates)
						candidates = groupRepostCandidates(candidates)
						idx, payload, checkErr := s.validateCandidates(pass.ctx, candidates, &pass.trace, 0)
						if checkErr == nil && idx >= 0 {
							deadline.Stop()
							tick.Stop()
							pass.trace.Winner = candidates[idx].rel.ID
							s.setAvailability(pass.ctx, int64(pass.title.Key), true, s.searchTTL())
							return answered(s.resolution(pass.title.Key, candidates, idx, payload, &pass.trace), nil)
						}
					}
					break feedWait
				}
				select {
				case <-deadline.C:
					break feedWait
				case <-pass.ctx.Done():
					deadline.Stop()
					tick.Stop()
					return answered(nil, pass.ctx.Err())
				case <-tick.C:
				}
			}
			deadline.Stop()
			tick.Stop()
		}
	}
	return nextStage
}

// decideFreshness reports missing sources and remembered "not available"
// answers, and decides whether the search may use cached results.
func (pass *resolvePass) decideFreshness() passAnswer {
	s := pass.s
	// Nothing to search at all (no enabled indexer, or debrid as the only
	// source without a torrent indexer) is a setup problem: say so instead
	// of "not available", and record nothing about the title.
	pass.offer = core.PlaybackVersionOffer(pass.ctx, pass.req.Prefer)
	if pass.prepared == nil && pass.search.AttachedKey == 0 && pass.pin == nil && pass.offer.ID == "" && len(pass.discovered) == 0 && len(pass.library) == 0 {
		if err := s.missingSources(); err != nil {
			pass.trace.Err = err.Error()
			return answered(nil, err)
		}
	}

	// Passive fast path: cached unavailable answer, unless this is a failover
	// request that already knows about specific releases, the viewer
	// picked a specific version, or the owner pinned a release.
	pass.forceFresh = pass.retryLibrary || pass.forgotten
	pass.pickedSlot = core.IsExplicitVersionSlotSelector(pass.req.Prefer)
	pass.offerFailed = pass.pickedSlot && pass.req.PreferredOnly && pass.hasExclude && pass.offer.ID != ""
	if pass.route != nil && pass.route.fallback {
		// Reuse the search completed by the Usenet pass, if available.
		pass.forceFresh = false
	} else if playbackSearch(pass.ctx) && (!pass.req.PreferredOnly || pass.pickedSlot) {
		if !pass.forceFresh && !pass.req.PreferredOnly {
			pass.ctx = context.WithValue(pass.ctx, joinColdDetailRefillKey{}, s.now())
		}
		followingSearch := pass.hasExclude && core.IsAutoVersionSelector(pass.req.Prefer) && s.activeLiveSearch(searchCacheKey(pass.search)) != nil
		// A version the viewer picked from a list names its file (the
		// offer). Once that file failed, only an equivalent copy may stand
		// in, and the known results were already checked for one. A fresh
		// fan-out waits for the slowest indexer and hid the answer for the
		// whole start budget (18 s on the lab) before failing anyway; the
		// viewer gets the plain "can't play right now" answer at once.
		pass.forceFresh = pass.forceFresh || (!followingSearch && !pass.offerFailed && s.searchNeedsRefresh(pass.ctx, pass.title, pass.search))
	} else if !pass.forceFresh && !pass.hasExclude && pass.req.Prefer == "" && pass.pin == nil && len(pass.discovered) == 0 && len(pass.library) == 0 && !s.hasRuntimeReprobe(pass.ctx, pass.title.Key) {
		if e, ok := s.getAvailability(pass.ctx, int64(pass.title.Key)); ok && !e.available {
			// With cached-only off, a remembered unavailable answer older
			// than unavailableRecheck may predate a download that has since
			// become ready: skip the fast path and fall through to a fresh
			// search. With cached-only on, the long cooloff stands.
			if s.cachedOnly() || s.now().Sub(e.checked) <= unavailableRecheck {
				if pass.route != nil {
					pass.route.cooloff = true
				}
				pass.trace.Err = "cached unavailable (cooloff)"
				return answered(nil, fmt.Errorf("%q: %w", pass.title.Title, core.ErrNotAvailable))
			}
			// The ordinary search cache may still hold a long-lived
			// non-empty result whose releases were all rejected; serving
			// it would never re-ask the indexer. Bypass it too.
			pass.forceFresh = true
		} else if !s.cachedOnly() {
			// The entry may already have expired under its own short TTL
			// (health-failed or fresh-release writes) while the search
			// cache still holds its rejected results. Peek at the last
			// unavailable check instead: within the window the remembered
			// answer still serves (without refreshing its checked time),
			// past it this Resolve rechecks with a fresh search.
			if checked, ok := s.lastUnavailableChecked(pass.ctx, int64(pass.title.Key)); ok {
				if s.now().Sub(checked) <= unavailableRecheck {
					if pass.route != nil {
						pass.route.cooloff = true
					}
					pass.trace.Err = "cached unavailable (cooloff)"
					return answered(nil, fmt.Errorf("%q: %w", pass.title.Title, core.ErrNotAvailable))
				}
				pass.forceFresh = true
			}
		}
	}

	if pass.hdrAuto && !pass.recheckingProbe {
		previous, refresh := s.preparedHDRRefresh(pass.ctx, pass.req, pass.search, pass.profile, pass.prepared)
		pass.forceFresh = pass.forceFresh || refresh
		pass.previousResults = previous
	}
	return nextStage
}

// searchIndexers asks the indexers, or reuses an answer another request paid for.
func (pass *resolvePass) searchIndexers() passAnswer {
	s := pass.s
	searchStart := time.Now()
	pass.search.Fresh = pass.forceFresh
	var cached bool
	// Disc admission already resolved a concrete, title-scoped offer. Reuse
	// that release as ranking input instead of waiting for the fleet again.
	exactChoice := core.PlaybackVersionOfferDetails(pass.ctx, pass.req.Prefer)
	if pass.req.PreferredOnly && exactChoice.ExactChoice {
		if core.DiscNavigation(pass.ctx) {
			// A different result with the same content ID must not replace
			// the concrete backup attached to this disc handle.
			pass.results = []core.Release{exactChoice.Release}
		} else {
			pass.results, _ = s.peekSearchCacheFor(pass.search)
			pass.results = withRelease(pass.results, exactChoice.Release)
		}
		cached = true
	} else if core.DiscNavigation(pass.ctx) && pass.req.PreferredOnly && pass.req.Prefer != "" {
		if rel, key, ok := s.LookupReleaseMeta(pass.req.Prefer); ok && key == pass.title.Key && releaseparse.DiscBackupFormat(rel.Name) != "" {
			pass.results = []core.Release{rel}
			cached = true
		}
	}
	pass.searchCtx = pass.ctx
	if pass.pickedSlot || (!pass.req.PreferredOnly && !pass.hasExclude && exactChoice.Release.ID == "") {
		pass.searchCtx = withSeasonSplit(pass.searchCtx, wantedAudio(pass.profile, pass.req.User, s.catalogLanguage()), pass.title)
	}
	// forceFresh=false still allows a cache miss or incomplete answer to
	// start a live search. After a listed Plex copy failed to open, check
	// known equivalents without leaving the player waiting on discovery.
	knownPlexCopies := pass.req.Client.Protocol == "plex" && pass.offerFailed && exactChoice.SameTier &&
		pass.exclusions.ID(pass.offer.ID) == core.ReleaseAlreadyTried
	if knownPlexCopies {
		pass.searchCtx = core.WithCachedIndexerSearch(pass.searchCtx)
	}
	if !cached && pass.route != nil && pass.route.fallback && pass.route.search != nil {
		pass.handoff = pass.route.search
		pass.search = pass.handoff.request
		pass.results = slices.Clone(pass.handoff.results)
		pass.early.live, pass.early.first = pass.handoff.live, pass.handoff.first
		if pass.early.live != nil {
			pass.newlyArrived = pass.early.nextResults(pass.ctx, pass.results, false)
			pass.results = append(pass.results, pass.newlyArrived...)
			pass.early.partial.Store(true)
		}
		core.NotePrivateHashes(pass.ctx, pass.handoff.private)
		if until, gap := pass.handoff.coverage.GapOnly(); gap {
			core.NoteSearchGap(pass.ctx, until)
		} else if pass.handoff.coverage.Incomplete() {
			core.NoteSearchIncomplete(pass.ctx)
		}
	} else if !cached {
		searchCtx, hitCoverage := core.WithSearchCoverage(pass.searchCtx)
		if pass.profileChanged {
			if entry, ok := s.searchEntryFor(pass.search); !ok || entry.incomplete {
				pass.forceFresh = true
			}
		}
		if pass.retryLibrary || pass.forgotten {
			// Answers another search fetched are not what this one is for.
			searchCtx = core.WithOwnSourceRequests(searchCtx)
		}
		if pass.recheckingProbe {
			searchCtx = core.WithCachedIndexerSearch(searchCtx)
		}
		if pass.recheckingProbe || knownPlexCopies {
			pass.forceFresh = false
			pass.search.Fresh = false
		}
		finishSearch := core.SourceSelectionStage(pass.ctx, "indexer_search")
		if entry, ok := s.titlePageSearchAnswer(pass.search); ok && !pass.forceFresh && playbackSearch(pass.ctx) {
			pass.search = withSearchEnrichment(pass.search, entry.req)
			pass.search.Daily = entry.req.Daily
			pass.results, cached, pass.reusedTitlePage = slices.Clone(entry.results), true, true
			core.NotePrivateHashes(searchCtx, entry.private)
			if !entry.gapUntil.IsZero() {
				core.NoteSearchGap(searchCtx, entry.gapUntil)
			}
		} else {
			pass.results, cached, pass.searchErr = s.searchWithNumbering(searchCtx, &pass.search, pass.forceFresh)
		}
		finishSearch()
		_, gapOnly := hitCoverage.GapOnly()
		pass.cachedIncomplete = cached && hitCoverage.Incomplete() && !gapOnly
	}
	if os.Getenv("ETHER_TRACE_PLAYBACK") != "" {
		s.log.Info("playback trace: resolver.searchCached",
			"key", pass.title.Key,
			"title", pass.title.Title,
			"cached", cached,
			"results", len(pass.results),
			"search_ms", time.Since(searchStart).Milliseconds(),
			"outcome", logredact.ErrorKind(pass.searchErr),
		)
	}
	path := "live-complete"
	if cached {
		path = "cache"
	} else if pass.handoff != nil {
		path = "reused-search"
	} else if pass.early.partial.Load() {
		path = "live-early"
	}
	if pass.searchErr == nil {
		pass.trace.Discovery = append(pass.trace.Discovery, DiscoveryTrace{Path: path, Count: len(pass.results)})
	}
	pass.trace.SearchDuration = time.Since(searchStart)
	if debuggate.Enabled(pass.ctx, s.logger()) {
		s.logger().Debug("resolver: search completed",
			"title_key", pass.title.Key,
			"path", path,
			"results", len(pass.results),
			"duration_ms", pass.trace.SearchDuration.Milliseconds(),
			"outcome", logredact.ErrorKind(pass.searchErr),
		)
	}
	if pass.searchErr != nil {
		core.NoteSearchIncomplete(pass.ctx) // the search did not finish
		if pass.prepared == nil && pass.pin == nil && pass.titleChoice == nil && pass.offer.ID == "" && len(pass.discovered) == 0 && len(pass.library) == 0 {
			pass.trace.Err = pass.searchErr.Error()
			return answered(nil, pass.searchErr)
		}
		// A pin carries its full release, so it can still play while
		// the indexers are failing; the search error stands otherwise.
		pass.results = nil
	}
	return nextStage
}

// mergeResults joins the search results with every release known from
// elsewhere.
func (pass *resolvePass) mergeResults() passAnswer {
	s := pass.s
	pass.shareDiscovery = pass.route != nil && !pass.route.only && !pass.route.fallback && pass.searchErr == nil
	if pass.shareDiscovery {
		pass.searchedRows = slices.Clone(pass.results)
	}
	if pass.handoff == nil {
		s.rememberReleases(pass.title, pass.results)
		s.observeSearchResults(pass.ctx, pass.title, pass.results)
	} else {
		core.NotePrivate(pass.ctx, pass.results)
		s.rememberReleases(pass.title, pass.newlyArrived)
		s.observeReleaseSearch(pass.ctx, pass.title, pass.newlyArrived)
	}
	pass.results = append(pass.results, novelReleases(pass.results, pass.previousResults)...)
	if pass.offer.ID != "" {
		core.NotePrivate(pass.ctx, []core.Release{pass.offer})
		pass.results = withRelease(pass.results, pass.offer)
	}
	for _, r := range pass.library {
		pass.results = withRelease(pass.results, r)
	}
	for _, r := range pass.discovered {
		pass.results = withRelease(pass.results, r)
	}
	for _, r := range pass.preparedAlternates {
		pass.results = withRelease(pass.results, r)
	}
	if pass.prepared != nil {
		// Use the current indexer record when both searches know the release.
		pass.results = withRelease(pass.results, pass.prepared.Release)
		for _, alt := range pass.prepared.Alternates {
			pass.results = withRelease(pass.results, alt)
		}
	}
	if pass.titleChoice != nil && s.rememberedChoiceRejectReason(pass.titleChoice.Release, s.withBroadcastEpisodes(pass.ctx, pass.search, []core.Release{pass.titleChoice.Release}), pass.exclude) == "" {
		pass.results = withRelease(pass.results, pass.titleChoice.Release)
	}
	if pass.pin != nil {
		pass.results = withRelease(pass.results, pass.pin.Release)
	}
	return nextStage
}

// rankResults filters and orders the results, refreshing an incomplete
// cached search that left nothing to play.
func (pass *resolvePass) rankResults() passAnswer {
	s := pass.s
	var err error
	pass.config = s.resolverCfg()
	if channelAvailabilityCheck(pass.ctx) {
		pass.config.HealthRace = 1
		pass.config.OptimisticStart = false
	}
	finishRank := core.SourceSelectionStage(pass.ctx, "source_ranking")
	pass.candidates, pass.clientRejected, err = s.rankCandidates(pass.ctx, pass.req, pass.search, pass.profile, pass.results, &pass.trace, pass.pinID)
	finishRank()
	if err != nil {
		pass.trace.Err = err.Error()
		return answered(nil, err)
	}
	if (len(pass.candidates) == 0 || pass.pickedSlot) && pass.cachedIncomplete && playbackSearch(pass.ctx) && !core.CachedIndexerSearch(pass.searchCtx) {
		// An incomplete snapshot can omit the picked slot even when it
		// has candidates for Auto. Refresh before evaluating availability.
		freshResults, _, freshErr := s.searchWithNumbering(pass.searchCtx, &pass.search, true)
		if freshErr == nil && len(freshResults) > 0 {
			if pass.shareDiscovery {
				pass.searchedRows = append(slices.Clone(freshResults), novelReleases(freshResults, pass.searchedRows)...)
			}
			s.rememberReleases(pass.title, freshResults)
			s.observeReleaseSearch(pass.ctx, pass.title, freshResults)
			pass.results = append(freshResults, novelReleases(freshResults, pass.results)...)
			core.NotePrivate(pass.ctx, freshResults)
			pass.candidates, pass.clientRejected, err = s.rankCandidates(pass.ctx, pass.req, pass.search, pass.profile, pass.results, &pass.trace, pass.pinID)
			if err != nil {
				pass.trace.Err = err.Error()
				return answered(nil, err)
			}
		}
		pass.cachedIncomplete = false
	}
	// A recheck of a Play's own probe reuses the search that Play just made.
	if pass.cachedIncomplete && !pass.recheckingProbe && playbackSearch(pass.ctx) && !core.CachedIndexerSearch(pass.searchCtx) {
		s.startSearchRefill(pass.title, pass.search, core.IndexerPurposePlayback)
	}
	return nextStage
}

// followTail keeps taking results from a search that is still running when
// the first ones left nothing to play.
func (pass *resolvePass) followTail() passAnswer {
	var err error
	// Allow a failed early slate to follow the search past the startup
	// target, with one shared wait budget under the caller's play deadline.
	pass.tailEligible = pass.early.live != nil && playbackSearch(pass.ctx) && core.IsAutoVersionSelector(pass.req.Prefer) && !pass.req.PreferredOnly
	pass.lateReplacementEligible = pass.tailEligible && core.ExplicitPlay(pass.ctx) && pass.pin == nil && pass.titleChoice == nil && pass.showChoice == nil &&
		!core.IsSpeculative(pass.ctx) && !core.SpeculativeIndexerWork(pass.ctx) && !core.IsBackgroundCheck(pass.ctx) &&
		!core.DiscNavigation(pass.ctx) && !channelAvailabilityCheck(pass.ctx)
	if len(pass.candidates) == 0 && pass.tailEligible {
		pass.candidates, err = pass.nextBatch()
		if err != nil {
			pass.trace.Err = err.Error()
			return answered(nil, err)
		}
	}
	return nextStage
}

// tryLateReplacement plays a cached release a running search found after the
// tried candidates failed. It succeeds or gives up once per pass.
func (pass *resolvePass) tryLateReplacement(tried []candidate) *core.Resolution {
	s := pass.s
	if !pass.lateReplacementEligible || pass.lateReplacementTried || pass.ctx.Err() != nil {
		return nil
	}
	autoReq := pass.req
	autoReq.Prefer = pass.requestedPreference
	res, attempted := s.replaceWithLateCached(pass.ctx, autoReq, pass.search, pass.profile, pass.early.live, pass.results, tried, &pass.trace)
	pass.lateReplacementTried = attempted
	return res
}

// nextBatch ranks the next results of a search that is still running. All
// batches share one wait budget under the caller's play deadline.
func (pass *resolvePass) nextBatch() ([]candidate, error) {
	s := pass.s
	if !pass.tailEligible || pastPlayDeadlineWithUnverified(pass.ctx) || core.PlaybackAudioSearch(pass.ctx).Exhausted() {
		return nil, nil
	}
	if pass.tailCtx == nil {
		deadline := time.Now().Add(lateSearchWait)
		if shared := usenetDiscoveryDeadline(pass.ctx); !shared.IsZero() && shared.Before(deadline) {
			deadline = shared
		}
		pass.tailCtx, pass.cancelTail = context.WithDeadline(pass.ctx, deadline)
	}
	core.NoteSearchIncomplete(pass.ctx)
	for {
		start := time.Now()
		extra := pass.early.nextResults(pass.tailCtx, pass.results, pass.handoff == nil)
		pass.trace.SearchDuration += time.Since(start)
		if len(extra) == 0 || pass.ctx.Err() != nil {
			return nil, nil
		}
		pass.results = append(pass.results, extra...)
		if pass.shareDiscovery {
			pass.searchedRows = append(pass.searchedRows, extra...)
		}
		core.NotePrivate(pass.ctx, extra)
		s.rememberReleases(pass.title, extra)
		s.observeReleaseSearch(pass.ctx, pass.title, extra)
		ranked, rejected, err := s.rankCandidates(pass.ctx, pass.req, pass.search, pass.profile, extra, &pass.trace, pass.pinID)
		pass.clientRejected = pass.clientRejected || rejected
		if autoVersion(pass.early.req.Prefer) {
			ranked = pinFirst(acceptableVariantAudio(clearIdentityVariants(ranked)), pass.pinID)
		}
		if len(ranked) > 0 || err != nil {
			return ranked, err
		}
	}
}
