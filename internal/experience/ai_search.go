package experience

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Service) descriptiveSource() core.DescriptiveSearcher {
	source, _ := s.d.Search.Vibe.Source.(core.DescriptiveSearcher)
	return source
}

func (s *Service) AISearchAvailable() bool {
	source := s.descriptiveSource()
	return source != nil && source.DescriptiveSearchAvailable()
}

func (s *Service) DescriptiveSearchAvailable() bool { return s.AISearchAvailable() }

// AISearch is for an explicit protocol job, whose lifetime permits waiting.
// Ordinary title search never calls this waiting path.
func (s *Service) AISearch(ctx context.Context, v *core.Viewer, d core.Device, query string, q frontend.ItemQuery) (frontend.SearchPage, error) {
	return s.describeSearch(ctx, v, d, query, q, true, false)
}

// AISearchProgress observes candidates from the existing shared job. Reuse the
// normal projection so partial pages obey the same current viewer policy.
func (s *Service) AISearchProgress(ctx context.Context, v *core.Viewer, d core.Device, query string, q frontend.ItemQuery, publish func(frontend.SearchPage)) (frontend.SearchPage, error) {
	observer := core.WithDescribeProgress(ctx, func(_ *core.CollectionSpec, _ []core.Title) {
		page, err := s.describeSearch(ctx, v, d, query, q, false, false)
		if err == nil && page.Descriptive != nil && page.Descriptive.State == frontend.DescriptivePartial {
			publish(page)
		}
	})
	return s.AISearch(observer, v, d, query, q)
}

// AISearchVisible uses the grid's batched local authorization path. A job's
// cached wire cards must not trigger fifty Item detail enrichments on a poll.
func (s *Service) AISearchVisible(ctx context.Context, v *core.Viewer, keys []core.RatingKey) ([]core.Title, error) {
	return s.PageArtworkTitles(s.NoProviderWait(ctx), v, keys)
}

// DescriptiveSearch reads/schedules the shared job and returns immediately.
func (s *Service) DescriptiveSearch(ctx context.Context, v *core.Viewer, d core.Device, query string, q frontend.ItemQuery) (frontend.SearchPage, error) {
	if core.SearchClientFrom(ctx) == "" {
		ctx = core.WithSearchClient(ctx, d.ID)
	}
	if v != nil {
		var leave func()
		ctx, leave = core.EnterSearch(ctx, v.ID, core.SearchClientFrom(ctx), query)
		defer leave()
	}
	return s.describeSearch(ctx, v, d, query, q, false, true)
}

func (s *Service) describeSearch(ctx context.Context, v *core.Viewer, d core.Device, query string, q frontend.ItemQuery, wait, subscribe bool) (frontend.SearchPage, error) {
	source := s.descriptiveSource()
	if source == nil || !source.DescriptiveSearchAvailable() {
		return frontend.SearchPage{}, frontend.ErrNotAvailable
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return frontend.SearchPage{}, err
	}
	readCtx := core.WithCatalogViewer(ctx, viewer)
	release := func(string) {}
	if subscribe {
		ctrl, _ := source.(core.DescriptiveSearchController)
		var slot context.Context
		readCtx, slot, release = s.ensureSearchGate().enter(readCtx, viewer, query, ctrl)
		if slot == nil {
			return frontend.SearchPage{}, ctx.Err()
		}
	}
	result, err := source.DescribeSearch(readCtx, viewer, query, wait)
	release(result.State)
	if result.State == "unavailable" {
		return frontend.SearchPage{}, frontend.ErrNotAvailable
	}
	if err != nil && result.State != "failed" {
		return frontend.SearchPage{}, err
	}
	status := &frontend.DescriptiveSearchStatus{State: frontend.DescriptiveSearchState(result.State), RetryAfterSeconds: result.RetryAfterSeconds}
	allowCtx := ctx
	if q.SearchView != "" {
		allowCtx = s.withArrLibraryScope(ctx, viewer, q.SearchView)
	}
	allowed, err := s.allowTitles(allowCtx, viewer, result.Items)
	if err != nil {
		return frontend.SearchPage{}, err
	}
	if q.SearchView == "" {
		allowed = s.GlobalSearchTitles(ctx, allowed)
	} else if len(allowed) > 0 {
		allowed, err = s.scopeDescribedTitles(ctx, viewer, d, q.SearchView, allowed)
		if err != nil {
			return frontend.SearchPage{}, err
		}
	}
	var items []core.Title
	for _, title := range allowed {
		match, e := s.matchesUserQuery(ctx, viewer, title, q)
		if e != nil {
			return frontend.SearchPage{}, e
		}
		if match {
			items = append(items, title)
		}
	}
	if err := s.sortTitles(ctx, items, q); err != nil {
		return frontend.SearchPage{}, err
	}
	offset := max(q.Offset, 0)
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 200)
	total := len(items)
	offset = min(offset, total)
	continuation := frontend.ContinuationExhausted
	if result.State != "ready" || offset+limit < total {
		continuation = frontend.ContinuationUnknown
	}
	return frontend.SearchPage{Page: core.Page{Items: items[offset:min(offset+limit, total)], Total: total}, Descriptive: status, Continuation: continuation}, nil
}

// scopeDescribedTitles uses the same library predicates as the lexical
// search. Probe only these candidate keys, then keep the AI's rank order.
func (s *Service) scopeDescribedTitles(ctx context.Context, v *core.Viewer, d core.Device, view string, candidates []core.Title) ([]core.Title, error) {
	if s.d.PluginLibraries != nil {
		lib, _, err := s.publishedLibraryByViewID(ctx, v, view)
		if err == nil && lib.Source == core.LibraryPlugin {
			return slices.DeleteFunc(candidates, func(t core.Title) bool { return t.LibraryID != lib.ID }), nil
		}
	}
	keys := make([]core.RatingKey, len(candidates))
	for i, title := range candidates {
		keys[i] = title.Key
	}
	ctx = core.WithSearchLocalOnly(s.NoProviderWait(ctx))
	page, err := s.LibraryItems(ctx, v, d, view, frontend.ItemQuery{
		IndexedOnly: true, CatalogueOnly: true, NoTotal: true, Limit: len(keys), Sort: core.SortKey,
		Filter: core.Filter{LocalOnly: true, IncludeKeys: keys},
	})
	if err != nil {
		return nil, err
	}
	members := make(map[core.RatingKey]bool, len(page.Items))
	for _, title := range page.Items {
		members[title.Key] = true
	}
	return slices.DeleteFunc(candidates, func(title core.Title) bool { return !members[title.Key] }), nil
}
