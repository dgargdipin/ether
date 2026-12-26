package frontend

import "context"

// LiveTVPlaybackQuality contains explicit output ceilings supplied by a
// client after tune. Zero leaves that part of the tune's quality unchanged.
type LiveTVPlaybackQuality struct {
	MaxWidth       int
	MaxHeight      int
	MaxBitrateKbps int
}

// LiveTVQualityNegotiator accepts a client's late quality request for an
// existing tune. It authorizes the viewer as Session does and makes the
// ceilings available to media delivery before returning.
type LiveTVQualityNegotiator interface {
	SessionWithQuality(ctx context.Context, id string, viewer *User, quality LiveTVPlaybackQuality) (LiveTVSessionInfo, error)
}
