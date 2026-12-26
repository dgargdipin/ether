package experience

import (
	"context"
	"slices"
	"strconv"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

var _ frontend.LibraryScopeReader = (*Service)(nil)

// libraryBrowseFilter composes the source pool and visible rules in indexed SQL.
func (s *Service) libraryBrowseFilter(ctx context.Context, v *core.User, lib core.Library, req core.Filter) core.Filter {
	f := req
	f.CatalogueSources = lib.BrowseSources()
	if lib.Source == core.LibraryCatalog && !lib.ArrBacked() && !lib.FolderOnly() {
		f.ManualLibraryID = lib.ID
	}
	for _, source := range f.CatalogueSources {
		if !lib.HasFolderSources() && (source == "tmdb-movies" || source == "tmdb-tv") {
			f.CatalogueSources = nil // The union includes the full catalogue.
			break
		}
	}
	// Unrestricted built-ins impose their type at each browse boundary.
	// Keeping it out of the request filter preserves recursive indexed paging.
	if (!core.IsBuiltinLibrary(lib.ID) || len(f.CatalogueSources) > 0) && req.Type != core.TypeSeason && req.Type != core.TypeEpisode {
		if mt := filterMediaType(lib); mt != "" || req.Type == "" {
			f.Type = mt
		}
	}
	if lib.Source == core.LibraryCollection {
		f.CollectionMembers = lib.CollectionID
		f.CatalogueSources = nil
	}
	if core.IsBuiltinLibrary(lib.ID) {
		if extra := core.BuiltinLibraryExtraRules(lib.Rules); len(extra) > 0 {
			f.ExtraRules = extra
		}
	} else {
		f.ExtraRules = lib.Rules
		f.ExtraFallback = lib.VisibilityDefault
	}
	return f
}

// LibraryBrowseFilter attaches the library's browse-only scope (such as a
// built-in library's "library"-scoped hide rules, or a custom library's rules,
// sources or collection) to req. scoped reports whether the library narrows
// browse results beyond the canonical catalogue policy.
func (s *Service) LibraryBrowseFilter(ctx context.Context, viewer *core.Viewer, viewID string, req core.Filter) (core.Filter, bool, error) {
	if s.d.PluginLibraries == nil {
		return req, false, nil
	}
	id, err := strconv.Atoi(viewID)
	if err != nil || id <= 0 {
		return req, false, nil
	}
	stored, err := s.d.PluginLibraries.Library(ctx, core.LibraryID(id))
	if err != nil {
		return req, false, nil
	}
	if stored.Source != core.LibraryBuiltin && stored.Source != core.LibraryCatalog && stored.Source != core.LibraryCollection {
		return req, false, nil
	}
	if stored.Source == core.LibraryCollection && stored.CollectionID <= 0 {
		req.IncludeKeys = []core.RatingKey{}
		return req, true, nil
	}
	var v *core.User
	if viewer != nil {
		v, err = s.viewer(ctx, viewer)
		if err != nil {
			return req, false, err
		}
	}
	out := s.libraryBrowseFilter(ctx, v, stored, req)
	return out, filterHasLibraryScope(out), nil
}

// LibraryMembers checks which of keys belong to libraryID's browse scope in one
// indexed query. scoped is false when libraryID has no per-library browse scope
// (e.g. an unrestricted built-in library or a plugin library).
func (s *Service) LibraryMembers(ctx context.Context, libraryID core.LibraryID, keys []core.RatingKey) (map[core.RatingKey]bool, bool, error) {
	if s.d.LibraryMembers != nil {
		members, _, scoped, err := s.d.LibraryMembers(ctx, libraryID, keys)
		return members, scoped, err
	}
	return nil, false, nil
}

// collectionLibraryScan is the in-process fallback for a collection library
// page the indexed path could not answer (a sort or request shape SQL cannot
// page). It walks the collection's ids in their stored order in bounded
// batches, applies the viewer policy and the request, and pages the kept
// titles. Each batch is bounded; the walk is the scan path every filter
// library already uses when its rules cannot be pushed into SQL.
func (s *Service) collectionLibraryScan(ctx context.Context, v *core.User, library *Library, q frontend.ItemQuery, collectionID int64) (core.Page, error) {
	filter := q.Filter
	filter.CollectionMembers = collectionID
	filter.CatalogueSources = nil
	filter.Type = library.Type
	if v.MaxContentRating != "" && (filter.MaxContentRating == "" || int(contentrating.EnforceLevelOf(v.MaxContentRating)) < int(contentrating.EnforceLevelOf(filter.MaxContentRating))) {
		filter.MaxContentRating = v.MaxContentRating
	}
	var kept []core.Title
	total := 0
	for offset := 0; ; {
		bq := core.BrowseQuery{Filter: filter, Sort: q.Sort, Desc: q.Desc, Offset: offset, Limit: 500}
		if q.Sort.IsLastViewed() {
			bq.Sort = core.SortTitle
			bq.SortLastViewed = true
			bq.SortViewerID = v.ID
		}
		page, err := s.d.Browse(ctx, bq)
		if err != nil {
			return core.Page{}, err
		}
		for i := range page.Items {
			title := &page.Items[i]
			if !s.visible(ctx, v, title) {
				continue
			}
			ok, e := s.matchesUserQuery(ctx, v, *title, q)
			if e != nil {
				return core.Page{}, e
			}
			if !ok {
				continue
			}
			kept = append(kept, *title)
			total++
		}
		if page.Total == 0 || len(page.Items) == 0 {
			break
		}
		offset += len(page.Items)
		if offset >= page.Total {
			break
		}
		if err := ctx.Err(); err != nil {
			return core.Page{}, err
		}
	}
	if q.AdjacentTo != 0 {
		return adjacentTitles(kept, q)
	}
	if q.StartAt != 0 {
		return startingTitles(kept, q)
	}
	start := min(max(q.Offset, 0), total)
	end := total
	if q.Limit > 0 {
		end = min(start+q.Limit, total)
	}
	return core.Page{Items: kept[start:end], Total: total, TotalExact: true}, nil
}

// browseLibraryScope resolves the source of a named view. Collection
// libraries can be browsed before their protocol presentation is configured.
func (s *Service) browseLibraryScope(ctx context.Context, v *core.User, viewID string) (core.Library, core.MediaType, error) {
	if s.d.PluginLibraries != nil {
		id, err := strconv.Atoi(viewID)
		if err != nil || id <= 0 {
			return core.Library{}, "", core.ErrNotFound
		}
		lib, err := s.d.PluginLibraries.Library(ctx, core.LibraryID(id))
		if err != nil || !v.AllowsLibrary(lib.ID) || lib.Hidden {
			return core.Library{}, "", core.ErrNotFound
		}
		if lib.Source == core.LibraryCollection && !lib.IsPluginBacked() {
			return lib, filterMediaType(lib), nil
		}
		mt, _, ok := s.publishedLibrary(ctx, lib)
		if !ok {
			return core.Library{}, "", core.ErrNotFound
		}
		return lib, mt, nil
	}
	libs, err := s.facetLibraries(v, viewID)
	if err != nil || len(libs) != 1 {
		return core.Library{}, "", core.ErrNotFound
	}
	return core.Library{ID: core.LibraryID(libs[0].ID), Source: core.LibraryBuiltin, MediaType: libs[0].Type}, libs[0].Type, nil
}

// indexedLibraryFilter composes a library's membership and viewer policy for
// requests that cannot fall back to walking the library.
func (s *Service) indexedLibraryFilter(ctx context.Context, v *core.User, lib core.Library, mt core.MediaType) (core.Filter, error) {
	var ex LibraryPageExclusions
	if s.d.PageExclusions != nil {
		ex = s.d.PageExclusions(ctx, v, mt)
		if ex.Err != nil {
			return core.Filter{}, ex.Err
		}
		if !ex.AvailabilityInSQL {
			return core.Filter{}, core.ErrNotAvailable
		}
	}
	base := s.libraryBrowseFilter(ctx, v, lib, core.Filter{Type: mt, LocalOnly: true})
	f, fits, none := viewerBrowseFilter(base, v, ex, mt)
	if !fits {
		return core.Filter{}, core.ErrNotAvailable
	}
	if none || lib.Source == core.LibraryCollection && lib.CollectionID <= 0 {
		f.IncludeKeys = []core.RatingKey{}
	}
	return f, nil
}

// Parent-only routes cannot tell which library the viewer opened. Use Arr or
// local-file membership when the request carries that scope or the show is
// reachable only through Arr/local-file libraries.
func (s *Service) arrChildSources(ctx context.Context, v *core.User, parent *core.Title, scoped []string) []string {
	if s.d.ArrChildren == nil || s.d.PluginLibraries == nil || (parent.Type != core.TypeShow && parent.Type != core.TypeSeason) {
		return nil
	}
	show := parent.Key
	if parent.Type == core.TypeSeason {
		show = parent.ShowKey
	}
	if len(scoped) == 0 && v.AllowsLibrary(core.LibraryShows) {
		if lib, err := s.d.PluginLibraries.Library(ctx, core.LibraryShows); err == nil && !lib.Hidden && lib.Source == core.LibraryBuiltin {
			if _, _, published := s.publishedLibrary(ctx, lib); published {
				return nil
			}
		}
	}
	var sources []string
	for _, lib := range s.allowedFilterLibraries(ctx, v) {
		if mt := filterMediaType(lib); mt != core.TypeShow && mt != "" {
			continue
		}
		libSource := ""
		if lib.ArrBacked() {
			libSource = lib.Sources[0]
		} else if lib.FolderOnly() {
			libSource = core.LocalCatalogueSource(lib.ID)
		}
		if len(scoped) > 0 && (libSource == "" || !slices.Contains(scoped, libSource)) {
			continue
		}
		member, err := s.d.PluginLibraries.MemberOf(ctx, lib, show)
		if err != nil || !member {
			continue
		}
		if libSource == "" {
			return nil
		}
		sources = append(sources, libSource)
	}
	return slices.Compact(sources)
}

// OwnedChildren implements frontend.OwnedChildrenReader so frontends that load
// show/season children directly from the catalogue (such as Plex) respect local
// folder and Arr episode ownership whenever the request is scoped to an owned
// library or the show is only reachable through owned libraries.
func (s *Service) OwnedChildren(ctx context.Context, v *core.User, parent *core.Title, recursive bool) ([]core.Title, bool, error) {
	if v == nil || parent == nil || (parent.Type != core.TypeShow && parent.Type != core.TypeSeason) {
		return nil, false, nil
	}
	var scoped []string
	if scope, ok := core.LibraryVisibilityScope(ctx); ok {
		scoped = scope.CatalogueSources
	}
	arrSources := s.arrChildSources(ctx, v, parent, scoped)
	if len(arrSources) == 0 {
		return nil, false, nil
	}
	items, err := s.d.ArrChildren(ctx, *parent, recursive, arrSources)
	if err != nil {
		return nil, true, err
	}
	if s.d.StepAside != nil && len(items) > 0 {
		items = s.d.StepAside.FilterAvailable(core.WithCatalogViewer(ctx, v), items)
	}
	return items, true, nil
}

// ownedChildrenMayScope reports whether show episodes in ctx may be restricted
// to owned local-folder or Arr libraries (so EpisodeBatch must not substitute
// unscoped canonical catalogue episodes).
func (s *Service) ownedChildrenMayScope(ctx context.Context, v *core.User) bool {
	if s.d.ArrChildren == nil || s.d.PluginLibraries == nil || v == nil {
		return false
	}
	if scope, ok := core.LibraryVisibilityScope(ctx); ok && len(scope.CatalogueSources) == 1 &&
		(core.IsLocalCatalogueSource(scope.CatalogueSources[0]) || core.IsArrCatalogueSource(scope.CatalogueSources[0])) {
		return true
	}
	if v.AllowsLibrary(core.LibraryShows) {
		if lib, err := s.d.PluginLibraries.Library(ctx, core.LibraryShows); err == nil && !lib.Hidden && lib.Source == core.LibraryBuiltin {
			if _, _, published := s.publishedLibrary(ctx, lib); published {
				return false
			}
		}
	}
	// Without a visible owned show library, the per-show resolver cannot
	// select owned episode membership even if the built-in section is hidden.
	libs, err := s.readFilterLibraries(ctx, v)
	if err != nil {
		return true
	}
	for _, lib := range libs {
		if mt := filterMediaType(lib); mt != core.TypeShow && mt != "" {
			continue
		}
		if lib.ArrBacked() || lib.FolderOnly() {
			return true
		}
	}
	return false
}

// ownedEpisodeSources resolves library precedence for the requested shows.
// A show present in a published catalogue library uses its catalogue order.
// A show admitted only through an owned source uses that source's episodes.
func (s *Service) ownedEpisodeSources(ctx context.Context, v *core.Viewer, shows []core.RatingKey) (map[string][]core.RatingKey, error) {
	if s.d.PluginLibraries == nil || v == nil || len(shows) == 0 {
		return nil, nil
	}
	var scoped []string
	if scope, ok := core.LibraryVisibilityScope(ctx); ok {
		scoped = scope.CatalogueSources
	}
	if len(scoped) == 0 && !s.ownedChildrenMayScope(ctx, v) {
		return nil, nil
	}
	membership, ok := s.d.PluginLibraries.(interface {
		MembersOf(context.Context, core.Library, []core.RatingKey) (map[core.RatingKey]bool, error)
	})
	if !ok {
		return nil, core.ErrUnsupported
	}
	unowned := make(map[core.RatingKey]bool)
	bySource := make(map[string][]core.RatingKey)
	libraries, err := s.readFilterLibraries(ctx, v)
	if err != nil {
		return nil, err
	}
	for _, lib := range libraries {
		if mt := filterMediaType(lib); mt != core.TypeShow && mt != "" {
			continue
		}
		var source string
		switch {
		case lib.ArrBacked():
			source = lib.Sources[0]
		case lib.FolderOnly():
			source = core.LocalCatalogueSource(lib.ID)
		}
		if len(scoped) > 0 && (source == "" || !slices.Contains(scoped, source)) {
			continue
		}
		members, err := membership.MembersOf(ctx, lib, shows)
		if err != nil {
			return nil, err
		}
		for key, allowed := range members {
			if !allowed {
				continue
			}
			if source == "" {
				unowned[key] = true
			} else {
				bySource[source] = append(bySource[source], key)
			}
		}
	}
	for source, keys := range bySource {
		bySource[source] = slices.DeleteFunc(keys, func(key core.RatingKey) bool { return unowned[key] })
	}
	return bySource, nil
}

// OwnedEpisodesPage applies the same library precedence as OwnedChildren to
// each of the candidate shows before loading the owned episode sets.
func (s *Service) OwnedEpisodesPage(ctx context.Context, v *core.Viewer, shows []core.RatingKey) (map[core.RatingKey][]core.Title, error) {
	if s.d.OwnedEpisodesPage == nil {
		return nil, nil
	}
	bySource, err := s.ownedEpisodeSources(ctx, v, shows)
	if err != nil || len(bySource) == 0 {
		return nil, err
	}
	pages, err := s.d.OwnedEpisodesPage(ctx, bySource)
	if err != nil || s.d.StepAside == nil || len(pages) == 0 {
		return pages, err
	}
	var items []core.Title
	for _, page := range pages {
		items = append(items, page...)
	}
	allowed := make(map[core.RatingKey]bool, len(items))
	for _, item := range s.d.StepAside.FilterAvailable(core.WithCatalogViewer(ctx, v), items) {
		allowed[item.Key] = true
	}
	for show, page := range pages {
		pages[show] = slices.DeleteFunc(page, func(item core.Title) bool { return !allowed[item.Key] })
	}
	return pages, nil
}
