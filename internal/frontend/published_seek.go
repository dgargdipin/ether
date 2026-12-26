package frontend

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

type PublishedRange = transcode.PublishedRange

type PublishedOutputRequest struct {
	SessionID, MediaURL string
	Origin, Duration    time.Duration
	AudioStream         *int
	Target              *time.Duration
	Accept              func()
}

// VelaPublishedOutput is an optional session port for retained HLS media.
// The caller holds its playback-plan lock. If target is set, the port
// calls accept synchronously only while the landing is still retained.
type VelaPublishedOutput interface {
	PublishedOutput(context.Context, SessionAccess, PublishedOutputRequest) []PublishedRange
}
