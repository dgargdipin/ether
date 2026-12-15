package frontend

import "context"

// ProjectEpisodeShows substitutes an episode's parent show in a browse page.
// It only reads parents for episodes with incomplete embedded show metadata.
// Other items are preserved and episodes without a resolvable show name are omitted.
func ProjectEpisodeShows(ctx context.Context, experience Experience, viewer *Viewer, device Device, items []Title) ([]Title, error) {
	var need []RatingKey
	requested := make(map[RatingKey]bool)
	for _, title := range items {
		if title.Type == TypeEpisode && title.ShowKey != 0 &&
			(title.ShowTitle == "" || title.ShowYear == 0 || title.ShowIDs.TMDB <= 0) && !requested[title.ShowKey] {
			need = append(need, title.ShowKey)
			requested[title.ShowKey] = true
		}
	}
	parents := make(map[RatingKey]Title, len(need))
	if len(need) != 0 {
		ctx := WithNoContainerExpand(ctx)
		if batch, ok := experience.(TitleBatchReader); ok {
			shows, err := batch.BatchTitles(ctx, viewer, need)
			if err != nil {
				return nil, err
			}
			for _, show := range shows {
				parents[show.Key] = show
			}
		} else {
			for _, key := range need {
				detail, err := experience.Item(ctx, ItemRequest{Viewer: viewer, Device: device, Key: key})
				if err == nil {
					parents[key] = detail.Title
				}
			}
		}
	}
	out := make([]Title, 0, len(items))
	for _, title := range items {
		if title.Type != TypeEpisode || title.ShowKey == 0 {
			out = append(out, title)
			continue
		}
		show := parents[title.ShowKey]
		if show.Type != TypeShow {
			show = Title{Key: title.ShowKey, Type: TypeShow}
		}
		if show.IDs.TMDB == 0 {
			show.IDs.TMDB = title.ShowIDs.TMDB
		}
		if show.Title == "" {
			show.Title = title.ShowTitle
		}
		if show.Year == 0 {
			show.Year = title.ShowYear
		}
		if show.Title != "" {
			out = append(out, show)
		}
	}
	return out, nil
}
