package core

import (
	"context"
	"net/http"
)

// StartupRecoveryReason prefixes the decision when Ether applies startup limits.
const StartupRecoveryReason = "Used compatibility settings after a playback startup problem"

// PlaybackMediaDelivered reports whether a response has written playback
// media bytes. Callers that need a complete response check that separately.
func PlaybackMediaDelivered(method string, media bool, status int, written int64) bool {
	return method == http.MethodGet && media && written > 0 &&
		(status == http.StatusOK || status == http.StatusPartialContent)
}

type startupSegmentKey struct{}

// WithStartupSegment records completion of the next video segment response.
func WithStartupSegment(ctx context.Context, complete func()) context.Context {
	return context.WithValue(ctx, startupSegmentKey{}, complete)
}

// NoteStartupSegmentDelivered runs after the full segment reaches the client writer.
func NoteStartupSegmentDelivered(ctx context.Context) {
	if complete, ok := ctx.Value(startupSegmentKey{}).(func()); ok {
		complete()
	}
}
