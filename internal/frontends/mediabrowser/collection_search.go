package mediabrowser

import (
	"errors"
	"net/http"
	"slices"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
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

func searchesBoxSets(r *http.Request, q frontend.ItemQuery) bool {
	return !slices.Contains(q.ExcludedTypes, frontend.MediaType("boxset")) &&
		(slices.Contains(q.UnservedTypes, "boxset") || (collectionView(r) == "" && !unscopedLibraryRequest(r)))
}

func searchesTitlesWithBoxSets(r *http.Request, q frontend.ItemQuery) bool {
	return len(q.Types) > 0 && (collectionView(r) != "" || unscopedLibraryRequest(r))
}

// searchPage shares type-aware search between Items and Search/Hints. Collections
// use the same authorized complete source as the BoxSet library listing.
func (i *instance) searchPage(r *http.Request, v *frontend.Viewer, term string, q frontend.ItemQuery, box, titlesWithBoxSets bool) (frontend.SearchPage, error) {
	if !box && collectionView(r) == "" && !unscopedLibraryRequest(r) {
		return frontend.SearchPage{}, nil
	}
	if !box {
		q.SearchView = facetView(r)
		if q.SearchView == "invalid" {
			key, err := ids.ParseRatingKeyGUID(firstLibraryParent(r))
			if err != nil {
				return frontend.SearchPage{}, nil
			}
			q.Filter.Query = term
			page, err := i.host.Experience.Children(r.Context(), v, device(r), key, q)
			return frontend.SearchPage{Page: page}, err
		}
		req := frontend.SearchRequest{Term: term, Options: q}
		return req.Read(r.Context(), i.host.Experience, v, device(r))
	}
	offset, limit := max(q.Offset, 0), q.Limit
	if limit <= 0 {
		limit = 50
	}
	if q.CountOnly {
		limit = 0
	}
	if !titlesWithBoxSets {
		return i.searchBoxSets(r, v, term, q, offset, limit)
	}
	start, end := paging.Bounds(maxPageOffset+maxPageSize, offset, limit)
	titleQuery := q
	titleQuery.Offset, titleQuery.Limit = start, end-start
	titleQuery.SearchView = collectionView(r)
	ctx := r.Context()
	if start == end {
		// Search returns its candidate count alongside a positive limit.
		titleQuery.Offset, titleQuery.Limit = 0, 1
		titleQuery.CountOnly = true
		ctx = frontend.WithSearchSummaryFacts(ctx)
	}
	req := frontend.SearchRequest{Term: term, Options: titleQuery}
	result, err := req.Read(ctx, i.host.Experience, v, device(r))
	if err != nil && !errors.Is(err, frontend.ErrNotFound) {
		return result, err
	}
	// The merged sequence has all title hits first. Translate the requested
	// range into collection coordinates using the title source's count.
	titleTotal := result.Page.Total
	collectionStart := max(0, start-titleTotal)
	collectionEnd := max(0, end-titleTotal)
	collections, err := i.searchBoxSets(r, v, term, q, collectionStart, collectionEnd-collectionStart)
	if err != nil {
		return result, err
	}
	result.Page.Items = append(paging.Slice(result.Page.Items, 0, end-start), paging.Slice(collections.Page.Items, 0, collectionEnd-collectionStart)...)
	result.Page.Total = titleTotal + collections.Page.Total
	return result, nil
}

func (i *instance) searchBoxSets(r *http.Request, v *frontend.Viewer, term string, q frontend.ItemQuery, offset, limit int) (frontend.SearchPage, error) {
	var result frontend.SearchPage
	if q.Favorite != nil && *q.Favorite {
		return result, nil
	}
	view := collectionView(r)
	collections, err := i.host.Experience.Collections(r.Context(), v, device(r), frontend.CollectionQuery{
		ViewID: view, IndexedOnly: view != "", Query: term, Offset: offset, Limit: limit, CountOnly: limit == 0,
	})
	if errors.Is(err, frontend.ErrNotAvailable) || errors.Is(err, frontend.ErrNotFound) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	for _, c := range collections.Items {
		result.Page.Items = append(result.Page.Items, frontend.Title{Key: c.Key, Title: c.Title, Summary: c.Summary, Type: "boxset"})
	}
	result.Page.Total = collections.Total
	return result, nil
}
