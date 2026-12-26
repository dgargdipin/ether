package transcode

import (
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const ladderRealtimeMargin = 1.3

// ladderCapacity is evaluated at session creation. Later samples can inform
// another session without changing this session's advertised renditions.
type ladderCapacity struct {
	manager  *Manager
	hardware *hardwareState
	request  core.HLSRequest
	protocol string
	session  string
}

func (c ladderCapacity) rejection(d core.Decision) string {
	info := c.request.Info
	v := info.Video()
	if v == nil || !d.EncodesVideo(info) || enhancementSelected(d) {
		return ""
	}
	// A rendition can first be requested after the opening segment. Include
	// decode guards that apply to a restart inside a transport-stream GOP.
	start := max(c.request.StartOffset, c.request.FirstSegmentAt, time.Nanosecond)
	spec := runSpec{Info: info, Decision: d, Protocol: c.protocol, Start: start, AdaptiveHLS: c.request.AdaptiveHLS}
	for i, device := range c.hardware.devices() {
		candidate := spec
		candidate.Accel, candidate.Features = device.hw, device.feat
		c.manager.guardDecode(&candidate, c.request.ReleaseID)
		if !candidate.usesHardwarePipeline() || i > 0 && !candidate.canGPUDecode() && !candidate.SoftwareDecode && !candidate.startupAVCHybrid() {
			continue
		}
		if reason, usable := c.route(candidate, device, i > 0); usable {
			return reason
		}
	}
	spec.Accel, spec.Features = core.HWAccel{Name: AccelNone}, c.hardware.feat
	reason, _ := c.route(spec, c.hardware, false)
	return reason
}

func (c ladderCapacity) route(spec runSpec, st *hardwareState, alternate bool) (reason string, usable bool) {
	v := spec.Info.Video()
	key, calibrates := vaapiToneKeyForState(st, spec)
	var result vaapiSpeedResult
	if calibrates {
		if measured, ok := st.vaapiSpeed.measured(key); ok {
			result = measured
		}
		if st.feat.vaapiVulkan.unavailable() && result.method.usesVulkan() {
			result.gpu, result.method = 0, ""
		}
		choice := c.manager.chooseLoadedToneRoute(spec, key, result, c.session)
		spec.vaapiToneDecision = &choice
		spec.SoftwareDecode = spec.SoftwareDecode || choice.Route == "cpu" && choice.softwareDecode
		if choice.Route == "unavailable" {
			return "tone-map route below realtime margin", true
		}
	}
	plan := planVideo(spec, v)
	encoder, hardwareEncode := spec.videoEncoder()
	pic := planPicture(spec, v, spec.Decision.VideoCodec)
	hardwareTone := hardwareToneGraph(plan)
	hardwareDecode := hasHardwareDecode(plan.inputArgs)
	if plan.err != nil || alternate && !spec.startupAVCHybrid() && pic.tonemap && !hardwareTone ||
		spec.startupAVCHybrid() && !hardwareDecode && !hardwareTone {
		return "", false
	}
	cmd := Command{
		Args:           append(plan.inputArgs, "-filter_complex", plan.graph, "-c:v", encoder),
		hardwareDevice: spec.Accel.Device, hardwareLoad: spec.hardwareLoad(),
	}
	speed := c.manager.measuredEncodeSpeed(spec, cmd)
	// The synthetic tone-map sample is Main10 HEVC. Only use its speed
	// for the route that was actually measured, with the same decode mode
	// and no extra subtitle or deinterlace work.
	if speed == 0 && calibrates && NormalizeCodec(v.Codec) == "hevc" && v.BitDepth == 10 &&
		v.Width <= key.input*16/9 && v.Height <= key.input && pic.w <= key.output*16/9+2 && pic.h <= key.output &&
		!spec.Decision.BurnSubtitles && !v.Interlaced && !v.VariableFrameRate {
		switch {
		case hardwareTone && hardwareDecode && spec.vaapiToneDecision.Route == "gpu":
			speed = spec.vaapiToneDecision.speed
		case !hardwareTone && !hardwareDecode == result.softwareDecode && spec.vaapiToneDecision.Route == "cpu" &&
			result.cpuScale == strings.Contains(plan.graph, "scale_vaapi="):
			speed = spec.vaapiToneDecision.speed
		}
	}
	if speed > 0 {
		if speed < ladderRealtimeMargin {
			return fmt.Sprintf("%s route measured %.2fx (requires %.1fx)", encoder, speed, ladderRealtimeMargin), true
		}
		return "", true
	}
	if pic.w > 1920 || pic.h > 1080 {
		switch {
		case !hardwareDecode && pic.tonemap && !hardwareTone:
			return fmt.Sprintf("%s with software decode and CPU tone mapping needs a speed measurement above 1080p", encoder), true
		case !hardwareEncode:
			return fmt.Sprintf("%s software encode needs a speed measurement above 1080p", encoder), true
		}
	}
	return "", true
}

func (c ladderCapacity) capBase(d core.Decision) (core.Decision, string) {
	reason := c.rejection(d)
	if reason == "" {
		return d, ""
	}
	spec := runSpec{Info: c.request.Info, Decision: d}
	for _, box := range []int{1080, 720, 480, 360, 240} {
		w, h := decisionOutputSize(c.request.Info.Video(), spec.Decision)
		targetW, targetH := fitRungBox(c.request.Info.Video(), box)
		if targetW >= w && targetH >= h {
			continue
		}
		spec.Decision = lowerEncodeDecision(spec, targetH, lowerQualityForSpeed)
		spec.Decision.ToneMapCalibrationMaxHeight = 0
		if c.rejection(spec.Decision) == "" {
			break
		}
	}
	// Keep a playable base even if every measured encode is below the
	// switching margin. The remaining measured-slow rungs stay unadvertised.
	return spec.Decision, reason
}
