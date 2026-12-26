package catalog

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

type titlePickerKey struct{}
type mcpTitleSearchKey struct{}

// WithMCPTitleSearch serves compact title summaries. With a cold movie and
// show snapshot it can use the stored picker, and root results need only the
// scalar fields and the facts read by the search policy.
func WithMCPTitleSearch(ctx context.Context) context.Context {
	return context.WithValue(ctx, mcpTitleSearchKey{}, true)
}

// WithTitlePicker requests movie and show matches for the console. A picker
// needs the usual local and provider scores, but no child-name snapshot.
func WithTitlePicker(ctx context.Context) context.Context {
	return context.WithValue(ctx, titlePickerKey{}, true)
}

// Read a bounded set of stored matches and score their names with the same
// lexicon as ordinary search. Never publish a query's subset as a snapshot.
func (c *Catalog) titlePickerRanks(ctx context.Context, q searchQuery, movie, show bool, limit int) ([]core.RatingKey, map[core.RatingKey]float64, map[core.RatingKey]string, error) {
	var types []core.MediaType
	if movie {
		types = append(types, core.TypeMovie)
	}
	if show {
		types = append(types, core.TypeShow)
	}
	arms, err := c.titlePostingArms(ctx, q, types, false, false, false)
	if err != nil {
		return nil, nil, nil, err
	}
	// Allow several aliases and spelling candidates per result. If the
	// scorer rejects enough to leave a short page, use its full budget.
	window := min(searchMaxCandidates, 4*limit)
	for {
		source := c.renderPostingRanks(ctx, arms, "", nil, window, false, true).groupTitles()
		hits, err := c.readLexemeRankSource(ctx, source, UnmatchedTitleName, window)
		if err != nil || len(hits) == 0 {
			return nil, nil, nil, err
		}
		keys := make([]core.RatingKey, len(hits))
		for i, hit := range hits {
			keys[i] = hit.Key
		}
		where, args := c.keyMembership("key", false, keys)
		records, err := c.readSearchRecords(ctx, where, args...)
		if err != nil || len(records) == 0 {
			return nil, nil, nil, err
		}
		var local searchIndexState
		local.ix.Store(buildTitleIndex(records))
		keys, scores, names, _ := local.searchKeyRanks(q, movie, show, limit, false, nil)
		if len(keys) >= limit || len(hits) < window || window == searchMaxCandidates {
			return keys, scores, names, nil
		}
		window = searchMaxCandidates
	}
}

// Tail and provider results can refer to a library title outside the local
// candidate window. Check that batch against the catalogue in picker mode.
func (c *Catalog) searchMembership(ctx context.Context, picker bool, count int, at func(int) core.RatingKey) (func(core.RatingKey) bool, error) {
	if !picker || count == 0 {
		return c.inLibrary, nil
	}
	keys := make([]core.RatingKey, count)
	for i := range keys {
		keys[i] = at(i)
	}
	held, err := c.storedSearchLibraryKeys(ctx, keys)
	if err != nil {
		return nil, err
	}
	return func(key core.RatingKey) bool { return held[key] }, nil
}
