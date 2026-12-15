package core

import "time"

// KeyframeIndexSource identifies how MediaInfo.Keyframes was produced.
// Only KeyframeIndexMP4STSS guarantees a complete, exact per-keyframe table
// from a non-fragmented MP4 moov/stss box.
type KeyframeIndexSource string

const (
	KeyframeIndexMP4STSS KeyframeIndexSource = "mp4_stss"
	KeyframeIndexMP4SIDX KeyframeIndexSource = "mp4_sidx"
	KeyframeIndexMKVCues KeyframeIndexSource = "mkv_cues"
)

// KeyframePoint ties a byte offset in a media file to the presentation time
// of the sync sample (keyframe) or cue point that starts there, as read from
// the container index (Matroska Cues, MP4 stss with stco/co64) or a packet
// scan. MediaInfo.Keyframes holds them sorted by Offset and Time.
type KeyframePoint struct {
	Offset int64         `json:"offset"`
	Time   time.Duration `json:"time"`
	// SampleSize is available for exact MP4 sync samples, in bytes.
	SampleSize uint32 `json:"sampleSize,omitempty"`
}
