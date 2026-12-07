package personalize

import (
	"slices"
	"sort"

	"github.com/braedonsaunders/ether/internal/core"
)

func mergeSkippedTitles(row core.HomeRow, observed []core.SkippedRowTitle) []core.SkippedRowTitle {
	if len(row.SkippedTitles) == 0 && len(observed) == 0 {
		return nil
	}
	seen := make(map[core.RatingKey]bool, len(row.Items))
	if !row.Hidden {
		for _, item := range row.Items {
			seen[item.Key] = true
		}
	}
	var skipped []core.SkippedRowTitle
	for _, group := range [][]core.SkippedRowTitle{row.SkippedTitles, observed} {
		for _, item := range group {
			if !seen[item.RatingKey] {
				seen[item.RatingKey] = true
				skipped = append(skipped, item)
			}
		}
	}
	return skipped
}

func (a *assembly) observeHomeOverlap(row *candRow, items []candItem) {
	if a.observe == nil {
		return
	}
	hub := a.hubID(row)
	for _, item := range items {
		a.observe(hub, item.t, "home_overlap", "")
	}
}

func (a *assembly) observeDraftSkips(kept, duplicates []*rankedRow, picked map[*rankedRow][]candItem, positions map[*rankedRow]int) {
	shown := make(map[core.RatingKey]string)
	if positions != nil {
		kept = slices.Clone(kept)
		sort.SliceStable(kept, func(i, j int) bool { return positions[kept[i]] < positions[kept[j]] })
	}
	for _, row := range kept {
		if positions != nil && positions[row] == 0 {
			continue
		}
		if !row.d.repeats {
			for _, item := range row.items {
				if earlier := shown[item.t.Key]; earlier != "" {
					a.observe(row.hubID, item.t, "earlier_row", earlier)
				}
			}
		}
		for _, item := range picked[row] {
			if shown[item.t.Key] == "" {
				shown[item.t.Key] = row.hubID
			}
		}
	}
	for _, row := range duplicates {
		for _, item := range row.items {
			if earlier := shown[item.t.Key]; earlier != "" {
				a.observe(row.hubID, item.t, "earlier_row", earlier)
			}
		}
	}
}
