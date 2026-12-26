package transcode

import (
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
)

// sourceRates keeps the file estimate separate from the video estimate used
// for a mux that carries only one of the file's audio tracks.
func sourceRates(info core.MediaInfo, v *core.StreamInfo) (file, video int) {
	aggregate := info.BitrateKbps
	if aggregate <= 0 && info.Size > 0 && info.Duration > 0 {
		aggregate = int(float64(info.Size) * 8 / info.Duration.Seconds() / 1000)
	}
	var measured, otherTracks int
	for i := range info.Streams {
		s := &info.Streams[i]
		rate := max(0, s.BitrateKbps)
		measured += rate
		if s.Type == "audio" {
			otherTracks += copiedAudioKbps(s)
		} else if s != v {
			otherTracks += rate
		}
	}
	file = max(aggregate, measured)
	if v != nil {
		video = v.BitrateKbps
		residual := aggregate - otherTracks
		switch {
		case video <= 0:
			video = residual
			if video <= 0 {
				video = aggregate
			}
		case video < residual/2:
			// A stale track tag can be far below the container measurement.
			// Allow for ordinary mux overhead and rounding, but account for
			// a large unexplained share after removing the other tracks.
			video = residual
		}
	}
	return file, video
}

// SourceBitrateKbps estimates original-file delivery, including every track.
func SourceBitrateKbps(info core.MediaInfo) int {
	file, _ := sourceRates(info, info.Video())
	return file
}

// SourceBitrateLimit compares the complete source file against the playback cap.
func SourceBitrateLimit(info core.MediaInfo, caps core.ClientCaps, opts core.DecideOptions, remoteCap int) core.PlaybackBitrateLimit {
	return playbackBitrateLimit(SourceBitrateKbps(info), caps, opts, remoteCap)
}

// playbackBitrateLimit compares the whole file against the effective delivery
// ceiling. A remote policy applies only away from home.
func playbackBitrateLimit(sourceKbps int, caps core.ClientCaps, opts core.DecideOptions, remoteCap int) core.PlaybackBitrateLimit {
	if !caps.Remote {
		remoteCap = 0
	}
	limit := minPositive(opts.MaxBitrateKbps, caps.MaxBitrateKbps, remoteCap)
	if limit == 0 {
		return core.PlaybackBitrateLimit{}
	}
	var source core.PlaybackBitrateLimitSource
	switch limit {
	case caps.UploadBudgetCapKbps:
		source = core.PlaybackBitrateUploadBudget
	case remoteCap:
		source = core.PlaybackBitrateRemote
	case caps.QualityRuleMaxBitrateKbps:
		source = core.PlaybackBitrateQualityRule
	case opts.MaxBitrateKbps:
		source = core.PlaybackBitrateRequest
	default:
		source = core.PlaybackBitrateCapabilities
	}
	return core.PlaybackBitrateLimit{Kbps: limit, Source: source, RejectsOriginal: sourceKbps > limit}
}

type streamRates struct {
	source, sourceVideo int
	video, audio, total int
}

func deliveryRates(info core.MediaInfo, d core.Decision) streamRates {
	v := info.Video()
	a := findStream(info, d.AudioStream, "audio")
	var r streamRates
	r.source, r.sourceVideo = sourceRates(info, v)
	switch {
	case a == nil:
	case d.AudioCopy:
		r.audio = copiedAudioKbps(a)
		// An audio-only file's aggregate is the best estimate for its
		// lone soundtrack when the track has no individual measurement.
		if v == nil && a.BitrateKbps <= 0 && r.source > r.audio {
			tracks := 0
			for _, stream := range info.Streams {
				if stream.Type == "audio" {
					tracks++
				}
			}
			if tracks == 1 {
				r.audio = r.source
			}
		}
	default:
		r.audio = encodedAudioKbps(d, a)
	}
	if v != nil {
		switch {
		case d.VideoCopy:
			r.video = r.sourceVideo
			if r.video <= 0 {
				r.video = bitrateCeiling(v.Height, v.Codec)
			}
		default:
			r.video = encodedVideoKbps(d, r.audio)
		}
	}
	r.total = r.video + r.audio
	if d.Kind == core.DecisionDirectPlay {
		r.total = r.source
	}
	return r
}

func encodedAudioKbps(d core.Decision, a *core.StreamInfo) int {
	kbps := audioBitrateKbps(d.AudioCodec, decisionAudioChannels(d, a))
	if d.AudioBitrateKbps > 0 {
		kbps = min(kbps, d.AudioBitrateKbps)
	}
	return kbps
}

const minRungVideoKbps = 200

func encodedVideoKbps(d core.Decision, audio int) int {
	if d.BitrateKbps <= 0 {
		return max(minRungVideoKbps, bitrateCeiling(d.MaxHeight, d.VideoCodec))
	}
	return max(minRungVideoKbps, d.BitrateKbps-audio)
}

func minimumBitrateReason(kbps int) string {
	return fmt.Sprintf("this stream needs at least %d kbps", kbps)
}
