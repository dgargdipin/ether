package mediabrowser

import (
	"net/http"
	"reflect"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func (i *instance) nextUpSeries(r *http.Request, viewer *frontend.Viewer) (frontend.RatingKey, bool) {
	raw := firstQuery(r, "seriesId")
	explicit := raw != ""
	if !explicit {
		raw = firstLibraryParent(r)
	}
	key, err := i.resolveItemKey(r, viewer, raw)
	if err != nil {
		return 0, explicit
	}
	if key.IsPluginKey() {
		title, ok := i.storedListTitle(r, viewer, key)
		if ok {
			switch title.Type {
			case frontend.TypeShow:
				return key, true
			case frontend.TypeSeason, frontend.TypeEpisode:
				return title.ShowKey, true
			}
		}
		return 0, true
	}
	switch key.Kind() {
	case frontend.KindShow:
		return key, true
	case frontend.KindSeason, frontend.KindEpisode:
		return i.seriesForItem(r, viewer, key), true
	default:
		return 0, explicit
	}
}

func (i *instance) seriesForItem(r *http.Request, viewer *frontend.Viewer, key frontend.RatingKey) frontend.RatingKey {
	title, ok := i.storedListTitle(r, viewer, key)
	if !ok {
		return 0
	}
	return parentShowKey(title)
}

func (i *instance) seriesNextUp(r *http.Request, v *frontend.Viewer, series frontend.RatingKey) ([]frontend.Title, error) {
	title, err := frontend.LoadSeriesNextUpWithOrder(r.Context(), i.host.Experience, v, device(r), series, queryBool(r, "EnableResumable", true), frontend.MixedNextUp(r))
	if err != nil || title == nil {
		return nil, err
	}
	return []frontend.Title{*title}, nil
}

// watchOrderNextUp lets a player ask about the exact item that just played.
func (i *instance) watchOrderNextUp(r *http.Request, v *frontend.Viewer) ([]frontend.Title, bool) {
	key, err := i.resolveItemKey(r, v, firstQuery(r, "fromItemId"))
	if err != nil {
		return nil, false
	}
	next, handled := frontend.WatchOrderNext(r.Context(), i.host.Experience, v, key, frontend.MixedNextUp(r))
	if next != nil {
		return []frontend.Title{*next}, true
	}
	return nil, handled
}

// watchOrderEpisodePage supplies the queue suffix for an opted-in player
// asking to start playback at a specific episode in its series.
func (i *instance) watchOrderEpisodePage(r *http.Request, v *frontend.Viewer, show frontend.RatingKey, q frontend.ItemQuery) (frontend.Page, bool) {
	if !frontend.MixedNextUp(r) || q.StartAt.Kind() != frontend.KindEpisode || q.Watched != nil || q.Favorite != nil ||
		q.FilterByProviderIDs || len(q.ExcludedTypes) > 0 || !reflect.DeepEqual(q.Filter, frontend.Filter{}) {
		return frontend.Page{}, false
	}
	title, ok := i.storedListTitle(r, v, q.StartAt)
	if !ok || parentShowKey(title) != show || q.Season != nil && *q.Season != title.Season {
		return frontend.Page{}, false
	}
	next, handled := frontend.WatchOrderNext(r.Context(), i.host.Experience, v, q.StartAt, true)
	if !handled {
		return frontend.Page{}, false
	}
	items := []frontend.Title{title}
	if next != nil {
		items = append(items, *next)
	}
	start := min(max(q.Offset, 0), len(items))
	end := len(items)
	if q.Limit > 0 {
		end = start + min(q.Limit, end-start)
	}
	return frontend.Page{Items: items[start:end], Total: len(items), TotalExact: true}, true
}

// Refresh the authorized episode metadata together. An omitted title retains
// the metadata Next Up already selected, including scheduled episodes.
func (i *instance) refreshNextUpEpisodes(r *http.Request, viewer *frontend.Viewer, page []frontend.Title, seriesScoped bool) {
	var keys []frontend.RatingKey
	for _, title := range page {
		if title.Type == frontend.TypeEpisode {
			keys = append(keys, title.Key)
		}
	}
	if len(keys) == 0 {
		return
	}
	stored := make(map[frontend.RatingKey]frontend.Title, len(keys))
	if batch, ok := i.host.Experience.(frontend.TitleBatchReader); ok {
		ctx := frontend.WithLocalResponse(r.Context())
		titles, err := batch.BatchTitles(ctx, viewer, keys)
		if err != nil {
			return
		}
		for _, title := range titles {
			stored[title.Key] = title
		}
	} else {
		for _, key := range keys {
			if title, ok := i.storedListTitle(r, viewer, key); ok {
				stored[key] = title
			}
		}
	}
	for n, title := range page {
		fresh := stored[title.Key]
		if title.Type != frontend.TypeEpisode || fresh.Type != frontend.TypeEpisode {
			continue
		}
		if seriesScoped {
			// The series lookup already projected the viewer's episode order.
			fresh.ShowKey, fresh.ParentKey = title.ShowKey, title.ParentKey
			fresh.Season, fresh.SeasonTitle, fresh.Episode = title.Season, title.SeasonTitle, title.Episode
		}
		if fresh.ShowTitle == "" {
			fresh.ShowTitle = title.ShowTitle
		}
		page[n] = fresh
	}
}
