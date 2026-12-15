package experience

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/libpath"
)

const (
	virtualPathLibraryPage  = 250
	virtualPathChildrenPage = 500
	virtualPathScanLimit    = libpath.ScanLimit
	virtualPathMaxInput     = 256
	virtualPathMaxDistinct  = 50
)

// VirtualPathView is one viewer-authorized library section. It carries no
// protocol or wire context.
type VirtualPathView struct {
	ID   string
	Type core.MediaType
}

// VirtualPathPage is one authorized page of catalogue titles.
type VirtualPathPage = core.Page

// VirtualPathCatalog is the authorized browse port for virtual library paths.
// Views, LibraryItems and Children must already enforce viewer policy. A nil
// function fails closed. This service does not resolve a source, release or
// playback detail; names come from libpath, which depends only on core and is
// shared with WebDAV rather than reimplemented here.
type VirtualPathCatalog struct {
	StoredTitles func(context.Context, *core.Viewer, []core.RatingKey) ([]core.Title, error)
	Views        func(context.Context, *core.Viewer) ([]VirtualPathView, error)
	LibraryItems func(context.Context, *core.Viewer, core.Device, string, int, int) (VirtualPathPage, error)
	Children     func(context.Context, *core.Viewer, core.Device, core.RatingKey, int, int) (VirtualPathPage, error)
}

// VirtualPaths resolves at most 50 distinct keys from at most 256 inputs.
// Hidden or unsupported keys are omitted. One requested set shares each
// library scan. A malformed or truncated page, or any port error, returns no
// paths.
func VirtualPaths(ctx context.Context, catalog VirtualPathCatalog, viewer *core.Viewer, device core.Device, keys []core.RatingKey) (map[core.RatingKey]string, error) {
	if len(keys) > virtualPathMaxInput {
		return nil, core.ErrNotAvailable
	}
	requested := make(map[core.RatingKey]bool, len(keys))
	for _, key := range keys {
		requested[key] = true
	}
	if len(requested) > virtualPathMaxDistinct {
		return nil, core.ErrNotAvailable
	}
	return assembleVirtualPaths(ctx, catalog, viewer, device, requested, false)
}

// IndexVirtualPaths walks each authorized library once and returns every path.
// Callers cache the map and look up pages in it.
func IndexVirtualPaths(ctx context.Context, catalog VirtualPathCatalog, viewer *core.Viewer, device core.Device) (map[core.RatingKey]string, error) {
	return assembleVirtualPaths(ctx, catalog, viewer, device, map[core.RatingKey]bool{}, true)
}

func assembleVirtualPaths(ctx context.Context, catalog VirtualPathCatalog, viewer *core.Viewer, device core.Device, requested map[core.RatingKey]bool, all bool) (map[core.RatingKey]string, error) {
	var needMovies, needShows bool
	wantedShows := map[core.RatingKey]bool{}
	wantedChildren := map[core.RatingKey]bool{}
	wantedEpisodes := map[core.RatingKey]bool{}
	if all {
		needMovies, needShows = true, true
	} else {
		var allocated []core.RatingKey
		addChild := func(key, show core.RatingKey) {
			if show != 0 {
				wantedShows[show], wantedChildren[show] = true, true
				wantedEpisodes[show] = wantedEpisodes[show] || key.Kind() == core.KindEpisode
			}
		}
		for key := range requested {
			switch key.Kind() {
			case core.KindMovie:
				needMovies = true
			case core.KindShow:
				wantedShows[key] = true
			case core.KindSeason, core.KindEpisode:
				if key.Allocated() {
					allocated = append(allocated, key)
					continue
				}
				show := key.Parent()
				if key.Kind() == core.KindEpisode {
					show = show.Parent()
				}
				addChild(key, show)
			}
		}
		if len(allocated) > 0 && catalog.StoredTitles != nil {
			titles, err := catalog.StoredTitles(ctx, viewer, allocated)
			if err != nil {
				return nil, err
			}
			for _, title := range titles {
				if requested[title.Key] {
					addChild(title.Key, title.ShowKey)
				}
			}
		}
		needShows = len(wantedShows) > 0
	}
	result := make(map[core.RatingKey]string)
	if needMovies {
		titles, err := virtualPathLibrary(ctx, catalog, viewer, device, core.TypeMovie)
		if err != nil {
			return nil, err
		}
		names := virtualPathSiblingNames(titles, libpath.MovieName)
		for _, title := range titles {
			if all || requested[title.Key] {
				name := names[title.Key]
				result[title.Key] = path.Join("Movies", name, name+".mkv")
			}
		}
	}
	if needShows {
		shows, err := virtualPathLibrary(ctx, catalog, viewer, device, core.TypeShow)
		if err != nil {
			return nil, err
		}
		names := virtualPathSiblingNames(shows, func(t core.Title) string { return libpath.Safe(t.Title) })
		for _, show := range shows {
			if !all && !wantedShows[show.Key] {
				continue
			}
			base := path.Join("TV", names[show.Key])
			if all || requested[show.Key] {
				result[show.Key] = base
			}
			if !all && !wantedChildren[show.Key] {
				continue
			}
			seasonItems, err := virtualPathChildren(ctx, catalog, viewer, device, show.Key)
			if err != nil {
				return nil, err
			}
			filtered := seasonItems[:0]
			for _, season := range seasonItems {
				if season.Type == core.TypeSeason {
					filtered = append(filtered, season)
				}
			}
			seasonNames := virtualPathSiblingNames(filtered, func(t core.Title) string { return fmt.Sprintf("Season %02d", t.Season) })
			for _, season := range filtered {
				seasonBase := path.Join(base, seasonNames[season.Key])
				if all || requested[season.Key] {
					result[season.Key] = seasonBase
				}
				if !all && !wantedEpisodes[show.Key] {
					continue
				}
				episodeItems, err := virtualPathChildren(ctx, catalog, viewer, device, season.Key)
				if err != nil {
					return nil, err
				}
				filteredEpisodes := episodeItems[:0]
				for _, episode := range episodeItems {
					if episode.Type == core.TypeEpisode {
						filteredEpisodes = append(filteredEpisodes, episode)
					}
				}
				episodeNames := virtualPathSiblingNames(filteredEpisodes, func(t core.Title) string { return strings.TrimSuffix(path.Base(libpath.Episode(t)), ".mkv") }, ".mkv")
				for _, episode := range filteredEpisodes {
					if all || requested[episode.Key] {
						result[episode.Key] = path.Join(seasonBase, episodeNames[episode.Key])
					}
				}
			}
		}
	}
	return result, nil
}

// VirtualPath builds the relative path for one already identified title.
// The caller supplies the title; this function does not look up or enrich it.
// Sibling names still come from the authorized library and children. A title
// absent from that tree is not found. A port or page error returns no path.
func VirtualPath(ctx context.Context, catalog VirtualPathCatalog, viewer *core.Viewer, device core.Device, title core.Title) (string, error) {
	if title.Type == core.TypeMovie {
		titles, err := virtualPathLibrary(ctx, catalog, viewer, device, core.TypeMovie)
		if err != nil {
			return "", err
		}
		name := virtualPathSiblingNames(titles, libpath.MovieName)[title.Key]
		if name == "" {
			return "", core.ErrNotFound
		}
		return path.Join("Movies", name, name+".mkv"), nil
	}
	showKey := title.Key
	if title.Type == core.TypeEpisode || title.Type == core.TypeSeason {
		showKey = title.ShowKey
	}
	if showKey == 0 {
		return "", core.ErrNotFound
	}
	shows, err := virtualPathLibrary(ctx, catalog, viewer, device, core.TypeShow)
	if err != nil {
		return "", err
	}
	showName := virtualPathSiblingNames(shows, func(t core.Title) string { return libpath.Safe(t.Title) })[showKey]
	if showName == "" {
		return "", core.ErrNotFound
	}
	base := path.Join("TV", showName)
	if title.Type == core.TypeShow {
		return base, nil
	}
	if title.Type != core.TypeSeason && title.Type != core.TypeEpisode {
		return "", core.ErrNotFound
	}
	seasonItems, err := virtualPathChildren(ctx, catalog, viewer, device, showKey)
	if err != nil {
		return "", err
	}
	filteredSeasons := seasonItems[:0]
	for _, season := range seasonItems {
		if season.Type == core.TypeSeason {
			filteredSeasons = append(filteredSeasons, season)
		}
	}
	seasonNames := virtualPathSiblingNames(filteredSeasons, func(t core.Title) string { return fmt.Sprintf("Season %02d", t.Season) })
	for _, season := range filteredSeasons {
		seasonName := seasonNames[season.Key]
		if seasonName == "" {
			continue
		}
		if title.Type == core.TypeSeason && season.Key == title.Key {
			return path.Join(base, seasonName), nil
		}
		if title.Type != core.TypeEpisode {
			continue
		}
		items, err := virtualPathChildren(ctx, catalog, viewer, device, season.Key)
		if err != nil {
			return "", err
		}
		episodes := items[:0]
		for _, episode := range items {
			if episode.Type == core.TypeEpisode {
				episodes = append(episodes, episode)
			}
		}
		names := virtualPathSiblingNames(episodes, func(t core.Title) string { return strings.TrimSuffix(path.Base(libpath.Episode(t)), ".mkv") }, ".mkv")
		if name := names[title.Key]; name != "" {
			return path.Join(base, seasonName, name), nil
		}
	}
	return "", core.ErrNotFound
}

func virtualPathLibrary(ctx context.Context, catalog VirtualPathCatalog, viewer *core.Viewer, device core.Device, typ core.MediaType) ([]core.Title, error) {
	if catalog.Views == nil || catalog.LibraryItems == nil {
		return nil, core.ErrNotAvailable
	}
	views, err := catalog.Views(ctx, viewer)
	if err != nil {
		return nil, err
	}
	var titles []core.Title
	for _, view := range views {
		if view.Type != typ {
			continue
		}
		items, err := libpath.WalkTitles(ctx, virtualPathLibraryPage, func(offset, limit int) (core.Page, error) {
			return catalog.LibraryItems(ctx, viewer, device, view.ID, offset, limit)
		})
		if err != nil {
			return nil, err
		}
		for _, title := range items {
			if title.Type == typ {
				titles = append(titles, title)
			}
		}
	}
	return titles, nil
}

func virtualPathChildren(ctx context.Context, catalog VirtualPathCatalog, viewer *core.Viewer, device core.Device, key core.RatingKey) ([]core.Title, error) {
	if catalog.Children == nil {
		return nil, core.ErrNotAvailable
	}
	return libpath.WalkTitles(ctx, virtualPathChildrenPage, func(offset, limit int) (core.Page, error) {
		return catalog.Children(ctx, viewer, device, key, offset, limit)
	})
}

func virtualPathSiblingNames(titles []core.Title, name func(core.Title) string, extension ...string) map[core.RatingKey]string {
	items := make([]libpath.NamedKey, 0, len(titles))
	ext := ""
	if len(extension) > 0 {
		ext = extension[0]
	}
	for _, title := range titles {
		items = append(items, libpath.NamedKey{Name: name(title), Key: title.Key, Extension: ext})
	}
	return libpath.Disambiguate(items)
}
