package experience

import (
	"context"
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
	if len(roots) > 0 && s.d.ParentTitles != nil {
		parents, err = s.d.ParentTitles(ctx, roots)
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
		views, err := s.Views(ctx, v)
		if err != nil {
			return nil, err
		}
		var view frontend.View
		for _, candidate := range views {
			if candidate.ID == viewID {
				view = candidate
				break
			}
		}
		if view.ID == "" {
			return nil, core.ErrNotFound
		}
		if view.PluginID != "" {
			return map[core.RatingKey]bool{}, nil
		}
		scopedType = view.Type
		if s.d.LibraryMembers != nil {
			keys := make([]core.RatingKey, 0, len(titles))
			for _, title := range titles {
				keys = append(keys, title.Key)
			}
			scoped, _, restricted, err = s.d.LibraryMembers(ctx, view.LibraryID, keys)
			if err != nil {
				return nil, err
			}
		}
	}
	for _, t := range titles {
		typ := t.Type
		parentAllowed := true
		if t.ShowKey != 0 {
			typ = core.TypeShow
			parent, found := parents[t.ShowKey]
			parentAllowed = found && TitleAllowed(s.d.Visibility.Policy, v, &parent)
		}
		allowed[t.Key] = allowed[t.Key] && parentAllowed && TitleAllowed(s.d.Visibility.Policy, v, &t) &&
			(viewID == "" || typ == scopedType && (!restricted || scoped[t.Key]))
	}
	return allowed, nil
}
