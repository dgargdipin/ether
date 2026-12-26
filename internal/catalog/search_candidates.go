package catalog

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

type searchLeafFactsKey struct{}

// PrepareSearchLeafFacts batches the raw facts used by the search renderer's
// canonical leaf-count fallback. The ordinary child readers still decide
// layout, ownership, airing and visibility.
func (c *Catalog) PrepareSearchLeafFacts(ctx context.Context, shows []core.RatingKey) context.Context {
	shows = uniqueRatingKeys(slices.DeleteFunc(slices.Clone(shows), func(key core.RatingKey) bool {
		return key.Kind() != core.KindShow || key.Allocated()
	}))
	if len(shows) < 2 {
		return ctx
	}
	ctx = context.WithValue(reqmemo.WithPageSnapshot(ctx), searchLeafFactsKey{}, true)
	if c.canProjectAlternateOrders() {
		// The order batch already reads owner-ordered library membership for
		// shows without an override. Point readers reuse those membership
		// facts under the same filter and resolve their own order provenance.
		_, _ = c.readShowOrders(ctx, shows)
	}
	keys := make([]any, 0, len(shows))
	through := make(map[core.RatingKey]int, len(shows))
	// Packed episodes support seasons 0–999. A legacy row with coordinates
	// beyond that window can still trigger the ordinary wider read.
	for _, show := range shows {
		keys = append(keys, int64(show))
		through[show] = 999
	}
	_ = c.loadSeriesIdentities(ctx, keys, through, make(map[core.RatingKey]*seriesIdentity, len(shows)))
	return ctx
}

// policyFacts is what deciding a title with f reads beyond its row: the
// facts f's rules read, and home-release dates when the release gate waits
// for a digital release. An unrestricted catalogue reads none.
func (c *Catalog) policyFacts(f *libraryfilter.Filter) core.TitleFacts {
	facts := f.Facts()
	if c.config().ReleaseMode == config.ModeDigital {
		facts |= core.FactHomeRelease
	}
	return facts
}

// viewerPolicyFacts is what the catalogue policy of ctx's viewer reads
// beyond a title's row, its browsing and its search rules alike: the
// direct and discovery checks a frontend applies to search results
// (VisibleForViewer, DiscoveryVisibleForViewer).
func (c *Catalog) viewerPolicyFacts(ctx context.Context) core.TitleFacts {
	id := core.CatalogViewerID(ctx)
	return c.policyFacts(c.viewerFilter(id, false)) | c.policyFacts(c.viewerFilter(id, true))
}

// finishCandidates completes a candidate window (core.SearchCandidates).
// Its library rows carry have, the facts the window was filtered by; they
// gain the rest of what the caller's policy and filters read, a title the
// caller judges on its full facts is read in full, and the others are
// recorded partial for the caller's page.
func (c *Catalog) finishCandidates(ctx context.Context, cand *core.SearchCandidates, items []core.Title, partial map[core.RatingKey]bool, have core.TitleFacts, episodeAirDeferred bool) error {
	var rows []core.Title
	var at []int
	for i := range items {
		if partial[items[i].Key] {
			rows = append(rows, items[i])
			at = append(at, i)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	need := (cand.Facts | c.policyFacts(c.visibilityFor(ctx)) | c.viewerPolicyFacts(ctx)) &^ have
	var err error
	if episodeAirDeferred {
		// Availability and alternate episode orders read the air date of
		// ranked candidates. Read it here even if no policy facts are missing.
		err = c.hydrateRows(ctx, rows, factSet(need), false)
	} else {
		err = c.hydrateFacts(ctx, rows, need)
	}
	if err != nil {
		return err
	}
	var full []int
	marked := make([]core.RatingKey, 0, len(rows))
	for j := range rows {
		items[at[j]] = rows[j]
		if cand.Detail != nil && cand.Detail(rows[j]) {
			full = append(full, at[j])
		} else {
			marked = append(marked, rows[j].Key)
		}
	}
	cand.MarkPartial(marked)
	return c.readSearchFull(ctx, items, full)
}

// SearchDetails returns items with the titles a candidate search (the
// core.SearchCandidates in ctx) returned partial read in full, each keeping
// its search score: the page its caller shows, as a search without
// SearchCandidates would have returned it. Other titles are unchanged.
func (c *Catalog) SearchDetails(ctx context.Context, items []core.Title) ([]core.Title, error) {
	defer core.MeasureSearch(ctx, "hydration")()
	cand := core.SearchCandidatesFrom(ctx)
	out := slices.Clone(items)
	var at []int
	for i := range out {
		if cand.Partial(out[i].Key) {
			at = append(at, i)
		}
	}
	if core.SearchCardFacts(ctx) {
		rows := make([]core.Title, 0, len(at))
		for _, i := range at {
			title := out[i]
			title.Genres, title.Keywords, title.Studios = nil, nil, nil
			rows = append(rows, title)
		}
		if err := c.hydrateFacts(ctx, rows, core.FactGenres|core.FactKeywords|core.FactStudios); err != nil {
			return nil, err
		}
		for j, i := range at {
			out[i] = rows[j]
		}
		return out, nil
	}
	if err := c.readSearchFull(ctx, out, at); err != nil {
		return nil, err
	}
	// A full read restores the stored coordinates. Reapply the effective
	// episode order after hydration so alternate-order results keep their
	// display title, air date and parent, as well as their rank.
	var episodes []core.Title
	var episodeAt []int
	for _, i := range at {
		if out[i].Type == core.TypeEpisode {
			episodes = append(episodes, out[i])
			episodeAt = append(episodeAt, i)
		}
	}
	if err := c.ProjectEpisodeTitles(ctx, episodes); err != nil {
		return nil, err
	}
	for j, i := range episodeAt {
		out[i] = episodes[j]
	}
	return out, nil
}

// SearchListDetails is SearchDetails for titles shown as list items
// (core.WithSearchListFacts): the partial ones gain the facts a list shows
// (hydrateListSlice) on the rows the search read, not cached, each keeping
// its search score.
func (c *Catalog) SearchListDetails(ctx context.Context, items []core.Title) ([]core.Title, error) {
	cand := core.SearchCandidatesFrom(ctx)
	out := slices.Clone(items)
	var rows, episodes []core.Title
	var at, episodeAt []int
	for i := range out {
		if cand.Partial(out[i].Key) {
			t := out[i]
			if t.Type == core.TypeEpisode {
				episodes = append(episodes, t)
				episodeAt = append(episodeAt, i)
				continue
			}
			// The facts the window read are read again with the list's.
			t.Genres, t.Studios, t.Countries, t.Keywords, t.AlternativeTitles = nil, nil, nil, nil, nil
			t.Cast, t.Directors, t.Writers, t.Crew = nil, nil, nil, nil
			rows = append(rows, t)
			at = append(at, i)
		}
	}
	if err := c.hydrateListSlice(ctx, rows); err != nil {
		return nil, err
	}
	for j, i := range at {
		out[i] = rows[j]
	}
	if len(episodes) > 0 {
		// Read canonical coordinates before applying the selected order again.
		// List hydration uses those coordinates for absolute episode numbers.
		full, err := c.SearchDetails(ctx, episodes)
		if err != nil {
			return nil, err
		}
		for j, i := range episodeAt {
			out[i] = full[j]
		}
	}
	return out, nil
}

// readSearchFull replaces items[i] for each i in at with its full stored
// title, read in one batch and cached as Get caches it, keeping its search
// score. A title no longer stored stays as it is.
func (c *Catalog) readSearchFull(ctx context.Context, items []core.Title, at []int) error {
	if len(at) == 0 {
		return nil
	}
	keys := make([]core.RatingKey, len(at))
	for j, i := range at {
		keys[j] = items[i].Key
	}
	batch, err := c.readStoredBatch(ctx, keys)
	if err != nil {
		return err
	}
	for _, i := range at {
		st, ok := batch[items[i].Key]
		if !ok {
			continue
		}
		full := st.t
		full.SearchScore = items[i].SearchScore
		full.SearchExactName = items[i].SearchExactName
		// Search and browse project the selected show order onto the page.
		// Keep that projection when replacing a partial title with its facts.
		full.EpisodeOrder = items[i].EpisodeOrder
		items[i] = full
	}
	return nil
}

// finishRankPage completes a ranking window's page served from the page
// cache: a title read partial that this request judges on its full facts
// is read in full, and the rest are recorded partial again.
func (c *Catalog) finishRankPage(ctx context.Context, cand *core.SearchCandidates, items []core.Title, partial []core.RatingKey) error {
	was := make(map[core.RatingKey]bool, len(partial))
	for _, k := range partial {
		was[k] = true
	}
	var full []int
	marked := make([]core.RatingKey, 0, len(partial))
	for i := range items {
		if !was[items[i].Key] {
			continue
		}
		if cand.Detail != nil && cand.Detail(items[i]) {
			full = append(full, i)
		} else {
			marked = append(marked, items[i].Key)
		}
	}
	cand.MarkPartial(marked)
	return c.readSearchFull(ctx, items, full)
}

// RankingDetails is SearchDetails for a ranking window
// (core.WithRankingCandidates): items with the titles it returned partial
// read in full, as a browse without the window returns them.
func (c *Catalog) RankingDetails(ctx context.Context, items []core.Title) ([]core.Title, error) {
	cand := core.RankingCandidatesFrom(ctx)
	out := slices.Clone(items)
	var at []int
	for i := range out {
		if cand.Partial(out[i].Key) {
			at = append(at, i)
		}
	}
	if err := c.readSearchFull(ctx, out, at); err != nil {
		return nil, err
	}
	return out, nil
}
