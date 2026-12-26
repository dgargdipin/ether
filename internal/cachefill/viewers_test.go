package cachefill

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestSpecificViewersGuideTheShelf(t *testing.T) {
	m, c, cat, w, now := selectionHarness(t)
	series(cat, 10, 0.01, now)
	series(cat, 20, 0.01, now)
	c.SpeculativeWarming = "off"
	c.PreloadEpisodesAhead = 1
	var scopes []string
	// The owner (1) is home; viewers 51 and 60 are shared accounts.
	m.deps.Household = func(_ context.Context, scope string) ([]core.User, error) {
		scopes = append(scopes, scope)
		if scope == "all" {
			return []core.User{{ID: 1}, {ID: 51}, {ID: 60}}, nil
		}
		return []core.User{{ID: 1}}, nil
	}
	completed(w, 51, core.EpisodeKey(10, 1, 1), now.Add(-time.Hour))
	completed(w, 60, core.EpisodeKey(20, 1, 1), now.Add(-time.Hour))
	keys := func() map[core.RatingKey]bool {
		t.Helper()
		plan, err := m.selectCandidates(context.Background(), *c, 10)
		if err != nil {
			t.Fatal(err)
		}
		out := map[core.RatingKey]bool{}
		for _, cand := range plan.Candidates {
			out[cand.Key] = true
		}
		return out
	}
	if got := keys(); len(got) != 0 {
		t.Fatalf("home scope learned from shared accounts: %v", got)
	}
	c.PreloadHouseholdScope = "viewers"
	c.PreloadHouseholdViewers = []int64{1, 51}
	got := keys()
	if len(got) != 1 || !got[core.EpisodeKey(10, 1, 2)] {
		t.Fatalf("chosen viewers' next episode missing or others leaked in: %v", got)
	}
	if scopes[len(scopes)-1] != "all" {
		t.Fatalf("chosen viewers were picked from scope %q, want all", scopes[len(scopes)-1])
	}
	// A chosen viewer who is no longer active simply drops out.
	c.PreloadHouseholdViewers = []int64{1, 99}
	if got := keys(); len(got) != 0 {
		t.Fatalf("unknown viewer added titles: %v", got)
	}
}
