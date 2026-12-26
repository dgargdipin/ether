package adapters

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/pluginitems"
)

// HydrateShelfArtwork reads a single artwork batch for the selected titles
// and their displayed ancestors. Candidate projection already resolved the
// ancestry and card shape, so there is no need to project the page again.
func (c *KindCatalog) HydrateShelfArtwork(ctx context.Context, rows []frontend.Row) error {
	var keys []core.RatingKey
	for _, row := range rows {
		for _, entry := range row.Entries {
			if entry.Title == nil {
				continue
			}
			title := entry.Title
			keys = append(keys, title.Key, title.ParentKey)
			for _, parent := range title.MediaParents {
				keys = append(keys, parent.Key)
			}
		}
	}
	items, err := c.items.ShelfArtwork(ctx, keys)
	if err != nil {
		return err
	}
	for i := range rows {
		row := &rows[i]
		visible := make(map[core.RatingKey]core.Title, len(row.Entries))
		for j := range row.Entries {
			entry := &row.Entries[j]
			if entry.Title == nil {
				continue
			}
			title := *entry.Title
			item, ok := items[title.Key]
			if !ok && (title.SelfChild || title.MediaRole == core.MediaRolePart) {
				item, ok = items[title.ParentKey]
			}
			if ok {
				pluginitems.ApplyArtwork(&title, item)
			}
			title.MediaParents = slices.Clone(title.MediaParents)
			for k := range title.MediaParents {
				parent := &title.MediaParents[k]
				if (title.SelfChild || title.MediaRole == core.MediaRolePart) && k == 0 {
					continue
				}
				if item, ok := items[parent.Key]; ok {
					var projected core.Title
					pluginitems.ApplyArtwork(&projected, item)
					parent.BackdropPath = projected.BackdropPath
				}
			}
			entry.Title = &title
			visible[title.Key] = title
		}
		for j := range row.Items {
			if title, ok := visible[row.Items[j].Key]; ok {
				row.Items[j] = title
			}
		}
	}
	return nil
}
