package resolver

import (
	"slices"
	"sort"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func TestOrdinaryCandidateOrder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		a, b, c candidate
		want    []string
	}{
		{"mixed protocols",
			candidate{keys: rankKeys{usenet: true, hasAge: true, age: 2, size: 4}},
			candidate{keys: rankKeys{usenet: true, hasAge: true, age: 1, size: 12}},
			candidate{keys: rankKeys{torrent: true, size: 8}}, []string{"a", "b", "c"}},
		{"singles and packs",
			candidate{keys: rankKeys{size: 12}},
			candidate{keys: rankKeys{size: 4}, verified: true},
			candidate{keys: rankKeys{size: 120, pack: true}, verified: true}, []string{"a", "b", "c"}},
		{"unknown Usenet age",
			candidate{keys: rankKeys{usenet: true, hasAge: true, age: 2, size: 4}},
			candidate{keys: rankKeys{usenet: true, hasAge: true, age: 1, size: 12}},
			candidate{keys: rankKeys{usenet: true, size: 8}}, []string{"a", "b", "c"}},
		{"different language ranks",
			candidate{langRank: 1, delivery: 1, keys: rankKeys{size: 4}},
			candidate{langRank: 1, delivery: 0, keys: rankKeys{size: 12}},
			candidate{langRank: 2, keys: rankKeys{size: 8}}, []string{"a", "b", "c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.a.rel.ID, tc.b.rel.ID, tc.c.rel.ID = "a", "b", "c"
			for _, candidates := range [][]candidate{
				{tc.a, tc.b, tc.c}, {tc.a, tc.c, tc.b}, {tc.b, tc.a, tc.c},
				{tc.b, tc.c, tc.a}, {tc.c, tc.a, tc.b}, {tc.c, tc.b, tc.a},
			} {
				sort.SliceStable(candidates, func(i, j int) bool {
					return compareCandidates(candidates[i], candidates[j])
				})
				got := []string{candidates[0].rel.ID, candidates[1].rel.ID, candidates[2].rel.ID}
				if !slices.Equal(got, tc.want) {
					t.Fatalf("order = %v, want %v for every input permutation", got, tc.want)
				}
			}
		})
	}
}

func TestExplicitLongEpisodeRangeTargetsMiddle(t *testing.T) {
	name := "Bluey.S03E01-E49.1080p.WEB-DL"
	rel := core.Release{ID: "bluey-pack", Name: name, Protocol: core.ProtocolUsenet, Info: releaseparse.Parse(name)}
	req := core.SearchRequest{Type: core.TypeEpisode, Season: 3, Episode: 25}
	if !releaseparse.EpisodeMatchesRequest(rel.Info, req) {
		t.Fatalf("range %v excludes S03E25", rel.Info.Episodes)
	}
	if got := withTarget(rel, req); got.Target == nil || got.Target.Episode != 25 || got.Target.PackID != rel.ID {
		t.Fatalf("wrong playback target: %+v", got.Target)
	}
}
