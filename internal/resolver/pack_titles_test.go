package resolver

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A season pack's target knows the show's titles, also when it comes back from
// a cache, and does not carry them as evidence.
func TestSeasonPackTargetKnowsTheShowsTitles(t *testing.T) {
	req := core.SearchRequest{Type: core.TypeEpisode, Title: "Copper Harbor", AlternativeTitles: []string{"Kupferhafen"}, Season: 1, Episode: 3}
	rel := core.Release{ID: "pack", Name: "Copper.Harbor.S01.1080p", Protocol: core.ProtocolTorrent, Info: core.ReleaseInfo{FullSeason: true, Seasons: []int{1}}}
	fresh := withTarget(rel, req)
	stored := fresh
	target := *fresh.Target
	target.PackTitles = nil // not stored
	stored.Target = &target
	for _, got := range []core.Release{fresh, withTarget(stored, req)} {
		if !slices.Contains(got.Target.PackTitles, "Copper Harbor") || !slices.Contains(got.Target.PackTitles, "Kupferhafen") || len(got.Target.ShowTitles) != 0 {
			t.Fatalf("titles %q, evidence %q", got.Target.PackTitles, got.Target.ShowTitles)
		}
	}
}

// More titles of the show can be known at Play than at the preparation. What
// was prepared is still the same file, for a changed episode it is not.
func TestPreparedPackOutlivesNewShowTitles(t *testing.T) {
	prepared := core.Release{ID: "pack", Protocol: core.ProtocolUsenet, Target: &core.ReleaseTarget{Season: 1, Episode: 3, PackTitles: []string{"Copper Harbor"}}}
	for episode, want := range map[int]bool{3: true, 4: false} {
		played := prepared
		played.Target = &core.ReleaseTarget{Season: 1, Episode: episode, PackTitles: []string{"Copper Harbor", "Kupferhafen"}}
		pick := recentWarmPick{nzb: []byte("nzb"), release: prepared}
		if got := pick.matches(played); got != want {
			t.Errorf("episode %d: prepared version kept=%v, want %v", episode, got, want)
		}
		p := &searchPreparation{releases: map[string]core.Release{"pack": prepared}, byID: map[string]*candidateCheck{"pack": {}}}
		cs := []candidate{{rel: played}}
		p.attach(cs)
		if got := cs[0].prepared != nil; got != want {
			t.Errorf("episode %d: check kept=%v, want %v", episode, got, want)
		}
	}
}
