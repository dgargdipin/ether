package mediabrowser

import (
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

const collectionsViewNumber int64 = 1<<61 + 1

func (i *instance) collectionsFolder(r *http.Request, v *frontend.Viewer) (map[string]any, bool) {
	page, err := i.host.Experience.Collections(r.Context(), v, device(r), frontend.CollectionQuery{ExistsOnly: true, Limit: 1})
	if err != nil || page.Total == 0 {
		return nil, false
	}
	id, _ := ids.GUID(ids.View, collectionsViewNumber)
	item := map[string]any{"Id": id, "Name": "Collections", "Type": "CollectionFolder", "CollectionType": "boxsets", "IsFolder": true, "ServerId": i.info.ID, "DisplayPreferencesId": id, "SortName": "Collections"}
	if i.protocol == "jellyfin" {
		i.jellyfinCollectionFolder(item, id)
		item["ParentId"] = jellyfinRootID()
	}
	if i.protocol == "emby" {
		i.embyViewDTO(item)
	}
	return item, true
}

// searchPage shares type-aware search between Items and Search/Hints. Collections
// use the same authorized complete source as the BoxSet library listing.
func (i *instance) searchPage(r *http.Request, v *frontend.Viewer, term string, q frontend.ItemQuery) (frontend.SearchPage, error) {
	box := collectionView(r) == "" && !unscopedLibraryRequest(r)
	for _, value := range route.Query(r.URL.Query(), "IncludeItemTypes") {
		for _, kind := range splitCSV(value) {
			if strings.EqualFold(kind, "BoxSet") {
				box = true
			}
		}
	}
	for _, kind := range q.ExcludedTypes {
		if kind == "boxset" {
			box = false
		}
	}
	if !box && collectionView(r) == "" && !unscopedLibraryRequest(r) {
		return frontend.SearchPage{}, nil
	}
	if !box {
		return i.host.Experience.Search(r.Context(), v, device(r), term, q)
	}
	offset, limit := max(q.Offset, 0), q.Limit
	if limit <= 0 {
		limit = 50
	}
	start, window := paging.Bounds(1000, offset, limit)
	titleQuery := q
	titleQuery.Offset, titleQuery.Limit = 0, window
	var result frontend.SearchPage
	var err error
	view := collectionView(r)
	if len(q.Types) > 0 && view != "" {
		titleQuery.Filter.Query = term
		result.Page, err = i.host.Experience.LibraryItems(r.Context(), v, device(r), view, titleQuery)
		if err != nil && err != frontend.ErrNotFound {
			return result, err
		}
	} else if len(q.Types) > 0 && unscopedLibraryRequest(r) {
		result, err = i.host.Experience.Search(r.Context(), v, device(r), term, titleQuery)
		if err != nil {
			return result, err
		}
	}
	if q.Favorite == nil || !*q.Favorite {
		collections, err := i.host.Experience.Collections(r.Context(), v, device(r), frontend.CollectionQuery{ViewID: view, IndexedOnly: view != "", Query: term, Limit: window})
		if err != nil && err != frontend.ErrNotAvailable && err != frontend.ErrNotFound {
			return result, err
		}
		for _, c := range collections.Items {
			result.Page.Items = append(result.Page.Items, frontend.Title{Key: c.Key, Title: c.Title, Summary: c.Summary, Type: "boxset"})
		}
		result.Page.Total += collections.Total
	}
	result.Page.Items = paging.Slice(result.Page.Items, start, window-start)
	return result, nil
}
