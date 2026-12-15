package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Service) MusicParentItems(ctx context.Context, viewer *core.Viewer, _ core.Device, viewID string, groups []frontend.MusicParentGroup, q frontend.ItemQuery) (core.Page, bool, error) {
	reader, ok := s.d.PluginLibraries.(interface {
		MusicParentItems(context.Context, core.Library, []frontend.MusicParentGroup, frontend.ItemQuery) (core.Page, bool, error)
	})
	if !ok || q.AdjacentTo != 0 || q.StartAt != 0 || (q.Sort != core.SortTitle && q.Sort != core.SortIndex) {
		return core.Page{}, false, nil
	}
	ctx = core.WithCatalogViewer(core.WithNoContainerExpand(ctx), viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return core.Page{}, true, err
	}
	var lib core.Library
	if viewID != "" {
		lib, _, err = s.publishedLibraryByViewID(ctx, v, viewID)
		if err != nil || lib.Source != core.LibraryPlugin {
			return core.Page{}, false, nil
		}
	}
	if viewID == "" {
		// Only a key-only group can imply the library. A credited person
		// may match in libraries other than those named by the parent IDs.
		hasKeyScope := false
		for _, group := range groups {
			hasKeyScope = hasKeyScope || len(group.Keys) > 0 && len(group.PersonIDs) == 0
		}
		if !hasKeyScope {
			return core.Page{}, false, nil
		}
	}
	allowedGroups := make([]frontend.MusicParentGroup, 0, len(groups))
	for _, group := range groups {
		allowed := frontend.MusicParentGroup{Recursive: group.Recursive, PersonIDs: group.PersonIDs}
		for _, key := range group.Keys {
			item, err := s.pluginItem(ctx, v, key)
			if err != nil {
				continue
			}
			if !v.AllowsLibrary(item.Library.ID) {
				// The collection-grant child reader handles this scope.
				return core.Page{}, false, nil
			}
			if lib.ID == 0 {
				lib = item.Library
			}
			if lib.ID != item.Library.ID {
				if viewID == "" {
					return core.Page{}, false, nil
				}
				continue
			}
			allowed.Keys = append(allowed.Keys, key)
		}
		if len(allowed.Keys)+len(allowed.PersonIDs) == 0 {
			return core.Page{TotalExact: true}, true, nil
		}
		allowedGroups = append(allowedGroups, allowed)
	}
	if lib.Source != core.LibraryPlugin {
		return core.Page{}, false, nil
	}
	if s.pluginTitlesHidden(v) || q.Favorite != nil && *q.Favorite {
		return core.Page{TotalExact: true}, true, nil
	}
	shape := q
	shape.Filter.Query = ""
	sqlQ, ok := s.pluginBrowseQuery(ctx, v, lib, shape)
	if !ok || q.Resumable || q.FilterByProviderIDs {
		return core.Page{}, false, nil
	}
	sqlQ.Filter.Query = q.Filter.Query
	return reader.MusicParentItems(ctx, lib, allowedGroups, sqlQ)
}
