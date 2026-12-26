package resolver

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// brokenPickIndexer takes four seconds to fail on one release. It works again
// after recoverAfter tries (0: never).
type brokenPickIndexer struct {
	*fakeIndexer
	id           string
	recoverAfter int
	mu           sync.Mutex
	fetched      []string
}

func (b *brokenPickIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	b.mu.Lock()
	b.fetched = append(b.fetched, r.ID)
	tries := 0
	for _, id := range b.fetched {
		if id == b.id {
			tries++
		}
	}
	b.mu.Unlock()
	if r.ID != b.id || b.recoverAfter > 0 && tries > b.recoverAfter {
		return b.fakeIndexer.FetchNZB(ctx, r)
	}
	time.Sleep(4 * time.Second)
	return nil, errors.New("connection reset")
}

// A saved version goes first. When it fails it is not tried again at once:
// it waits for its normal place in the ranking, so it is tried at most twice.
func TestFailedSavedVersionIsNotRepeatedAtOnce(t *testing.T) {
	movie := matrixTitle()
	episode := testEpisodeTitle(95396, 1, 2)
	first := rel("saved", "The.Signal.1999.1080p.BluRay.x264-AAA", 9000)
	second := rel("saved", "The.Signal.1999.720p.WEB-DL.x264-BBB", 3000)
	better := rel("other", "The.Signal.1999.1080p.BluRay.x264-CCC", 9000)
	worse := rel("other", "The.Signal.1999.720p.WEB-DL.x264-DDD", 3000)
	show := rel("saved", "Severance.S01E02.720p.WEB-DL.x264-BBB", 1000)
	showTop := rel("other", "Severance.S01E02.1080p.BluRay.x264-AAA", 4000)
	for _, tc := range []struct {
		name         string
		title        *core.Title
		releases     []core.Release // the saved one first
		only         bool
		recoverAfter int
		want         string
		order        []string // what was tried
		slotOrder    []string // the same for the Auto row of the menu, which puts the saved version first
	}{
		{name: "it ranks first", title: movie, releases: []core.Release{first, worse}, want: "other", order: []string{"saved", "saved", "other"}},
		{name: "it ranks first and recovers", title: movie, releases: []core.Release{first, worse}, recoverAfter: 1, want: "saved", order: []string{"saved", "saved"}},
		{name: "another copy ranks first", title: movie, releases: []core.Release{second, better}, want: "other", order: []string{"saved", "other"}, slotOrder: []string{"saved", "saved", "other"}},
		{name: "nothing else exists", title: movie, releases: []core.Release{first}, order: []string{"saved", "saved"}},
		{name: "only the saved version is wanted", title: movie, releases: []core.Release{first}, only: true, recoverAfter: 1, want: "saved", order: []string{"saved", "saved"}},
		{name: "it is also the saved series version", title: episode, releases: []core.Release{show, showTop}, want: "other", order: []string{"saved", "other"}, slotOrder: []string{"saved", "saved", "other"}},
	} {
		for _, prefer := range []string{"", versionSlot{Kind: "auto"}.id()} {
			t.Run(tc.name+"/"+prefer, func(t *testing.T) {
				want := tc.order
				if prefer != "" && tc.slotOrder != nil {
					want = tc.slotOrder
				}
				synctest.Test(t, func(t *testing.T) {
					cfg := testCfg()
					cfg.Resolver.HealthRace = 1 // one at a time, to see the order
					ix := &brokenPickIndexer{id: "saved", recoverAfter: tc.recoverAfter, fakeIndexer: &fakeIndexer{releases: tc.releases}}
					svc := New(ix, fakeHealth{}, nil, cfg, Options{})
					defer svc.Close()
					pick := svc.normalizeSearchResults(searchRequestFor(tc.title), tc.releases[:1])[0]
					if err := svc.RecordViewerChoice(t.Context(), 7, tc.title, pick.ID, pick, nil); err != nil {
						t.Fatal(err)
					}
					// Known results, so no early check runs during a search.
					if _, _, err := svc.searchCached(t.Context(), svc.searchRequest(t.Context(), tc.title), true); err != nil {
						t.Fatal(err)
					}
					ctx := core.WithExplicitPlay(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback))
					res, err := svc.Resolve(ctx, core.ResolveRequest{Title: tc.title, Client: webCaps(), User: &core.User{ID: 7}, Prefer: prefer, PreferredOnly: tc.only})
					got := ""
					if res != nil {
						got = res.Release.ID
					}
					ix.mu.Lock()
					defer ix.mu.Unlock()
					if got != tc.want || (err == nil) != (tc.want != "") || !slices.Equal(ix.fetched, want) {
						t.Errorf("played %q (err %v) after trying %v, want %q after %v", got, err, ix.fetched, tc.want, want)
					}
				})
			})
		}
	}
}
