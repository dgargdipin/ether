package resolver

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// coverageIndexer answers like fakeIndexer and notes on the search's
// coverage what its fleet missed: note is nil for a complete answer.
type coverageIndexer struct {
	fakeIndexer
	note func(context.Context)
}

func (c *coverageIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	if c.note != nil {
		c.note(ctx)
	}
	return c.fakeIndexer.Search(ctx, req)
}

// An answer that lacks only an indexer Ether refused without a request
// (spent quota, a pause) is cached like a complete one until that indexer
// can be asked again: Auto, a picked release or slot and another viewer
// reuse it, and it is searched again once the indexer is back. A request
// that failed keeps the short incomplete entry, which a picked version
// bypasses.
func TestSearchGapCachesAnswerUntilIndexerReturns(t *testing.T) {
	hd := rel("hd", "The.Signal.1999.1080p.BluRay.x264-GRP", 8000)
	uhd := rel("uhd", "The.Signal.1999.2160p.UHD.BluRay.x265-GRP", 20000)
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	title := matrixTitle()
	start := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	back := start.Add(10 * time.Minute) // within the 30 minute search cache TTL

	t.Run("refused without a request", func(t *testing.T) {
		clock := &fakeClock{t: start}
		idx := &coverageIndexer{
			fakeIndexer: fakeIndexer{releases: []core.Release{hd, uhd}},
			note:        func(ctx context.Context) { core.NoteSearchGap(ctx, back) },
		}
		svc := New(idx, fakeHealth{}, nil, testCfg(), Options{Now: clock.now})
		defer svc.Close()
		if res, err := svc.Resolve(ctx, core.ResolveRequest{Title: title, Client: appleTVCaps()}); err != nil || res == nil {
			t.Fatalf("first play: %+v, %v", res, err)
		}
		entry, ok := svc.searchEntryFor(searchRequestFor(title))
		if !ok || entry.incomplete || !entry.expires.Equal(back) {
			t.Fatalf("cache entry ok=%v incomplete=%v expires=%v; want a whole answer until %v", ok, entry.incomplete, entry.expires, back)
		}
		clock.add(2 * time.Minute) // an incomplete entry lasts 30s
		slot := versionSlot{Kind: "tier", Height: 1080}.id()
		for _, tc := range []struct {
			name string
			req  core.ResolveRequest
		}{
			{"auto", core.ResolveRequest{Title: title, Client: appleTVCaps()}},
			{"picked release", core.ResolveRequest{Title: title, Client: appleTVCaps(), Prefer: hd.ID, PreferredOnly: true}},
			{"picked slot", core.ResolveRequest{Title: title, Client: appleTVCaps(), Prefer: slot, PreferredOnly: true}},
			{"another viewer", core.ResolveRequest{Title: title, Client: webCaps()}},
		} {
			res, err := svc.Resolve(ctx, tc.req)
			if tc.req.Prefer == hd.ID && (err != nil || res == nil || res.Release.ID != hd.ID) {
				t.Fatalf("%s: %+v, %v", tc.name, res, err)
			} else if tc.req.Prefer == "" && (err != nil || res == nil) {
				t.Fatalf("%s: %+v, %v", tc.name, res, err)
			}
			if n := idx.searches.Load(); n != 1 {
				t.Fatalf("%s: searches=%d; want 1 while the refused indexer is out", tc.name, n)
			}
			if trace := svc.Traces()[0]; !slices.ContainsFunc(trace.Discovery, func(d DiscoveryTrace) bool { return d.Path == "cache" }) {
				t.Fatalf("%s: discovery %+v; want the cached answer", tc.name, trace.Discovery)
			}
		}
		clock.add(10 * time.Minute)
		if _, err := svc.Resolve(ctx, core.ResolveRequest{Title: title, Client: appleTVCaps()}); err != nil {
			t.Fatal(err)
		}
		if n := idx.searches.Load(); n != 2 {
			t.Fatalf("searches=%d; want a new search once the refused indexer is back", n)
		}
	})

	t.Run("request failed", func(t *testing.T) {
		clock := &fakeClock{t: start}
		idx := &coverageIndexer{
			fakeIndexer: fakeIndexer{releases: []core.Release{hd, uhd}},
			note:        core.NoteSearchIncomplete,
		}
		svc := New(idx, fakeHealth{}, nil, testCfg(), Options{Now: clock.now})
		defer svc.Close()
		if res, err := svc.Resolve(ctx, core.ResolveRequest{Title: title, Client: appleTVCaps()}); err != nil || res == nil {
			t.Fatalf("first play: %+v, %v", res, err)
		}
		entry, ok := svc.searchEntryFor(searchRequestFor(title))
		if !ok || !entry.incomplete || !entry.expires.Equal(start.Add(incompleteSearchTTL)) {
			t.Fatalf("cache entry ok=%v incomplete=%v expires=%v; want the %v incomplete entry", ok, entry.incomplete, entry.expires, incompleteSearchTTL)
		}
		res, err := svc.Resolve(ctx, core.ResolveRequest{Title: title, Client: appleTVCaps(), Prefer: hd.ID, PreferredOnly: true})
		if err != nil || res == nil || res.Release.ID != hd.ID {
			t.Fatalf("picked version: %+v, %v", res, err)
		}
		if n := idx.searches.Load(); n != 2 {
			t.Fatalf("searches=%d; want the picked version to search again", n)
		}
	})
}

// An answer missing a refused indexer never proves a title unavailable:
// the indexer may hold it. One that found nothing is not cached either.
func TestSearchGapDoesNotMarkUnavailable(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	gap := func(ctx context.Context) { core.NoteSearchGap(ctx, now.Add(time.Hour)) }
	other := rel("x", "Other.Movie.2020.1080p.BluRay.x264-GRP", 8000)
	for _, tc := range []struct {
		name        string
		releases    []core.Release
		note        func(context.Context)
		unavailable bool
	}{
		{"empty answer with a gap", nil, gap, false},
		{"no candidate with a gap", []core.Release{other}, gap, false},
		{"empty complete answer", nil, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx := &coverageIndexer{fakeIndexer: fakeIndexer{releases: tc.releases}, note: tc.note}
			svc := New(idx, fakeHealth{}, nil, testCfg(), Options{Now: func() time.Time { return now }})
			defer svc.Close()
			title := matrixTitle()
			if _, err := svc.Resolve(ctx, core.ResolveRequest{Title: title, Client: webCaps()}); err == nil {
				t.Fatal("resolved a title with no candidate")
			}
			if known, avail := svc.Available(ctx, title.Key); (known && !avail) != tc.unavailable {
				t.Fatalf("known=%v avail=%v; want unavailable %v", known, avail, tc.unavailable)
			}
			if entry, ok := svc.searchEntryFor(searchRequestFor(title)); tc.note != nil && len(tc.releases) == 0 && ok {
				t.Fatalf("an empty answer with a gap was cached: %+v", entry)
			}
		})
	}
}
