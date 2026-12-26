package debrid

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// The provider-level pins of claims_base_test.go on every lane. This file
// uses nothing the claims added, so it runs on the code before claims too:
// that is where testdata/claims_lanes.golden.json was recorded.

type claimLane struct {
	name string
	ctx  func() context.Context
}

func claimLanes() []claimLane {
	return []claimLane{
		{"play", context.Background},
		{"ask", func() context.Context {
			return core.WithIndexerPurpose(context.Background(), core.IndexerPurposeConsole)
		}},
		{"prepare", func() context.Context {
			return core.WithNextEpisodePreparation(context.Background(), core.EpisodeKey(1, 1, 1), func() bool { return true })
		}},
		{"background", func() context.Context {
			return core.WithBackgroundBudget(context.Background(), func(context.Context, string, string, int64) error { return nil })
		}},
	}
}

// laneGolden is the recorded result of every base case on every lane, by
// "case@lane".
func laneGolden(t *testing.T) map[string]sweepResult {
	t.Helper()
	raw, err := os.ReadFile("testdata/claims_lanes.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden map[string]sweepResult
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	return golden
}

func TestBaseLaneSequences(t *testing.T) {
	golden := laneGolden(t)
	for _, tc := range baseCases() {
		for _, ln := range claimLanes() {
			t.Run(tc.name+"@"+ln.name, func(t *testing.T) {
				want, ok := golden[tc.name+"@"+ln.name]
				if !ok {
					t.Fatal("no recorded sequence")
				}
				got, acq, err := runBase(t, tc, ln.ctx(), nil)
				torrent := ""
				if acq != nil {
					torrent = acq.TorrentID
				}
				if rule := ruleTrace(want.Requests, tc.ruleKeeps, true); !slices.Equal(got, rule) || errText(err) != want.Err || torrent != want.Torrent {
					t.Fatalf("requests %q (%v, torrent %q)\nwant %q (%s, torrent %q)", got, err, torrent, rule, want.Err, want.Torrent)
				}
			})
		}
	}
}
