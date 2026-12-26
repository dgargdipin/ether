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
func (s *Session) boundHLSRateLocked(track, seg int, rp *runPlan) {
	if !s.boundedHLSVideo(rp.decision) || track < 0 || track >= len(s.rungs) {
		return
	}
	window := s.hlsRunPeakWindowLocked(seg)
	floor := s.velaRungSwitch && velaFloorDecision(s.info, rp.decision)
	adaptive := s.adaptiveHLS && !floor
	var peak int
	if adaptive {
		peak = s.adaptivePeakBudgetLocked(track, window)
	} else {
		peak = s.rungPeakKbpsLocked(track)
	}
	if rp.budgeted {
		peak = minPositive(peak, rp.decision.BitrateKbps)
		// Keep the video floor together with its minimum VBV window.
		fps := hlsRateFrameRate(s.info)
		video := min(core.MinUploadBudgetKbps, videoBitrate(s.info, rp.decision))
		minimumPayload := float64(video) * (1 + vbvReserveSeconds(fps)/window.Seconds())
		minimumPayload += float64(hlsAudioPeakKbps(s.info, rp.decision))
		peak = max(peak, hlsMuxKbps(minimumPayload))
	}
	if adaptive {
		rp.rate = adaptiveHLSRate(s.info, rp.decision, rp.rate, peak, window)
	} else {
		rp.rate = boundedHLSRate(s.info, rp.decision, rp.rate, peak, window)
	}
	if floor {
		rp.rate = velaFloorRate(s.info, rp.decision, rp.rate)
	}
}

// fitRunRateLocked fits the rate of a run starting at seg to its rendition's
// declared peak and the source limit. A run that starts in Vela's short
// opening needs the half-second window. When the steady window would allow
// a different rate, the run ends with the opening cuts and the next run
// encodes the steady segments at their own rate.
func (s *Session) fitRunRateLocked(track, seg int, rp *runPlan) {
	planned := *rp
	fit := func(rp *runPlan, seg int) {
		s.boundHLSRateLocked(track, seg, rp)
		if s.sourceLimitKbps > 0 && rp.decision.EncodesVideo(s.info) {
			rp.rate = boundedHLSRate(s.info, rp.decision, rp.rate, s.sourceLimitKbps, s.hlsRunPeakWindowLocked(seg))
		}
	}
	fit(rp, seg)
	end := s.velaOpeningEndLocked()
	if seg >= end || (rp.planEnd >= 0 && rp.planEnd <= end) {
		return
	}
	fit(&planned, end)
	if planned.rate != rp.rate {
		rp.planEnd = end
	}
}

func velaFloorRate(info core.MediaInfo, d core.Decision, rate rateControl) rateControl {
	if rate.TargetKbps <= 0 {
		return rate
	}
	fps := hlsRateFrameRate(info)
	if d.H264FrameRate > 0 {
		fps = d.H264FrameRate
	}
	// Limit the burst without reducing the nominal video rate, and never
	// below the minimum VBV window.
	rate.BufsizeKbps = min(rate.BufsizeKbps, max(vbvFloorKbits(rate.TargetKbps, fps), rate.TargetKbps*2/5))
	rate.Quality = false
	return rate
}

func (s *Session) boundedHLSVideo(d core.Decision) bool {
	return s.proto == core.ProtocolHLS && !s.liveInput && d.EncodesVideo(s.info) &&
		(s.container == ContainerMPEGTS || s.container == ContainerFMP4)
}

// vbvFloorSeconds is the smallest VBV window, in seconds of maxrate, that a
// capped encode may run with. The buffer bounds the largest picture, and every
// segment opens with an IDR. At the usual 5-8x I/P size ratio an IDR coded at
// the quality of its P pictures is about a quarter second of the nominal rate
// at 24 fps: 5-8% of a four-second GOP, and a third of the bits of a
// half-second Vela opening segment. A smaller buffer starves every keyframe,
// and a one-frame buffer forces per-picture CBR on every encoder; Intel's HEVC
// Main10 rate control then emits empty pictures and stops the encode (#1741).
// When the delivery budget cannot carry the nominal rate and this window, the
// target and maxrate come down instead.
const vbvFloorSeconds = 0.25

// vbvReserveSeconds is the floor in seconds of maxrate. A very slow source
// still needs room for one whole frame.
func vbvReserveSeconds(fps float64) float64 {
	if fps <= 0 {
		fps = 24
	}
	return max(vbvFloorSeconds, 1/fps)
}

// vbvFloorKbits is the smallest VBV buffer for maxrate.
func vbvFloorKbits(maxrate int, fps float64) int {
	return int(math.Ceil(float64(maxrate) * vbvReserveSeconds(fps)))
}

// vbvRateLimit is the largest maxrate whose floor-sized buffer still fits the
// payload over the peak window: maxrate + buffer/window <= payload.
func vbvRateLimit(payload, seconds, fps float64) int {
	return int(math.Floor(payload / (1 + vbvReserveSeconds(fps)/seconds)))
}

// adaptiveHLSRate gives VBR a 50% peak allowance and two seconds of target
// bits. When the delivery budget is tighter, the minimum VBV window is
// reserved first: the target and maxrate drop to fit it. The remaining
// headroom is shared between the VBR peak and a larger buffer.
func adaptiveHLSRate(info core.MediaInfo, d core.Decision, rate rateControl, peak int, window time.Duration) rateControl {
	target := videoBitrate(info, d)
	maxrate := minPositive(target*3/2, rate.MaxrateKbps)
	buffer := minPositive(target*2, rate.BufsizeKbps)
	target = min(target, maxrate)
	seconds := window.Seconds()
	payload := hlsVideoPayloadKbps(info, d, peak)
	if seconds > 0 && payload > 0 {
		fps := hlsRateFrameRate(info)
		rateLimit := vbvRateLimit(payload, seconds, fps)
		if rateLimit < 1 {
			return boundedHLSRate(info, d, rate, peak, window)
		}
		target = min(target, rateLimit)
		buffer = min(buffer, target*2)
		// Share headroom using the requested VBR peak before applying the
		// VBV-floor ceiling to the resulting maxrate.
		headroom := payload - float64(target)
		wanted := float64(maxrate-target) + float64(buffer)/seconds
		if headroom < wanted {
			maxrate = target + int(math.Floor(float64(maxrate-target)*headroom/wanted))
		}
		maxrate = min(maxrate, rateLimit)
		// Every maxrate up to rateLimit leaves at least the floor here.
		buffer = min(buffer, int(math.Floor((payload-float64(maxrate))*seconds)))
	}
	rate.TargetKbps, rate.MaxrateKbps, rate.BufsizeKbps = target, maxrate, max(1, buffer)
	return rate
}

func hlsVideoPayloadKbps(info core.MediaInfo, d core.Decision, peak int) float64 {
	// The same 10% mux and 16 kbit/s allowance used by encodedHLSPeakKbps.
	return float64(peak-16)*10/11 - float64(hlsAudioPeakKbps(info, d))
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
	payload := hlsVideoPayloadKbps(info, d, peak)
	if payload <= 0 {
		return rate
	}
	video := videoBitrate(info, d)
	if rate.MaxrateKbps > 0 {
		video = min(video, rate.MaxrateKbps)
	}
	fps := hlsRateFrameRate(info)
	if d.H264FrameRate > 0 {
		fps = d.H264FrameRate
	}
	// Keep the minimum VBV window. If necessary lower the maxrate within the
	// same budget instead of shrinking the buffer below it.
	video = min(video, vbvRateLimit(payload, window.Seconds(), fps))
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
