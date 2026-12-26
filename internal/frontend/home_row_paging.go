package frontend

import (
	"context"

	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
)

// ReadDistinctHomeRowPage builds a page from ordered home rows, expanding a
// row's prefix when needed to fill the page after projection and deduplication.
// Impressions use the same order and count only items delivered on this page.
func ReadDistinctHomeRowPage[T any](ctx context.Context, experience Experience, req RowRequest, mediaType MediaType,
	q ItemQuery, maxCandidates int, include func(Row) bool, project func([]Title, bool) ([]T, error),
	identity func(T) (string, RatingKey),
) ([]T, []NeutralImpression, error) {
	windowSize := req.Limit
	previousSize := make(map[string]int)
	for {
		rows, err := ReadRowSnapshot(ctx, experience, req)
		if err != nil {
			return nil, nil, err
		}
		collector := paging.NewDistinctPage[string, T](q.Offset, q.Limit)
		var impressions []NeutralImpression
		expand := false
		rank := 0
		for _, row := range rows {
			if !include(row) {
				continue
			}
			items := row.Items[:min(len(row.Items), req.Limit)]
			size := len(items)
			if len(row.Entries) > 0 {
				size = min(len(row.Entries), req.Limit)
				items = nil
				for _, entry := range row.Entries[:size] {
					if entry.Kind == RowEntryTitle && entry.Title != nil {
						items = append(items, *entry.Title)
					}
				}
			}
			impression := NeutralImpression{RowID: row.ID, Kind: row.Kind,
				Title: row.Title, Purpose: row.Purpose, Rank: rank, Situation: row.Situation}
			rank++
			for start := 0; start < len(items) && !collector.Full(); start += windowSize {
				window := items[start:min(start+windowSize, len(items))]
				if mediaType == TypeShow {
					window, err = ProjectEpisodeShows(ctx, experience, req.Viewer, req.Device, window)
					if err != nil {
						return nil, nil, err
					}
				}
				var matching []Title
				for _, title := range window {
					if title.Type == mediaType {
						matching = append(matching, title)
					}
				}
				cards, err := project(matching, row.PreviewOnFocus)
				if err != nil {
					return nil, nil, err
				}
				for _, card := range cards {
					id, key := identity(card)
					if collector.Add(id, card) {
						impression.Items = append(impression.Items, key)
					}
					if collector.Full() {
						break
					}
				}
			}
			if len(impression.Items) != 0 {
				impressions = append(impressions, impression)
			}
			if collector.Full() {
				break
			}
			// A full prefix may have more even if the producer omitted More.
			// Some rows have a producer-side cap and cannot grow when asked.
			rowKey := row.Key
			if rowKey == "" {
				rowKey = row.ID
			}
			if previous, tried := previousSize[rowKey]; req.Limit < maxCandidates &&
				(row.More || size == req.Limit) && (!tried || size > previous) {
				previousSize[rowKey] = size
				expand = true
				break
			}
		}
		if !expand {
			return collector.Items, impressions, nil
		}
		req.Limit = min(req.Limit*2, maxCandidates)
	}
}
