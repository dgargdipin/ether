package frontend

import "context"

// SearchRequest keeps the term separate from browse predicates. Options.SearchView
// can name an authorized library, while the other options apply independently.
type SearchRequest struct {
	Term    string
	Options ItemQuery
}

func (r SearchRequest) Read(ctx context.Context, source Experience, viewer *Viewer, device Device) (SearchPage, error) {
	return source.Search(ctx, viewer, device, r.Term, r.Options)
}

func (r SearchRequest) ReadUnified(ctx context.Context, source UnifiedSearcher, viewer *Viewer, device Device) (UnifiedSearchPage, error) {
	return source.UnifiedSearch(ctx, viewer, device, r.Term, r.Options)
}

func (r SearchRequest) ReadTypeAhead(ctx context.Context, source TypeAheadSearcher, viewer *Viewer, device Device) (TypeAheadPage, error) {
	return source.SearchTypeAhead(ctx, viewer, device, r.Term, r.Options)
}
