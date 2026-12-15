package speedtest

import (
	"context"
	"errors"
	"time"
)

// Duration caps the measurement window, including opening its connections.
const Duration = 10 * time.Second

// Result contains measurements only. It must never contain upstream error
// text, credentials, URLs, release titles or article identifiers.
type Result struct {
	Status            string    `json:"status"`
	At                time.Time `json:"at"`
	Seconds           float64   `json:"seconds"`
	Bytes             int64     `json:"bytes"`
	MBps              float64   `json:"mbps"`
	MBpsPerConnection float64   `json:"mbpsPerConnection"`
	StreamMbps        float64   `json:"streamMbps"`
	TypicalMbps       float64   `json:"typicalMbps,omitempty"`
	Connections       int       `json:"connections"`
	Opened            int       `json:"opened"`
	Refused           int       `json:"refused"`
	Misses            int       `json:"misses"`
	StreamsPlaying    int       `json:"streamsPlaying,omitempty"`
	SpareOnly         bool      `json:"spareOnly"`
}

// ReachedDeadline distinguishes a bounded sample from an interrupted transfer.
func ReachedDeadline(ctx context.Context, deadline time.Time, err error) bool {
	effective, ok := ctx.Deadline()
	return ok && effective.Equal(deadline) && !time.Now().Before(deadline) &&
		ctx.Err() != context.Canceled && errors.Is(err, context.DeadlineExceeded)
}

// FinishTransfer publishes rates only for a usable sample. The caller classifies
// the transfer outcome before passing its evidence here.
func (r *Result) FinishTransfer(status string, bytes int64, elapsed time.Duration, readers int) {
	r.Status = status
	r.Seconds = elapsed.Seconds()
	if status != "ok" {
		return
	}
	if bytes <= 0 || readers <= 0 || elapsed <= 0 {
		r.Status = "unavailable"
		return
	}
	r.Bytes, r.Connections = bytes, readers
	r.MBps = float64(bytes) / (1e6 * r.Seconds)
	r.MBpsPerConnection = r.MBps / float64(readers)
	// Leave 20% headroom for variable bitrate, protocol overhead and bursts.
	r.StreamMbps = r.MBps * 8 * 0.8
}

// Observation is a playback sample with no viewer or release identity.
type Observation struct {
	At            time.Time `json:"at"`
	SourceReadBps int64     `json:"sourceReadBps"`
	MediaBps      int64     `json:"mediaBps"`
}

// ValidStatus restricts wire results to application-defined outcomes.
func (r Result) ValidStatus() bool {
	switch r.Status {
	case "ok", "unavailable", "paused", "busy", "empty_vault", "no_readable_nzb", "sample_missing", "no_recent_file", "already_running":
		return true
	}
	return false
}
