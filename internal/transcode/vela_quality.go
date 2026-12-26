package transcode

import (
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// QualitySupport is a snapshot of the local encoder and filter inventory.
// Planning must never probe hardware or start a process.
type QualitySupport struct{ HEVC, ToneMap, DolbyVision5 bool }

const (
	velaAdaptiveFloorHeight   = 240
	velaAdaptiveStereoCapKbps = 3000
)

// IsVelaAdaptiveFloor identifies the WAN fallback even for sources whose
// aspect ratio produces a shorter picture than the 240p class.
func IsVelaAdaptiveFloor(r core.HLSRung) bool {
	return strings.HasPrefix(r.ID, "240p")
}

// Also recognize a floor decision installed as the base when the client's
// initial bandwidth estimate cannot carry the next rung.
func velaFloorDecision(info core.MediaInfo, d core.Decision) bool {
	return d.EncodesVideo(info) && d.MaxHeight > 0 && d.MaxHeight <= velaAdaptiveFloorHeight &&
		videoBitrate(info, d) <= 204
}

func (m *Manager) QualitySupport() QualitySupport {
	return qualitySupportFor(m.hardware())
}

func qualitySupportFor(st *hardwareState) QualitySupport {
	if st == nil {
		return QualitySupport{}
	}
	support := QualitySupport{DolbyVision5: st.feat.hasFilter("tonemapx")}
	for _, device := range st.devices() {
		_, hw := videoEncoder("hevc", device.hw, device.feat)
		support.HEVC = support.HEVC || hw
		support.ToneMap = support.ToneMap || len(toneMapPaths(device.feat, device.hw)) > 0 || device.feat.vaapiToneMap != nil
	}
	return support
}

// VelaQualityVariants is an explicit menu, independent of the throughput-drop
// heuristics in buildRungs. Same-resolution bitrate choices are intentional.
// All bitrates here are video targets; audio is added exactly once.
func VelaQualityVariants(info core.MediaInfo, base core.Decision, caps core.ClientCaps, maxWidth, maxHeight, maxKbps int, support QualitySupport) ([]core.QualityVariant, []core.QualityLimitation) {
	return qualityVariants(info, base, caps, maxWidth, maxHeight, maxKbps, support, false, false)
}

// VelaAdaptiveSDRVariants plans the SDR alternative of an HDR master with
// the same per-rendition audio budget as the switching set.
func VelaAdaptiveSDRVariants(info core.MediaInfo, base core.Decision, caps core.ClientCaps, maxWidth, maxHeight, maxKbps int, support QualitySupport) ([]core.QualityVariant, []core.QualityLimitation) {
	return qualityVariants(info, base, caps, maxWidth, maxHeight, maxKbps, support, false, true)
}

// AdaptiveQualitySupport includes software HEVC for the lower-resolution ladder.
func (m *Manager) AdaptiveQualitySupport(info core.MediaInfo, base core.Decision) QualitySupport {
	st := m.hardware()
	support := qualitySupportFor(st)
	base.VideoCodec = "hevc"
	support.HEVC = false
	for _, device := range st.devices() {
		encoder, _ := (runSpec{Info: info, Decision: base, Accel: device.hw, Features: device.feat}).videoEncoder()
		support.HEVC = support.HEVC || encoder != "libx264"
	}
	return support
}

// AdaptiveQualityVariants stays within the decoder family and range of the
// negotiated HLS output. The explicit quality menu can offer other formats.
func AdaptiveQualityVariants(info core.MediaInfo, base core.Decision, caps core.ClientCaps, maxWidth, maxHeight, maxKbps int, support QualitySupport) ([]core.QualityVariant, []core.QualityLimitation) {
	return qualityVariants(info, base, caps, maxWidth, maxHeight, maxKbps, support, true, caps.Protocol == "vela")
}

// AdaptiveAudio gives each muxed variant the same encoded audio and sample clock.
func AdaptiveAudio(info core.MediaInfo, base core.Decision, caps core.ClientCaps) (core.Decision, bool) {
	a := pickAudio(info, base.AudioStream)
	if a == nil {
		return base, true
	}
	if losslessAudio(a) && !base.AudioCopy && (base.AudioCodec == "ac3" || base.AudioCodec == "eac3") {
		// Keep the surround output already negotiated for HLS on every rung.
		base.Kind = core.DecisionTranscode
		return base, true
	}
	if len(caps.TranscodeAudioCodecs) > 0 {
		caps.AudioCodecs = caps.TranscodeAudioCodecs
	}
	if !caps.SupportsAudio("aac") {
		return base, false
	}
	base.AudioStream = a.Index
	base.AudioCodec, base.AudioCopy = "aac", false
	base.AudioChannels, base.AudioSampleRate, base.AudioBitrateKbps = targetAudioChannels("aac", a, caps), 48000, 0
	applyAudioLimits(&base, a, caps)
	if base.AudioSampleRate == noCompatibleAudioRate {
		return base, false
	}
	base.Kind = core.DecisionTranscode
	return base, true
}

// VelaAdaptiveBaseAudio chooses the codec, layout and sample rate shared by
// every rendition in a Vela adaptive master.
func VelaAdaptiveBaseAudio(info core.MediaInfo, base core.Decision, caps core.ClientCaps, maxKbps int) (core.Decision, bool) {
	v, a := info.Video(), pickAudio(info, base.AudioStream)
	if v == nil || a == nil {
		return base, true
	}
	if len(caps.TranscodeAudioCodecs) > 0 {
		caps.AudioCodecs = caps.TranscodeAudioCodecs
	}
	channels := 2
	maxKbps = minPositive(maxKbps, caps.MaxBitrateKbps)
	if a.Channels > 2 && !caps.Remote && (maxKbps == 0 || maxKbps > velaAdaptiveStereoCapKbps) {
		channels = 6
	}
	base.AudioStream = a.Index
	width, height := displaySize(v)
	if !base.VideoCopy {
		width, height = decisionOutputSize(v, base)
	}
	video := videoBitrate(info, base)
	for _, codec := range []string{"aac", "eac3", "ac3"} {
		if !caps.SupportsAudio(codec) || segmentedAudioRefused(caps, codec) {
			continue
		}
		d := base
		d.Kind, d.AudioCodec, d.AudioCopy = core.DecisionTranscode, codec, false
		d.AudioChannels, d.AudioSampleRate, d.AudioBitrateKbps = channels, 48000, 0
		applyAudioLimits(&d, a, caps)
		if d.AudioSampleRate == noCompatibleAudioRate {
			continue
		}
		if d.AudioChannels < 6 {
			d.AudioChannels = min(d.AudioChannels, 2)
		}
		d.AudioBitrateKbps = velaAdaptiveAudioKbps(d, caps, max(height, width*9/16))
		d.BitrateKbps = video + decisionAudioKbps(info, d)
		return d, true
	}
	return base, false
}

// VelaAdaptiveSelectedAudio preserves the selected AC-3 stream across the
// entire switching set. If it needs conversion, prefer a compatible layout
// with as many of the original channels as the client can play.
func VelaAdaptiveSelectedAudio(info core.MediaInfo, base core.Decision, caps core.ClientCaps, maxKbps int) (core.Decision, bool) {
	a := pickAudio(info, base.AudioStream)
	if info.Video() == nil || a == nil || a.Codec != "ac3" {
		return VelaAdaptiveBaseAudio(info, base, caps, maxKbps)
	}
	if base.AudioCopy && caps.SupportsAudio(a.Codec) && !segmentedAudioRefused(caps, a.Codec) {
		return base, true
	}
	if len(caps.TranscodeAudioCodecs) > 0 {
		caps.AudioCodecs = caps.TranscodeAudioCodecs
	}
	best, channels := base, 0
	width, height := HLSVideoSize(info, base)
	height = max(height, width*9/16)
	for _, codec := range []string{"aac", "eac3", "ac3"} {
		if !caps.SupportsAudio(codec) || segmentedAudioRefused(caps, codec) {
			continue
		}
		d := base
		d.Kind, d.AudioCodec, d.AudioCopy = core.DecisionTranscode, codec, false
		d.AudioChannels, d.AudioSampleRate, d.AudioBitrateKbps = min(a.Channels, 6), 48000, 0
		applyAudioLimits(&d, a, caps)
		if d.AudioSampleRate == noCompatibleAudioRate || decisionAudioChannels(d, a) <= channels {
			continue
		}
		d.AudioBitrateKbps = velaAdaptiveAudioKbps(d, caps, height)
		d.BitrateKbps = videoBitrate(info, base) + decisionAudioKbps(info, d)
		best, channels = d, decisionAudioChannels(d, a)
	}
	return best, channels > 0
}

func velaAdaptiveAudioKbps(d core.Decision, caps core.ClientCaps, height int) int {
	stereo, surround := 192, 384
	switch {
	case height <= velaAdaptiveFloorHeight:
		stereo, surround = 96, 160
	case height <= 360:
		stereo, surround = 128, 192
	case height <= 720:
		stereo, surround = 160, 256
	}
	kbps := stereo
	if d.AudioChannels > 2 {
		kbps = surround
		if d.AudioCodec == "ac3" || d.AudioCodec == "eac3" {
			kbps = max(kbps, 224)
		}
	}
	return constrainedAudioBitrate(d.AudioCodec, kbps, caps.AudioLimits)
}

func qualityVariants(info core.MediaInfo, base core.Decision, caps core.ClientCaps, maxWidth, maxHeight, maxKbps int, support QualitySupport, adaptive, adaptiveAudio bool) ([]core.QualityVariant, []core.QualityLimitation) {
	v := info.Video()
	if v == nil || v.Width <= 0 || v.Height <= 0 {
		return nil, nil
	}
	var out []core.QualityVariant
	var limits []core.QualityLimitation
	codec := "h264"
	sourceRange := encodedRange(v)
	if support.HEVC && caps.SupportsVideo("hevc") &&
		(!caps.SupportsVideo("h264") || sourceRange != rangeSDR && sourceRange != rangeDV &&
			slices.Contains(caps.HDRFormats, sourceRange) && !caps.ExplicitNoHDR) {
		codec = "hevc"
	}
	dr := rangeSDR
	if adaptive {
		_, _, codec, dr = qualityMetadata(info, rung{decision: base})
		if codec != "h264" && codec != "hevc" {
			return nil, nil
		}
		if codec == "hevc" && !support.HEVC {
			return nil, []core.QualityLimitation{{Height: v.Height, Reason: "encoder_hevc_unavailable"}}
		}
		if dr == rangeDV || (codec != "hevc" && dr != rangeSDR) {
			return nil, []core.QualityLimitation{{Height: v.Height, Reason: "dynamic_range_unavailable"}}
		}
	}
	keepHDR := codec == "hevc" && sourceRange != rangeSDR && sourceRange != rangeDV && slices.Contains(caps.HDRFormats, sourceRange) && !caps.ExplicitNoHDR
	type qualityStep struct{ height, video int }
	sourceSize := false
	steps := []qualityStep{{2160, 40000}, {1080, 20000}, {1080, 12000}, {1080, 8000}, {720, 6000}, {720, 4000}, {480, 1500}, {360, 800}}
	if adaptive && caps.Protocol == "vela" {
		steps = append(steps, qualityStep{velaAdaptiveFloorHeight, 204})
	}
	// These presets start at AVC bitrates. Use HEVC budgets before
	// rejecting rungs above the encoder's ceiling, including HDR output.
	if adaptive && codec == "hevc" {
		for n := range steps {
			if steps[n].height >= 720 {
				steps[n].video = min(steps[n].video*6/10, bitrateCeiling(steps[n].height, codec))
			}
		}
	}
	var cappedVideo int
	var cappedAverage int
	if adaptive && maxKbps > 0 {
		cappedAverage = min(maxKbps*10/12, maxKbps-100)
		cappedVideo = cappedAverage - decisionAudioKbps(info, base)
	}
	// The copy clock may be unavailable even on a fast link. Offer a
	// source-size encode under the peak budget before the standard steps.
	if adaptive && base.VideoCopy {
		w, sourceHeight := displaySize(v)
		h := minPositive(sourceHeight, maxHeight, caps.VideoMaxHeights[codec])
		if maxWidth > 0 && maxWidth < w {
			h = min(h, even(sourceHeight*maxWidth/w))
		}
		target := bitrateCeiling(h, codec)
		if maxKbps > 0 {
			target = min(target, cappedVideo)
		}
		if b := caps.VideoMaxBitrates[codec]; b > 0 {
			target = min(target, b)
		}
		if h > 480 && target >= bitrateCeiling(h, codec)/4 {
			steps = append([]qualityStep{{h, target}}, steps...)
			sourceSize = true
		}
	}
	for index, step := range steps {
		if adaptive && step.height > 720 && step.video > bitrateCeiling(step.height, codec) {
			continue
		}
		// Use source naming classes (width for scope movies), never duplicate a
		// taller class by clamping it to the source dimensions.
		if v.Height < step.height && v.Width < step.height*16/9 {
			continue
		}
		w, h := fitRungBox(v, step.height)
		if sourceSize && index == 0 {
			w, h = displayOutputSize(v, step.height)
		}
		ranges := []string{rangeSDR}
		if adaptive {
			ranges = []string{dr}
		} else if keepHDR {
			ranges = []string{sourceRange}
			if step.height == 2160 {
				ranges = append(ranges, rangeSDR)
			}
		}
		for _, dr := range ranges {
			stepCodec := codec
			videoKbps := step.video
			if !adaptive && dr == rangeSDR {
				hevcToneMap := base.ToneMap && base.VideoCodec == "hevc" && support.HEVC &&
					caps.SupportsVideo("hevc") && qualityHEVCProfileAllowed(caps.VideoProfiles["hevc"], dr) &&
					caps.VideoLevels["hevc"] == 0 && (caps.VideoMaxHeights["hevc"] == 0 || h <= caps.VideoMaxHeights["hevc"])
				if hevcToneMap {
					stepCodec, videoKbps = "hevc", step.video*6/10
				} else if caps.SupportsVideo("h264") {
					stepCodec = "h264"
				}
			}
			reason := ""
			switch {
			case !slices.Contains(caps.VideoCodecs, stepCodec):
				reason = "decoder_unavailable"
			case (maxWidth > 0 && w > maxWidth) || (maxHeight > 0 && h > maxHeight):
				reason = "resolution_limit"
			case caps.VideoMaxHeights[stepCodec] > 0 && h > caps.VideoMaxHeights[stepCodec]:
				reason = "decoder_resolution_limit"
			case stepCodec == "hevc" && !qualityHEVCProfileAllowed(caps.VideoProfiles[stepCodec], dr):
				reason = "decoder_profile_limit"
			case v.DolbyVision && v.DolbyVisionProfile == 5 && !support.DolbyVision5:
				reason = "encoder_dv5_tonemap_unavailable"
			case sourceRange != rangeSDR && dr == rangeSDR && !support.ToneMap:
				reason = "encoder_tonemap_unavailable"
			}
			d := base
			d.Kind, d.VideoCopy, d.VideoCodec = core.DecisionTranscode, false, stepCodec
			d.Enhancement = core.VideoEnhancement{}
			d.MaxHeight = h
			d.H264Level, d.H264FrameRate = 0, 0
			d.ToneMap = sourceRange != rangeSDR && dr == rangeSDR
			d.StripDolbyVision = v.DolbyVision
			d.ConvertDolbyVision = false
			if adaptiveAudio && !d.AudioCopy && d.AudioCodec != "" {
				d.AudioBitrateKbps = velaAdaptiveAudioKbps(d, caps, step.height)
			}
			audio := decisionAudioKbps(info, d)
			if adaptive && step.height == 360 && cappedAverage-audio >= minRungVideoKbps {
				videoKbps = min(videoKbps, cappedAverage-audio)
			}
			d.BitrateKbps = videoKbps + audio
			peak := peakKbps(d.BitrateKbps)
			if limit := caps.VideoLevels[stepCodec]; reason == "" && stepCodec == "hevc" && limit > 0 {
				// Only the adaptive encoder enforces an advertised HEVC level.
				level := adaptiveHEVCLevel(rung{width: w, height: h, peakKbps: peak}, v.FrameRate)
				if !adaptive || v.FrameRate <= 0 || level == 0 || level > limit {
					reason = "decoder_level_unverified"
				}
			}
			if (maxKbps > 0 && peak > maxKbps) || (caps.VideoMaxBitrates[stepCodec] > 0 && videoKbps > caps.VideoMaxBitrates[stepCodec]) {
				reason = "bitrate_limit"
			}
			if reason != "" {
				limits = append(limits, core.QualityLimitation{Height: step.height, Reason: reason})
				continue
			}
			id := fmt.Sprintf("%dp%dk-%s-%s", step.height, videoKbps, stepCodec, dr)
			if slices.ContainsFunc(out, func(q core.QualityVariant) bool { return q.Rung.ID == id }) {
				continue
			}
			d.Reason = "explicit Vela quality " + id
			d.ReasonCode = ""
			out = append(out, core.QualityVariant{StepHeight: step.height, Decision: d, AdaptiveAudio: adaptiveAudio, Rung: core.HLSRung{ID: id, Width: w, Height: h, VideoBitrate: videoKbps * 1000, PeakVideoBitrate: qualityPeakVideoKbps(peak, audio) * 1000, Codec: stepCodec, DynamicRange: dr, AverageBandwidth: d.BitrateKbps * 1000, Bandwidth: peak * 1000}})
		}
	}
	if !adaptive && sourceRange != rangeSDR && !keepHDR {
		reason := "display_hdr_undeclared"
		if !support.HEVC {
			reason = "encoder_hevc_hdr_unavailable"
		} else if !slices.Contains(caps.VideoCodecs, "hevc") {
			reason = "decoder_hevc_unavailable"
		}
		limits = append(limits, core.QualityLimitation{Height: v.Height, Reason: reason})
	}
	return out, limits
}

// Apply the session muxer's audio rules before comparing a quality variant
// with the base. Some manual variants still carry a copied audio decision.
func adaptiveQualityVariant(info core.MediaInfo, container string, q core.QualityVariant) core.QualityVariant {
	d := q.Decision
	d.Container = container
	if d.AudioStream < 0 {
		if a := pickAudio(info, -1); a != nil {
			d.AudioStream = a.Index
		}
	}
	d = segmentableAudio(info, d)
	if d.AudioCopy && d.AudioCodec == "" {
		if a := findStream(info, d.AudioStream, "audio"); a != nil {
			d.AudioCodec = a.Codec
		}
	}
	if q.Rung.VideoBitrate > 0 {
		d.BitrateKbps = q.Rung.VideoBitrate/1000 + decisionAudioKbps(info, d)
		q.Rung.AverageBandwidth = d.BitrateKbps * 1000
		q.Rung.Bandwidth = peakKbps(d.BitrateKbps) * 1000
	}
	q.Decision = d
	return q
}

func qualityRung(info core.MediaInfo, q core.QualityVariant) rung {
	return rung{id: q.Rung.ID, decision: q.Decision, width: q.Rung.Width, height: q.Rung.Height, avgKbps: q.Rung.AverageBandwidth / 1000, peakKbps: q.Rung.Bandwidth / 1000, codecs: rungCodecs(info, q.Decision, q.Rung.Height), adaptiveAudio: q.AdaptiveAudio}
}

func qualityMetadata(info core.MediaInfo, r rung) (video, peak int, codec, dr string) {
	codec, dr = r.decision.VideoCodec, rangeSDR
	if v := info.Video(); v != nil {
		if r.decision.VideoCopy {
			codec = v.Codec
			dr = dynamicRange(v)
			if r.decision.StripDolbyVision {
				dr = encodedRange(v)
			}
		} else if codec == "hevc" && !r.decision.ToneMap {
			dr = encodedRange(v)
		}
	}
	video = videoBitrate(info, r.decision) * 1000
	if r.decision.VideoCopy {
		video = max(0, r.avgKbps-decisionAudioKbps(info, r.decision)) * 1000
	}
	// Match the payload budget boundHLSRate reserves for maxrate plus the
	// VBV reservoir over the HLS peak window, excluding audio/mux overhead.
	peak = max(video, qualityPeakVideoKbps(r.peakKbps, decisionAudioKbps(info, r.decision))*1000)
	if r.decision.VideoCopy {
		peak = max(video, (r.peakKbps-decisionAudioKbps(info, r.decision))*1000)
	}
	return
}

// HDROutput reports a decision whose HLS output carries HDR (PQ or HLG,
// including a Dolby Vision copy) rather than SDR.
func HDROutput(info core.MediaInfo, d core.Decision) bool {
	return OutputDynamicRange(info, d) != rangeSDR
}

// OutputDynamicRange reports the dynamic range carried by the HLS decision.
func OutputDynamicRange(info core.MediaInfo, d core.Decision) string {
	if info.Video() == nil {
		return rangeSDR
	}
	_, _, _, dr := qualityMetadata(info, rung{decision: d})
	return dr
}

func qualityHEVCProfileAllowed(profiles []string, dr string) bool {
	if len(profiles) == 0 {
		return true
	}
	want := "main"
	if dr != rangeSDR {
		want = "main10"
	}
	for _, profile := range profiles {
		if strings.ReplaceAll(strings.ToLower(profile), " ", "") == want {
			return true
		}
	}
	return false
}

func qualityPeakVideoKbps(totalPeak, audio int) int {
	return max(0, ((totalPeak-16)*10+10)/11-audio)
}
