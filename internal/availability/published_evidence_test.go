package availability

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

type recentShowEvidenceCatalog struct {
	*fakeCatalog
	t         *testing.T
	caller    context.Context
	denied    core.RatingKey
	failBatch bool
	reads     [][]core.RatingKey
}

func (c *recentShowEvidenceCatalog) PublishedDiscoveryEvidence(ctx context.Context, shows, releases []core.RatingKey, _ core.Filter) (map[core.RatingKey]core.PublishedDiscoveryEvidence, error) {
	c.t.Helper()
	if ctx.Done() != c.caller.Done() || len(releases) != 0 {
		c.t.Fatalf("show evidence read changed the caller context or requested releases %v", releases)
	}
	c.reads = append(c.reads, slices.Clone(shows))
	if c.failBatch && len(shows) > 1 {
		return nil, errors.New("page evidence failed")
	}
	found := make(map[core.RatingKey]core.PublishedDiscoveryEvidence, len(shows))
	for _, key := range shows {
		if key != c.denied {
			found[key] = core.PublishedDiscoveryEvidence{Admitted: true}
		}
	}
	return found, nil
}

func TestRestrictedRecentlyAddedBatchesPublishedShowEvidence(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failBatch bool
	}{
		{name: "page reads"},
		{name: "retry the original read", failBatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := setup(t)
			x.c.Availability.ShowMode = config.ModePlayable
			request, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx := core.WithPublishedAvailability(reqmemo.With(request))
			catalog := &recentShowEvidenceCatalog{fakeCatalog: x.cat, t: t, caller: request, denied: core.ShowKey(1), failBatch: tc.failBatch}
			x.s.d.Catalog = catalog
			recent := experience.Recent{Visibility: experience.Visibility{FilterAvailable: x.s.FilterDiscovery}}
			var titles []core.Title
			for id := int64(1); id <= 7; id++ {
				titles = append(titles, core.Title{Key: core.ShowKey(id), Type: core.TypeShow, ContentRating: "PG", Released: x.now.Add(-time.Hour)})
			}
			titles[1].Adult = true
			var offsets []int
			got, more, err := recent.Added(ctx, &core.User{ID: 1, MaxContentRating: "PG"}, core.TypeShow, 3, func(_ context.Context, q core.BrowseQuery) (core.Page, error) {
				offsets = append(offsets, q.Offset)
				return core.Page{Items: titles[q.Offset:min(len(titles), q.Offset+q.Limit)]}, nil
			})
			var keys []core.RatingKey
			for _, title := range got {
				keys = append(keys, title.Key)
			}
			if err != nil || !more || !slices.Equal(keys, []core.RatingKey{core.ShowKey(3), core.ShowKey(4), core.ShowKey(5)}) || !slices.Equal(offsets, []int{0, 4}) {
				t.Fatalf("got keys %v, more %v, error %v, page offsets %v", keys, more, err, offsets)
			}
			firstPage := []core.RatingKey{core.ShowKey(1), core.ShowKey(3), core.ShowKey(4)}
			secondPage := []core.RatingKey{core.ShowKey(5), core.ShowKey(6), core.ShowKey(7)}
			want := [][]core.RatingKey{firstPage, secondPage}
			if tc.failBatch {
				want = [][]core.RatingKey{firstPage, firstPage[:1], firstPage[1:2], firstPage[2:], secondPage, secondPage[:1], secondPage[1:2]}
			}
			if !slices.EqualFunc(catalog.reads, want, slices.Equal[[]core.RatingKey, core.RatingKey]) {
				t.Fatalf("evidence reads %v, want %v", catalog.reads, want)
			}
			catalog.denied = core.ShowKey(5)
			x.s.clearVisibility()
			if got := x.s.FilterDiscovery(ctx, titles[4:5]); len(got) != 0 || len(catalog.reads) != len(want)+1 {
				t.Fatalf("visibility after invalidation %v, evidence reads %v", got, catalog.reads)
			}
		})
	}
}
