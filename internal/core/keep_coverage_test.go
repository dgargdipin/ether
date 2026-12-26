package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

// Keep's own refusals are one classification: a policy leaves the pass
// complete, a spent share is a gap until a known time (a policy beside it
// does not change that), and anything else missing is an ordinary
// incomplete search. All count as incomplete for caching, and only gaps
// alone are a gap for playback's cache. Outside Keep every refusal is an
// ordinary miss.
func TestKeepRefusalCoverage(t *testing.T) {
	until := time.Unix(1800000000, 0)
	type state struct{ policyOnly, shareOnly, keepGap, gapOnly bool }
	for _, tc := range []struct {
		name  string
		keep  bool
		note  func(context.Context)
		kinds []string
		want  state
	}{
		{"policy", true, func(ctx context.Context) { NoteKeepPolicy(ctx, KeepCoverageTunnel) }, []string{"tunnel"}, state{true, false, false, false}},
		{"two policies", true, func(ctx context.Context) {
			NoteKeepPolicy(ctx, KeepCoverageTunnel)
			NoteKeepPolicy(ctx, KeepCoverageSignedOut)
		}, []string{"signed-out", "tunnel"}, state{true, false, false, false}},
		{"share", true, func(ctx context.Context) { NoteKeepShare(ctx, KeepCoverageIndexerShare, until) }, []string{"indexer-share"}, state{false, true, true, true}},
		{"share error", true, func(ctx context.Context) {
			NoteKeepMiss(ctx, fmt.Errorf("wrapped: %w", errors.Join(errors.New("x"), &KeepShareError{Kind: KeepCoverageSourceShare, Until: until, Err: ErrBudgetExhausted})))
		}, []string{"source-share"}, state{false, true, true, true}},
		{"policy error", true, func(ctx context.Context) {
			NoteKeepMiss(ctx, &KeepPolicyError{Kind: KeepCoverageSourceLimit, Err: ErrBudgetExhausted})
		}, []string{"source-limit"}, state{true, false, false, false}},
		{"policy and share", true, func(ctx context.Context) {
			NoteKeepPolicy(ctx, KeepCoverageTunnel)
			NoteKeepShare(ctx, KeepCoverageIndexerShare, until)
		}, []string{"indexer-share", "tunnel"}, state{false, true, true, false}},
		{"share and other gap", true, func(ctx context.Context) {
			NoteKeepShare(ctx, KeepCoverageIndexerShare, until)
			NoteSearchGap(ctx, until.Add(time.Hour))
		}, []string{"indexer-share"}, state{false, false, true, true}},
		{"policy and outage", true, func(ctx context.Context) {
			NoteKeepPolicy(ctx, KeepCoverageTunnel)
			NoteSearchIncomplete(ctx)
		}, []string{"tunnel"}, state{false, false, false, false}},
		{"unknown kind", true, func(ctx context.Context) { NoteKeepPolicy(ctx, "tracker.example") }, nil, state{false, false, false, false}},
		{"share as policy", true, func(ctx context.Context) { NoteKeepPolicy(ctx, KeepCoverageIndexerShare) }, nil, state{false, false, false, false}},
		{"share without end", true, func(ctx context.Context) { NoteKeepShare(ctx, KeepCoverageSourceShare, time.Time{}) }, nil, state{false, false, false, false}},
		{"policy outside Keep", false, func(ctx context.Context) { NoteKeepPolicy(ctx, KeepCoverageTunnel) }, nil, state{false, false, false, false}},
		{"share outside Keep", false, func(ctx context.Context) { NoteKeepShare(ctx, KeepCoverageIndexerShare, until) }, nil, state{false, false, true, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.keep {
				ctx = WithKeptBackground(ctx)
			}
			outer, parent := WithSearchCoverage(ctx)
			inner, c := WithSearchCoverage(outer)
			tc.note(inner)
			for _, cov := range []*SearchCoverage{c, parent} {
				_, gapOnly := cov.GapOnly()
				_, keepGap := cov.KeepGapUntil()
				got := state{cov.KeepPolicyOnly(), cov.KeepShareOnly(), keepGap, gapOnly}
				if !cov.Incomplete() || got != tc.want || !slices.Equal(cov.KeepCoverage(), tc.kinds) && len(tc.kinds)+len(cov.KeepCoverage()) > 0 {
					t.Fatalf("incomplete %t state %+v kinds %v, want %+v %v", cov.Incomplete(), got, cov.KeepCoverage(), tc.want, tc.kinds)
				}
			}
			// A follower that took this answer gets the same record.
			jctx, joined := WithSearchCoverage(ctx)
			if c.KeepRefusalsOnly() {
				NoteKeepRefusals(jctx, c)
				if !slices.Equal(joined.KeepCoverage(), tc.kinds) || joined.KeepPolicyOnly() != tc.want.policyOnly || joined.KeepShareOnly() != tc.want.shareOnly {
					t.Fatalf("joined kinds %v", joined.KeepCoverage())
				}
			}
		})
	}
	for value, ok := range map[string]bool{"": true, "signed-out": true, "indexer-share,signed-out,tunnel": true, "tunnel,signed-out": false, "tunnel,tunnel": false, "tracker.example": false, "tunnel,": false} {
		if ValidKeepCoverage(value) != ok {
			t.Errorf("ValidKeepCoverage(%q) = %t", value, !ok)
		}
	}
}
