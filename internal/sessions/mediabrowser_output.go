package sessions

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// A complete target remains authoritative. An empty or partial target can
// still tell us which transport the player knows how to open.
func mediaBrowserFallbackTarget(caps core.ClientCaps, info core.MediaInfo, delivery string) bool {
	if (caps.Protocol != "jellyfin" && caps.Protocol != "emby") || info.Video() == nil {
		return false
	}
	hasTransport, matchesTransport := false, false
	if p := caps.Profiles; p != nil {
		for _, target := range p.Transcoding {
			if target.MediaType != "" && !strings.EqualFold(target.MediaType, "video") {
				continue
			}
			switch target.Delivery {
			case "hls", "dash", "http":
				hasTransport = true
				matchesTransport = matchesTransport || target.Delivery == delivery
			default:
				continue
			}
			if len(target.Containers) > 0 && len(target.VideoCodecs) > 0 &&
				(profileStream(info, "audio", -1) == nil || len(target.AudioCodecs) > 0) {
				return false
			}
		}
	}
	return !hasTransport || matchesTransport
}

func (b *Broker) mediaBrowserFallback(ps *core.PlaySession, caps core.ClientCaps, opts core.DecideOptions, allow *bool, delivery string) (core.Decision, bool) {
	if b.deps.Transcoder == nil || !mediaBrowserFallbackTarget(caps, ps.Info, delivery) {
		return core.Decision{}, false
	}
	opts.DirectPlay = false
	caps.NoVideoTranscode = b.videoOff(caps)
	caps.TranscodeVideoCodecs = []string{"h264"}
	// A declared HEVC decoder can keep the original picture. The fallback
	// encoder still targets AVC when the source itself cannot be copied.
	if ps.Info.Video().Codec == "hevc" && caps.SupportsVideo("hevc") {
		caps.TranscodeVideoCodecs = append(caps.TranscodeVideoCodecs, "hevc")
	}
	caps.TranscodeAudioCodecs = []string{"aac"}
	// Registry defaults may include surround codecs for the app family.
	// Require a device profile to advertise AC-3 before using it here.
	if p := caps.Profiles; p != nil && !caps.ConvertSurroundAudio {
		declaredAC3 := slices.ContainsFunc(p.DirectPlay, func(profile core.ClientDirectPlayProfile) bool {
			return slices.Contains(profile.AudioCodecs, "ac3")
		}) || slices.ContainsFunc(p.Transcoding, func(profile core.ClientTranscodeProfile) bool {
			return slices.Contains(profile.AudioCodecs, "ac3")
		})
		if declaredAC3 {
			caps.TranscodeAudioCodecs = append(caps.TranscodeAudioCodecs, "ac3")
		}
	}
	caps.AudioLimits = append(slices.Clone(caps.AudioLimits), core.AudioLimit{Codec: "aac", Name: "audio.channels", Type: "upperBound", Value: 2})
	if delivery == "http" {
		opts.Protocol, opts.HTTPContainer = core.ProtocolHTTP, transcode.ContainerFMP4
	} else {
		opts.Protocol = core.ProtocolHLS
		caps.HLSContainers = slices.DeleteFunc(slices.Clone(caps.HLSContainers), func(container string) bool {
			return profileName(container) != "mp4" && profileName(container) != transcode.ContainerMPEGTS
		})
	}
	decide := func(caps core.ClientCaps) (core.Decision, bool) {
		d := b.deps.Transcoder.Decide(ps.Info, caps, opts)
		if d.VideoCodec != "h264" && !d.VideoCopy && len(caps.TranscodeVideoCodecs) > 1 {
			caps.TranscodeVideoCodecs = caps.TranscodeVideoCodecs[:1]
			d = b.deps.Transcoder.Decide(ps.Info, caps, opts)
		}
		if d.Kind == "" || d.Kind == core.DecisionDirectPlay || (d.VideoCodec != "h264" && !(d.VideoCopy && d.VideoCodec == "hevc")) ||
			(d.AudioCodec != "" && !slices.Contains(caps.TranscodeAudioCodecs, d.AudioCodec)) ||
			(d.Container != transcode.ContainerFMP4 && (delivery != "hls" || d.Container != transcode.ContainerMPEGTS)) ||
			(caps.NoVideoTranscode && decisionEncodesVideo(d, ps.Info)) ||
			(allow != nil && !*allow && decisionEncodes(d, ps.Info)) ||
			(d.Kind == core.DecisionRemux && !opts.DirectStream) {
			return d, false
		}
		if caps.StartupAVC {
			markStartupAVC(&d)
		}
		return b.constrainProfileH264(d, ps.Info, caps)
	}
	if profile := caps.Profiles; profile != nil && !caps.ConvertSurroundAudio {
		if audio := profileStream(ps.Info, "audio", opts.AudioStream); audio != nil && audio.Codec == "eac3" {
			declared := *profile
			declared.Transcoding = slices.DeleteFunc(slices.Clone(profile.Transcoding), func(target core.ClientTranscodeProfile) bool {
				return target.Delivery != delivery || (target.MediaType != "" && !strings.EqualFold(target.MediaType, "video")) ||
					!slices.ContainsFunc(target.AudioCodecs, core.IsEAC3)
			})
			if len(declared.Transcoding) > 0 {
				copyCaps := caps
				copyCaps.TranscodeAudioCodecs = []string{"eac3"}
				if d, ok := decide(copyCaps); ok && d.AudioCopy && d.AudioCodec == "eac3" && profileDeliveryAllowed(&declared, d, ps.Info, delivery) {
					return d, true
				}
			}
		}
	}
	d, ok := decide(caps)
	if !ok || caps.Profiles == nil {
		return d, ok
	}
	p := *caps.Profiles
	p.Transcoding = []core.ClientTranscodeProfile{{MediaType: "video", Delivery: delivery}}
	return d, profileDeliveryAllowed(&p, d, ps.Info, delivery)
}
