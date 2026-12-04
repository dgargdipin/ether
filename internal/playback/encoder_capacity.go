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
	"github.com/braedonsaunders/ether/internal/transcode"
)

// preferVideoCopy holds the primary while verifying compatible alternatives
// within the existing alternate preparation budget.
func (m *Manager) preferVideoCopy(ctx context.Context, s *session, profile core.QualityProfile, primary *generation, tried []string) *generation {
	mode, videoOff := m.config().Resolver.PreferDirectVersions, m.videoOff(s.caps)
	if mode == "off" && !videoOff {
		return nil
	}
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
	if !explicit || (!opts.DirectPlay && !opts.DirectStream) {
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
	if !videoOff {
		if !encoderBusy {
			releaseID := primary.releaseID()
			if reader, ok := m.deps.Resolver.(viewerChoiceReader); ok && releaseID != "" &&
				reader.ActiveViewerChoiceRelease(core.ResolveRequest{Title: s.title, Client: s.caps, User: &s.user, Prefer: s.prefer}) == releaseID {
				return nil
			}
			if mode == "only" && s.caps.PreferredSourceHeight < 720 {
				// An output cap can require encoding even when the device
				// supports the source. Use the negotiated device capabilities
				// with the delivery limits cleared to distinguish the two.
				compatOpts := opts
				compatOpts.MaxBitrateKbps, compatOpts.MaxHeight, compatOpts.MaxWidth = 0, 0, 0
				compat := transcode.Decide(info, s.caps.SourceCompatibilityCaps(), compatOpts, transcode.Policy{})
				if compat.Kind != "" && !compat.EncodesVideo(info) {
					return nil
				}
			}
		}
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
	canCopy := func(info core.MediaInfo, res *core.Resolution) bool {
		if v := info.Video(); v == nil || v.Codec == "" ||
			profile.MinHeight > 0 && warmResolutionHeight(v.Width, v.Height) < profile.MinHeight {
			return false
		}
		d := decide(info, res)
		return (opts.DirectPlay && d.Kind == core.DecisionDirectPlay) ||
			(opts.DirectStream && d.Kind != "" && d.Kind != core.DecisionDirectPlay && d.VideoCopy)
	}

	// When the primary can play, avoid spending most of the startup budget
	// proving that a different source saves an encode. Preserve the longer
	// search when a video encode is forbidden or cannot be admitted.
	budget := 1750 * time.Millisecond
	if videoOff || encoderBusy {
		budget = 3 * time.Second
	}
	ctx, cancel := context.WithTimeout(withDeferredGenerationFills(ctx), budget)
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
	var candidates []core.Release
	for _, alt := range alternates {
		if ctx.Err() != nil || len(candidates) >= failoverRaceWidth {
			break
		}
		if alt.ID == "" || alt.ID == primary.releaseID() || alt.OpensOnDemand() ||
			slices.Contains(tried, alt.ID) || alt.Info.Edition != primary.res.Release.Info.Edition {
			continue
		}
		m.mu.Lock()
		failed := m.openFailures[s.ident.key][alt.ID]
		m.mu.Unlock()
		if failed {
			continue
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
		if !canCopy(facts, &core.Resolution{Release: alt}) || !releaseMatchesTitle(alt, s.title) {
			continue
		}
		if m.releaseBlocked(ctx, alt.ID) || m.titleReleaseRejected(ctx, s.ident.key, alt) ||
			m.releaseNamesakeRejected(ctx, s, alt) {
			continue
		}
		candidates = append(candidates, alt)
	}

	verify := func(g *generation) error {
		info := g.infoSnapshot()
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case info.Estimated:
			return errors.New("video copy requires measured stream facts")
		case info.Video() == nil || info.Video().Codec == "":
			return errors.New("alternate lacks a measured video codec")
		case profile.MinHeight > 0 && warmResolutionHeight(info.Video().Width, info.Video().Height) < profile.MinHeight:
			return errors.New("alternate is below the measured video height floor")
		case !canCopy(info, g.res):
			d := decide(info, g.res)
			return fmt.Errorf("negotiated delivery cannot copy video: %s", d.Reason)
		case m.knownHardSubbed(ctx, g):
			return errors.New("alternate has hardcoded subtitles")
		case probedRequiredAudioRejection(profile, s.title, g.res.Release, info, false) != "":
			return errors.New("alternate lacks profile-required audio")
		case keepPreferredAudio && !preferredAudio(info):
			return errors.New("alternate lacks the primary's preferred audio language")
		case !m.probedAudioAcceptable(s, profile, info):
			return errors.New("alternate lacks viewer audio language")
		default:
			return nil
		}
	}
	fallback := func(size int64) core.MediaInfo { return core.MediaInfo{Size: size, Estimated: true} }
	g, _, err := m.raceGenerations(ctx, s, tried, candidates, fallback, failoverRaceWidth, verify, nil, false)
	if g == nil {
		m.log.Warn("starting video encode after copy alternate check", "session", s.id, "candidates", len(candidates), "err", err, "reason", d.Reason)
		return nil
	}
	g.res.VersionSelector = primary.res.VersionSelector
	g.res.Alternates = append([]core.Release{primary.res.Release}, primary.res.Alternates...)
	g.res.Alternates = slices.DeleteFunc(g.res.Alternates, func(alt core.Release) bool { return alt.ID == g.releaseID() })
	m.log.Info("selected alternate that copies video", "session", s.id, "release", g.releaseID())
	return g
}
