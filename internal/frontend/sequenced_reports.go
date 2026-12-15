package frontend

import (
	"context"
	"fmt"
	"math"
	"time"
)

// ProgressSample is the exact Silo v2 sample before conversion to duration.
// InstallationID is the server installation identity, not the device ID.
type ProgressSample struct {
	InstallationID  string
	Sequence        uint64
	PositionSeconds float64
	Paused          bool
	// Stop finalizes playback under the same ownership gate as sample ordering.
	Stop bool
}

type ReportOutcome string

const (
	ReportApplied  ReportOutcome = "applied"
	ReportReplayed ReportOutcome = "replayed"
	ReportStale    ReportOutcome = "stale_sample"
	ReportConflict ReportOutcome = "conflict"
)

// SampleReporter reports an idempotent sample and returns its durable outcome.
// It is additive to Sessions.Report, whose existing semantics stay unchanged.
type SampleReporter interface {
	ReportSample(context.Context, SessionAccess, string, ProgressSample) (ReportOutcome, error)
}

// ValidProgressPosition checks that seconds can be converted to a duration.
func ValidProgressPosition(seconds float64) bool {
	return seconds >= 0 && seconds*float64(time.Second) < float64(math.MaxInt64)
}

// ProgressFingerprint is the exact position and pause payload of a sample.
func ProgressFingerprint(sample ProgressSample) string {
	return fmt.Sprintf("%016x/%t", math.Float64bits(sample.PositionSeconds+0), sample.Paused)
}

// CompareProgressReceipt returns Applied when a new sample may be written.
// Callers publish the new receipt only after the write succeeds.
func CompareProgressReceipt[T uint64 | string](previous, incoming T, oldFingerprint, fingerprint string) ReportOutcome {
	switch {
	case incoming < previous:
		return ReportStale
	case incoming > previous:
		return ReportApplied
	case oldFingerprint == fingerprint:
		return ReportReplayed
	default:
		return ReportConflict
	}
}
