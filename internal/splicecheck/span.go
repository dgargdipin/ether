package splicecheck

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
)

// VideoSpan measures the presentation interval available from one TS segment.
// The full continuity checker still verifies frame order, decoding and joins.
func VideoSpan(ctx context.Context, path, ffprobe string) (float64, error) {
	if ffprobe == "" {
		ffprobe = "ffprobe"
	}
	data, err := invoke(ctx, ffprobe, "-v", "error", "-select_streams", "v:0", "-show_packets", "-show_entries", "packet=pts_time,duration_time", "-of", "json", path)
	if err != nil {
		return 0, err
	}
	var result struct{ Packets []packet }
	if err = json.Unmarshal(data, &result); err != nil {
		return 0, err
	}
	start, end := math.Inf(1), math.Inf(-1)
	for _, p := range result.Packets {
		pts, ptsErr := number(p.PTS)
		duration, durationErr := number(p.Duration)
		if ptsErr != nil || durationErr != nil || duration <= 0 {
			return 0, fmt.Errorf("missing video packet timing")
		}
		start = min(start, pts)
		end = max(end, pts+duration)
	}
	if end <= start {
		return 0, fmt.Errorf("no video packet span")
	}
	// ffprobe prints timestamps to microsecond precision.
	return math.Round((end-start)*1e6) / 1e6, nil
}
