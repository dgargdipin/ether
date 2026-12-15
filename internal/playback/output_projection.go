package playback

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// SessionOutput projects delivered stream facts from an in-memory snapshot
// and the optional current encoder run. The negotiated decision stays intact.
func SessionOutput(ps *core.PlaySession, encoder *core.EncoderStatus) events.PlaybackStreamContext {
	d := core.Decision{
		Kind: ps.Decision, VideoCopy: ps.DecisionVideoCopy, AudioCopy: ps.DecisionAudioCopy,
		AudioStream: -1, SubtitleStream: -1,
	}
	hasSelection := ps.DeliveryDecision != nil
	if hasSelection {
		d = *ps.DeliveryDecision
	}
	if encoder != nil && encoder.Decision.Kind != "" && !strings.EqualFold(encoder.Phase, "released") {
		d = encoder.Decision
		hasSelection = true
	} else {
		encoder = nil
	}
	return projectOutput(ps.Info, d, hasSelection, encoder, ps.SpeedBps)
}

func defaultAudio(info core.MediaInfo) *core.StreamInfo {
	var first *core.StreamInfo
	for i := range info.Streams {
		st := &info.Streams[i]
		if st.Type != "audio" {
			continue
		}
		if st.Default {
			return st
		}
		if first == nil {
			first = st
		}
	}
	return first
}

func selectedAudio(info core.MediaInfo, index int) *core.StreamInfo {
	for i := range info.Streams {
		st := &info.Streams[i]
		if st.Type == "audio" && index >= 0 && st.Index == index {
			return st
		}
	}
	return nil
}

func outputTrackMode(kind core.DecisionKind, copyTrack bool) string {
	switch kind {
	case core.DecisionDirectPlay:
		return "direct_play"
	case core.DecisionRemux, core.DecisionTranscode:
		if copyTrack {
			return "copy"
		}
		return "transcode"
	default:
		return ""
	}
}

func projectOutput(info core.MediaInfo, d core.Decision, hasSelection bool, encoder *core.EncoderStatus, speedBps int64) events.PlaybackStreamContext {
	out := events.PlaybackStreamContext{
		Delivery: normalizeDeliveryMode(d.Kind), SubtitleDecision: "none",
		Container: info.Container, BitrateKbps: info.BitrateKbps,
	}
	if d.Container != "" {
		out.Container = d.Container
	}
	if d.BitrateKbps > 0 {
		out.BitrateKbps = d.BitrateKbps
	}
	out.BandwidthKbps = out.BitrateKbps
	if speedBps > 0 {
		out.BandwidthKbps = int(speedBps * 8 / 1000)
	}
	if hasSelection && d.SubtitleStream >= 0 {
		out.SubtitleDecision = "sidecar"
		if d.BurnSubtitles {
			out.SubtitleDecision = "burn"
		}
	}

	if v := info.Video(); v != nil {
		out.VideoDecision = outputTrackMode(d.Kind, d.VideoCopy || d.Kind == core.DecisionRemux)
		out.VideoCodec = v.Codec
		out.VideoHeight = v.Height
		out.VideoDynamicRange = streamDynamicRange(v)
		if out.VideoDecision == "transcode" {
			out.VideoCodec = d.VideoCodec
			if out.VideoCodec == "" {
				out.VideoCodec = "h264"
			}
			if _, h := transcode.OutputGeometry(v, d.MaxHeight); h > 0 {
				out.VideoHeight = h
			} else if d.MaxHeight > 0 {
				out.VideoHeight = d.MaxHeight
			}
			out.VideoDynamicRange = transcode.OutputDynamicRange(info, d)
		} else if out.VideoDecision == "copy" && d.StripDolbyVision {
			d.VideoCopy = true
			out.VideoDynamicRange = transcode.OutputDynamicRange(info, d)
		}
		out.VideoResolution = normalizeResolutionTier(out.VideoHeight)
	}

	audio := selectedAudio(info, d.AudioStream)
	if audio == nil && (!hasSelection || d.Kind == core.DecisionDirectPlay) {
		audio = defaultAudio(info)
	}
	if audio != nil {
		out.AudioDecision = outputTrackMode(d.Kind, d.AudioCopy)
		out.AudioCodec = audio.Codec
		out.AudioChannels = audio.Channels
		if out.AudioDecision == "transcode" {
			out.AudioCodec = d.AudioCodec
			if out.AudioCodec == "" {
				out.AudioCodec = "aac"
			}
			out.AudioChannels = transcode.OutputAudioChannels(d, audio)
		}
	}
	if encoder != nil {
		out.TranscodeSpeed = encoder.Speed
		out.Throttled = strings.EqualFold(encoder.Phase, "throttled")
		if out.VideoDecision == "transcode" {
			out.HWDecode = encoder.HWDecoder != ""
			out.HWEncode = encoder.HWEncoder != "" || strings.EqualFold(encoder.Processor, "gpu")
		}
	}
	return out
}
