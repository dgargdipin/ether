package experience

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type SpokenChildrenPage struct {
	Parent PluginItemView
	Tracks []core.Title
}

// StoredSpokenChildren returns the viewer's track listings for a candidate
// page without expanding containers or resolving plugin sources.
func (s *Service) StoredSpokenChildren(ctx context.Context, viewer *core.Viewer, keys []core.RatingKey) (map[core.RatingKey]frontend.StoredSpokenBook, error) {
	reader, ok := s.d.PluginLibraries.(interface {
		SpokenChildrenPage(context.Context, []core.RatingKey) (map[core.RatingKey]SpokenChildrenPage, error)
	})
	if !ok {
		return nil, core.ErrUnsupported
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	ctx = core.WithNoContainerExpand(core.WithCatalogViewer(ctx, v))
	pages, err := reader.SpokenChildrenPage(ctx, keys)
	if err != nil {
		return nil, err
	}
	parents := make(map[core.RatingKey]PluginItemView, len(pages))
	for key, page := range pages {
		parents[key] = page.Parent
	}
	published := make(map[core.LibraryID]bool)
	allowedParents := s.allowedPluginViews(ctx, v, parents, published)
	grantedTracks := make(map[core.RatingKey]PluginItemView)
	var candidates []core.Title
	for key, page := range pages {
		if !allowedParents[key] {
			continue
		}
		candidates = append(candidates, page.Tracks...)
		lib := page.Parent.Library
		if !v.AllowsLibrary(lib.ID) || !published[lib.ID] {
			for _, track := range page.Tracks {
				grantedTracks[track.Key] = PluginItemView{Title: track, Library: lib}
			}
		}
	}
	allowedTracks := s.allowedPluginViews(ctx, v, grantedTracks, published)
	filtered, err := s.filterPluginTitles(ctx, v, candidates, frontend.ItemQuery{})
	if err != nil {
		return nil, err
	}
	visible := make(map[core.RatingKey]bool, len(filtered))
	for _, track := range filtered {
		visible[track.Key] = true
	}
	out := make(map[core.RatingKey]frontend.StoredSpokenBook, len(allowedParents))
	for key, page := range pages {
		if !allowedParents[key] {
			continue
		}
		lib := page.Parent.Library
		direct := v.AllowsLibrary(lib.ID) && published[lib.ID]
		tracks := slices.DeleteFunc(page.Tracks, func(track core.Title) bool {
			return !visible[track.Key] || (!direct && !allowedTracks[track.Key])
		})
		t := page.Parent.Title
		if t.MediaRole == core.MediaRoleAlbum || t.MediaRole == core.MediaRoleAudiobook || t.MBItemType == "MusicAlbum" || t.MBItemType == "AudioBook" {
			frontend.SortBrowseTitles(tracks, frontend.ItemQuery{Sort: core.SortIndex})
		}
		out[key] = frontend.StoredSpokenBook{Title: t, Tracks: tracks}
	}
	return out, nil
}

func (s *Service) SpokenHomeFacts(ctx context.Context, viewer *core.Viewer, books, tracks []core.RatingKey) (map[core.RatingKey]core.SpokenHomeBook, error) {
	reader, ok := s.d.PluginLibraries.(interface {
		SpokenHomeFacts(context.Context, []core.RatingKey, []core.RatingKey, int64) (map[core.RatingKey]core.SpokenHomeBook, error)
	})
	if !ok {
		return nil, core.ErrUnsupported
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	ctx = core.WithCatalogViewer(ctx, v)
	views, err := s.d.PluginLibraries.ItemsMany(ctx, books)
	if err != nil {
		return nil, err
	}
	published := make(map[core.LibraryID]bool)
	allowed := s.allowedPluginViews(ctx, v, views, published)
	books = slices.DeleteFunc(slices.Clone(books), func(key core.RatingKey) bool {
		// A collection grant for a book alone does not authorize counting
		// tracks from its otherwise inaccessible source library.
		return !allowed[key] || !published[views[key].Library.ID]
	})
	return reader.SpokenHomeFacts(ctx, books, tracks, v.ID)
}
