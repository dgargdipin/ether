package transcode

import (
	"math"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// boundHLSRateLocked applies after ramp, clamp and rung decisions are resolved.
// The manifest peak includes audio and mux overhead; it cannot also be the
// video's maxrate plus an unrestricted eight-second reservoir. Fit both the
// nominal video rate and reservoir into the published peak measurement window.
func (s *Session) boundHLSRateLocked(track int, rp *runPlan) {
	if s.proto != core.ProtocolHLS || s.liveInput || !rp.decision.EncodesVideo(s.info) ||
		(s.container != ContainerMPEGTS && s.container != ContainerFMP4) || track < 0 || track >= len(s.rungs) {
		return
	}
	peak := s.rungPeakKbpsLocked(track)
	window := s.hlsPeakWindowLocked()
	if rp.budgeted {
		peak = minPositive(peak, rp.decision.BitrateKbps)
		// Reserve at least one frame of VBV buffering at the video floor.
		fps := hlsRateFrameRate(s.info)
		video := min(core.MinUploadBudgetKbps, videoBitrate(s.info, rp.decision))
		minimumPayload := float64(video) + math.Ceil(float64(video)/fps)/window.Seconds()
		minimumPayload += float64(decisionAudioKbps(s.info, rp.decision))
		peak = max(peak, int(math.Ceil(minimumPayload*11/10))+16)
	}
	rp.rate = boundedHLSRate(s.info, rp.decision, rp.rate, peak, window)
}

func hlsRateFrameRate(info core.MediaInfo) float64 {
	if v := info.Video(); v != nil && v.FrameRate > 0 {
		return v.FrameRate
	}
	return 24
}

func boundedHLSRate(info core.MediaInfo, d core.Decision, rate rateControl, peak int, window time.Duration) rateControl {
	if peak <= 16 || window <= 0 {
		return rate
	}
	// The same 10% mux and 16kbit/s allowance used by encodedHLSPeakKbps.
	payload := float64(peak-16)*10/11 - float64(decisionAudioKbps(info, d))
	if payload <= 0 {
		return rate
	}
	video := videoBitrate(info, d)
	if rate.MaxrateKbps > 0 {
		video = min(video, rate.MaxrateKbps)
	}
	fps := hlsRateFrameRate(info)
	// x264 must have room for at least one frame. If necessary lower the
	// maxrate within the same budget instead of letting it enlarge the buffer.
	video = min(video, int(math.Floor(payload/(1+1/(fps*window.Seconds())))))
	if video <= 0 {
		return rate
	}
	buffer := int(math.Floor((payload - float64(video)) * window.Seconds()))
	existingBuffer := rate.BufsizeKbps
	if existingBuffer <= 0 {
		existingBuffer = videoBitrate(info, d) * 2
	}
	buffer = min(buffer, existingBuffer)
	if buffer <= 0 {
		return rate
	}
	rate.TargetKbps, rate.MaxrateKbps, rate.BufsizeKbps = video, video, buffer
	return rate
}
