package experience

import (
	"context"
	"slices"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// ScheduledVisibility applies the library and maturity policy to dates
// without requiring the scheduled title to be playable today.
func (s *Service) ScheduledVisibility(ctx context.Context, viewer *core.Viewer, viewID string, titles []core.Title) (map[core.RatingKey]bool, error) {
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	ctx = core.WithCatalogViewer(ctx, v)
	var roots []core.RatingKey
	seen := map[core.RatingKey]bool{}
	for _, t := range titles {
		if t.ShowKey != 0 && !seen[t.ShowKey] {
			roots = append(roots, t.ShowKey)
			seen[t.ShowKey] = true
		}
	}
	parents := map[core.RatingKey]core.Title{}
	if len(roots) > 0 && s.d.VisibilityRows != nil {
		parents, err = s.d.VisibilityRows(ctx, roots, core.VisibilityFacts)
		if err != nil {
			return nil, err
		}
	}
	allowed := s.sectionOrFilterAllowedBatchWithParents(ctx, v, titles, s.d.Visibility.SectionFor, func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error) {
		return parents, nil
	})
	var scoped map[core.RatingKey]bool
	var scopedType core.MediaType
	var restricted bool
	if viewID != "" {
		var libraryID core.LibraryID
		if s.d.PluginLibraries != nil {
			lib, typ, err := s.publishedLibraryByViewID(ctx, v, viewID)
			if err != nil {
				return nil, err
			}
			if strconv.FormatInt(int64(lib.ID), 10) != viewID {
				return nil, core.ErrNotFound
			}
			if lib.Source == core.LibraryPlugin {
				return map[core.RatingKey]bool{}, nil
			}
			libraryID, scopedType = lib.ID, typ
		} else {
			for _, lib := range s.libraries() {
				if strconv.Itoa(lib.ID) == viewID && SectionAllowed(v, lib.ID) {
					libraryID, scopedType = core.LibraryID(lib.ID), lib.Type
					break
				}
			}
			if libraryID == 0 {
				return nil, core.ErrNotFound
			}
		}
		if s.d.LibraryMembers != nil && len(titles) > 0 {
			keys := make([]core.RatingKey, 0, len(titles))
			for _, title := range titles {
				keys = append(keys, title.Key)
			}
			scoped, _, restricted, err = s.d.LibraryMembers(ctx, libraryID, keys)
			if err != nil {
				return nil, err
			}
		}
	}
	policyTitles := slices.Clone(titles)
	for _, parent := range parents {
		policyTitles = append(policyTitles, parent)
	}
	ctx = s.preparePageVisibility(ctx, v, policyTitles)
	parentAllowed := make(map[core.RatingKey]bool, len(parents))
	for key, parent := range parents {
		parentAllowed[key] = frontend.ScheduledTitleAllowed(ctx, s.d.Visibility.Policy, v, &parent)
	}

	for _, t := range titles {
		typ := t.Type
		showAllowed := true
		if t.ShowKey != 0 {
			typ = core.TypeShow
			showAllowed = parentAllowed[t.ShowKey]
		}
		allowed[t.Key] = allowed[t.Key] && showAllowed && frontend.ScheduledTitleAllowed(ctx, s.d.Visibility.Policy, v, &t) &&
			(viewID == "" || typ == scopedType && (!restricted || scoped[t.Key]))
	}
	return allowed, nil
}
