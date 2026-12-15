package playback

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// preferVideoCopy holds the primary while verifying compatible alternatives
// within the existing alternate preparation budget. It can also verify an
// alternate that avoids tone mapping a 4K source.
func (m *Manager) preferVideoCopy(ctx context.Context, s *session, profile core.QualityProfile, primary *generation, tried []string) *generation {
	videoOff := m.videoOff(s.caps)
	// A disc open keeps the authored disc it resolved. A video file that copies
	// video has no menus: swapping one in fails the disc session as
	// feature_unavailable. Phone and tablet viewports cap the height below the
	// disc's 1080p (an iPad sends 1366x1024), so the disc always "needs" a video
	// encode there; the BD-J and menu paths scale their own output instead.
	if core.DiscNavigation(ctx) {
		return nil
	}
	selection, explicit := core.PlaybackSourceDecision(ctx)
	opts := selection.Options
	if !explicit {
		return nil
	}
	// Source-specific track selections cannot be applied to another file.
	if opts.SubtitleStream >= 0 || opts.AudioStream >= 0 {
		return nil
	}
	if m.deps.Transcoder == nil || m.deps.FetchNZB == nil || primary.res == nil ||
		s.exact || !isAutoVersionSelector(s.prefer) ||
		s.caps.Download || s.caps.BroadcastBitrateKbps > 0 || core.IsBackgroundAnalysis(ctx) {
		return nil
	}

	decide := selection.Decide
	if decide == nil {
		decide = func(info core.MediaInfo, _ *core.Resolution) core.Decision {
			return m.deps.Transcoder.Decide(info, s.caps, opts)
		}
	}
	info := primary.infoSnapshot()
	d := decide(info, primary.res)
	// Subtitle burn-in is part of the requested output. Keep the selected
	// source when the encoder is needed to render its subtitle track.
	// A strict pin, or a preferred release that is playing, is not replaced.
	if d.Kind == "" || d.Kind == core.DecisionDirectPlay || d.BurnSubtitles || !d.EncodesVideo(info) || m.ownerChoiceCovers(s, primary.releaseID()) {
		return nil
	}
	slot, _ := m.deps.Transcoder.(interface{ VideoEncoderBusy(string) bool })
	encoderBusy := slot != nil && slot.VideoEncoderBusy(s.caps.MultiviewGroup)
	v := info.Video()
	avoidToneMapping := d.ToneMap && warmResolutionHeight(v.Width, v.Height) >= 2160
	canUseEncoder := !videoOff && !encoderBusy
	if (canUseEncoder && !avoidToneMapping) || (!canUseEncoder && !opts.DirectPlay && !opts.DirectStream) {
		return nil
	}
	wanted, _ := m.wantedAudioLanguages(s, profile)
	preferredAudio := func(info core.MediaInfo) bool {
		if len(wanted) == 0 {
			return false
		}
		return slices.ContainsFunc(releasepolicy.ProbedAudioLanguages(info.Streams), func(lang string) bool {
			return releaseparse.LanguageMatch(lang, wanted[0]) != releaseparse.LanguageNoMatch
		})
	}
	keepPreferredAudio := !info.Estimated && preferredAudio(info)
	compatible := func(info core.MediaInfo, res *core.Resolution) bool {
		if v := info.Video(); v == nil || v.Codec == "" ||
			profile.MinHeight > 0 && warmResolutionHeight(v.Width, v.Height) < profile.MinHeight {
			return false
		}
		d := decide(info, res)
		if canUseEncoder && avoidToneMapping && d.Kind != "" && !d.ToneMap && !d.BurnSubtitles {
			return true
		}
		return (opts.DirectPlay && d.Kind == core.DecisionDirectPlay) ||
			(opts.DirectStream && d.Kind != "" && d.Kind != core.DecisionDirectPlay && d.VideoCopy)
	}

	ctx, cancel := context.WithTimeout(withDeferredGenerationFills(ctx), 3*time.Second)
	defer cancel()
	ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
	estimator, _ := m.deps.Resolver.(interface {
		EstimateReleaseMedia(*core.Title, core.Release, []string) core.MediaInfo
	})
	alternates := primary.res.Alternates
	if ranked, ok := m.deps.Resolver.(interface {
		PlaybackAlternates(context.Context, core.ResolveRequest, core.QualityProfile, *core.Resolution) []core.Release
	}); ok {
		user := m.effectiveResolveUser(ctx, s.user)
		req := core.ResolveRequest{Title: s.title, Client: s.caps, User: &user, Exclude: tried}
		alternates = ranked.PlaybackAlternates(ctx, req, profile, primary.res)
	}
	alternates = s.orderFallbackQuality(alternates)
	pool := make([]core.Release, 0, len(alternates))
	m.mu.Lock()
	for _, alt := range alternates {
		if alt.ID != "" && alt.ID != primary.releaseID() && !alt.OpensOnDemand() &&
			core.SameReleaseCut(alt.Info, primary.res.Release.Info) &&
			!slices.Contains(tried, alt.ID) && !m.openFailures[s.ident.key][alt.ID] {
			pool = append(pool, alt)
		}
	}
	m.mu.Unlock()
	if batcher, ok := m.deps.Resolver.(core.ReleaseBatchBlockChecker); ok && len(pool) > 0 {
		ids := make([]string, 0, len(pool))
		for _, alt := range pool {
			ids = append(ids, alt.ID)
		}
		if blocked, err := batcher.ReleasesBlocked(ctx, ids); err == nil {
			ctx = withPreloadedBlocks(ctx, blocked)
		}
	}
	ctx = m.withPreloadedReleaseProbes(ctx, pool)
	var candidates []core.Release
	for _, alt := range pool {
		if ctx.Err() != nil || len(candidates) >= failoverRaceWidth {
			break
		}
		facts, probed := m.cachedReleaseProbe(ctx, alt)
		if probed && keepPreferredAudio && !preferredAudio(facts) {
			continue
		}
		if !probed {
			if estimator == nil {
				continue
			}
			facts = estimator.EstimateReleaseMedia(s.title, alt, s.user.AudioLanguages)
		}
		if !compatible(facts, &core.Resolution{Release: alt}) || !m.releaseMatchesTitle(ctx, alt, s.title) {
			continue
		}
		if m.releaseBlocked(ctx, alt.ID) || m.titleReleaseRejected(ctx, s.ident.key, alt) ||
			m.releaseNamesakeRejected(ctx, s, alt) {
			continue
		}
		candidates = append(candidates, alt)
	}

	verify := func(_ context.Context, g *generation) error {
		info := g.infoSnapshot()
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case info.Estimated:
			return errors.New("alternate requires measured stream facts")
		case info.Video() == nil || info.Video().Codec == "":
			return errors.New("alternate lacks a measured video codec")
		case profile.MinHeight > 0 && warmResolutionHeight(info.Video().Width, info.Video().Height) < profile.MinHeight:
			return errors.New("alternate is below the measured video height floor")
		case !compatible(info, g.res):
			d := decide(info, g.res)
			return fmt.Errorf("alternate requires the same video processing: %s", d.Reason)
		case m.knownHardSubbed(ctx, g):
			return errors.New("alternate has hardcoded subtitles")
		case probedRequiredAudioRejection(profile, s.title, g.res.Release, info, false) != "":
			return errors.New("alternate lacks profile-required audio")
		case keepPreferredAudio && !info.StreamListIncomplete && !preferredAudio(info):
			return errors.New("alternate lacks the primary's preferred audio language")
		case !m.probedAudioAcceptable(s, profile, info):
			return errors.New("alternate lacks viewer audio language")
		default:
			return nil
		}
	}
	fallback := func(size int64) core.MediaInfo { return core.MediaInfo{Size: size, Estimated: true} }
	g, _, err := m.raceGenerations(ctx, s, tried, candidates, fallback, failoverRaceWidth, verify, nil, false, nil)
	if g == nil {
		m.log.Warn("keeping the selected version after checking alternatives", "session", s.id, "candidates", len(candidates), "err", err, "reason", d.Reason)
		return nil
	}
	g.res.VersionSelector = primary.res.VersionSelector
	switch {
	case canUseEncoder:
		g.res.AutoSelectionReason = core.AutoSourceSelection
	case videoOff:
		g.res.AutoSelectionReason = core.AutoEncoderDisabled
		g.res.SelectionDetail = "The higher-ranked version needed video encoding and video transcoding was disabled"
	default:
		g.res.AutoSelectionReason = core.AutoEncoderBusy
		g.res.SelectionDetail = "The higher-ranked version needed video encoding and all video encoder slots were occupied"
	}
	g.res.Alternates = append([]core.Release{primary.res.Release}, primary.res.Alternates...)
	g.res.Alternates = slices.DeleteFunc(g.res.Alternates, func(alt core.Release) bool { return alt.ID == g.releaseID() })
	m.log.Info("selected version that needs less video processing", "session", s.id, "release", g.releaseID(),
		"chosen_score", g.res.Release.Score, "previous_release", primary.releaseID(), "previous_score", primary.res.Release.Score,
		"reason", g.res.AutoSelectionReason, "primaryToneMap", d.ToneMap)
	return g
}
