package experience

import (
	"context"
	"fmt"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// ExportLibraryPage uses the regular catalogue and discovery policy. It does
// not resolve a source, issue a session, or materialize a library in memory.
func (s *Service) ExportLibraryPage(ctx context.Context, viewer *core.Viewer, device core.Device, viewID string, after core.RatingKey, limit int) (frontend.LibraryExportPage, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	var viewerID int64
	if viewer != nil {
		viewerID = viewer.ID
	}
	scope, err := reqmemo.Do(ctx, fmt.Sprintf("library:export:%s:%d:%s", s.d.Protocol, viewerID, viewID), func() (exportScope, error) {
		return s.exportScope(ctx, viewer, viewID)
	})
	if err != nil {
		return frontend.LibraryExportPage{}, err
	}
	v, filter := scope.viewer, scope.filter
	if scope.none {
		return frontend.LibraryExportPage{Done: true}, nil
	}
	if len(filter.CatalogueSources) == 1 && (core.IsArrCatalogueSource(filter.CatalogueSources[0]) || core.IsLocalCatalogueSource(filter.CatalogueSources[0])) {
		ctx = core.WithLibraryVisibilityScope(ctx, filter)
	}
	limit = min(max(limit, 1), 250)
	if after.IsLocalFileKey() {
		return s.exportPersonalVideos(ctx, scope, after, limit)
	}
	// An export row shows list facts (genres, directors, three cast) and
	// carries what this viewer's policy reads; a title availability judges
	// on its facts comes back in full. Detail stays with one-title reads.
	q := core.BrowseQuery{Filter: filter, Sort: core.SortKey, AfterKey: after, Limit: limit, NoTotal: true}
	if detail, ok := s.d.Visibility.FactJudge(ctx); ok {
		facts := s.d.Visibility.TitleFacts(v)
		lean := frontend.ExportTitlesOnly(ctx)
		if !lean {
			facts |= core.FactGenres
		}
		q.ListRows = &core.ListRows{Facts: facts, Detail: detail, OmitCredits: lean, OmitAddedTime: lean}
	}
	page, err := s.d.Browse(ctx, q)
	if err != nil {
		return frontend.LibraryExportPage{}, err
	}
	result := frontend.LibraryExportPage{Done: len(page.Items) < limit, Next: after, Items: []core.Title{}}
	if len(page.Items) > 0 {
		result.Next = page.Items[len(page.Items)-1].Key
	}
	ctx = s.d.Visibility.PrepareLocalMovies(ctx, v, page.Items)
	candidates := s.d.Visibility.Available(ctx, v, page.Items)
	for _, t := range candidates {
		if s.d.Visibility.Playable(ctx, v, &t) {
			result.Items = append(result.Items, t)
		}
	}
	if result.Done && scope.stored.HasFolderSources() && len(page.Items) < limit {
		personal, err := s.exportPersonalVideos(ctx, scope, 0, limit-len(page.Items))
		if err != nil {
			return frontend.LibraryExportPage{}, err
		}
		if len(personal.Items) > 0 {
			result.Items = append(result.Items, personal.Items...)
			result.Next = personal.Next
			result.Done = personal.Done
		}
	}
	return result, nil
}

func (s *Service) exportPersonalVideos(ctx context.Context, scope exportScope, after core.RatingKey, limit int) (frontend.LibraryExportPage, error) {
	page := frontend.LibraryExportPage{Done: true, Next: after, Items: []core.Title{}}
	exporter, ok := s.d.LocalPersonal.(interface {
		ExportVideos(context.Context, *core.User, core.Library, core.RatingKey, int) ([]core.Title, error)
	})
	if !ok || !scope.stored.HasFolderSources() || s.d.Protocol != "xtream" ||
		!s.localPersonalLibraryAllowed(ctx, scope.viewer, scope.stored.ID) {
		return page, nil
	}
	items, err := exporter.ExportVideos(ctx, scope.viewer, scope.stored, after, limit)
	if err != nil {
		return page, err
	}
	page.Done = len(items) < limit
	if len(items) > 0 {
		page.Next = items[len(items)-1].Key
	}
	for index := range items {
		items[index].Type = scope.library.Type
	}
	page.Items = items
	return page, nil
}

// exportScope is what an export of viewID reads besides the library: the
// active viewer, the view's library, its exclusions and the folded filter.
type exportScope struct {
	viewer  *core.User
	library Library
	stored  core.Library
	ex      LibraryPageExclusions
	filter  core.Filter
	none    bool
}

func (s *Service) exportScope(ctx context.Context, viewer *core.Viewer, viewID string) (exportScope, error) {
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return exportScope{}, err
	}
	id, err := strconv.Atoi(viewID)
	if err != nil || s.d.Browse == nil {
		return exportScope{}, core.ErrNotFound
	}
	var out exportScope
	if s.d.PluginLibraries != nil {
		stored, err := s.d.PluginLibraries.Library(ctx, core.LibraryID(id))
		if err != nil {
			return exportScope{}, core.ErrNotFound
		}
		mt, _, ok := s.publishedLibrary(ctx, stored)
		if !ok || !v.AllowsLibrary(stored.ID) || stored.Source == core.LibraryPlugin {
			return exportScope{}, core.ErrNotFound
		}
		if stored.Source == core.LibraryCollection && stored.CollectionID <= 0 {
			return exportScope{viewer: v, library: Library{ID: int(stored.ID), Name: stored.Name, Type: mt, Virtual: true}, none: true}, nil
		}
		lib := Library{ID: int(stored.ID), Name: stored.Name, Type: mt, Virtual: !core.IsBuiltinLibrary(stored.ID)}
		f := s.libraryBrowseFilter(ctx, v, stored, core.Filter{Type: mt, MaxContentRating: v.MaxContentRating})
		f.Type = mt
		out = exportScope{viewer: v, library: lib, stored: stored, filter: f}
	} else {
		if !SectionAllowed(v, id) {
			return exportScope{}, core.ErrNotFound
		}
		var library *Library
		libs := s.libraries()
		for j := range libs {
			if libs[j].ID == id {
				library = &libs[j]
				break
			}
		}
		if library == nil {
			return exportScope{}, core.ErrNotFound
		}
		out = exportScope{viewer: v, library: *library, filter: core.Filter{Type: library.Type, MaxContentRating: v.MaxContentRating}}
	}
	if s.d.PageExclusions != nil {
		out.ex = s.d.PageExclusions(ctx, v, out.library.Type)
		if out.ex.Err != nil {
			return exportScope{}, out.ex.Err
		}
		if folded, fits, none := viewerBrowseFilter(out.filter, v, out.ex, out.library.Type); fits {
			out.filter, out.none = folded, none
		}
	}
	return out, nil
}

// PrepareExportVisibility shares one page's child policy decisions across
// the season and episode walks. Its memo is released after the export page.
func (s *Service) PrepareExportVisibility(ctx context.Context, viewer *core.Viewer, titles []core.Title) (context.Context, error) {
	if len(titles) == 0 {
		return ctx, nil
	}
	ctx = frontend.WithFreshRequestMemo(ctx)
	active, err := s.viewer(ctx, viewer)
	if err != nil {
		return ctx, err
	}
	_, err = s.visibleCandidates(ctx, active, titles)
	return ctx, err
}
