package sessions

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func startupRecoverySurface(protocol frontend.Protocol) bool {
	return protocol == "plex" || protocol == "jellyfin" || protocol == "emby" || protocol == "vela"
}

// startupVideo describes the video the decoder received, including any resize
// on an encoded path. Direct and remux paths retain the source geometry.
func startupVideo(info core.MediaInfo, d core.Decision) (string, int) {
	v := info.Video()
	if v == nil || info.Estimated {
		return "", 0
	}
	if d.Kind == core.DecisionDirectPlay || d.VideoCopy {
		return profileName(v.Codec), v.Height
	}
	_, height := transcode.OutputGeometry(v, d.MaxHeight)
	return profileName(d.VideoCodec), height
}

const (
	startupAVCMaxHeight   = 1080
	startupAVCLowerHeight = 720
	startupAVCEncode      = "h264-encode" // separate copied input from the compatibility encode
)

func (b *Broker) noteStartupVideoFailure(ctx context.Context, s *brokerSession, explicit bool) {
	b.observeStartupVideoFailure(ctx, s, explicit, false)
}

func (b *Broker) observeStartupVideoFailure(ctx context.Context, s *brokerSession, explicit, stalled bool) {
	if s.live || s.discAuthored || s.queued || s.outgoing || s.caps.NoPlaybackTelemetry ||
		(s.public.Protocol == "vela" && s.confirmedPlayback) ||
		!startupRecoverySurface(s.public.Protocol) {
		return
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil || (ps.Experience != nil && ps.Experience.Pictured && (!stalled || ps.Watched > 0)) {
		return
	}
	if !explicit && (ps.Experience == nil || !ps.Experience.Requested || (ps.ViewOffset == nil && ps.BytesServed == 0)) {
		return
	}
	codec, height := deliveredStartupVideo(ps, s.decision)
	if codec != "" && height > 0 {
		b.rememberStartupVideoFailure(ctx, s, codec, height)
	}
}

func deliveredStartupVideo(ps *core.PlaySession, d core.Decision) (string, int) {
	if ps.DeliveryDecision != nil {
		d = *ps.DeliveryDecision
	}
	codec, height := startupVideo(ps.Info, d)
	if codec == "h264" && d.Kind == core.DecisionTranscode && !d.VideoCopy {
		codec = startupAVCEncode
	}
	return codec, height
}

func (b *Broker) noteStartupVideoSuccess(ctx context.Context, s *brokerSession) {
	if s.live || s.discAuthored || s.queued || s.outgoing || s.caps.NoPlaybackTelemetry ||
		!startupRecoverySurface(s.public.Protocol) {
		return
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil || ps.Experience == nil || !ps.Experience.Pictured || ps.Experience.PicturedAt.IsZero() {
		return
	}
	codec, height := deliveredStartupVideo(ps, s.decision)
	if codec == "" || height <= 0 {
		return
	}
	pictured := ps.Experience.PicturedAt
	b.mu.Lock()
	current := b.sessions[s.public.ID]
	if current == nil || current.playID != s.playID || !pictured.After(current.startupSuccessAt) {
		b.mu.Unlock()
		return
	}
	current.startupSuccessAt = pictured
	b.mu.Unlock()
	b.clearStartupVideoFailure(ctx, s, codec, height, pictured)
}

func (b *Broker) applyStartupRecovery(ctx context.Context, req *frontend.PlanRequest, info core.MediaInfo, decision core.Decision) bool {
	if req.Viewer == nil || req.Device.ID == "" || req.Item == 0 || req.Channel != "" ||
		req.Intent.Estimate || req.Caps.StaticRead || !startupRecoverySurface(req.Protocol) {
		return false
	}
	codec, height := startupVideo(info, decision)
	if codec == "" || height <= 0 {
		return false
	}
	key := deviceKey{viewer: req.Viewer.ID, protocol: req.Protocol, device: req.Device.ID}
	failures := b.startupVideoFailures(ctx, key)
	if len(failures) == 0 {
		return false
	}
	ceiling := startupAVCMaxHeight
	encodedFailure := failures[startupAVCEncode]
	if encodedFailure > 0 && encodedFailure <= startupAVCMaxHeight {
		ceiling = startupAVCLowerHeight
	}
	matchedCodec := codec
	failed := failures[codec]
	if codec == "h264" && (failed == 0 || encodedFailure > 0 && encodedFailure < failed) {
		matchedCodec, failed = startupAVCEncode, encodedFailure
	}
	if req.Caps.StartupAVC {
		if height <= ceiling {
			return false
		}
	} else if failed == 0 || height < failed {
		return false
	}
	if !b.forceStartupAVC(req) {
		return false
	}
	req.Caps.MaxHeight = stricterLimit(req.Caps.MaxHeight, ceiling)
	if ceiling == startupAVCLowerHeight {
		req.Intent.Options.MaxWidth = stricterLimit(req.Intent.Options.MaxWidth, 1280)
		req.Caps.MaxBitrateKbps = stricterLimit(req.Caps.MaxBitrateKbps, 4000)
	}
	if failed == 0 || height < failed {
		matchedCodec, failed = "", 0
	}
	b.playCapsLog().Info("Startup recovery overrode playback capabilities", "protocol", req.Protocol,
		"viewer", req.Viewer.ID, "device", req.Device.ID, "codec", codec, "height", height,
		"matchedCodec", matchedCodec, "failedHeight", failed, "storedFailures", failures, "recoveryMaxHeight", ceiling)
	return true
}

func (b *Broker) forceStartupAVC(req *frontend.PlanRequest) bool {
	if b.videoOff(req.Caps) || (req.Intent.AllowTranscoding != nil && !*req.Intent.AllowTranscoding) {
		return false
	}
	c := &req.Caps
	if len(c.VideoCodecs) > 0 && !c.SupportsVideo("h264") && !slices.Contains(c.TranscodeVideoCodecs, "h264") {
		return false
	}
	c.StartupAVC = true
	c.MaxHeight = stricterLimit(c.MaxHeight, startupAVCMaxHeight)
	c.MaxBitrateKbps = stricterLimit(c.MaxBitrateKbps, 10000)
	c.VideoLevels = maps.Clone(c.VideoLevels)
	if c.VideoLevels == nil {
		c.VideoLevels = make(map[string]int)
	}
	c.VideoLevels["h264"] = stricterLimit(c.VideoLevels["h264"], 41)
	c.VideoCodecs = []string{"h264"}
	c.TranscodeVideoCodecs = []string{"h264"}
	c.HDR10, c.DolbyVision, c.DolbyVisionBaseOnly = false, false, false
	c.HDRFormats, c.DVProfiles, c.DVProfileVariants = nil, nil, nil
	c.AlwaysEncodeVideo = true
	req.Intent.Options.MaxWidth = stricterLimit(req.Intent.Options.MaxWidth, 1920)
	req.Intent.Options.DirectPlay, req.Intent.Options.DirectStream = false, false
	req.Intent.Options.DisableVideoTranscode = true // Suppress optional enhancement.
	return true
}

func markStartupAVC(d *core.Decision) {
	const reason = "Used compatibility settings after a playback startup problem"
	d.StartupAVC = true
	if d.Reason == "" {
		d.Reason = reason
	} else if !strings.HasPrefix(d.Reason, reason) {
		d.Reason = reason + ". " + d.Reason
	}
}

// decideStartupAVC retains profile constraints and lowers the output height
// when required by the declared H.264 level or delivery profile.
func (b *Broker) decideStartupAVC(ps *core.PlaySession, req frontend.PlanRequest) (core.Decision, error) {
	var rejected core.Decision
	var decisionErr error
	for _, height := range []int{0, 720, 576, 480, 360, 240, 144} {
		attempt := req
		attempt.Intent.Options.MaxHeight = stricterLimit(req.Intent.Options.MaxHeight, height)
		d, err := b.decideProfileOutput(ps, attempt)
		if err != nil {
			decisionErr = err
			continue
		}
		rejected = d
		if d.Kind != core.DecisionTranscode || d.VideoCopy || d.VideoCodec != "h264" {
			continue
		}
		if d, ok := constrainedH264(d, ps.Info, attempt.Caps, true); ok {
			markStartupAVC(&d)
			return d, nil
		}
	}
	if decisionErr != nil && rejected.Kind == "" {
		return core.Decision{}, decisionErr
	}
	return core.Decision{}, &frontend.NoCompatiblePathError{RejectedPaths: []frontend.RejectedPlaybackPath{
		{Path: "video", Reasons: []string{outputRejection(rejected, ps.Info, req.Intent.AllowTranscoding)}},
	}}
}

func (b *Broker) startupAdmission(ctx context.Context) func(*core.PlaySession, *frontend.PlanRequest) (core.Decision, error) {
	return func(ps *core.PlaySession, req *frontend.PlanRequest) (core.Decision, error) {
		candidate := *req
		if !req.Caps.StartupAVC {
			b.applyStartupRecovery(ctx, &candidate, ps.Info, core.Decision{Kind: core.DecisionDirectPlay})
		}
		d, err := b.admitPlanDecision(ps, &candidate)
		if err == nil && !candidate.Caps.StartupAVC && b.applyStartupRecovery(ctx, &candidate, ps.Info, d) {
			d, err = b.admitPlanDecision(ps, &candidate)
		}
		*req = candidate
		return d, err
	}
}

// Some clients ask for the next delivery mode before stopping the first
// binding. Match the old attempt under the owner gate and treat a narrower
// delivery request as retry evidence even if its failed-stop is still in flight.
func (b *Broker) noteClientStartupRetry(ctx context.Context, req frontend.PlanRequest, ps *core.PlaySession, previousID string) {
	if !startupRecoverySurface(req.Protocol) || req.Intent.Estimate || req.Caps.StaticRead ||
		req.Intent.Queued || req.Viewer == nil || req.Item == 0 || ps.Info.Video() == nil {
		return
	}
	var previous *brokerSession
	revision := sourceRevision(ps)
	b.mu.Lock()
	for id, s := range b.sessions {
		if (previousID != "" && id != previousID) || s.public.ViewerID != req.Viewer.ID ||
			s.public.Protocol != req.Protocol || s.public.Device.ID != req.Device.ID ||
			s.public.Item != req.Item || s.outgoing || s.queued ||
			(s.playID != ps.ID && (s.sourceETag == "" || s.sourceETag != revision)) {
			continue
		}
		opts := req.Intent.Options
		if !(s.opts.DirectPlay && !opts.DirectPlay || s.opts.DirectStream && !opts.DirectStream ||
			opts.MaxHeight > 0 && (s.opts.MaxHeight == 0 || opts.MaxHeight < s.opts.MaxHeight) ||
			opts.MaxBitrateKbps > 0 && s.opts.MaxBitrateKbps > opts.MaxBitrateKbps) {
			continue
		}
		if previous != nil {
			previous = nil
			break
		}
		snapshot := *s
		previous = &snapshot
	}
	b.mu.Unlock()
	if previous != nil {
		b.noteStartupVideoFailure(ctx, previous, false)
	}
}
