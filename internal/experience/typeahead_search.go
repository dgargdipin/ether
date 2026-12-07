package experience

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Service) SearchTypeAhead(ctx context.Context, v *core.Viewer, d core.Device, query string, q frontend.ItemQuery) (frontend.TypeAheadPage, error) {
	if q.Limit <= 0 {
		q.Limit = frontend.TypeAheadMaxCards
	}
	q.Limit = min(q.Limit, frontend.TypeAheadMaxCards)
	offset, limit := max(q.Offset, 0), q.Limit
	// A generation owns one bounded rank window. Persist only the keys
	// outside this call, so later pages cannot be reordered by new imports.
	q.Offset, q.Limit = 0, 4*frontend.TypeAheadMaxCards
	ctx = core.WithSearchSummaryFacts(core.WithSearchLocalOnly(ctx))
	ctx = core.WithCatalogViewer(core.WithExplicitSearch(s.NoProviderWait(ctx)), v)
	var offers *core.SearchOffers
	if q.SearchSupplements && offset == 0 && !core.IsShortSearch(query) {
		ctx, offers = core.WithSearchOffers(ctx)
	}
	var page frontend.SearchPage
	var confident bool
	var err error
	if q.SearchView == "" {
		page, confident, err = s.search(ctx, v, d, query, q, true)
	} else {
		read := q
		read.Limit++
		read.Filter.Query = query
		page.Page, err = s.LibraryItems(ctx, v, d, q.SearchView, read)
		page.Continuation = frontend.ContinuationExhausted
		if len(page.Page.Items) > q.Limit {
			page.Page.Items = page.Page.Items[:q.Limit]
			page.Continuation = frontend.ContinuationMore
		}
		confident = namesTitle(query, page.Page.Items)
	}
	if err != nil {
		return frontend.TypeAheadPage{}, err
	}
	result := frontend.TypeAheadPage{
		SearchPage: page,
		Confident:  confident,
		Exact:      namesExactTitle(query, page.Page.Items),
	}
	for _, title := range page.Page.Items {
		result.Ranked = append(result.Ranked, title.Key)
	}
	end := min(offset+limit, len(page.Page.Items))
	result.Page.Items = page.Page.Items[min(offset, end):end]
	result.Continuation = frontend.ContinuationExhausted
	if end < len(result.Ranked) {
		result.Continuation = frontend.ContinuationMore
	}
	if offers == nil || result.Exact {
		return result, nil
	}
	for _, offer := range offers.Offers() {
		result.Sources = append(result.Sources, frontend.TypeAheadSource{
			ID: offer.ID, Kind: offer.Kind, Label: offer.Label,
			Read: func(work context.Context) ([]core.Title, error) {
				current, err := s.viewer(work, v)
				if err != nil {
					return nil, err
				}
				work = core.WithSearchOfferWork(core.WithCatalogViewer(core.WithExplicitSearch(work), current))
				if offer.Kind == "plugin" {
					if s.d.PluginLibraries == nil || !current.AllowsLibrary(offer.Library) {
						return nil, nil
					}
					lib, err := s.d.PluginLibraries.Library(work, offer.Library)
					if err != nil || lib.Source != core.LibraryPlugin {
						return nil, nil
					}
					if _, _, published := s.publishedLibrary(work, lib); !published ||
						(q.SearchView == "" && !s.PluginInGlobalSearch(work, lib.PluginID)) {
						return nil, nil
					}
				}
				titles, err := offer.Find(work)
				if err != nil {
					return nil, err
				}
				if offer.Kind == "plugin" {
					return s.filterPluginTitles(work, current, titles, q)
				}
				return s.visibleCandidates(work, current, titles)
			},
		})
	}
	if !confident && s.DescriptiveSearchAvailable() {
		result.Sources = append(result.Sources, frontend.TypeAheadSource{
			ID: "description", Kind: "description", Label: "Matches your description", Lead: true,
			Read: func(work context.Context) ([]core.Title, error) {
				page, err := s.AISearch(work, v, d, query, q)
				if work.Err() != nil {
					// AISearch has released its waiter. The controller keeps
					// any shared job that another request is still reading.
					if ctrl, ok := s.descriptiveSource().(core.DescriptiveSearchController); ok {
						ctrl.CancelDescribeSearch(v, query)
					}
				}
				if page.Descriptive != nil && (page.Descriptive.State == frontend.DescriptiveFailed || page.Descriptive.State == frontend.DescriptiveBusy) {
					return nil, core.ErrNotAvailable
				}
				return page.Page.Items, err
			},
		})
	}
	slices.SortFunc(result.Sources, func(a, b frontend.TypeAheadSource) int {
		if a.Lead != b.Lead {
			if a.Lead {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	return result, nil
}

var _ frontend.TypeAheadSearcher = (*Service)(nil)
