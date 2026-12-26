package core

import (
	"context"
	"sync/atomic"
	"time"
)

// SearchCoverage records whether a fleet search heard from every indexer it
// meant to ask. A search that skipped a paused indexer, or lost one to a
// timeout or an outage, is incomplete: its answer must not be cached as the
// fleet's answer or turned into "unavailable", because the missing indexer
// may hold the release.
//
// An indexer Ether refused without sending a request, because its quota is
// spent or it is paused until a known time, is a gap (NoteSearchGap): the
// search is still incomplete, but its answer stands until that indexer can
// be asked again (GapOnly).
type SearchCoverage struct {
	missingEvidence atomic.Bool
	incomplete      atomic.Bool
	// gapUntil is the earliest time, in Unix nanoseconds, a gap's indexer
	// can be asked again; 0 for no gap.
	gapUntil atomic.Int64
	// otherGap is set by a gap that is not a spent Keep share.
	otherGap atomic.Bool
	// keep holds the Keep refusal kinds noted (keepCoverageKinds bits).
	keep   atomic.Uint32
	parent *SearchCoverage
}

type searchCoverageKey struct{}

// WithSearchCoverage returns ctx carrying a fresh coverage record. A record
// already on ctx becomes its parent: a gap noted on the new record is also
// noted on the outer one, so a caller that spans several resolves (playback
// retries) sees every gap while each resolve still judges only its own.
func WithSearchCoverage(ctx context.Context) (context.Context, *SearchCoverage) {
	c := &SearchCoverage{parent: SearchCoverageFrom(ctx)}
	return context.WithValue(ctx, searchCoverageKey{}, c), c
}

// SearchCoverageFrom returns ctx's coverage record, or nil.
func SearchCoverageFrom(ctx context.Context) *SearchCoverage {
	c, _ := ctx.Value(searchCoverageKey{}).(*SearchCoverage)
	return c
}

// CarrySearchCoverage carries src's coverage record into dst, for a search
// that runs on a context detached from its caller.
func CarrySearchCoverage(dst, src context.Context) context.Context {
	if c := SearchCoverageFrom(src); c != nil {
		return context.WithValue(dst, searchCoverageKey{}, c)
	}
	return dst
}

// NoteSearchIncomplete marks ctx's search as missing an indexer's answer.
func NoteSearchIncomplete(ctx context.Context) {
	for c := SearchCoverageFrom(ctx); c != nil; c = c.parent {
		c.incomplete.Store(true)
	}
}

// NoteSearchGap marks ctx's search as missing the answer of an indexer
// Ether refused without a request (its quota spent, a pause) and that every
// caller can ask again at until. A zero until is an ordinary gap
// (NoteSearchIncomplete).
func NoteSearchGap(ctx context.Context, until time.Time) {
	if until.IsZero() {
		NoteSearchIncomplete(ctx)
		return
	}
	for c := SearchCoverageFrom(ctx); c != nil; c = c.parent {
		c.otherGap.Store(true)
	}
	noteGapUntil(ctx, until)
}

func noteGapUntil(ctx context.Context, until time.Time) {
	at := until.UnixNano()
	for c := SearchCoverageFrom(ctx); c != nil; c = c.parent {
		for {
			old := c.gapUntil.Load()
			if (old != 0 && old <= at) || c.gapUntil.CompareAndSwap(old, at) {
				break
			}
		}
	}
}

// Incomplete reports whether an indexer's answer was missing, a gap or a
// Keep refusal (keep_coverage.go) included, so that no such answer is
// cached as the fleet's. A nil record reports false.
func (c *SearchCoverage) Incomplete() bool {
	return c != nil && (c.incomplete.Load() || c.gapUntil.Load() != 0 || c.keep.Load() != 0)
}

// GapOnly reports whether the only answers the search missed were gaps
// (NoteSearchGap), and the earliest time one of their indexers can be
// asked again. Spent Keep shares are gaps. A complete search, or one that
// missed another answer, reports false.
func (c *SearchCoverage) GapOnly() (time.Time, bool) {
	if c == nil || c.incomplete.Load() || c.keep.Load()&^keepShareBits != 0 {
		return time.Time{}, false
	}
	at := c.gapUntil.Load()
	if at == 0 {
		return time.Time{}, false
	}
	return time.Unix(0, at), true
}

// A source partial record notes that a source answered a search but said its
// answer holds only part of what it has (an add-on's "incomplete": true). It
// is kept apart from SearchCoverage, which also counts Ether's own skipped,
// failed or unfinished lookups.
type sourcePartialKey struct{}

// WithSourcePartial returns ctx carrying a fresh source partial record for
// one indexer's answer.
func WithSourcePartial(ctx context.Context) (context.Context, *atomic.Bool) {
	p := new(atomic.Bool)
	return context.WithValue(ctx, sourcePartialKey{}, p), p
}

// NoteSourcePartial marks the answer on ctx as partial by its source's own
// report. Without a record it does nothing.
func NoteSourcePartial(ctx context.Context) {
	if p, _ := ctx.Value(sourcePartialKey{}).(*atomic.Bool); p != nil {
		p.Store(true)
	}
}

// NoteKeepEvidenceGap marks a missing input that can change the winning
// release. An incomplete indexer search alone can still prove a match.
func NoteKeepEvidenceGap(ctx context.Context) {
	if KeepWork(ctx) {
		for c := SearchCoverageFrom(ctx); c != nil; c = c.parent {
			c.missingEvidence.Store(true)
			c.incomplete.Store(true)
		}
	}
}

func (c *SearchCoverage) MissingEvidence() bool {
	return c != nil && c.missingEvidence.Load()
}
