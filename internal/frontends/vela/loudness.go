package vela

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// pageLoudness loads the page's audio and video measurements in batches.
func (i *instance) pageLoudness(r *http.Request, ts []frontend.Title) map[frontend.RatingKey]frontend.Loudness {
	if i.host.Loudness == nil {
		return nil
	}
	var refs []frontend.LoudnessRef
	var videoKeys []frontend.RatingKey
	for _, t := range ts {
		switch t.MediaClass {
		case frontend.MediaClassMusic, frontend.MediaClassAudiobook, frontend.MediaClassPodcast:
			refs = append(refs, frontend.LoudnessRef{Key: t.Key, Parent: t.ParentKey})
		case "", frontend.MediaClassVideo:
			if t.Type == frontend.TypeMovie || t.Type == frontend.TypeEpisode ||
				t.Key.Kind() == frontend.KindMovie || t.Key.Kind() == frontend.KindEpisode {
				videoKeys = append(videoKeys, t.Key)
			}
		}
	}
	var out map[frontend.RatingKey]frontend.Loudness
	if reader, ok := i.host.Loudness.(frontend.VideoPageLoudnessReader); ok && len(videoKeys) != 0 {
		out = reader.PageVideoLoudness(videoKeys)
	}
	if len(refs) == 0 {
		return out
	}
	audio := i.host.Loudness.PageLoudness(r.Context(), refs)
	if len(out) == 0 {
		return audio
	}
	for key, value := range audio {
		out[key] = value
	}
	return out
}

// setVideoLoudness projects the measurement for the selected source stream,
// falling back to the container's default (or first embedded audio stream).
func (i *instance) setVideoLoudness(plan object, key frontend.RatingKey, media frontend.MediaInfo, selected int) {
	if plan["media"] == "audio" {
		return
	}
	delete(plan, "loudness")
	reader, ok := i.host.Loudness.(frontend.VideoLoudnessReader)
	if !ok || key == 0 || media.Estimated || media.Video() == nil {
		return
	}
	source := frontend.LoudnessSource(frontend.AudioSourceForMedia(media, "").Size)
	if source == "" {
		return
	}
	for _, stream := range media.Streams {
		if stream.Type == "audio" && !stream.External && stream.Index == selected {
			if value, found := reader.VideoTrackLoudness(key, source, selected); found && value.Source == frontend.LoudnessMeasured {
				plan["loudness"] = loudnessWire(value)
				return
			}
			break
		}
	}
	defaultIndex := media.DefaultEmbeddedAudioIndex()
	if defaultIndex >= 0 && defaultIndex != selected {
		if value, found := reader.VideoTrackLoudness(key, source, defaultIndex); found && value.Source == frontend.LoudnessMeasured {
			plan["loudness"] = loudnessWire(value)
		}
	}
}

// loudnessWire is media.loudness / PlaybackPlan.loudness.
func loudnessWire(l frontend.Loudness) object {
	out := object{
		"trackGainDb": l.TrackGainDB,
		"reference":   -18,
		"source":      l.Source,
	}
	if l.Source == frontend.LoudnessMeasured {
		out["trackPeak"] = l.TrackPeak
		out["lufs"] = l.LUFS
	}
	if l.AlbumGainDB != nil {
		out["albumGainDb"] = *l.AlbumGainDB
	}
	if l.AlbumPeak != nil {
		out["albumPeak"] = *l.AlbumPeak
	}
	if l.Trim != nil {
		out["trim"] = object{
			"startMs":        l.Trim.StartMs,
			"endMs":          l.Trim.EndMs,
			"fadeInEndMs":    l.Trim.FadeInEndMs,
			"fadeOutStartMs": l.Trim.FadeOutStartMs,
		}
	}
	return out
}

// losslessAudio names codecs that keep every sample.
var losslessAudio = map[string]bool{"flac": true, "alac": true, "wavpack": true, "ape": true, "tta": true, "truehd": true, "mlp": true}

// audioQualityWire describes the audio stream a plan plays (media.quality,
// PlaybackPlan.audioQuality): {codec, bitDepth?, sampleRateHz?, bitrateKbps?, lossless?}.
func audioQualityWire(m frontend.MediaInfo) object {
	for _, st := range m.Streams {
		if st.Type != "audio" || st.Codec == "" {
			continue
		}
		codec := st.Codec
		out := object{"codec": codec}
		lossless := losslessAudio[codec] || len(codec) > 4 && codec[:4] == "pcm_"
		if lossless {
			out["lossless"] = true
		}
		if st.BitsPerRawSample != nil && *st.BitsPerRawSample > 0 {
			out["bitDepth"] = *st.BitsPerRawSample
		} else if bits := sampleFormatBits(st.SampleFormat); bits > 0 && lossless {
			out["bitDepth"] = bits
		}
		if st.SampleRate > 0 {
			out["sampleRateHz"] = st.SampleRate
		}
		if st.BitrateKbps > 0 {
			out["bitrateKbps"] = st.BitrateKbps
		} else if m.BitrateKbps > 0 {
			out["bitrateKbps"] = m.BitrateKbps
		}
		return out
	}
	return nil
}

func sampleFormatBits(f string) int {
	switch f {
	case "s16", "s16p":
		return 16
	case "s32", "s32p":
		return 24 // ffmpeg decodes 24-bit lossless into 32-bit samples
	}
	return 0
}
