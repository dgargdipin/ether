package experience

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Service) libraryPeople(ctx context.Context, viewer *core.Viewer, q frontend.PeopleQuery, terms []string, exact string) ([]frontend.PersonDetail, error) {
	if s.d.LibraryPeopleIndex == nil || q.PluginResultsOnly || (len(terms) == 0 && strings.TrimSpace(q.Query) != "") {
		return nil, nil
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	if q.ItemKeys != nil {
		if len(q.ItemKeys) == 0 {
			return nil, nil
		}
		return s.peopleMatchingLibraryFilter(ctx, v, core.Filter{LocalOnly: true, IncludeKeys: q.ItemKeys}, q.Limit, terms, exact)
	}
	lib, mt, err := s.browseLibraryScope(ctx, v, q.ViewID)
	if err != nil || lib.Source == core.LibraryPlugin {
		return nil, err
	}
	types, err := peopleTypes(q.Scope)
	if err != nil || !slices.Contains(types, mt) {
		return nil, err
	}
	f, err := s.indexedLibraryFilter(ctx, v, lib, mt)
	if err != nil || f.IncludeKeys != nil && len(f.IncludeKeys) == 0 {
		return nil, err
	}
	return s.peopleMatchingLibraryFilter(ctx, v, f, q.Limit, terms, exact)
}

func (s *Service) peopleMatchingLibraryFilter(ctx context.Context, v *core.User, f core.Filter, limit int, terms []string, exact string) ([]frontend.PersonDetail, error) {
	credits, err := s.d.LibraryPeopleIndex(ctx, f, terms, limit)
	if err != nil {
		return nil, err
	}
	out := make([]frontend.PersonDetail, 0, len(credits))
	for _, credit := range credits {
		person, err := s.currentPerson(ctx, v, frontend.PersonDetail{
			ID: personFacetID(credit.PersonID), TMDB: credit.PersonID, ArtworkItem: credit.Key,
		})
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if personMatches(person.Name, terms) {
			out = append(out, person)
		}
	}
	return mergePeopleLists(out, nil, exact, limit), nil
}
