package core

import (
	"context"
	"math/bits"
	"slices"
	"strings"
	"time"
)

// Keep coverage kinds name a source whose answer a Keep search went without
// because of a standing rule for Keep, not an outage: the same source would
// answer playback. They are the only values stored for a Keep job's coverage.
const (
	// A site's session is missing or rejected; Keep never signs in.
	KeepCoverageSignedOut = "signed-out"
	// A source's declared limit leaves Keep nothing on any day: a plugin's
	// one search per window, or an indexer limit too small for background
	// work.
	KeepCoverageSourceLimit = "source-limit"
	// A plugin search needs a tunnel; Keep never opens one.
	KeepCoverageTunnel = "tunnel"
	// A ranking plugin needs a tunnel; Keep ranks without it.
	KeepCoverageTunnelRanking = "tunnel-ranking"
	// The profile ranks with plugins but no plugin host runs; Keep ranks
	// without them, as playback does.
	KeepCoveragePluginRankingUnavailable = "plugin-ranking-unavailable"
	// A release rule's plugin condition needs a tunnel; for Keep it is
	// unknown, so the rule refuses the release.
	KeepCoverageTunnelCondition = "tunnel-condition"
	// Keep's share of an indexer's daily budget is spent until the next day.
	KeepCoverageIndexerShare = "indexer-share"
	// Keep's half of a plugin's declared allowance is spent until a search
	// leaves its window.
	KeepCoverageSourceShare = "source-share"
)

// keepCoverageKinds is the one classification of Keep's own refusals, in
// stored (sorted) order. A refusal that can never end for Keep is complete for
// the pass: the title settles and the kind is recorded. A spent share ends at
// a known time, so the search is a gap until then (NoteKeepShare).
var keepCoverageKinds = []struct {
	kind   string
	closes bool
}{
	{KeepCoverageIndexerShare, true},
	{KeepCoveragePluginRankingUnavailable, false},
	{KeepCoverageSignedOut, false},
	{KeepCoverageSourceLimit, false},
	{KeepCoverageSourceShare, true},
	{KeepCoverageTunnel, false},
	{KeepCoverageTunnelCondition, false},
	{KeepCoverageTunnelRanking, false},
}

func keepCoverageBit(kind string, closes bool) uint32 {
	for i, k := range keepCoverageKinds {
		if k.kind == kind && k.closes == closes {
			return 1 << i
		}
	}
	return 0
}

var keepShareBits = func() uint32 {
	var mask uint32
	for i, k := range keepCoverageKinds {
		if k.closes {
			mask |= 1 << i
		}
	}
	return mask
}()

// NoteKeepPolicy records that a source refused a Keep search by a rule that
// never ends for Keep. Keep's pass is complete without that answer; the kind
// is recorded. On any other search, or for a kind that is not one of these,
// the missing answer is an ordinary incomplete search.
func NoteKeepPolicy(ctx context.Context, kind string) {
	bit := keepCoverageBit(kind, false)
	if bit == 0 || !KeepWork(ctx) {
		NoteSearchIncomplete(ctx)
		return
	}
	for c := SearchCoverageFrom(ctx); c != nil; c = c.parent {
		c.keep.Or(bit)
	}
}

// NoteKeepShare records that a Keep search went without a source because
// Keep's share of it is spent until until. It is a gap (NoteSearchGap) that
// also names the share. Without a known end it is an incomplete search.
func NoteKeepShare(ctx context.Context, kind string, until time.Time) {
	bit := keepCoverageBit(kind, true)
	if bit == 0 || !KeepWork(ctx) || until.IsZero() {
		NoteSearchGap(ctx, until)
		return
	}
	for c := SearchCoverageFrom(ctx); c != nil; c = c.parent {
		c.keep.Or(bit)
	}
	noteGapUntil(ctx, until)
}

// KeepShareError is a refusal of a Keep request because Keep's share of a
// source is spent until Until. It wraps the budget refusal.
type KeepShareError struct {
	Kind  string
	Until time.Time
	Err   error
}

func (e *KeepShareError) Error() string { return e.Err.Error() }
func (e *KeepShareError) Unwrap() error { return e.Err }

// KeepPolicyError is a refusal of a Keep request by a rule that never ends
// for Keep (NoteKeepPolicy). It wraps the refusal.
type KeepPolicyError struct {
	Kind string
	Err  error
}

func (e *KeepPolicyError) Error() string { return e.Err.Error() }
func (e *KeepPolicyError) Unwrap() error { return e.Err }

// NoteKeepMiss notes err's refusal when it is a KeepShareError or a
// KeepPolicyError and reports whether it was one.
func NoteKeepMiss(ctx context.Context, err error) bool {
	switch e := keepRefusal(err).(type) {
	case *KeepShareError:
		NoteKeepShare(ctx, e.Kind, e.Until)
	case *KeepPolicyError:
		NoteKeepPolicy(ctx, e.Kind)
	default:
		return false
	}
	return true
}

// keepRefusal finds the first Keep refusal in err's chain, or nil.
func keepRefusal(err error) error {
	for err != nil {
		switch e := err.(type) {
		case *KeepShareError, *KeepPolicyError:
			return e
		case interface{ Unwrap() []error }:
			for _, cause := range e.Unwrap() {
				if found := keepRefusal(cause); found != nil {
					return found
				}
			}
			return nil
		case interface{ Unwrap() error }:
			err = e.Unwrap()
		default:
			return nil
		}
	}
	return nil
}

// KeepCoverage lists the recorded kinds, sorted.
func (c *SearchCoverage) KeepCoverage() []string {
	if c == nil {
		return nil
	}
	mask := c.keep.Load()
	out := make([]string, 0, bits.OnesCount32(mask))
	for i, k := range keepCoverageKinds {
		if mask&(1<<i) != 0 {
			out = append(out, k.kind)
		}
	}
	return out
}

// KeepRefusalsOnly reports that the only answers the search missed were
// refused by Keep's own rules: policies, and shares whose gap is all the
// gaps it has. Nil or a search that missed nothing reports false.
func (c *SearchCoverage) KeepRefusalsOnly() bool {
	return c != nil && c.keep.Load() != 0 && !c.incomplete.Load() && !c.otherGap.Load()
}

// KeepPolicyOnly reports that every answer the search missed was refused by
// a rule that never ends for Keep: the pass is complete.
func (c *SearchCoverage) KeepPolicyOnly() bool {
	return c.KeepRefusalsOnly() && c.keep.Load()&keepShareBits == 0 && c.gapUntil.Load() == 0
}

// KeepGapUntil reports, for a Keep search, whether every answer it missed
// can be asked again at a known time, and the earliest such time. Refusals
// that never end for Keep are complete answers and do not count. Outside
// Keep there are no such refusals and it matches GapOnly.
func (c *SearchCoverage) KeepGapUntil() (time.Time, bool) {
	if c == nil || c.incomplete.Load() {
		return time.Time{}, false
	}
	at := c.gapUntil.Load()
	if at == 0 {
		return time.Time{}, false
	}
	return time.Unix(0, at), true
}

// KeepShareOnly reports that the only answers the search missed for a time
// were held back by spent Keep shares (KeepGapUntil). Refusals that never
// end for Keep may sit beside them.
func (c *SearchCoverage) KeepShareOnly() bool {
	return c.KeepRefusalsOnly() && c.keep.Load()&keepShareBits != 0
}

// NoteKeepRefusals copies c's Keep refusals onto ctx's coverage. It is for a
// search that took c's answer without asking (a joined flight).
func NoteKeepRefusals(ctx context.Context, c *SearchCoverage) {
	if c == nil {
		return
	}
	mask := c.keep.Load()
	until := c.gapUntil.Load()
	for i, k := range keepCoverageKinds {
		if mask&(1<<i) == 0 {
			continue
		}
		if k.closes {
			NoteKeepShare(ctx, k.kind, time.Unix(0, until))
		} else {
			NoteKeepPolicy(ctx, k.kind)
		}
	}
}

// ValidKeepCoverage reports whether s is a stored coverage value: known
// kinds, sorted, each once, joined by commas; or empty.
func ValidKeepCoverage(s string) bool {
	if s == "" {
		return true
	}
	parts := strings.Split(s, ",")
	if !slices.IsSorted(parts) || len(slices.Compact(slices.Clone(parts))) != len(parts) {
		return false
	}
	for _, p := range parts {
		if !slices.ContainsFunc(keepCoverageKinds, func(k struct {
			kind   string
			closes bool
		}) bool {
			return k.kind == p
		}) {
			return false
		}
	}
	return true
}

// KeepGapError is a Keep search that missed only gaps with a known end. The
// job retries at RetryAt instead of backing off. Share is set when spent Keep
// shares are all it missed.
type KeepGapError struct {
	Until time.Time
	Share bool
	Err   error
}

func (e *KeepGapError) Error() string      { return e.Err.Error() }
func (e *KeepGapError) Unwrap() error      { return e.Err }
func (e *KeepGapError) RetryAt() time.Time { return e.Until }
