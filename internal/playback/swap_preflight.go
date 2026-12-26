package playback

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func (m *Manager) videoTranscodingOff() bool {
	if m.config().Transcode.VideoTranscodingOff() {
		return true
	}
	if v, ok := m.deps.Transcoder.(interface{ VideoTranscodingOff() bool }); ok && v.VideoTranscodingOff() {
		return true
	}
	return false
}

func (m *Manager) videoOff(caps core.ClientCaps) bool {
	return caps.NoVideoTranscode || m.videoTranscodingOff()
}

func (m *Manager) sessionVideoOff(s *session) bool {
	return s.noVideoTranscodeActive() || m.videoTranscodingOff()
}

func (m *Manager) probedNeedsVideoTranscode(info core.MediaInfo, caps core.ClientCaps) (core.Decision, bool) {
	video := info.Video()
	if info.Estimated || video == nil {
		return core.Decision{}, false
	}
	if len(caps.VideoCodecs) == 0 && len(caps.Containers) == 0 && caps.MaxHeight == 0 &&
		caps.MaxBitrateKbps == 0 && len(caps.VideoMaxHeights) == 0 && len(caps.VideoMaxBitrates) == 0 &&
		caps.Product == "" && caps.Platform == "" && caps.Protocol == "" && !caps.ExplicitNoHDR {
		return core.Decision{}, false
	}
	if m.videoOff(caps) {
		caps.NoVideoTranscode = true
	}
	opts := core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}
	// Source preparation checks video copy. The broker checks the selected
	// tracks and available audio fallback when it chooses a playback path.
	originalOpts := opts
	originalOpts.MaxHeight = caps.MaxHeight
	if caps.OriginalSourceVideoCandidate(info.Container, video.Codec) && caps.OriginalPlayback.SupportsVideo(info) &&
		len(transcode.OriginalPlaybackBudgetRejection(info, caps, originalOpts, m.config().Transcode.RemoteMaxBitrateKbps)) == 0 {
		return core.Decision{Kind: core.DecisionDirectPlay, Container: info.Container, VideoCodec: video.Codec, VideoCopy: true, Reason: "original_runtime"}, false
	}
	var dec core.Decision
	if m.deps.Transcoder != nil {
		dec = m.deps.Transcoder.Decide(info, caps, opts)
	} else {
		dec = transcode.Decide(info, caps, opts, transcode.Policy{RemoteMaxBitrateKbps: m.config().Transcode.RemoteMaxBitrateKbps})
	}
	if dec.Kind == "" || dec.Kind == core.DecisionDirectPlay {
		return dec, false
	}
	if dec.VideoCopy {
		return dec, false
	}
	return dec, true
}

func (m *Manager) sourceCopyRejection(ctx context.Context, info core.MediaInfo, res *core.Resolution, caps core.ClientCaps) error {
	selection, _ := core.PlaybackSourceDecision(ctx)
	if !info.Estimated && info.Video() != nil && selection.CheckVideoCopy != nil {
		ps := &core.PlaySession{Info: info, Resolution: res}
		err := selection.CheckVideoCopy(ctx, ps)
		var noPath *frontend.NoCompatiblePathError
		if errors.Is(err, core.ErrVideoTranscodingDisabled) || errors.As(err, &noPath) {
			return err
		}
		// The final plan owns transient failures, such as a failed read of
		// track preferences. Those failures do not reject a release.
		return nil
	}
	return m.sourceCopyHint(ctx, info, res, caps)
}

// sourceCopyHint is safe during reuse checks under the playback manager lock.
func (m *Manager) sourceCopyHint(ctx context.Context, info core.MediaInfo, res *core.Resolution, caps core.ClientCaps) error {
	selection, _ := core.PlaybackSourceDecision(ctx)
	if !info.Estimated && selection.DirectPlayCheck != nil {
		var release core.Release
		if res != nil {
			release = res.Release
		}
		if reason, checked := selection.DirectPlayCheck(info, release, caps); checked {
			if reason == "" {
				return nil
			}
			return fmt.Errorf("%w (%s)", core.ErrVideoTranscodingDisabled, reason)
		}
	}
	if d, needs := m.probedNeedsVideoTranscode(info, caps); needs {
		if d.Reason == "" {
			return core.ErrVideoTranscodingDisabled
		}
		return fmt.Errorf("%w (%s)", core.ErrVideoTranscodingDisabled, d.Reason)
	}
	return nil
}

func (m *Manager) sessionNeedsVideoTranscode(ctx context.Context, s *session, g *generation, caps core.ClientCaps) bool {
	if !m.videoOff(caps) || g == nil {
		return false
	}
	info := g.infoSnapshot()
	if m.sourceCopyHint(ctx, info, g.res, caps) != nil {
		return true
	}
	if info.Estimated || info.BitrateKbps <= 0 {
		capKbps := caps.MaxBitrateKbps
		if capKbps <= 0 && caps.Remote {
			capKbps = m.config().Transcode.RemoteMaxBitrateKbps
		}
		if capKbps > 0 && g.res != nil {
			dur := info.Duration
			if dur <= 0 && s != nil && s.title != nil {
				dur = s.title.Runtime
			}
			if !sourceFitsBitrate(g.res.Release.Size, dur, info.BitrateKbps, capKbps) {
				return true
			}
		}
		if info.Estimated && g.res != nil && !rememberedCodecCurrent(g.res.Release, caps) {
			return true
		}
	}
	return false
}

// swapChecker is implemented by HLS sessions whose delivered format is
// fixed for their lifetime (a segmented-Matroska header the player never
// refetches). It is optional: other sessions accept any replacement.
type swapChecker interface {
	CheckSwap(info core.MediaInfo) error
}

// preflightSwap reports whether the session's running HLS stream can take
// g as its replacement input. It runs before a failover publishes g, so an
// incompatible candidate is released and the next one tried. The mismatch
// is specific to this session: the release is not marked bad.
func (m *Manager) preflightSwap(ctx context.Context, s *session, g *generation) error {
	if m.sessionVideoOff(s) {
		caps := s.caps
		caps.NoVideoTranscode = true
		if _, needs := m.probedNeedsVideoTranscode(g.infoSnapshot(), caps); needs {
			return core.ErrVideoTranscodingDisabled
		}
	}
	if m.deps.HLSLookup == nil {
		return nil
	}
	hls, ok := m.deps.HLSLookup(s.id)
	if !ok || hls == nil {
		return nil
	}
	c, ok := hls.(swapChecker)
	if !ok {
		return nil
	}
	if err := c.CheckSwap(g.infoSnapshot()); err != nil {
		if errors.Is(err, core.ErrVideoTranscodingDisabled) || errors.Is(err, core.ErrReplacementNeedsHardware) {
			return err
		}
		return fmt.Errorf("%w: %v", core.ErrNotAvailable, err)
	}
	if preparer, ok := hls.(interface {
		PrepareSwap(context.Context, string, core.MediaInfo, time.Duration) error
	}); ok {
		at := time.Duration(0)
		if position, ok := hls.(core.PlaybackPosition); ok {
			at = position.RequestedPosition()
		}
		if source, ok := hls.(core.RecoveryBufferSource); ok {
			b := source.RecoveryBuffer()
			if b.ReadyUntil > at && b.ReadyUntil < g.infoSnapshot().Duration {
				at = b.ReadyUntil
			}
		}
		if err := preparer.PrepareSwap(ctx, m.urlFor(g), g.infoSnapshot(), at); err != nil {
			return fmt.Errorf("%w: replacement picture preparation failed", core.ErrNotAvailable)
		}
	}
	return nil
}
