package core

import (
	"context"
	"strings"
	"time"
)

// Loudness is how loud an audio item plays and where it starts, ends and
// fades, so a client can level it (ReplayGain 2.0, reference -18 LUFS) and
// time a crossfade. Peaks are linear true peak (1.0 = 0 dBTP).
type Loudness struct {
	TrackGainDB   float64
	TrackPeak     float64
	LUFS          float64
	PeakDBTP      float64
	RangeLU       float64
	ThresholdLUFS float64
	// AlbumGainDB and AlbumPeak are set once every track of the item's album
	// is measured.
	AlbumGainDB *float64
	AlbumPeak   *float64
	Source      string // LoudnessMeasured or LoudnessProvider
	Trim        *LoudnessTrim
}

// VideoLoudnessInput identifies the audio stream of a completed playback.
type VideoLoudnessInput struct {
	Key      RatingKey
	Size     int64
	Stream   int
	Default  bool // whether Stream is the default embedded audio track
	Duration time.Duration
	// Open pins the source generation for a background read while it is
	// still available. The returned release function drops that reference.
	Open func() (MediaSource, func(), bool)
}

// LoudnessTrim marks silence and fades in milliseconds from the start.
type LoudnessTrim struct {
	StartMs        int64
	EndMs          int64
	FadeInEndMs    int64
	FadeOutStartMs int64
}

const (
	LoudnessMeasured = "measured" // Ether measured the file
	LoudnessProvider = "provider" // the catalogue's estimate, gain only
)

// HistoryPlay is one completed play in a viewer's history.
type HistoryPlay struct {
	Key RatingKey
	At  time.Time
}

// AudioShapingState is playback telemetry from a client.
type AudioShapingState struct {
	NightMode     bool   `json:"nightMode"`
	DialogueBoost string `json:"dialogueBoost"`
	Loudness      bool   `json:"loudness"`
	AppliedBy     string `json:"appliedBy"`
}

func (s *AudioShapingState) Effects() AudioEffects {
	if s == nil {
		return 0
	}
	var effects AudioEffects
	if s.DialogueBoost == "low" || s.DialogueBoost == "high" {
		effects |= AudioDialogueBoost
	}
	if s.Loudness {
		effects |= AudioLoudnessLevelling
	}
	if s.NightMode {
		effects |= AudioNightMode
	}
	if s.AppliedBy == "client" {
		return effects << 3
	}
	return effects
}

// LiveAudioShapingReport carries sequenced playback telemetry along an authorized live heartbeat.
type LiveAudioShapingReport struct {
	State    AudioShapingState
	Sequence uint64
}

type liveAudioShapingKey struct{}

func WithLiveAudioShaping(ctx context.Context, report *LiveAudioShapingReport) context.Context {
	if report == nil {
		return ctx
	}
	return context.WithValue(ctx, liveAudioShapingKey{}, report)
}

func LiveAudioShaping(ctx context.Context) *LiveAudioShapingReport {
	report, _ := ctx.Value(liveAudioShapingKey{}).(*LiveAudioShapingReport)
	return report
}

// AudioEffects records processing applied by Ether or on the playback device.
type AudioEffects uint8

const (
	AudioDialogueBoost AudioEffects = 1 << iota
	AudioLoudnessLevelling
	AudioNightMode
	AudioDeviceDialogueBoost
	AudioDeviceLoudnessLevelling
	AudioDeviceNightMode
)

// AppliedAudioEffects reflects the encoder's filter chain.
func (d *Decision) AppliedAudioEffects() AudioEffects {
	if d == nil || d.AudioCopy || d.Kind == DecisionDirectPlay {
		return 0
	}
	var effects AudioEffects
	for _, filter := range d.AudioFilters {
		switch {
		case strings.HasPrefix(filter, "pan=stereo|FL=0.7*FL+0.7*FC|"), strings.HasPrefix(filter, "speechnorm="):
			effects |= AudioDialogueBoost
		case strings.HasPrefix(filter, "loudnorm="), strings.HasPrefix(filter, "volume=") && strings.HasSuffix(filter, "dB"):
			effects |= AudioLoudnessLevelling
		case strings.HasPrefix(filter, "acompressor="):
			effects |= AudioNightMode
		}
	}
	return effects
}
