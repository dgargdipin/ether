package adapters

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

type rankingModesFake struct {
	*rankingManagerFake
	shadow, tunnel bool
	tunnelErr      error
	asked          *int // counts mode lookups
}

func (m rankingModesFake) HotShadow(string) bool {
	if m.asked != nil {
		*m.asked++
	}
	return m.shadow
}
func (m rankingModesFake) HotTunnel(context.Context, string) (bool, error) {
	if m.asked != nil {
		*m.asked++
	}
	return m.tunnel, m.tunnelErr
}

type noHooks struct{ deterministicRanking }

func (noHooks) HasRankKey() bool   { return false }
func (noHooks) HasCondMatch() bool { return false }

const dubStep = "plugin:test.dub/dub"

// A ranking plugin that cannot run for this resolve and will not later is
// not applicable to Keep: it ranks without it, as playback does, and the
// title can settle. A plugin still loading is a gap that closes. A tunnel
// plugin is never run for Keep: it ranks without it and records the kind.
func TestKeepRankingPresence(t *testing.T) {
	rels := []core.Release{{ID: "a", Name: "film.1080p"}, {ID: "b", Name: "film.DUB.1080p"}}
	cond := core.ReleaseCondition{Field: dubStep, Operator: "equals", Value: "dub"}
	for _, tc := range []struct {
		name   string
		step   string
		config json.RawMessage
		setup  func(*rankingModesFake)
		noHost bool
		gap    bool     // Keep notes a closable evidence gap
		kinds  []string // Keep records these refusals
		ranked bool     // the step ranks for playback
		match  [2]bool  // the condition's (matched, known) for playback
	}{
		{name: "ready", step: dubStep, ranked: true, match: [2]bool{true, true}},
		{name: "not declared", step: "plugin:test.other/dub"},
		{name: "invalid config", step: dubStep, config: json.RawMessage(`[1]`), match: [2]bool{true, true}},
		{name: "no hooks", step: dubStep, setup: func(m *rankingModesFake) { m.rt = noHooks{} }, match: [2]bool{false, true}},
		{name: "no plugin host", step: dubStep, noHost: true, match: [2]bool{false, true}},
		{name: "shadow", step: dubStep, setup: func(m *rankingModesFake) { m.notReady, m.shadow = true, true }, match: [2]bool{false, true}},
		{name: "shadow behind a tunnel", step: dubStep, setup: func(m *rankingModesFake) { m.notReady, m.shadow, m.tunnel = true, true, true }, match: [2]bool{false, true}},
		{name: "tunnel unknown", step: dubStep, setup: func(m *rankingModesFake) { m.tunnelErr = context.Canceled }, gap: true, ranked: true, match: [2]bool{true, true}},
		{name: "loading", step: dubStep, setup: func(m *rankingModesFake) { m.notReady = true }, gap: true, match: [2]bool{false, true}},
		{name: "tunnel", step: dubStep, setup: func(m *rankingModesFake) { m.tunnel = true }, kinds: []string{core.KeepCoverageTunnelCondition, core.KeepCoverageTunnelRanking}, ranked: true, match: [2]bool{true, true}},
		// Ready, but no instance could be leased: a gap, and Keep asks the
		// plugin nothing more in this resolve.
		{name: "unavailable", step: dubStep, setup: func(m *rankingModesFake) { m.rt = &countingHot{unavailable: true} }, gap: true, match: [2]bool{false, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, keep := range []bool{false, true} {
				asked := 0
				m := rankingModesFake{rankingManagerFake: fixtureRanking(t), asked: &asked}
				if tc.setup != nil {
					tc.setup(&m)
				}
				a := Ranking{Manager: m, Registry: m.registry}
				if tc.noHost {
					a.Manager = nil
				}
				ctx := core.WithExplicitPlay(context.Background())
				if keep {
					ctx = core.WithKeptBackground(context.Background())
				}
				ctx, cov := core.WithSearchCoverage(ctx)
				s := a.NewResolve(ctx, core.ClientCaps{})
				keys := s.Rank(tc.step, tc.config, rels, nil)
				field := cond
				field.Field = tc.step
				matched, known := s.Match(rels[1], field, false)
				// Playback runs a tunnel plugin; Keep never does, and does not
				// run one it cannot yet tell apart.
				skipped := keep && (tc.name == "tunnel" || tc.name == "tunnel unknown")
				if (keys != nil) != (tc.ranked && !skipped) {
					t.Fatalf("keep=%t ranked %v", keep, keys)
				}
				want := tc.match
				switch {
				case keep && tc.name == "tunnel":
					want = [2]bool{false, false} // unknown
				case keep && tc.name == "tunnel unknown":
					want = [2]bool{false, true} // as while loading
				}
				if [2]bool{matched, known} != want {
					t.Fatalf("keep=%t condition (%t,%t), want %v", keep, matched, known, want)
				}
				// Playback finds a shadow plugin not offered by HotReady and
				// never asks for the mode.
				if !keep && asked != 0 {
					t.Fatalf("playback looked up the mode %d times", asked)
				}
				if h, ok := m.rt.(*countingHot); ok && h.calls != map[bool]int{false: 2, true: 1}[keep] {
					t.Fatalf("keep=%t asked the unavailable plugin %d times", keep, h.calls)
				}
				if !keep {
					continue
				}
				if cov.MissingEvidence() != tc.gap {
					t.Fatalf("gap %t, want %t", cov.MissingEvidence(), tc.gap)
				}
				if got := cov.KeepCoverage(); !slices.Equal(got, tc.kinds) && len(got)+len(tc.kinds) > 0 {
					t.Fatalf("kinds %v, want %v", got, tc.kinds)
				}
			}
		})
	}
}

// A tunnel plugin's condition is unknown for Keep. Under every rule action
// Keep is at most as permissive as playback: it never admits a release that
// the condition could exclude.
func TestKeepTunnelConditionFailsSafe(t *testing.T) {
	rels := []core.Release{{ID: "plain", Name: "film.1080p"}, {ID: "dub", Name: "film.DUB.1080p"}}
	for _, action := range []string{"require", "avoid", "prefer"} {
		t.Run(action, func(t *testing.T) {
			policy, err := releasepolicy.Compile([]core.ReleaseRule{{ID: "r", Name: "dub", Action: action, Conditions: []core.ReleaseCondition{{Field: dubStep, Operator: "equals", Value: "dub"}}}})
			if err != nil {
				t.Fatal(err)
			}
			evaluate := func(ctx context.Context, tunnel bool) []releasepolicy.Result {
				m := rankingModesFake{rankingManagerFake: fixtureRanking(t), tunnel: tunnel}
				s := Ranking{Manager: m, Registry: m.registry}.NewResolve(ctx, core.ClientCaps{})
				var out []releasepolicy.Result
				for _, r := range rels {
					out = append(out, policy.Evaluate(r, releasepolicy.Context{ExternalMatch: func(r core.Release, c core.ReleaseCondition) (bool, bool) { return s.Match(r, c, false) }}))
				}
				return out
			}
			play := evaluate(core.WithExplicitPlay(context.Background()), true)
			ctx, cov := core.WithSearchCoverage(core.WithKeptBackground(context.Background()))
			keep := evaluate(ctx, true)
			for i := range rels {
				if !keep[i].Rejected && play[i].Rejected {
					t.Errorf("%s: Keep admits what playback rejects", rels[i].ID)
				}
				if action != "prefer" && !keep[i].Rejected {
					t.Errorf("%s: Keep admits a release the condition could exclude", rels[i].ID)
				}
				if slices.Contains(keep[i].Preferences, 1) {
					t.Errorf("%s: Keep prefers on an unknown condition", rels[i].ID)
				}
			}
			if !cov.KeepPolicyOnly() || !slices.Equal(cov.KeepCoverage(), []string{core.KeepCoverageTunnelCondition}) {
				t.Fatalf("coverage %v policy-only %t", cov.KeepCoverage(), cov.KeepPolicyOnly())
			}
		})
	}
}
