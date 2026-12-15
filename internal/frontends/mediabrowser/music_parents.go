package mediabrowser

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

type musicParentSet struct {
	albums bool
	keys   []frontend.RatingKey
	people []string
}

func parseMusicParents(r *http.Request) []musicParentSet {
	var sets []musicParentSet
	for _, field := range []string{"AlbumIds", "ArtistIds", "AlbumArtistIds", "ContributingArtistIds"} {
		values := route.Query(r.URL.Query(), field)
		if len(values) == 0 {
			continue
		}
		set := musicParentSet{albums: field == "AlbumIds"}
		for _, value := range values {
			for _, id := range splitCSV(value) {
				key, err := ids.ParseRatingKeyGUID(id)
				if err == nil && key != 0 {
					set.keys = append(set.keys, key)
				} else if !set.albums {
					if guidLike(id) {
						id = strings.ReplaceAll(strings.ToLower(id), "-", "")
					}
					set.people = append(set.people, id)
				}
			}
		}
		slices.Sort(set.keys)
		slices.Sort(set.people)
		set.keys = slices.Compact(set.keys)
		set.people = slices.Compact(set.people)
		sets = append(sets, set)
	}
	return sets
}

func (i *instance) musicParentPage(r *http.Request, v *frontend.Viewer, q frontend.ItemQuery, sets []musicParentSet, parent string) (frontend.Page, error) {
	ctx := r.Context()
	view := facetView(r)
	parentKey, _ := ids.ParseRatingKeyGUID(parent)
	if parentKey != 0 && view == "invalid" {
		view = ""
	}
	if view == "invalid" {
		return frontend.Page{}, nil
	}
	groups := make([]frontend.MusicParentGroup, 0, len(sets)+1)
	for _, set := range sets {
		group := frontend.MusicParentGroup{Keys: set.keys, Recursive: q.Recursive || !set.albums}
		for _, id := range set.people {
			if person, err := i.musicPersonID(r, v, view, id); err == nil {
				group.PersonIDs = append(group.PersonIDs, person)
			}
		}
		if len(group.Keys)+len(group.PersonIDs) == 0 {
			return frontend.Page{}, nil
		}
		groups = append(groups, group)
	}
	if sets[0].albums && (q.Sort == "" || q.Sort == frontend.SortTitle && !q.Desc) {
		q.Sort = frontend.SortIndex
	} else if q.Sort == "" {
		q.Sort = frontend.SortTitle
	}
	if reader, ok := i.host.Experience.(frontend.MusicParentReader); ok && len(route.Query(r.URL.Query(), "Ids")) == 0 {
		indexedGroups := groups
		if parentKey != 0 {
			indexedGroups = append(indexedGroups, frontend.MusicParentGroup{Keys: []frontend.RatingKey{parentKey}, Recursive: q.Recursive})
		}
		if page, handled, err := reader.MusicParentItems(ctx, v, device(r), view, indexedGroups, q); handled || err != nil {
			return page, err
		}
	}
	// A lone facet person can use the ordinary indexed library page directly.
	if len(sets) == 1 && len(sets[0].keys) == 0 && len(groups[0].PersonIDs) == 1 && q.Filter.Person == 0 && parentKey == 0 && len(route.Query(r.URL.Query(), "Ids")) == 0 {
		q.Filter.Person = groups[0].PersonIDs[0]
		q.SuppressExpand = true
		count := q.Limit == 0
		if count {
			q.Offset, q.Limit = 0, 1
		}
		page, err := i.host.Experience.LibraryItems(ctx, v, device(r), view, q)
		if count {
			page.Items = nil
		}
		return page, err
	}
	sub := q
	sub.Offset, sub.Limit, sub.AdjacentTo, sub.StartAt = 0, 0, 0, 0
	sub.SuppressExpand = true
	var result map[frontend.RatingKey]frontend.Title
	intersect := func(matches map[frontend.RatingKey]frontend.Title) {
		if result == nil {
			result = matches
			return
		}
		for key := range result {
			if _, ok := matches[key]; !ok {
				delete(result, key)
			}
		}
	}
	children := func(key frontend.RatingKey, query frontend.ItemQuery) ([]frontend.Title, error) {
		page, err := i.host.Experience.Children(ctx, v, device(r), key, query)
		if errors.Is(err, frontend.ErrNotFound) {
			return nil, nil
		}
		return page.Items, err
	}
	for n, group := range groups {
		matches := make(map[frontend.RatingKey]frontend.Title)
		childQuery := sub
		childQuery.Recursive = group.Recursive
		for _, key := range group.Keys {
			if view != "" && !i.libraryAllowsParent(r, v, key) {
				continue
			}
			items, err := children(key, childQuery)
			if err != nil {
				return frontend.Page{}, err
			}
			for _, item := range items {
				if !sets[n].albums || item.ParentKey == 0 || item.ParentKey == key || slices.ContainsFunc(item.MediaParents, func(p frontend.TitleParent) bool {
					return p.Key == key && p.Role == frontend.MediaRoleAlbum
				}) {
					matches[item.Key] = item
				}
			}
		}
		for _, person := range group.PersonIDs {
			if q.Filter.Person != 0 && q.Filter.Person != person {
				continue
			}
			personQuery := sub
			personQuery.Filter.Person = person
			for offset := 0; ; {
				personQuery.Offset, personQuery.Limit = offset, 200
				page, err := i.host.Experience.LibraryItems(ctx, v, device(r), view, personQuery)
				if errors.Is(err, frontend.ErrNotFound) {
					break
				}
				if err != nil {
					return frontend.Page{}, err
				}
				for _, item := range page.Items {
					matches[item.Key] = item
				}
				offset += len(page.Items)
				if len(page.Items) == 0 || page.TotalExact && offset >= page.Total || len(page.Items) < personQuery.Limit && !page.ScanTruncated {
					break
				}
			}
		}
		intersect(matches)
		if len(result) == 0 {
			return frontend.Page{}, nil
		}
	}
	if parentKey != 0 {
		items, err := children(parentKey, sub)
		if err != nil {
			return frontend.Page{}, err
		}
		matches := make(map[frontend.RatingKey]frontend.Title, len(items))
		for _, item := range items {
			matches[item.Key] = item
		}
		intersect(matches)
	}
	if values := route.Query(r.URL.Query(), "Ids"); len(values) > 0 {
		matches := make(map[frontend.RatingKey]frontend.Title)
		for _, value := range values {
			for _, id := range splitCSV(value) {
				if key, err := ids.ParseRatingKeyGUID(id); err == nil {
					matches[key] = frontend.Title{}
				}
			}
		}
		intersect(matches)
	}
	items := make([]frontend.Title, 0, len(result))
	for _, title := range result {
		items = append(items, title)
	}
	frontend.SortBrowseTitles(items, q)
	if q.AdjacentTo != 0 {
		anchor := slices.IndexFunc(items, func(t frontend.Title) bool { return t.Key == q.AdjacentTo })
		if anchor < 0 {
			return frontend.Page{}, frontend.ErrNotFound
		}
		items = items[max(anchor-1, 0):min(anchor+2, len(items))]
	}
	return frontend.Page{Items: paging.Slice(items, q.Offset, q.Limit), Total: len(items), TotalExact: true}, nil
}

func (i *instance) musicPersonID(r *http.Request, v *frontend.Viewer, view, id string) (int64, error) {
	facet, err := i.resolveFacetFilter(r, v, view, "person", id)
	if err != nil {
		return 0, err
	}
	person, err := strconv.ParseInt(facet.Key, 10, 64)
	if person <= 0 && err == nil {
		err = strconv.ErrSyntax
	}
	return person, err
}
