package silo

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
)

func personalItemError(w http.ResponseWriter, err error) {
	if errors.Is(err, frontend.ErrForbidden) {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}
	if errors.Is(err, frontend.ErrNotFound) {
		notFound(w)
		return
	}
	http.Error(w, "Unavailable", http.StatusServiceUnavailable)
}

func (i *instance) personalList(w http.ResponseWriter, r *http.Request, kind frontend.PersonalList) {
	v, credential, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	query := r.URL.Query()
	limit, err := paging.ParseLimit(query.Get("limit"), 50, 200)
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	offset, err := paging.ParseOffset(query.Get("cursor"), limit)
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	q := frontend.PageQuery{Limit: limit, Offset: offset}
	page, err := i.personalMembershipPage(r, v, kind, q)
	if err != nil || (page.NextOffset != 0 && (page.NextOffset <= offset || page.NextOffset > offset+limit)) {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	items, err := i.personalCards(r, v, credential, kind, page)
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	pageInfo := map[string]any{"has_more": page.NextOffset != 0}
	if page.NextOffset != 0 {
		pageInfo["next_cursor"] = strconv.Itoa(page.NextOffset)
	} else if kind != frontend.NotInterestedList {
		pageInfo["next_cursor"] = nil
	}
	reply(w, http.StatusOK, map[string]any{"items": items, "page": pageInfo})
}

func (i *instance) personalMembershipPage(r *http.Request, v *frontend.Viewer, kind frontend.PersonalList, q frontend.PageQuery) (frontend.PersonalListPage, error) {
	if reader, ok := i.host.Experience.(frontend.PersonalListReader); ok {
		return reader.PersonalList(r.Context(), v, device(r), kind, q)
	}
	// Older experience hosts expose the standalone Not Interested page.
	if kind != frontend.NotInterestedList || i.host.Experience == nil {
		return frontend.PersonalListPage{}, frontend.ErrNotAvailable
	}
	entries, err := i.host.Experience.NotInterested(r.Context(), v, device(r), q)
	if err != nil {
		return frontend.PersonalListPage{}, err
	}
	page := frontend.PersonalListPage{Keys: make([]frontend.RatingKey, 0, len(entries.Items))}
	for _, entry := range entries.Items {
		page.Keys = append(page.Keys, entry.Key)
	}
	if q.Offset < entries.Total && len(page.Keys) < entries.Total-q.Offset {
		if len(page.Keys) == 0 || len(page.Keys) > q.Limit {
			return frontend.PersonalListPage{}, frontend.ErrNotAvailable
		}
		page.NextOffset = q.Offset + len(page.Keys)
	}
	return page, nil
}

func (i *instance) personalCards(r *http.Request, v *frontend.Viewer, credential string, kind frontend.PersonalList, page frontend.PersonalListPage) ([]any, error) {
	items := make([]any, 0, len(page.Keys))
	if len(page.Keys) == 0 {
		return items, nil
	}
	ctx := frontend.WithNoContainerExpand(r.Context())
	titles := page.Titles
	var states map[frontend.RatingKey]frontend.WatchStatus
	if titles == nil {
		titles = make(map[frontend.RatingKey]frontend.Title, len(page.Keys))
		if batch, ok := i.host.Experience.(frontend.TitleBatchReader); ok {
			loaded, err := batch.BatchTitles(frontend.WithLocalResponse(ctx), v, page.Keys)
			if err != nil {
				return nil, err
			}
			for _, title := range loaded {
				titles[title.Key] = title
			}
		} else {
			states = make(map[frontend.RatingKey]frontend.WatchStatus, len(page.Keys))
			for _, key := range page.Keys {
				detail, err := i.host.Experience.Item(ctx, frontend.ItemRequest{Viewer: v, Device: device(r), Key: key})
				if errors.Is(err, frontend.ErrNotFound) {
					continue
				}
				if err != nil {
					return nil, err
				}
				if detail.Title.Key == key {
					titles[key], states[key] = detail.Title, detail.UserData
				}
			}
		}
	}
	ordered := make([]frontend.Title, 0, len(titles))
	keys := make([]frontend.RatingKey, 0, len(titles))
	for _, key := range page.Keys {
		if title, ok := titles[key]; ok {
			ordered = append(ordered, title)
			keys = append(keys, key)
		}
	}
	if states == nil && len(keys) > 0 {
		var err error
		states, err = i.host.Experience.UserData(ctx, v, keys)
		if err != nil {
			return nil, err
		}
	}
	artwork := i.sectionArtwork(r, v, credential, ordered)
	for _, title := range ordered {
		state := states[title.Key]
		if kind == frontend.NotInterestedList {
			state.IsNotInterested = true
		}
		if kind == frontend.WatchlistList {
			state.InWatchlist = true
		}
		item := i.titleDTO(r, title, state)
		i.paintCardArtwork(r, artwork[title.Key], item)
		if badge := page.Badges[title.Key]; badge != "" {
			item["badge"] = badge
		}
		items = append(items, item)
	}
	return items, nil
}
