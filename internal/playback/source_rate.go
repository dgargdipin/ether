package playback

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func setPlaybackRate(src core.MediaSource, info core.MediaInfo, points []IndexPoint) {
	if setter, ok := src.(core.PlaybackRateSetter); ok {
		setter.SetPlaybackRate(playbackPeakRate(info, src.Size(), points))
	}
}

// playbackPeakRate includes sustained VBR bursts visible in the container
// index. Use roughly ten seconds of media to average out individual GOPs.
// Only existing probe data is used, so setting the hint adds no source I/O.
func playbackPeakRate(info core.MediaInfo, size int64, points []IndexPoint) int64 {
	var rate float64
	if size > 0 && info.Duration > 0 {
		rate = float64(size) / info.Duration.Seconds()
	}
	if !info.Estimated {
		rate = max(rate, float64(info.BitrateKbps)*125)
	}
	for first, last := 0, 1; last < len(points); last++ {
		end := points[last]
		for first+1 < last && end.Time-points[first+1].Time >= 10*time.Second {
			first++
		}
		start := points[first]
		span := end.Time - start.Time
		if span >= 10*time.Second && span <= 20*time.Second && start.Offset >= 0 && end.Offset <= size && end.Offset > start.Offset {
			rate = max(rate, float64(end.Offset-start.Offset)/span.Seconds())
		}
	}
	return int64(rate)
}
