package resolver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/vault"
)

type nzbOpeningBudgetKey struct{}
type observationTitleKey struct{}
type exactVersionCheckKey struct{}
type speculativeChecksKey struct{}
type healthAttemptsKey struct{}
type singleGroupHedgeKey struct{}
type releaseExclusionsKey struct{}

// One allowance follows the whole resolve through discovery, preparation and
// ranked validation. Candidate positions cannot enforce this limit because
// later search results can reorder releases already checked during discovery.
func reserveSpeculativeCheck(ctx context.Context) bool {
	if !core.IsSpeculative(ctx) {
		return true
	}
	budget, _ := ctx.Value(speculativeChecksKey{}).(*atomic.Int64)
	return budget == nil || budget.Add(1) <= speculativeHealthAttempts
}

func claimHealthAttempt(ctx context.Context) bool {
	budget, _ := ctx.Value(healthAttemptsKey{}).(*atomic.Int64)
	if budget == nil {
		return true
	}
	limit := int64(maxHealthAttempts)
	if core.IsSpeculative(ctx) && int64(speculativeHealthAttempts) < limit {
		limit = int64(speculativeHealthAttempts)
	}
	for {
		used := budget.Load()
		if used >= limit {
			return false
		}
		if budget.CompareAndSwap(used, used+1) {
			return true
		}
	}
}

// launchValidation runs one candidate check in its own goroutine: a
// per-candidate timeout over workCtx, reusing a prepared check when present,
// trying any quiet repost-group fallbacks if the leader fails, tagging the
// result with its candidate index and sending it on results.
// The caller owns workCtx cancellation and joining wg; results buffering is
// the caller's choice and is unchanged by this extraction.
func (s *Service) launchValidation(wg *sync.WaitGroup, workCtx context.Context, cand candidate, i int, finalWave bool, results chan<- validation) {
	if !claimHealthAttempt(workCtx) {
		results <- validation{index: i, err: errHealthBudget, budgetExhausted: true}
		return
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		results <- s.runValidation(workCtx, cand, i, finalWave)
	}()
}

type rankedCandidateDeadlineKey struct{}
type rankedCandidateConnectWaitKey struct{}

// runValidation starts after the caller has reserved a health check for the lead.
func (s *Service) runValidation(workCtx context.Context, cand candidate, i int, finalWave bool) validation {
	places := checkPlacesFrom(workCtx)
	runMemberCtx := func(parent context.Context, m candidate, final bool) validation {
		if m.prepared == nil && plainUsenet(m.rel) {
			if err := places.start(parent); err != nil {
				return validation{rel: m.rel, err: err}
			}
			defer places.finish()
		}
		budget := checkBudgetFor(parent, m.rel, final)
		if end := obfuscatedPlayDeadline(parent, m.rel); !end.IsZero() {
			now := time.Now()
			if ordinaryEnd := now.Add(budget); end.After(ordinaryEnd) {
				waited, _ := core.UsenetConnectWaitTime(parent)
				parent = context.WithValue(parent, rankedCandidateDeadlineKey{}, ordinaryEnd)
				parent = context.WithValue(parent, rankedCandidateConnectWaitKey{}, waited)
				budget = end.Sub(now)
			}
		}
		if end, ok := parent.Deadline(); ok && m.rel.OpensOnDemand() && m.keys.addonOrder > 0 && playbackSearch(parent) {
			budget = time.Until(end)
		}
		timeout := context.WithTimeout
		if m.rel.GrantedLocalFile() {
			timeout = func(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
				return core.WithLocalStartupTimeout(ctx, d, nil)
			}
		} else if !m.rel.OpensOnDemand() && protocolOf(m.rel) == core.ProtocolUsenet {
			timeout = func(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
				return core.WithUsenetHealthTimeout(ctx, d, nil)
			}
		}
		checkCtx, cancel := timeout(parent, budget)
		defer cancel()
		var checked validation
		if m.prepared != nil {
			checked = m.prepared.wait(checkCtx)
		} else {
			checked = s.validateOne(checkCtx, m.rel)
		}
		// Retire the losing open before publishing its result: a timeout must
		// not let the next on-demand candidate start beside it.
		cancel()
		attempt := describeCandidateCheck(checkCtx, checked)
		// A quota refusal did not check the media. Leave the health check slot
		// available for the next copy or the next release.
		if attempt.refundHealthSlot() {
			if attempts, ok := parent.Value(healthAttemptsKey{}).(*atomic.Int64); ok {
				attempts.Add(-1)
			}
		}
		return attempt.validation
	}

	var v validation
	var tried []fallbackValidation
	budgetExhausted := false
	var hedged []int

	allowHedge, _ := workCtx.Value(singleGroupHedgeKey{}).(bool)
	hedgeCandidateIdx := -1
	if allowHedge && len(cand.fallbacks) > 0 && spendsGrab(cand.rel) {
		for idx, fb := range cand.fallbacks {
			if fb.rel.OpensOnDemand() || s.isBadRelease(fb.rel) || s.recentlyFailedRelease(fb.rel) {
				continue
			}
			if sameUpload(cand.rel, fb.rel) {
				continue
			}
			hedgeCandidateIdx = idx
			break
		}
	}

	if width := coldPlayCheckWidth(s.resolverCfg().HealthRace); hedgeCandidateIdx >= 0 && coldPlay(workCtx) && width > 1 {
		members := []candidate{cand}
		positions := []int{-1}
		for pos, fb := range cand.fallbacks {
			if fb.rel.OpensOnDemand() || s.isBadRelease(fb.rel) || s.recentlyFailedRelease(fb.rel) {
				continue
			}
			cid := fb.rel.EffectiveContentID()
			if slices.ContainsFunc(members, func(m candidate) bool {
				return sameIndexedNZB(m.rel, fb.rel) || cid != "" && m.rel.EffectiveContentID() == cid
			}) {
				continue
			}
			members = append(members, fb)
			positions = append(positions, pos)
			if len(members) == width {
				break
			}
		}
		width = len(members)
		claimed := make([]bool, width)
		leadFinished := false
		out := RunRankedWindow(workCtx, RankedWindowConfig[validation]{
			Count: width, Width: width, WideWidth: width,
			OnLaunch:   func(j int) { claimed[j] = j == 0 || claimHealthAttempt(workCtx) },
			SpendsGrab: func(j int) bool { return spendsGrab(members[j].rel) },
			HedgeDelay: func(int) time.Duration { return coldPlayGrabDelay },
			Run: func(ctx context.Context, j int, _ bool) validation {
				if !claimed[j] {
					return validation{err: errHealthBudget, budgetExhausted: true}
				}
				return runMemberCtx(ctx, members[j], finalWave && positions[j] == len(cand.fallbacks)-1)
			},
			Succeeded:  func(v validation) bool { return v.healthy && v.err == nil },
			FirstReady: func(int) bool { return true },
			OnResult: func(j int, result validation) {
				if j == 0 {
					leadFinished = true
					v = result
					return
				}
				pos, fb := positions[j], members[j]
				hedged = append(hedged, pos)
				if errors.Is(result.err, errHealthBudget) {
					budgetExhausted = true
					return
				}
				if result.rel.ID != "" {
					fb.rel = result.rel
				}
				tried = append(tried, fallbackValidation{trace: fb.trace, rel: fb.rel, val: result})
				if !result.healthy || result.err != nil {
					if workCtx.Value(speculativeHealthKey{}) == nil && (result.err == nil || permanentFailure(result.err) || (!result.healthChecked && permanentGrabFailure(result.err))) {
						s.recordFailedValidation(workCtx, fb.rel, result)
					}
				}
			},
		})
		if out.Err != nil {
			return validation{index: i, err: out.Err}
		}
		if out.Winner > 0 {
			promoted := members[out.Winner]
			if out.Result.rel.ID != "" {
				promoted.rel = out.Result.rel
			}
			if leadFinished {
				tried = append(tried, fallbackValidation{trace: cand.trace, rel: cand.rel, val: v})
			}
			v = out.Result
			v.promoted, v.fallbacks = &promoted, tried
		}
	} else if hedgeCandidateIdx >= 0 {
		leadCtx, cancelLead := context.WithCancel(workCtx)
		hedgeCtx, cancelHedge := context.WithCancel(workCtx)
		var subWG sync.WaitGroup
		leadCh := make(chan validation, 1)
		var hedgeCh chan validation
		delay := s.healthHedgeDelay(cand.rel)
		if coldPlay(workCtx) {
			delay = coldPlayGrabDelay
		}
		hedgeTimer := time.NewTimer(delay)
		graceTimer := time.NewTimer(rankedSourceGrace)
		cleanup := func() {
			hedgeTimer.Stop()
			graceTimer.Stop()
			cancelLead()
			cancelHedge()
			subWG.Wait()
		}

		subWG.Add(1)
		go func() {
			defer subWG.Done()
			leadCh <- runMemberCtx(leadCtx, cand, false)
		}()

		select {
		case lv := <-leadCh:
			v = lv
		case <-workCtx.Done():
			cleanup()
			return validation{index: i, err: workCtx.Err()}
		case <-hedgeTimer.C:
			if workCtx.Err() == nil && claimHealthAttempt(workCtx) {
				hedged = append(hedged, hedgeCandidateIdx)
				fb := cand.fallbacks[hedgeCandidateIdx]
				hedgeCh = make(chan validation, 1)
				subWG.Add(1)
				go func() {
					defer subWG.Done()
					hedgeCh <- runMemberCtx(hedgeCtx, fb, finalWave && hedgeCandidateIdx == len(cand.fallbacks)-1)
				}()
			} else if workCtx.Err() == nil {
				budgetExhausted = true
			}
			var leadVal, hedgeVal *validation
			graceExpired := false
			graceTick := graceTimer.C
			for {
				if leadVal != nil && leadVal.healthy && leadVal.err == nil {
					v = *leadVal
					break
				}
				if hedgeVal != nil && hedgeVal.healthy && hedgeVal.err == nil && (leadVal != nil || graceExpired) {
					fb := cand.fallbacks[hedgeCandidateIdx]
					fbRel := fb.rel
					if hedgeVal.rel.ID != "" {
						fbRel = hedgeVal.rel
					}
					tried = append(tried, fallbackValidation{trace: fb.trace, rel: fbRel, val: *hedgeVal})
					promoted := fb
					promoted.rel = fbRel
					if leadVal != nil && !rejectsCandidate(leadVal.err) {
						tried = append(tried, fallbackValidation{trace: cand.trace, rel: cand.rel, val: *leadVal})
					}
					fv := *hedgeVal
					fv.promoted = &promoted
					fv.fallbacks = tried
					v = fv
					break
				}
				if leadVal != nil && (hedgeVal != nil || hedgeCh == nil) {
					v = *leadVal
					if hedgeVal != nil {
						fb := cand.fallbacks[hedgeCandidateIdx]
						fbRel := fb.rel
						if hedgeVal.rel.ID != "" {
							fbRel = hedgeVal.rel
						}
						if errors.Is(hedgeVal.err, errHealthBudget) {
							budgetExhausted = true
						} else {
							tried = append(tried, fallbackValidation{trace: fb.trace, rel: fbRel, val: *hedgeVal})
							if workCtx.Value(speculativeHealthKey{}) == nil && (hedgeVal.err == nil || permanentFailure(hedgeVal.err) || (!hedgeVal.healthChecked && permanentGrabFailure(hedgeVal.err))) {
								s.recordFailedValidation(workCtx, fbRel, *hedgeVal)
							}
						}
					}
					break
				}
				select {
				case lv := <-leadCh:
					leadVal = &lv
					leadCh = nil
				case hv := <-hedgeCh:
					hedgeVal = &hv
					hedgeCh = nil
				case <-graceTick:
					graceExpired = true
					graceTick = nil
				case <-workCtx.Done():
					cleanup()
					return validation{index: i, err: workCtx.Err()}
				}
			}
		}
		cleanup()
	} else {
		v = runMemberCtx(workCtx, cand, finalWave && len(cand.fallbacks) == 0)
	}

	if v.promoted == nil && (!v.healthy || v.err != nil) && !errors.Is(v.err, core.ErrPreparing) && len(cand.fallbacks) > 0 && workCtx.Err() == nil {
		if workCtx.Value(speculativeHealthKey{}) == nil && (v.err == nil || permanentFailure(v.err) || (!v.healthChecked && permanentGrabFailure(v.err))) {
			s.recordFailedValidation(workCtx, cand.rel, v)
		}
		if errors.Is(v.err, errHealthBudget) {
			budgetExhausted = true
		}
		var left []int
		for fbi := range cand.fallbacks {
			if !slices.Contains(hedged, fbi) {
				left = append(left, fbi)
			}
		}
		width := 1
		if places != nil && plainUsenet(cand.rel) {
			width = places.limit
		}
		// The first copy leaves its place to one of the others. Any further
		// copy needs a place that no other release is using.
		inherited := -1
		borrowed := map[int]bool{}
		giveBack := func(j int) {
			if j == inherited {
				inherited = -1
			}
			if borrowed[j] {
				delete(borrowed, j)
				places.leave()
			}
		}
		cutOff := inconclusiveCheck(workCtx, v)
		running := map[int]bool{}
		var interrupted []fallbackValidation
		outcomeOf := func(j int, fv validation) fallbackValidation {
			fb := cand.fallbacks[left[j]]
			if fv.rel.ID != "" {
				fb.rel = fv.rel
			}
			return fallbackValidation{trace: fb.trace, rel: fb.rel, val: fv}
		}
		out := RunRankedWindow(workCtx, RankedWindowConfig[validation]{
			Count: len(left), Width: width, WideWidth: width,
			BeforeLaunch: func(_, next, inflight int, _ time.Time, _ bool) (LaunchAction, time.Time) {
				fb := cand.fallbacks[left[next]]
				if budgetExhausted || inflight >= width || pastPlayDeadline(workCtx) && (cutOff || hasUnverified(workCtx)) {
					return LaunchHold, time.Time{}
				}
				if fb.rel.OpensOnDemand() && !core.OnDemandAllowedAt(workCtx, fb.rel, i) {
					return LaunchSkip, time.Time{}
				}
				// Skip quiet fallbacks whose cross-indexer content identity is
				// already known dead (e.g. the leader's failed grab/check).
				if s.isBadRelease(fb.rel) || s.recentlyFailedRelease(fb.rel) {
					return LaunchSkip, time.Time{}
				}
				for j := range running {
					// The running check also answers for this copy.
					if sameUpload(cand.fallbacks[left[j]].rel, fb.rel) {
						return LaunchHold, time.Time{}
					}
				}
				if inherited >= 0 && !places.borrow() {
					return LaunchHold, time.Time{}
				}
				if !claimHealthAttempt(workCtx) {
					if inherited >= 0 {
						places.leave()
					}
					budgetExhausted = true
					return LaunchHold, time.Time{}
				}
				if inherited < 0 {
					inherited = next
				} else {
					borrowed[next] = true
				}
				running[next] = true
				return LaunchAllow, time.Time{}
			},
			Run: func(ctx context.Context, j int, _ bool) validation {
				return runMemberCtx(ctx, cand.fallbacks[left[j]], finalWave && left[j] == len(cand.fallbacks)-1)
			},
			Succeeded:  func(v validation) bool { return v.healthy && v.err == nil },
			FirstReady: func(int) bool { return true },
			OnResult: func(j int, fv validation) {
				giveBack(j)
				delete(running, j)
				if errors.Is(fv.err, errHealthBudget) {
					budgetExhausted = true
					return
				}
				outcome := outcomeOf(j, fv)
				tried = append(tried, outcome)
				if fv.healthy && fv.err == nil {
					return
				}
				cutOff = cutOff || inconclusiveCheck(workCtx, fv)
				if workCtx.Value(speculativeHealthKey{}) == nil && (fv.err == nil || permanentFailure(fv.err) || (!fv.healthChecked && permanentGrabFailure(fv.err))) {
					s.recordFailedValidation(workCtx, outcome.rel, fv)
				}
			},
			OnDrop: func(j int, fv validation, recorded bool) {
				if !recorded && !errors.Is(fv.err, errHealthBudget) {
					interrupted = append(interrupted, outcomeOf(j, fv))
				}
			},
		})
		for j := range running {
			giveBack(j)
		}
		if out.Winner >= 0 {
			promoted := cand.fallbacks[left[out.Winner]]
			if out.Result.rel.ID != "" {
				promoted.rel = out.Result.rel
			}
			v = out.Result
			v.promoted, v.fallbacks = &promoted, tried
			budgetExhausted = false
		} else {
			tried = append(tried, interrupted...)
		}
		if v.promoted == nil {
			v.fallbacks = tried
			v.budgetExhausted = budgetExhausted
		}
	}
	v.index = i
	return v
}

func backgroundNextEpisode(ctx context.Context) bool {
	previous, _ := core.NextEpisodePreparation(ctx)
	return previous != 0 && core.IsBackgroundCheck(ctx)
}

func (s *Service) fetchPlaybackCandidate(ctx context.Context, rel core.Release) ([]byte, error) {
	if backgroundNextEpisode(ctx) && protocolOf(rel) != core.ProtocolTorrent {
		return nil, core.ErrForegroundOnly
	}
	if !core.PlaybackAudioSearch(ctx).Admit() {
		return nil, errHealthBudget
	}
	fetch := func(ctx context.Context, r core.Release) ([]byte, error) {
		if key := vault.KeyOf(r); key != "" && s.vault != nil && r.Protocol != core.ProtocolTorrent {
			rec, err := s.vault.Get(ctx, key)
			if err == nil && rec != nil && rec.Kind == vault.KindUsenet && len(rec.XML) > 0 {
				if rec.NZB.HasExecutablePayload() {
					return nil, core.ErrNotMediaFile
				}
				if ctx.Value(cachedFitReadKey{}) == nil {
					s.persistWrite(ctx, func(ctx context.Context) error { return s.vault.Touch(ctx, key, true) })
				}
				return rec.XML, nil
			}
			if s.indexer == nil {
				if err != nil {
					return nil, err
				}
				return nil, vault.ErrPayloadMissing
			}
		}
		if s.indexer == nil {
			return nil, core.ErrNotAvailable
		}
		return s.indexer.FetchNZB(ctx, r)
	}
	title, _ := ctx.Value(observationTitleKey{}).(*core.Title)
	if err := core.CheckPlaybackIdentity(ctx, title, rel, nil); err != nil {
		return nil, err
	}
	payload, err := s.FetchPlaybackNZB(ctx, rel, fetch)
	if err != nil {
		return payload, err
	}
	if err := core.CheckPlaybackIdentity(ctx, title, rel, payload); err != nil {
		return nil, err
	}
	return payload, nil
}

func (s *Service) validateOne(ctx context.Context, rel core.Release) (result validation) {
	playChecks, _ := ctx.Value(autoPlayChecksKey{}).(*autoPlayChecks)
	if playChecks != nil {
		select {
		case playChecks.slots <- struct{}{}:
			defer func() { <-playChecks.slots }()
		case <-ctx.Done():
			return validation{rel: rel, err: ctx.Err()}
		}
		if err := ctx.Err(); err != nil {
			return validation{rel: rel, err: err}
		}
		defer func() {
			// A discovery check can finish without ever being adopted by
			// ranked validation. Remember confirmed health failures there too.
			if ctx.Err() == nil && result.healthChecked && !result.healthCached && result.stagedHealth == nil &&
				!core.IsOwnerPinnedRelease(ctx, rel.ID) &&
				(result.err == nil && !result.healthy || permanentFailure(result.err)) {
				s.noteFailedHealth(rel.ID)
			}
		}()
	}
	if s.ExecutableRelease(rel) {
		return validation{rel: rel, err: core.ErrNotMediaFile}
	}
	defer func() { rememberVerifiedAlternate(ctx, result) }()
	if core.ExplicitPlay(ctx) && playbackSearch(ctx) && (protocolOf(rel) == core.ProtocolTorrent || (playChecks != nil && protocolOf(rel) == core.ProtocolUsenet)) {
		started := time.Now()
		defer func() {
			total := time.Since(started)
			message := "cold debrid candidate validation"
			if protocolOf(rel) == core.ProtocolUsenet {
				message = "cold Usenet candidate validation"
			}
			s.logger().DebugContext(ctx, message, "release_ref", logredact.Fingerprint(rel.ID),
				"fetch_ms", result.fetchDuration.Milliseconds(), "health_ms", result.healthDuration.Milliseconds(),
				"other_ms", max(0, total-result.fetchDuration-result.healthDuration).Milliseconds(),
				"cache_race", debrid.PlayCacheOnly(ctx), "total_ms", total.Milliseconds(),
				"outcome", logredact.ErrorKind(result.err))
		}()
	}
	defer vault.HoldRelease(s.vault, rel)()
	pinned := core.IsOwnerPinnedRelease(ctx, rel.ID)
	if !reserveSpeculativeCheck(ctx) {
		return validation{err: errHealthBudget, budgetExhausted: true}
	}
	if key := vault.KeyOf(rel); !pinned && key != "" && s.vault != nil {
		if err := s.verifyVault(ctx, key); err != nil {
			return validation{err: err}
		}
	}
	if !pinned && protocolOf(rel) == core.ProtocolUsenet && s.usenetVerdicts != nil {
		if urlKey := s.usenetVerdictURLKey(rel); urlKey != "" {
			if verdict, ok := s.usenetVerdicts.Lookup(s.now(), urlKey, "", ""); ok && !verdict.Available {
				return validation{rel: rel, err: core.ErrArticleMissing}
			}
		}
	}
	title, _ := ctx.Value(observationTitleKey{}).(*core.Title)
	var key core.RatingKey
	if title != nil {
		key = title.Key
	}
	exactTitleKey, exactCheck := ctx.Value(exactVersionCheckKey{}).(core.RatingKey)
	if !key.Valid() && exactCheck {
		key = exactTitleKey
	}

	var completeObservation func(context.Context, core.Release) error
	if title != nil && s.beginObservation != nil && vault.KeyOf(rel) == "" {
		completeObservation = s.beginObservation(ctx, title, rel)
	}
	v := validation{rel: rel}
	searchHealthKeys := s.releaseHealth.KeysForObservation(rel)
	prepared := preparedAutoSource(ctx)
	reusedPrepared := !pinned && preparedMatchesRelease(prepared, rel) && s.preparedReadyValid(ctx, key, rel, prepared.NZB)
	if reusedPrepared {
		v.nzb = bytes.Clone(prepared.NZB)
	} else {
		finishFetch := core.MeasureWait(ctx, "resolver.fetch_descriptor")
		if s.beginNZBOpening != nil && protocolOf(rel) == core.ProtocolUsenet && vault.KeyOf(rel) == "" &&
			!core.IsBackgroundCheck(ctx) && ctx.Err() == nil {
			if budget, _ := ctx.Value(nzbOpeningBudgetKey{}).(*atomic.Bool); budget != nil && (playChecks != nil || budget.CompareAndSwap(false, true)) {
				var stop func()
				ctx, stop = s.beginNZBOpening(ctx, rel.ID)
				defer stop()
			}
		}
		if end, ok := ctx.Value(rankedCandidateDeadlineKey{}).(time.Time); ok {
			waited, _ := core.UsenetConnectWaitTime(ctx)
			if base, ok := ctx.Value(rankedCandidateConnectWaitKey{}).(time.Duration); ok && waited > base {
				end = end.Add(waited - base)
			}
			grabCtx, stop := context.WithDeadline(ctx, end)
			v = s.grabCandidate(grabCtx, rel).validation
			stop()
		} else {
			v = s.grabCandidate(ctx, rel).validation
		}
		finishFetch()
	}
	if v.err == nil && debrid.IsPayload(v.nzb) && core.ExplicitPlay(ctx) && ctx.Err() == nil {
		if hook := core.PlanReady(ctx); hook != nil {
			if verdict := hook(rel.ID, v.nzb, v.fetchDuration); verdict != nil {
				started := time.Now()
				defer func() { verdict(result.healthy && result.err == nil, time.Since(started)) }()
			}
		}
	}
	if protocolOf(rel) == core.ProtocolTorrent && ctx.Err() == nil && v.err != nil {
		if exactCheck {
			ekey := versionSourceKey(exactTitleKey, rel.ID)
			switch {
			case errors.Is(v.err, core.ErrWrongContent):
				s.noteFailedGrab(ctx, titleSourceKeys(exactTitleKey, rel), "torrent cannot serve the selected title or file")
			case errors.Is(v.err, core.ErrNotCached) && !errors.Is(v.err, core.ErrDownloadLimit):
				s.noteFailedHealth(ekey)
			}
		} else if !pinned && key.Valid() && errors.Is(v.err, core.ErrWrongContent) {
			s.noteFailedGrab(ctx, titleSourceKeys(key, rel), "torrent cannot serve the selected title or file")
		}
		if !pinned && errors.Is(v.err, core.ErrNotCached) &&
			!errors.Is(v.err, core.ErrDownloadLimit) &&
			!errors.Is(v.err, core.ErrDebridThrottled) &&
			!errors.Is(v.err, core.ErrDebridAddPaced) {
			s.noteUncachedTorrent(rel)
		}
	}
	if v.err == nil {
		rel, extraKeys := s.learnGrabbedContent(ctx, key, rel, v.nzb)
		v.rel = rel
		v.extraContentKeys = extraKeys
		if s.ExecutableRelease(rel) {
			v.err = core.ErrNotMediaFile
			return v
		}
		if !pinned && title != nil && s.TitleReleaseRejected(ctx, key, rel) {
			v.err = core.ErrReleaseRejected
			return v
		}
		if !pinned && s.isBadRelease(rel, extraKeys...) {
			v.err = core.ErrReleaseRejected
			return v
		}
		if !pinned {
			if ex, _ := ctx.Value(releaseExclusionsKey{}).(core.ReleaseExclusions); ex.MatchesContent(rel) {
				v.err = core.ErrSourceUnavailable
				return v
			}
		}
		s.con.mu.Lock()
		if recent, ok := s.con.recent[rel.ID]; ok {
			recent.rel.SourceHash = rel.SourceHash
			if rel.ContentID != "" {
				recent.rel.ContentID = rel.ContentID
			}
			s.con.recent[rel.ID] = recent
		}
		s.con.mu.Unlock()
		verifyKeys := s.allVerificationKeys(rel, extraKeys...)
		if !pinned && !s.recentlyVerifiedKeys(ctx, verifyKeys) && s.recentlyFailedRelease(rel, extraKeys...) {
			v.err = core.ErrArticleMissing
			return v
		}
		if payload := core.PlexTapCandidateFrom(ctx).Payload; payload != nil && !rel.OpensOnDemand() && !rel.GrantedLocalFile() && !s.usenetVerdictRejected(rel, v.nzb) {
			payload(rel, v.nzb)
		}
		v.healthy = true
		if reusedPrepared {
			if s.usenetVerdictRejected(rel, v.nzb) {
				v.healthy = false
				v.err = core.ErrArticleMissing
				return v
			}
			verified := s.preparedPlaybackVerified(ctx, prepared, verifyKeys)
			// The quicker automatic slate can bypass slow sources only
			// on a successful health check or an existing verified payload.
			if verified || ctx.Value(verifyPreparedAutoKey{}) == nil || protocolOf(rel) != core.ProtocolUsenet {
				v.healthChecked = verified
				v.healthCached = verified
				if !verified && s.health != nil && protocolOf(rel) == core.ProtocolUsenet && core.PlaybackAudioSearch(ctx) == nil {
					s.optimisticCheck(rel, v.nzb)
				}
				return v
			}
		}
		if s.health != nil {
			v.healthChecked = true
			at := time.Now()
			reusedVerdict := false
			if !pinned && protocolOf(rel) == core.ProtocolUsenet && s.usenetVerdicts != nil {
				urlKey, nzbHash, contentID := s.usenetVerdictKeys(rel, v.nzb)
				if verdict, ok := s.usenetVerdicts.Lookup(s.now(), urlKey, nzbHash, contentID); ok {
					if !verdict.Available {
						v.healthy = false
						v.err = core.ErrArticleMissing
						return v
					}
					if s.healthTTL > 0 && !s.usenetBackingOff() {
						v.healthy = true
						v.healthCached = true
						reusedVerdict = true
					}
				}
			}
			if !reusedVerdict {
				healthCtx, cancelHealth := withHealthDeadline(ctx, minForegroundHealthCheck, rel.GrantedLocalFile())
				var evidence *core.ReleaseEvidence
				healthKeys := s.releaseHealth.KeysForObservation(rel)
				if s.releaseHealth != nil && protocolOf(rel) == core.ProtocolUsenet && playbackSearch(ctx) && s.releaseHealth.Observing() {
					healthCtx, evidence = core.WithReleaseEvidence(healthCtx)
				}
				var staged *stagedCheck
				if s.stagedHealthFor(ctx, rel, pinned) && !s.usenetBackingOff() {
					staged = s.newStagedCheck(healthCtx, rel, v.nzb, verifyKeys, extraKeys, slices.Concat(healthKeys, searchHealthKeys), evidence)
					healthCtx = core.WithStagedHealth(healthCtx, staged.request)
				}
				observationCtx := healthCtx
				backingOff := s.usenetBackingOff() && protocolOf(rel) == core.ProtocolUsenet
				if end := obfuscatedPlayDeadline(ctx, rel); !end.IsZero() && !backingOff {
					healthCtx = core.WithObfuscatedHealthBudget(healthCtx, ctx, end, func() {
						noteObfuscatedPlayCheck(ctx, rel.ID)
						observationCtx = ctx
					})
				}
				if backingOff {
					v.healthy, v.err = core.CheckReleaseHealth(healthCtx, s.health, rel.ID, v.nzb)
					if v.healthy && v.err == nil && ctx.Value(speculativeHealthKey{}) == nil {
						s.markVerifiedKeys(ctx, verifyKeys)
					}
				} else {
					v.healthy, v.healthCached, v.err = s.checkHealthCachedKeys(healthCtx, rel.ID, verifyKeys, v.nzb)
				}
				if protocolOf(rel) == core.ProtocolUsenet && !v.healthCached && errors.Is(v.err, core.ErrArticleMissing) {
					core.ReportMissingUsenetCheck(ctx, rel.ID, time.Since(at))
					if !pinned {
						// A conclusive negative applies to the same NZB even
						// when discovery ran ahead of the ranked check.
						s.recordUsenetVerdict(rel, v.nzb, false, core.ErrArticleMissing.Error())
						s.noteFailedHealth(rel.ID)
					}
				}
				if staged.started() {
					v.stagedHealth = staged.request
					if playChecks != nil {
						playChecks.noteStaged(staged.request)
					} else if series, _ := ctx.Value(savedSeriesKey{}).(*savedSeriesChecks); series != nil {
						series.stages.noteStaged(staged.request)
					}
				}
				// A staged check that passed its first stage reports once its
				// background stage ends (stagedCheck.done).
				if evidence != nil && !v.healthCached && v.stagedHealth == nil {
					s.releaseHealth.Observe(observationCtx, rel, append(healthKeys, searchHealthKeys...), v.nzb, evidence, v.err, v.healthy, false, true)
				}
				cancelHealth()
				if !v.healthCached && v.stagedHealth == nil && !pinned && ctx.Value(speculativeHealthKey{}) == nil {
					if v.healthy && v.err == nil {
						s.recordUsenetVerdict(rel, v.nzb, true, "")
					} else if (!v.healthy && v.err == nil) || permanentFailure(v.err) && !errors.Is(v.err, core.ErrArticleMissing) {
						reason := "health_unhealthy"
						if v.err != nil {
							reason = v.err.Error()
						}
						s.recordUsenetVerdict(rel, v.nzb, false, reason)
					}
				}
			}
			if v.healthy && v.err == nil && !v.healthCached {
				if completeObservation != nil {
					s.persistWrite(ctx, func(ctx context.Context) error { return completeObservation(ctx, rel) })
				} else if title != nil && s.observed != nil && vault.KeyOf(rel) == "" {
					s.persistBookkeeping(ctx, func(ctx context.Context) { s.observed(ctx, title, rel) })
				}
			}
			v.healthDuration = time.Since(at)
		}
	}
	return v
}

type candidateCheck struct {
	besideSaved       bool      // made beside a saved series version: an optimistic start uses it instead of fetching again
	retained          bool      // ownership transferred to ready-source validation
	started           time.Time // includes time spent checking during source discovery
	done              chan struct{}
	cancel            context.CancelFunc
	result            validation                       // immutable after done closes
	finished          time.Time                        // when result was set; read only after done closes
	retrySpeculative  func(context.Context) validation // foreground may admit work speculation refused
	shortLocalProbe   bool
	foregroundTorrent bool
	startNow          chan struct{} // normal validation can advance a delayed hedge
}

func (c candidate) fetchedBesideSaved() bool { return c.prepared != nil && c.prepared.besideSaved }

func (c *candidateCheck) wait(ctx context.Context) validation {
	select {
	case c.startNow <- struct{}{}:
	default:
	}
	select {
	case <-c.done:
		localProbeExpired := c.shortLocalProbe && ctx.Err() == nil &&
			!core.IsBackgroundFileProbe(ctx) && errors.Is(c.result.err, context.DeadlineExceeded)
		if c.retrySpeculative != nil && errors.Is(c.result.err, debrid.ErrPlayCacheDeferred) {
			if !debrid.PlayCacheOnly(ctx) {
				return c.retrySpeculative(ctx)
			}
			return c.result
		}
		notCachedOnDiscovery := !c.foregroundTorrent && errors.Is(c.result.err, core.ErrNotCached)
		if c.retrySpeculative != nil && (localProbeExpired || notCachedOnDiscovery || errors.Is(c.result.err, core.ErrBudgetExhausted) || errors.Is(c.result.err, core.ErrForegroundOnly) || (!core.IsSpeculative(ctx) && errors.Is(c.result.err, errHealthBudget))) {
			return c.retrySpeculative(ctx)
		}
		return c.result
	case <-ctx.Done():
		// Discovery owns this check for the same Resolve. Cancel and join it
		// before failover can launch another open; never reopen a live check.
		c.cancel()
		<-c.done
		res := c.result
		if res.healthy && res.err == nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return res
			}
			return validation{err: ctx.Err()}
		}
		// Preserve any already-fetched NZB and healthChecked state so
		// lastResort can play an inconclusive Usenet check after a timeout,
		// while reporting ctx.Err() when c.cancel() stopped the check.
		if res.err == nil || errors.Is(res.err, context.Canceled) && !errors.Is(res.err, core.ErrSourceLayoutUnknown) {
			res.err = ctx.Err()
		}
		return res
	}
}

// pendingPrep is one descriptor-preparation call running alongside the
// speculative checks. done is buffered so the goroutine can always finish;
// consumed marks that the result was already taken (or drained by close).
type pendingPrep struct {
	cancel   context.CancelFunc
	done     chan []core.Release
	consumed bool
}

// Owned by one Resolve call. Its deferred close cancels and joins speculative
// checks unless ready-source validation explicitly takes ownership.
type candidateChecks struct {
	all   []*candidateCheck
	preps []*pendingPrep
}

func (c *candidateChecks) start(ctx context.Context, s *Service, rel core.Release) *candidateCheck {
	return c.startAfter(ctx, s, rel, 0)
}

func (c *candidateChecks) startAfter(ctx context.Context, s *Service, rel core.Release, delay time.Duration) *candidateCheck {
	budget := candidateBudget
	if rel.GrantedLocalFile() {
		budget = core.LocalFileProbeTimeout(ctx)
	} else if !core.IsSpeculative(ctx) && !core.IsBackgroundCheck(ctx) {
		budget = finalCandidateBudget
	}
	var cancel context.CancelFunc
	if !rel.GrantedLocalFile() && !rel.OpensOnDemand() && protocolOf(rel) == core.ProtocolUsenet {
		ctx, cancel = core.WithUsenetHealthTimeout(context.WithoutCancel(ctx), budget+delay, nil)
	} else {
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), budget+delay)
	}
	stop := context.AfterFunc(s.bgCtx, cancel)
	f := &candidateCheck{
		started: time.Now(), done: make(chan struct{}), cancel: cancel,
		shortLocalProbe: rel.GrantedLocalFile() && core.IsBackgroundFileProbe(ctx),
	}
	if delay > 0 {
		f.startNow = make(chan struct{}, 1)
	}
	c.all = append(c.all, f)
	go func() {
		defer close(f.done)
		defer cancel()
		defer stop()
		if delay > 0 {
			timer := time.NewTimer(delay)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				f.result = validation{err: ctx.Err()}
				f.finished = time.Now()
				return
			case <-timer.C:
			case <-f.startNow:
			}
		}
		f.result = s.validateOne(ctx, rel)
		f.finished = time.Now()
	}()
	return f
}

func (c *candidateChecks) close() {
	for _, f := range c.all {
		if f.retained {
			continue
		}
		f.cancel()
	}
	for _, p := range c.preps {
		p.cancel()
	}
	for _, f := range c.all {
		if f.retained {
			continue
		}
		<-f.done
	}
	for _, p := range c.preps {
		if !p.consumed {
			<-p.done
			p.consumed = true
		}
	}
}

// grabCandidate returns the same timed attempt to both the optimistic and
// health-checked source paths. Callers still own the deadline and retries.
func (s *Service) grabCandidate(ctx context.Context, rel core.Release) sourceAttemptResult {
	started := time.Now()
	nzb, err := s.fetchPlaybackCandidate(ctx, rel)
	return describeSourceAttempt(ctx, validation{rel: rel, nzb: nzb, err: err, grabAttempted: true, fetchDuration: time.Since(started)})
}

func (s *Service) learnGrabbedContent(ctx context.Context, key core.RatingKey, rel core.Release, nzb []byte) (core.Release, []string) {
	if len(nzb) > 0 {
		rel.SourceHash = fmt.Sprintf("%x", sha256.Sum256(nzb))
	}
	return s.learnReleaseContent(ctx, key, rel, nzb)
}
