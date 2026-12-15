package availability

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestExplicitSearchOpensAiredEpisodeWithoutHealthCheck(t *testing.T) {
	x := setup(t)
	ep := core.Title{Key: core.EpisodeKey(7, 1, 10), Type: core.TypeEpisode,
		Season: 1, Episode: 10, Released: x.now.Add(-24 * time.Hour)}
	x.cat.titles[ep.Key] = ep
	release := x.release("episode")
	assertVisible := func(want bool) {
		t.Helper()
		got := x.s.FilterDiscovery(core.WithPublishedAvailability(t.Context()), []core.Title{ep})
		if (len(got) != 0) != want {
			t.Fatalf("published visibility = %v, want %v", got, want)
		}
	}
	console := core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole)
	x.s.RecordSearch(core.WithUnattendedSearch(console), &ep, []core.Release{release})
	assertVisible(false)
	x.v.reject = true
	x.s.RecordSearch(console, &ep, []core.Release{release})
	assertVisible(false)
	x.v.reject = false
	x.s.RecordSearch(console, &ep, []core.Release{release})
	assertVisible(true)
	if x.s.hasPlayableObservation(t.Context(), ep.Key) || x.f.calls != 0 || x.v.calls != 0 {
		t.Fatal("search evidence must not record verified health or start provider work")
	}
	if x.s.isGateOpenFor(t.Context(), x.s.currentGatePolicy(), ep.Key, true) {
		t.Fatal("a search admission must stay eligible for configured health checks")
	}
}

func TestPremiereSearchEvidenceAfterGracePeriod(t *testing.T) {
	x := setup(t)
	ep := core.Title{Key: core.EpisodeKey(7, 1, 1), Type: core.TypeEpisode,
		Season: 1, Episode: 1, Released: x.now.Add(-time.Hour)}
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposeDetail)
	releases := []core.Release{x.release("premiere")}
	x.s.RecordSearch(ctx, &ep, releases)
	if len(x.s.FilterDiscovery(ctx, []core.Title{ep})) != 0 {
		t.Fatal("an unverified listing opened a new premiere")
	}
	x.now = ep.Released.Add(showEvidence)
	x.s.RecordSearch(core.WithCachedIndexerSearch(ctx), &ep, releases)
	if len(x.s.FilterDiscovery(ctx, []core.Title{ep})) != 1 {
		t.Fatal("the cached search did not open the aired premiere after the grace period")
	}
}
