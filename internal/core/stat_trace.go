package core

import (
	"context"
	"sync"
	"time"
)

// StatTrace collects how one STAT sample ran (usenet.Fetcher.StatStream),
// for the release health log line. Safe for concurrent use; the zero value
// is ready.
type StatTrace struct {
	mu sync.Mutex
	s  StatTraceStats
}

// StatTraceStats is a snapshot of a StatTrace.
type StatTraceStats struct {
	// Conns is the most connections one pass of the sample used at once
	// (workers that sent at least one batch, summed over the tier's
	// providers).
	Conns int
	// Depth is the deepest STAT pipeline one batch carried.
	Depth int
	// Resent counts straggler ids sent again on an idle connection, and
	// ResentWon those whose first answer came from the re-send.
	Resent, ResentWon int
	// ResentWait is the longest a straggler batch had been waiting on its
	// provider when its ids were re-sent.
	ResentWait time.Duration
	// Wall is the time StatStream ran.
	Wall time.Duration
	// RetentionDemoted counts providers asked after the others because the
	// post is older than their learned retention.
	RetentionDemoted int
	// Undecided records a provider error that remained unresolved when
	// sampling stopped.
	Undecided bool
}

// Update applies fn to the trace under its lock.
func (t *StatTrace) Update(fn func(*StatTraceStats)) {
	if t == nil {
		return
	}
	t.mu.Lock()
	fn(&t.s)
	t.mu.Unlock()
}

// Stats returns a snapshot.
func (t *StatTrace) Stats() StatTraceStats {
	if t == nil {
		return StatTraceStats{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.s
}

type statTraceKey struct{}

// WithStatTrace attaches t to the STAT requests made with ctx. A nil t
// returns ctx unchanged.
func WithStatTrace(ctx context.Context, t *StatTrace) context.Context {
	if t == nil {
		return ctx
	}
	return context.WithValue(ctx, statTraceKey{}, t)
}

// StatTraceFrom returns the trace attached by WithStatTrace, or nil.
func StatTraceFrom(ctx context.Context) *StatTrace {
	t, _ := ctx.Value(statTraceKey{}).(*StatTrace)
	return t
}
