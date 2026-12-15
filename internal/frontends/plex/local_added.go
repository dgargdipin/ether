package plex

import (
	"context"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Server) localAddedTimes(ctx context.Context, titles []frontend.Title) map[frontend.RatingKey]int64 {
	scope, scoped := localLibraryScope(ctx)
	searchSections := localSearchSections(ctx)
	if !scoped && len(searchSections) == 0 {
		return nil
	}
	reader, ok := s.catalog().(frontend.LocalFileAddedTimesCatalog)
	if !ok {
		return nil
	}
	var library frontend.LibraryID
	if scoped {
		id, _ := strconv.ParseInt(strings.TrimPrefix(scope.CatalogueSources[0], "local:"), 10, 64)
		library = frontend.LibraryID(id)
	}
	byLibrary := make(map[frontend.LibraryID][]frontend.RatingKey)
	for _, title := range titles {
		id := library
		if sec, ok := searchSections[title.Key]; ok {
			id = sectionLibraryID(sec)
		}
		if id != 0 {
			byLibrary[id] = append(byLibrary[id], title.Key)
		}
	}
	out := make(map[frontend.RatingKey]int64)
	for id, keys := range byLibrary {
		dates, err := reader.LocalFileAddedTimes(ctx, id, keys)
		if err != nil {
			continue
		}
		for _, key := range keys {
			out[key] = dates[key]
		}
	}
	return out
}
