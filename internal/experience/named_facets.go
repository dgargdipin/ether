package experience

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// NamedFacetIDs maps exact credited genre or studio names on one visible title
// to the same identifier namespace as library facets.
func (s *Service) NamedFacetIDs(ctx context.Context, viewer *core.Viewer, _ core.Device, key core.RatingKey, kind string, names []string) (map[string]string, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if kind != "genre" && kind != "studio" {
		return nil, errors.New("experience: unsupported facet")
	}
	if len(names) > 256 {
		return nil, errors.New("experience: too many facet names")
	}
	wanted := make(map[string]bool, len(names))
	for _, name := range names {
		if name == "" || len(name) > 1024 {
			return nil, errors.New("experience: invalid facet name")
		}
		wanted[name] = true
	}
	active, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	// Scalar detail reads usually request both sets of names. Keep separate
	// page-prefetch entries, but share one current membership proof and fact
	// read for the scalar requests.
	loaded, err := reqmemo.Do(ctx, namedFacetMemoKey(s, active.ID, key, kind), func() (namedFacetTitle, error) {
		return reqmemo.Do(ctx, namedFacetMemoKey(s, active.ID, key, ""), func() (namedFacetTitle, error) {
			var title *core.Title
			rows, err := s.visibilityRows(ctx, active, []core.RatingKey{key}, core.FactGenres|core.FactStudios)
			if err != nil {
				return namedFacetTitle{}, err
			}
			if rows != nil {
				if row, ok := rows[key]; ok {
					title = &row
				}
				if title == nil || title.Key != key || !s.visible(ctx, active, title) {
					err = core.ErrNotFound
				}
			} else if s.d.CachedGet != nil {
				title, err = s.d.CachedGet(ctx, key)
				if err == nil && (title == nil || title.Key != key || !s.visible(ctx, active, title)) {
					err = core.ErrNotFound
				}
			} else {
				title, err = s.item(ctx, active, key)
			}
			if err != nil {
				return namedFacetTitle{}, err
			}
			return namedFacetTitle{title}, nil
		})
	})
	if err != nil {
		return nil, err
	}
	title := loaded.title
	if title == nil {
		return nil, core.ErrNotFound
	}
	values := title.Genres
	if kind == "studio" {
		values = title.Studios
	}
	out := make(map[string]string)
	seen := map[string]string{}
	for _, name := range values {
		if name == "" {
			continue
		}
		id := facetID(kind, name)
		if previous, ok := seen[id]; ok && previous != name {
			return nil, errors.New("experience: facet identifier collision")
		}
		seen[id] = name
		if wanted[name] {
			out[name] = id
		}
	}
	return out, nil
}

type namedFacetTitle struct{ title *core.Title }

func namedFacetMemoKey(s *Service, viewer int64, key core.RatingKey, kind string) string {
	return fmt.Sprintf("named-facet-title:%p:%d:%d:%s", s, viewer, key, kind)
}

// PrefetchNamedFacetIDs authorizes one page with the same current membership,
// visibility and fact checks as NamedFacetIDs. Only this read request retains
// the partial rows; scalar calls keep their existing full-title fallback.
func (s *Service) PrefetchNamedFacetIDs(ctx context.Context, viewer *core.Viewer, keys []core.RatingKey, kind string) error {
	if len(keys) > 500 {
		return errors.New("experience: too many facet titles")
	}
	if !reqmemo.Active(ctx) || len(keys) == 0 {
		return nil
	}
	var facts core.TitleFacts
	switch kind {
	case "genre":
		facts = core.FactGenres
	case "studio":
		facts = core.FactStudios
	default:
		return errors.New("experience: unsupported facet")
	}
	ctx = core.WithCatalogViewer(ctx, viewer)
	active, err := s.viewer(ctx, viewer)
	if err != nil {
		return err
	}
	rows, err := s.visibilityRows(ctx, active, keys, facts)
	_, scoped := core.LibraryVisibilityScope(ctx)
	storedEpisodes := !scoped && core.PublishedAvailability(ctx) &&
		!slices.ContainsFunc(keys, func(key core.RatingKey) bool { return key.Kind() != core.KindEpisode || key.Allocated() })
	if err == nil && rows == nil && storedEpisodes {
		rows, err = s.policyRows(ctx, active, keys, facts, s.d.ArtworkRows)
	}
	if err != nil {
		return err
	}
	partial := rows != nil
	if !partial {
		if s.d.CachedGetMany == nil {
			return nil
		}
		rows, err = s.d.CachedGetMany(ctx, keys)
		if err != nil {
			return err
		}
	}
	titles := make([]core.Title, 0, len(rows))
	for key, row := range rows {
		if row.Key == key {
			titles = append(titles, row)
		}
	}
	visibility := withoutSectionCheck(s.d.Visibility)
	readParents := s.d.ParentTitles
	if s.d.CachedGetMany != nil {
		var parentKeys []core.RatingKey
		for _, title := range titles {
			if title.ShowKey != 0 {
				parentKeys = append(parentKeys, title.ShowKey)
			}
		}
		if len(parentKeys) > 0 {
			var parents map[core.RatingKey]core.Title
			if storedEpisodes {
				parents, err = s.visibilityRows(ctx, active, parentKeys, core.VisibilityFacts)
			}
			if err == nil && parents == nil {
				parents, err = s.d.CachedGetMany(ctx, parentKeys)
			}
			if err != nil {
				return err
			}
			readParents = func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error) {
				return parents, nil
			}
			visibility.GetTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
				if parent, ok := parents[key]; ok && parent.Key == key {
					return &parent, nil
				}
				return nil, core.ErrNotFound
			}
		}
	}
	members := s.sectionOrFilterAllowedBatchWithParents(ctx, active, titles, s.d.Visibility.SectionFor, readParents)
	admitted := make(map[core.RatingKey]core.Title, len(titles))
	ctx = visibility.PrepareLocalMovies(ctx, active, titles)
	for _, title := range visibility.Available(ctx, active, titles) {
		if members[title.Key] && visibility.Playable(ctx, active, &title) {
			admitted[title.Key] = title
		}
	}
	for _, key := range keys {
		title, ok := admitted[key]
		var result namedFacetTitle
		if ok {
			result.title = &title
		} else if !partial {
			// A scalar cached lookup can admit extra cases, such as a title
			// with a pinned child. Leave these misses to that reader.
			continue
		}
		if _, err := reqmemo.Do(ctx, namedFacetMemoKey(s, active.ID, key, kind), func() (namedFacetTitle, error) { return result, nil }); err != nil {
			return err
		}
	}
	return nil
}

// LookupNamedFacet resolves exact catalogue or plugin metadata for an active
// viewer. Browse applies the viewer's policy to titles inside the facet.
func (s *Service) LookupNamedFacet(ctx context.Context, viewer *core.Viewer, viewID, kind, name string) (core.FacetValue, error) {
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return core.FacetValue{}, err
	}
	music := kind == "musicgenre"
	if music {
		kind = "genre"
	}
	var libs []core.Library
	facet := core.FacetValue{ID: facetID(kind, name), Key: name, Title: name}
	if viewID != "" {
		lib, mt, err := s.browseLibraryScope(ctx, v, viewID)
		if err != nil {
			return core.FacetValue{}, err
		}
		if lib.Source == core.LibraryPlugin {
			return s.lookupPluginNamedFacet(ctx, []core.Library{lib}, music, kind, name)
		}
		if music || s.d.Browse == nil {
			return core.FacetValue{}, core.ErrNotFound
		}
		f, err := s.indexedLibraryFilter(ctx, v, lib, mt)
		if err != nil {
			return core.FacetValue{}, err
		}
		switch kind {
		case "genre":
			f.Genres = []string{name}
		case "studio":
			f.Studio = name
		default:
			return core.FacetValue{}, core.ErrNotFound
		}
		page, err := s.d.Browse(core.WithCatalogViewer(ctx, v), core.BrowseQuery{Filter: f, Limit: 1, NoTotal: true})
		if err != nil {
			return core.FacetValue{}, err
		}
		if len(page.Items) == 0 {
			return core.FacetValue{}, core.ErrNotFound
		}
		return facet, nil
	}
	if !music && s.d.HasNamedFacet != nil {
		catalogue, err := s.facetLibraries(v, "")
		if err != nil {
			return core.FacetValue{}, err
		}
		if len(catalogue) > 0 {
			found, err := s.d.HasNamedFacet(ctx, kind, name)
			if err != nil || found {
				return facet, err
			}
		}
	}
	if s.d.PluginLibraries == nil {
		return core.FacetValue{}, core.ErrNotFound
	}
	libs, err = s.d.PluginLibraries.Libraries(ctx)
	if err != nil {
		return core.FacetValue{}, err
	}
	allowed := make([]core.Library, 0, len(libs))
	for _, lib := range libs {
		if v.AllowsLibrary(lib.ID) {
			allowed = append(allowed, lib)
		}
	}
	return s.lookupPluginNamedFacet(ctx, allowed, music, kind, name)
}

func (s *Service) lookupPluginNamedFacet(ctx context.Context, libs []core.Library, music bool, kind, name string) (core.FacetValue, error) {
	probe, ok := s.d.PluginLibraries.(interface {
		HasNamedFacet(context.Context, core.Library, string, string) (bool, error)
	})
	if !ok {
		return core.FacetValue{}, core.ErrNotFound
	}
	for _, lib := range libs {
		if lib.Source != core.LibraryPlugin {
			continue
		}
		mt, native, published := s.publishedLibrary(ctx, lib)
		if !published || (music && native != "music" && mt != "music") {
			continue
		}
		found, err := probe.HasNamedFacet(ctx, lib, kind, name)
		if err != nil {
			return core.FacetValue{}, err
		}
		if found {
			return core.FacetValue{ID: facetID(kind, name), Key: name, Title: name}, nil
		}
	}
	return core.FacetValue{}, core.ErrNotFound
}
