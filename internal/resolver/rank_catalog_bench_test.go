package resolver

import (
	"context"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// BenchmarkRankCatalogEpisode adds the sibling season, episode and stored
// titles that a mirrored show contributes to episode identity checks.
func BenchmarkRankCatalogEpisode(b *testing.B) {
	s, req, sreq, profile := episodeRankSetup(b)
	req.Title.ShowKey = core.ShowKey(9001)
	facts := core.EpisodeIdentity{
		Seasons:  map[int]string{1: "Season 1", 2: "Season 2", 3: "Season 3"},
		Episodes: map[int]string{}, StoredTitles: map[core.RatingKey][]string{},
	}
	for i := 1; i <= 12; i++ {
		name := fmt.Sprintf("Harbor Lights %d", i)
		if i == 5 {
			name = req.Title.Title
		}
		facts.Episodes[i] = name
		facts.StoredTitles[core.EpisodeKey(9001, 2, i)] = []string{name}
	}
	calls := 0
	s.episodeIdentity = func(context.Context, core.RatingKey, core.EpisodeOrder, int, int, []string) (core.EpisodeIdentity, error) {
		calls++
		return facts, nil
	}
	releases := episodeRankReleases(episodeRankNames(475, ""))
	run := func() {
		var trace Trace
		cands, _, err := s.rankCandidates(b.Context(), req, sreq, profile, releases, &trace, "")
		if err != nil || len(cands) == 0 || len(trace.Candidates) != len(releases) {
			b.Fatalf("%d candidates, %d traces: %v", len(cands), len(trace.Candidates), err)
		}
	}
	run()
	if calls == 0 {
		b.Fatal("missing episode identity")
	}
	b.ReportAllocs()
	for b.Loop() {
		run()
	}
}
