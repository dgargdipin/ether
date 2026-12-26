package frontend

import (
	"context"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// LoudnessRef names a title and its album (parent) for a loudness lookup.
type LoudnessRef struct {
	Key    core.RatingKey
	Parent core.RatingKey
}

// LoudnessReader answers measured loudness for a page of titles in a bounded
// number of indexed queries, and for the exact source a playback opened.
type LoudnessReader interface {
	PageLoudness(ctx context.Context, refs []LoudnessRef) map[core.RatingKey]core.Loudness
	ForSource(ctx context.Context, key core.RatingKey, source string) (core.Loudness, bool)
}

// VideoLoudnessReader answers an already measured video audio stream.
type VideoLoudnessReader interface {
	VideoTrackLoudness(key core.RatingKey, source string, stream int) (core.Loudness, bool)
}

// VideoPageLoudnessReader returns a measured track for each requested video
// title, preferring a known default audio track.
type VideoPageLoudnessReader interface {
	PageVideoLoudness(keys []core.RatingKey) map[core.RatingKey]core.Loudness
}

// Loudness re-exports core.Loudness for frontends.
type Loudness = core.Loudness

// LoudnessMeasured and LoudnessProvider name where a loudness came from.
const (
	LoudnessMeasured = core.LoudnessMeasured
	LoudnessProvider = core.LoudnessProvider
)

// AudioShapingState describes the effects applied to playback.
type AudioShapingState = core.AudioShapingState

// LiveAudioShapingReport carries a sequenced audio shaping observation.
type LiveAudioShapingReport = core.LiveAudioShapingReport

// WithLiveAudioShaping attaches an observation to the live playback heartbeat.
func WithLiveAudioShaping(ctx context.Context, report *LiveAudioShapingReport) context.Context {
	return core.WithLiveAudioShaping(ctx, report)
}

// QueuedHandover is how long an item a queued successor took over may keep
// playing out (a crossfade) before the server retires its session.
const QueuedHandover = 15 * time.Second

// LoudnessSource is the byte-size key already used by video measurements.
func LoudnessSource(size int64) string {
	if size <= 0 {
		return ""
	}
	return "size:" + strconv.FormatInt(size, 10)
}

// AudioSource identifies the copy opened for playback.
type AudioSource struct {
	Size      int64
	ReleaseID string
}

// AudioSourceForMedia uses the opened byte size when a probe reports a
// different size for the container.
func AudioSourceForMedia(info MediaInfo, releaseID string) AudioSource {
	size := info.FileSize
	if size <= 0 {
		size = info.Size
	}
	return AudioSource{Size: size, ReleaseID: releaseID}
}

// ID is the stored measurement key for this copy.
func (s AudioSource) ID() string {
	key := LoudnessSource(s.Size)
	if key == "" {
		return ""
	}
	return key + ":" + s.ReleaseID
}
