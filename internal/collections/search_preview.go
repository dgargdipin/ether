package collections

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type searchPreviewKey struct{}

// WithSearchPreview selects the bounded candidate path for one-off searches.
func WithSearchPreview(ctx context.Context) context.Context {
	return context.WithValue(ctx, searchPreviewKey{}, true)
}

func IsSearchPreview(ctx context.Context) bool {
	bounded, _ := ctx.Value(searchPreviewKey{}).(bool)
	return bounded
}

// searchCatalogueSnapshot gives the normal evaluator a fixed-size view of
// the local catalogue. All title facts come from the same read as the full
// snapshot, so the preview and collection builds apply the same rules.
func (s *Service) searchCatalogueSnapshot(ctx context.Context, sp core.CollectionSpec, rules []*rule, now time.Time) (*snapshot, error) {
	const perType = 500
	const maxGenreProbes = 4
	var genre, year *rule
	if sp.Match == MatchAll {
		for _, r := range rules {
			switch {
			case r.field == "genre" && (r.op == "is" || r.op == "in") && genre == nil:
				genre = r
			case r.field == "year" && r.op == "between" && len(r.nums) == 2 && year == nil:
				year = r
			}
		}
	}
	var genres []string
	if genre != nil {
		genres = genre.tags[:min(len(genre.tags), maxGenreProbes)]
	}
	var yearFrom, yearTo int
	if year != nil {
		yearFrom, yearTo = int(year.nums[0]), int(year.nums[1])
	}
	order, desc := core.SortPopularity, true
	switch sp.Sort {
	case "title", "rating", "released", "added", "popularity":
		order, desc = core.SortOrder(sp.Sort), sp.SortDesc
	case "runtime":
		order, desc = core.SortDuration, sp.SortDesc
	}
	snap := &snapshot{entries: make(map[core.RatingKey]*entry), builtAt: now}
	in := newInterner()
	ec := &evalCtx{now: now}
	for _, kind := range kindsFor(sp.MediaType) {
		items, err := s.mirror.SnapshotCandidates(ctx, coreType(kind), order, desc, perType, now, genres, yearFrom, yearTo)
		if err != nil {
			return nil, err
		}
		candidates := make([]*cand, 0, len(items))
		for _, item := range items {
			e := entryFromTitle(item.Title, in, now)
			e.detail = e.detail || item.Detailed
			if genre != nil && !genre.matchTags(e) || year != nil && !year.match(e, ec) {
				continue
			}
			candidates = append(candidates, &cand{e: e})
		}
		mode := sp.Sort
		if order == core.SortPopularity {
			mode = "popularity"
		}
		sortCands(candidates, mode, desc, 0)
		for _, candidate := range candidates[:min(len(candidates), perType)] {
			e := candidate.e
			snap.entries[e.key] = e
			snap.order = append(snap.order, e)
		}
	}
	// A catalogue source's order is popularity; named sorts are applied
	// after all sources and rules have been evaluated.
	slices.SortFunc(snap.order, func(a, b *entry) int {
		if a.pop > b.pop || a.pop == b.pop && a.key < b.key {
			return -1
		}
		if a.key == b.key {
			return 0
		}
		return 1
	})
	return snap, nil
}
