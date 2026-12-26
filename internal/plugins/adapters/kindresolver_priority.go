package adapters

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// A preference probe has its own flight. Its misses and partial answers
// must leave the saved winner available for the next play.
type kindPriorityProbeKey struct{}

// A saved video refresh can publish a complete menu even if the saved
// source remains the best usable copy.
type kindSavedVideoRefresh struct{}

const kindVideoRetryDelay = 30 * time.Second

func (r *KindResolver) playbackOrder(ctx context.Context, pluginID string) plugins.PlaybackOrder {
	if r.mgr != nil {
		order, _ := r.mgr.KindPlaybackOrder(ctx, pluginID)
		return order
	}
	return plugins.PlaybackOrder{}
}

func releaseSourceFamily(src core.PlayableSource) string {
	src = kindstream.NormalizeNZBSource(src)
	if src.Release == nil {
		return ""
	}
	if cand := src.Release.Candidate; cand != nil && cand.PluginRelease != nil {
		return "plugin"
	}
	rel, err := releaseFromHint(*src.Release, "")
	if err != nil {
		return ""
	}
	switch rel.Protocol {
	case core.ProtocolUsenet:
		return "usenet"
	case core.ProtocolTorrent:
		return "debrid"
	}
	return ""
}

// The music plugin's WebDAV source IDs predate its playbackSources setting.
// Other direct sources can use their source-family ID directly.
func sourceRank(order plugins.PlaybackOrder, src core.PlayableSource) (int, int) {
	family := src.ID
	if family == "scene-ftp" || family == "scene-ftp-ftp" {
		family = "webdav"
	}
	release := releaseSourceFamily(src)
	if release != "" && !slices.Contains(order.Sources, family) {
		family = "releases"
	}
	rank := 0
	if order.Sources != nil {
		rank = slices.Index(order.Sources, family)
		if rank < 0 {
			rank = len(order.Sources) + 1
		}
	}
	subrank := 0
	if family == "releases" && order.Releases != nil {
		subrank = slices.Index(order.Releases, release)
		if subrank < 0 {
			subrank = len(order.Releases) + 1
		}
	}
	return rank, subrank
}

func preferredToSaved(order plugins.PlaybackOrder, candidate, saved core.PlayableSource) bool {
	rank, subrank := sourceRank(order, candidate)
	oldRank, oldSubrank := sourceRank(order, saved)
	return (order.Sources == nil || rank < len(order.Sources)) &&
		(rank < oldRank || (rank == oldRank && subrank < oldSubrank))
}

func needsPriorityProbe(order plugins.PlaybackOrder, saved core.PlayableSource) bool {
	rank, subrank := sourceRank(order, saved)
	return rank > 0 || subrank > 0
}

// higherRankedVideoKnown lets the normal ranked open reconsider a better
// picture before replaying a previous automatic fallback. The plugin's order
// and the configured source families still decide which copy leads.
func (r *KindResolver) higherRankedVideoKnown(ctx context.Context, pluginID string, item core.KindItem, partIdx *int, saved core.PlayableSource, exclude []string, order plugins.PlaybackOrder) bool {
	savedRelease := playableSourceRelease(saved, item.Title)
	height := savedRelease.Info.ResolutionTier()
	if height == 0 {
		return false
	}
	if _, paused := r.videoRetry.Admit(savedVideoRefreshKey(item, partIdx, savedRelease.ID), r.now()); !paused.IsZero() {
		return false
	}
	sources, ok, err := r.cachedCandidatesFor(ctx, item, partIdx)
	if err != nil || !ok {
		return false
	}
	savedRank, savedSubrank := sourceRank(order, saved)
	for _, src := range r.filterAndOrderCandidates(ctx, pluginID, item, sources, exclude) {
		rel := playableSourceRelease(src, item.Title)
		if rel.ID == savedRelease.ID {
			return false
		}
		rank, subrank := sourceRank(order, src)
		if (rank < savedRank || rank == savedRank && subrank <= savedSubrank) &&
			rel.Info.ResolutionTier() > height && !r.isSourceBackingOff(src) && !r.videoRetryPaused(item, partIdx, rel.ID) {
			return true
		}
	}
	return false
}

func kindVideoRetryKey(item core.KindItem, part *int, release string) string {
	return refusedKey(item.Ref, part) + "\x00" + logredact.Fingerprint(release)
}

func savedVideoRefreshKey(item core.KindItem, part *int, release string) string {
	return kindVideoRetryKey(item, part, "menu:"+release)
}

func (r *KindResolver) videoRetryPaused(item core.KindItem, part *int, release string) bool {
	_, until := r.videoRetry.Admit(kindVideoRetryKey(item, part, release), r.now())
	return !until.IsZero()
}

func (r *KindResolver) pauseHigherVideoRetry(ctx context.Context, item core.KindItem, part *int, failures []kindstream.SourceFailure, winning core.PlayableSource) {
	height := playableSourceRelease(winning, item.Title).Info.ResolutionTier()
	if height == 0 || ctx.Err() != nil {
		return
	}
	for _, failure := range failures {
		rel := playableSourceRelease(failure.Source, item.Title)
		if rel.Info.ResolutionTier() > height && !errors.Is(failure.Err, context.Canceled) {
			r.videoRetry.Pause(kindVideoRetryKey(item, part, rel.ID), r.now(), kindVideoRetryDelay)
		}
	}
}

type priorityOpen struct {
	skipReason string
	bytes      kindstream.ByteSource
	src        core.PlayableSource
	parts      []core.KindItemPart
	fallback   *priorityFallback
	err        error
}

type priorityFallback struct {
	answer   kindResolveResult
	failures []kindstream.SourceFailure
}

func startPriorityOpen(ctx context.Context, open func() priorityOpen) <-chan priorityOpen {
	done := make(chan priorityOpen)
	go func() {
		result := open()
		select {
		case done <- result:
		case <-ctx.Done():
			if result.bytes != nil {
				_ = result.bytes.Close()
			}
		}
	}()
	return done
}

func (r *KindResolver) openWithSourcePriority(ctx context.Context, rec pluginitems.KindRecord, lib core.Library, item core.KindItem, partIdx *int, accept, exclude, hostRefused []string, order plugins.PlaybackOrder, saved core.PlayableSource, expired, refreshVideo bool) (result priorityOpen, upgraded bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	savedDone := startPriorityOpen(ctx, func() priorityOpen {
		openCtx, stop := withHardTimeout(ctx, r.candidateOpenTimeout)
		defer stop()
		if expired {
			openCtx = newznab.WithVaultedPluginNZB(openCtx)
		}
		bs, err := kindstream.Open(openCtx, saved, r.kindstreamDeps(ctx, rec, lib, item, partIdx, nil))
		return priorityOpen{bytes: bs, src: saved, err: err}
	})
	budget := min(r.candidateOpenTimeout, plugins.ResolverTotal)
	if refreshVideo {
		budget = min(budget, resolver.RankedVideoLeadGrace)
	}
	if dl, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(dl)-kindPreparingDeadlineMargin)
	}
	probeCtx, stopProbe := context.WithTimeout(ctx, budget)
	defer stopProbe()
	preferredDone := startPriorityOpen(probeCtx, func() priorityOpen {
		var mode any = true
		resolveCtx := withHostRefused(probeCtx, hostRefused)
		if refreshVideo {
			mode = kindSavedVideoRefresh{}
			resolveCtx = core.WithoutLocalResponse(resolveCtx)
		}
		resolveCtx = context.WithValue(resolveCtx, kindPriorityProbeKey{}, mode)
		answer, err := r.resolveSourcesFlight(resolveCtx, rec, lib, item, partIdx, "", accept, exclude)
		if err != nil {
			return priorityOpen{err: err}
		}
		candidates := r.filterAndOrderCandidates(resolveCtx, rec.PluginID, item, answer.sources, exclude)
		savedRelease := playableSourceRelease(saved, item.Title)
		rank, subrank := sourceRank(order, saved)
		preferred := candidates[:0]
		var alternatives []core.PlayableSource
		for _, candidate := range candidates {
			rel := playableSourceRelease(candidate, item.Title)
			if r.isSourceBackingOff(candidate) || r.videoRetryPaused(item, partIdx, rel.ID) || rel.ID == savedRelease.ID {
				continue
			}
			crank, csubrank := sourceRank(order, candidate)
			betterVideo := refreshVideo && crank == rank && csubrank == subrank &&
				rel.Info.ResolutionTier() > savedRelease.Info.ResolutionTier()
			if preferredToSaved(order, candidate, saved) || betterVideo {
				preferred = append(preferred, candidate)
			} else if refreshVideo {
				alternatives = append(alternatives, candidate)
			}
		}
		var skipped *skippedSources
		if len(alternatives) > 0 {
			skipped = &skippedSources{}
		}
		bs, src, err := kindstream.OpenSources(probeCtx, preferred, r.kindstreamDeps(ctx, rec, lib, item, partIdx, skipped))
		result := priorityOpen{bytes: bs, src: src, parts: answer.parts, skipReason: answer.skipReason, err: err}
		if skipped != nil && errors.Is(err, core.ErrSourceUnavailable) && len(skipped.attempts) == len(preferred) &&
			!slices.ContainsFunc(skipped.attempts, func(f kindstream.SourceFailure) bool {
				return f.PluginAnswer() || !errors.Is(f.Err, core.ErrSourceUnavailable)
			}) {
			// Open only the alternatives that the probe did not try. The
			// discovery already published the full menu independently.
			answer.sources = alternatives
			result.fallback = &priorityFallback{answer: answer, failures: skipped.attempts}
		}
		return result
	})
	probeDeadline := probeCtx.Done()
	var skipReason string
	var fallback *priorityFallback
	for savedDone != nil || preferredDone != nil {
		select {
		case <-ctx.Done():
			if result.bytes != nil {
				_ = result.bytes.Close()
			}
			return priorityOpen{err: ctx.Err()}, false
		case result = <-savedDone:
			savedDone = nil
		case preferred := <-preferredDone:
			preferredDone, probeDeadline = nil, nil
			skipReason = preferred.skipReason
			fallback = preferred.fallback
			if preferred.err == nil {
				if result.bytes != nil {
					_ = result.bytes.Close()
				}
				return preferred, true
			}
		case <-probeDeadline:
			preferredDone, probeDeadline = nil, nil
		}
	}
	result.skipReason = skipReason
	result.fallback = fallback
	return result, false
}
