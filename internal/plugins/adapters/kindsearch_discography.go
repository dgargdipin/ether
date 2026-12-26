package adapters

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/pluginitems"
)

// storedNamedDiscography includes saved children of an exact artist match.
func (c *KindCatalog) storedNamedDiscography(ctx context.Context, rec pluginitems.KindRecord, lib core.Library, query string, items []core.KindItem) ([]core.KindItem, core.RatingKey, map[core.RatingKey]bool) {
	if rec.Decl.Browse.Expand == nil {
		return items, 0, nil
	}
	want := searchName(query)
	if want == "" {
		return items, 0, nil
	}
	var hit *core.KindItem
	for i := range items {
		if rec.Decl.Browse.Expand.ExpandsLevel(items[i].Level) && searchName(items[i].Title) == want {
			hit = &items[i]
			break
		}
	}
	if hit == nil {
		return items, 0, nil
	}
	named := *hit
	page, err := c.items.Children(ctx, named.Ref, "", 200)
	if err != nil || len(page.Items) == 0 {
		return items, 0, nil
	}
	discography := make(map[core.RatingKey]bool, len(page.Items))
	seen := make(map[core.RatingKey]bool, len(items)+len(page.Items))
	for _, it := range items {
		seen[it.Key] = true
	}
	for _, it := range page.Items {
		if it.Key == 0 {
			continue
		}
		discography[it.Key] = true
		if !seen[it.Key] {
			seen[it.Key] = true
			items = append(items, it)
		}
	}
	return items, named.Key, discography
}

func searchName(value string) string {
	return pluginitems.SearchContainerName(value)
}
