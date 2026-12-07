package core

import (
	"context"
	"errors"
	"time"
)

// RepairEvent reports verified damage and bounded recovery work. Offset is in
// the selected media file, never an NNTP article or archive-volume coordinate.
// Estimate is conservative, not a guarantee; zero means not yet known.
type RepairEvent struct {
	Key            int
	Attempt        uint64 // distinguishes concurrent readers repairing one article
	Offset         int64
	Approximate    bool
	Phase          string // missing, planning, repairing, repaired, failed, obsolete
	Estimate       time.Duration
	RemainingBytes int64
}

// RepairWindow is playback's current useful repair lifetime. A zero deadline
// leaves the source's ordinary bound in force. Stop cancels obsolete work.
type RepairWindow struct {
	Deadline       time.Time
	Stop           bool
	ReadAheadBytes int64
}

type RepairReporter interface {
	SetRepairHandler(func(RepairEvent) RepairWindow)
}

// RecoveryBuffer reports contiguous, published media, not the encoder's input
// offset. It deliberately does not claim that bytes reached the client.
type RecoveryBuffer struct {
	Position, ReadyUntil time.Duration
	SeekAt               time.Time // a discontinuous output request invalidates older telemetry
	// DeliveredUntil is contiguous complete HTTP delivery, not a promise that
	// the client retained or decoded it. Zero means unavailable.
	DeliveredUntil time.Duration
}
type RecoveryBufferSource interface{ RecoveryBuffer() RecoveryBuffer }

// BufferedInputSwapper preserves published media before starting replacement
// input at the contiguous buffer boundary. The caller must verify identity timeline alignment at the playhead and
// buffer boundary; differing trailing durations alone do not prevent reuse.
type BufferedInputSwapper interface {
	SwapInputBuffered(context.Context, string, MediaInfo, time.Duration) error
}

type replacementReleaseKey struct{}

// WithReplacementRelease identifies the media release for an input swap or retry.
func WithReplacementRelease(ctx context.Context, releaseID string) context.Context {
	return context.WithValue(ctx, replacementReleaseKey{}, releaseID)
}

func ReplacementRelease(ctx context.Context) string {
	releaseID, _ := ctx.Value(replacementReleaseKey{}).(string)
	return releaseID
}

// ReplacementOutputWaiter waits for the replacement to extend the contiguous
// published output. A successful return does not claim client delivery or decode.
type ReplacementOutputWaiter interface {
	WaitForReplacementOutput(context.Context, string) error
}

// InputSwapState identifies the input currently held by an encoder session.
type InputSwapState interface {
	CurrentSwapInput() string
}

// ErrReplacementSuperseded means a seek or another input change abandoned
// the original handoff; its old source must not be used for rollback.
var ErrReplacementSuperseded = errors.New("replacement output superseded")

// ErrEncoderExhausted means the encoder session reached its per-session or
// per-segment failure cap or the client is gone; further failover swaps
// against this session cannot succeed.
var ErrEncoderExhausted = errors.New("encoder session exhausted")

// DamagedSegmentSkipper advances a mid-stream HLS session past a bounded range
// of corrupt input segments when no alternate release can recover them.
type DamagedSegmentSkipper interface {
	SkipDamagedSegment(ctx context.Context, inputURL string, info MediaInfo, at time.Duration) error
}

// PlaybackTimeline carries actual client position without changing history.
type PlaybackTimeline interface {
	PlaybackProgress(userID int64, clientID string, key RatingKey, position time.Duration, state string)
}

// OutputBitrateReducer switches segmented output to an encode under a total
// bitrate budget while retaining the current input and the delivered format.
type OutputBitrateReducer interface {
	ReduceOutputBitrate(ctx context.Context, input string, limitKbps int) (Decision, error)
}

// AdaptiveBitrateCapper caps the active master after a source down-failover.
type AdaptiveBitrateCapper interface {
	CapAdaptiveBitrate(input string, kbps int) (Decision, error)
}
