package experience

import (
	"context"
	"maps"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Service) localMovieLibraries(ctx context.Context, v *core.User) ([]core.Library, error) {
	if s.d.LocalMovieTitles == nil {
		return nil, nil
	}
	var libs []core.Library
	var err error
	if s.d.LocalMovieLibraryList != nil {
		libs, err = s.d.LocalMovieLibraryList(ctx)
		if err == nil {
			libs = s.filterPublishedLibraries(ctx, v, libs)
		}
	} else {
		libs, err = s.readFilterLibraries(ctx, v)
	}
	if err != nil {
		return nil, err
	}
	var local []core.Library
	scope, scoped := core.LibraryVisibilityScope(ctx)
	for _, lib := range libs {
		sources := lib.BrowseSources()
		if lib.FolderOnly() && len(sources) == 1 && core.IsLocalCatalogueSource(sources[0]) &&
			(!scoped || slices.Contains(scope.CatalogueSources, sources[0])) &&
			searchScopeType(filterMediaType(lib), core.TypeMovie) && !lib.RulesBroken {
			local = append(local, lib)
		}
	}
	return local, nil
}

// BindLocalMovieTitles exposes the same read-only admission used by detail and search.
func BindLocalMovieTitles(d ServiceDeps) func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	return (&Service{d: d}).localMovieTitles
}

// ReadLocalMovieTitles resolves local movie metadata for an authenticated surface.
func (s *Service) ReadLocalMovieTitles(ctx context.Context, viewer *core.Viewer, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	if viewer == nil || s.d.LocalMovieTitles == nil || !slices.ContainsFunc(keys, func(key core.RatingKey) bool {
		return key.Kind() == core.KindMovie
	}) {
		return nil, nil
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	return frontend.ReadLocalMovieAdmission(ctx, v, keys, s.localMovieTitles)
}

// localMovieTitles authorizes only the supplied keys against published local
// libraries. A catalogue row by itself does not prove local file membership.
func (s *Service) localMovieTitles(ctx context.Context, v *core.User, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	if s.d.LocalMovieTitles == nil {
		return nil, nil
	}
	var movies []core.RatingKey
	for _, key := range keys {
		if key.Kind() == core.KindMovie {
			movies = append(movies, key)
		}
	}
	if len(movies) == 0 {
		return nil, nil
	}
	libs, err := s.localMovieLibraries(ctx, v)
	if err != nil {
		return nil, err
	}
	resolved := movies
	var aliases map[core.RatingKey]core.RatingKey
	if len(libs) != 0 && s.d.ResolveTitleAliases != nil {
		aliases, err = s.d.ResolveTitleAliases(ctx, movies)
		if err != nil {
			return nil, err
		}
		if len(aliases) > 0 {
			resolved = slices.Clone(movies)
			for i, key := range movies {
				if canonical := aliases[key]; canonical != 0 {
					resolved[i] = canonical
				}
			}
		}
	}
	out := make(map[core.RatingKey]core.Title)
	for _, lib := range libs {
		titles, err := s.readLocalMovies(ctx, v, lib, resolved)
		if err != nil {
			return nil, err
		}
		maps.Copy(out, titles)
	}
	if len(aliases) > 0 {
		requested := make(map[core.RatingKey]core.Title, len(out))
		for i, key := range movies {
			if title, ok := out[resolved[i]]; ok {
				requested[key] = title
			}
		}
		return requested, nil
	}
	return out, nil
}

func (s *Service) readLocalMovies(ctx context.Context, v *core.User, lib core.Library, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	ctx = core.WithCatalogViewer(ctx, v)
	filter := s.libraryBrowseFilter(ctx, v, lib, core.Filter{Type: core.TypeMovie, MaxContentRating: v.MaxContentRating})
	filter.Type = core.TypeMovie
	out, err := s.d.LocalMovieTitles(ctx, v, filter, keys)
	if err != nil {
		return nil, err
	}
	if s.d.StepAside != nil && len(out) > 0 {
		titles := slices.Collect(maps.Values(out))
		clear(out)
		for _, title := range s.d.StepAside.FilterAvailable(ctx, titles) {
			out[title.Key] = title
		}
	}
	return out, nil
}

// localMovieTitle reads through the request's local admission, so a detail
// or item lookup reuses what the request's lists already read.
func (s *Service) localMovieTitle(ctx context.Context, v *core.User, key core.RatingKey) (*core.Title, error) {
	rows, err := frontend.ReadLocalMovieAdmission(ctx, v, []core.RatingKey{key}, s.localMovieTitles)
	if title, ok := rows[key]; ok {
		return &title, nil
	}
	return nil, err
}

// searchLocalMovies contributes only indexed title hits from local libraries
// the viewer can open. The ordinary catalogue search still owns remote hits.
func (s *Service) searchLocalMovies(ctx context.Context, v *core.User, query string, q frontend.ItemQuery, window int) ([]core.Title, error) {
	libs, err := s.localMovieLibraries(ctx, v)
	if err != nil || len(libs) == 0 {
		return nil, err
	}
	sources := make([]string, len(libs))
	for i, lib := range libs {
		sources[i] = lib.BrowseSources()[0]
	}
	hits, err := s.d.LocalMovieSearchMemberships(ctx, query, sources, window)
	if err != nil {
		return nil, err
	}
	var items []core.Title
	seen := make(map[core.RatingKey]bool)
	for i, lib := range libs {
		scores := hits[sources[i]]
		keys := slices.Collect(maps.Keys(scores))
		titles, err := s.readLocalMovies(ctx, v, lib, keys)
		if err != nil {
			return nil, err
		}
		for key, title := range titles {
			if !seen[key] {
				seen[key] = true
				title.SearchScore = scores[key]
				items = append(items, title)
			}
		}
	}
	return s.filterTitleCandidates(ctx, v, items, q)
}
