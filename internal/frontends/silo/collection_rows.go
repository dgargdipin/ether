package silo

import (
	"context"
	"net/http"
	"slices"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func (i *instance) countCollectionCards(ctx context.Context, row frontend.Row, views []frontend.View) int {
	n := 0
	for _, entry := range row.Entries {
		c := entry.Collection
		if entry.Kind != frontend.RowEntryCollection || c == nil {
			continue
		}
		view := collectionCardView(c, views)
		if view == "" {
			continue
		}
		if _, err := i.wireID(ctx, "library", view); err != nil {
			continue
		}
		n++
	}
	return n
}

func (i *instance) collectionSection(r *http.Request, v *frontend.Viewer, credential string, row frontend.Row, views []frontend.View, art map[frontend.RatingKey][]frontend.GrantedImage) map[string]any {
	var cards []any
	var heroKeys []frontend.RatingKey
	for _, entry := range row.Entries {
		c := entry.Collection
		if entry.Kind != frontend.RowEntryCollection || c == nil {
			continue
		}
		view := collectionCardView(c, views)
		if view == "" {
			continue
		}
		libraryID, err := i.wireID(r.Context(), "library", view)
		if err != nil {
			continue
		}
		card := map[string]any{
			"id": ids.RatingKeyGUID(c.Key), "source": "library", "title": c.Title,
			"library_id": libraryID, "poster_is_collage": false,
		}
		if !c.Key.IsHomeNetwork() {
			card["item_count"] = c.ChildCount
		}
		i.paintCatalogArtwork(r, art[c.Key], card)
		if row.Layout.Present.Card == "landscape" && card["backdrop_url"] != nil {
			card["poster_url"] = card["backdrop_url"]
			delete(card, "poster_thumbhash")
		}
		if card["poster_url"] == nil {
			card["poster_url"] = ""
		}
		if c.Summary != "" {
			card["overview"] = c.Summary
		}
		cards = append(cards, card)
		heroKeys = append(heroKeys, c.Key)
	}
	if len(cards) == 0 {
		return nil
	}
	if row.Layout.Present.Card == "landscape" {
		i.paintCollectionHeroes(r, v, credential, cards, heroKeys)
	}
	return map[string]any{
		"id": row.ID, "title": row.Title, "section_type": "collection_posters", "customized": false,
		"featured": false, "is_custom": false, "item_limit": len(cards), "total_count": len(cards),
		"items": []any{}, "collections": cards,
	}
}

func collectionCardView(c *frontend.Collection, views []frontend.View) string {
	if c.Key.IsHomeNetwork() {
		if view := collectionViewFor(frontend.TypeShow, views); view != "" {
			return view
		}
		if index := slices.IndexFunc(views, func(view frontend.View) bool {
			return !view.Subset && view.PluginID == "" && view.Type == ""
		}); index >= 0 {
			return views[index].ID
		}
		return ""
	}
	return collectionViewFor(c.Type, views)
}

func collectionViewFor(typ frontend.MediaType, views []frontend.View) string {
	for _, view := range views {
		if !view.Subset && view.PluginID == "" && (view.Type == typ || typ == "" && (view.Type == "movie" || view.Type == "show")) {
			return view.ID
		}
	}
	return ""
}

// collectionPreviewTitles is how many leading titles a card may take its
// preview from: the first one the viewer may open that has a backdrop.
const collectionPreviewTitles = 6

// paintCollectionHeroes gives each card of a row of logos the backdrop of a
// title it holds, so the hero shows the service's films rather than its logo.
// A collection with no eligible title keeps its own artwork.
func (i *instance) paintCollectionHeroes(r *http.Request, v *frontend.Viewer, credential string, cards []any, keys []frontend.RatingKey) {
	reader, ok := i.host.Experience.(frontend.CollectionPreviews)
	if !ok || len(cards) != len(keys) {
		return
	}
	picks, err := reader.CollectionPreviewTitles(r.Context(), v, keys, collectionPreviewTitles)
	if err != nil {
		i.logSectionError("collection-previews", frontend.PlacementHome, "", "", err)
		return
	}
	var all []frontend.Title
	seen := map[frontend.RatingKey]bool{}
	for _, key := range keys {
		for _, t := range picks[key] {
			if !seen[t.Key] {
				seen[t.Key] = true
				all = append(all, t)
			}
		}
	}
	if len(all) == 0 {
		return
	}
	art := i.sectionArtwork(r, v, credential, all)
	for n, card := range cards {
		m, ok := card.(map[string]any)
		if !ok {
			continue
		}
		for _, t := range picks[keys[n]] {
			hero := map[string]any{}
			i.paintCatalogArtwork(r, art[t.Key], hero)
			if u, ok := hero["backdrop_url"].(string); ok && u != "" {
				m["backdrop_url"] = u
				if th, ok := hero["backdrop_thumbhash"]; ok {
					m["backdrop_thumbhash"] = th
				} else {
					delete(m, "backdrop_thumbhash")
				}
				break
			}
		}
	}
}
