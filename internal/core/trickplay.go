package core

import (
	"context"
	"time"
)

// TrickplaySource identifies one playable source thumbnails can be
// extracted from: the release being streamed and the loopback URL its
// bytes are readable through (Playback.InputURL). Info carries the
// duration and, when known, the container keyframe index used to align
// extractions to keyframes.
type TrickplaySource struct {
	// Current fences publication after the owning source changes or disappears.
	Current   func() bool `json:"-"`
	ReleaseID string
	InputURL  string
	Info      MediaInfo
	// AvailableUntil is the playback position already read by the client.
	// Generators must only fill intervals at or before this point and may
	// advance it on later calls as playback progresses.
	AvailableUntil time.Duration
	Request        *TrickplayRequest
}

// TrickplayProvider supplies on-the-fly preview thumbnails (Plex "BIF"
// indexes) for releases as they stream. It is an optional capability:
// callers reach it through a type assertion or an optional dependency and
// must tolerate its absence. Implementations only extract from sources
// handed to EnsureTrickplay (an active playback or warmup session); they
// never resolve or download a title just for thumbnails.
type TrickplayProvider interface {
	// EnsureTrickplay starts (or continues) progressive thumbnail
	// generation for the source in the background. It returns
	// immediately; duplicate calls for a release already generating are
	// no-ops.
	EnsureTrickplay(ctx context.Context, src TrickplaySource)
	// TrickplayAvailable reports whether thumbnails for the release
	// exist or are being generated, so a front end can advertise them
	// (Plex's indexes="sd").
	TrickplayAvailable(releaseID string) bool
	// TrickplayBIF returns a snapshot of the release's sparse BIF index
	// built from the frames generated so far.
	TrickplayBIF(releaseID string) ([]byte, bool)
	// TrickplayFrame returns the JPEG of the latest generated frame at
	// or before at (a fallback still when no real frame precedes it).
	TrickplayFrame(releaseID string, at time.Duration) ([]byte, bool)
	// SetTrickplayFallback records a low-fidelity still (TMDB episode
	// still or backdrop, already JPEG at roughly BIF width) used to fill
	// not-yet-generated intervals. Real frames replace it as they arrive.
	SetTrickplayFallback(releaseID string, jpeg []byte)
}

// TrickplayLeaser is supplied by the runtime-owned shared provider. Acquire
// registers a holder and starts generation atomically with idle cancellation.
// Calls return promptly; consumers retain one lease until their source ends.
type TrickplayLeaser interface {
	AcquireTrickplay(context.Context, TrickplaySource) (TrickplayLease, error)
}

// TrickplayLease holds one release. Ensure after Release is inert. Release is
// idempotent; cancelIfIdle applies the caller's idle policy only when no other
// holder remains. Only the runtime owner can Close the provider.
type TrickplayLease interface {
	Ensure(context.Context, TrickplaySource)
	Release(cancelIfIdle bool)
}

// TrickplayState describes what a shared provider has published for one
// release without starting generation.
type TrickplayState struct {
	SampleJPEG    []byte
	CoverageUntil time.Duration
	Revision      uint64
	Generating    bool
}

// TrickplaySheetSnapshot captures one sheet's addressable cell JPEGs and
// metadata atomically from the provider.
type TrickplaySheetSnapshot struct {
	State    TrickplayState
	Cells    [][]byte
	Fallback bool
	Drawn    bool
}

// TrickplayInspector is an optional read-only capability on TrickplayProvider
// implementations that expose per-slot real-frame coverage, revision, and
// fallback status without starting generation.
type TrickplayInspector interface {
	TrickplayState(releaseID string, duration time.Duration) (TrickplayState, bool)
	TrickplaySheetSnapshot(releaseID string, duration time.Duration, startSlot, slotCount int) (TrickplaySheetSnapshot, bool)
}

const (
	TrickplayPreviewHeight  = 180
	TrickplayCoarseInterval = time.Minute
	TrickplayMaxJPEGBytes   = 32 << 10
)

// TrickplayRequest selects either the whole-title coarse index or a bounded
// set of fine slots in a requested sheet or around a scrub position.
type TrickplayRequest struct {
	Coarse bool
	Start  time.Duration
	Slots  int
}

// TrickplayDemand distinguishes live capability advertisement from readiness.
type TrickplayDemand interface {
	TrickplayEnabled() bool
	RequestTrickplay(context.Context, TrickplaySource)
}
