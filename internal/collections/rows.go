package collections

import (
	"context"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// rowItems is how many titles a collection row carries per media type.
const rowItems = 24

// rowPageKeys caps keys for a Home or section shelf. Mixed collections keep up
// to rowItems movies and up to rowItems shows so neither section's shelf is
// starved when the other media type clusters near the front of the list.
func rowPageKeys(keys []core.RatingKey, mediaType string) ([]core.RatingKey, bool) {
	if mediaType != MediaMixed {
		if len(keys) <= rowItems {
			return keys, false
		}
		return keys[:rowItems], true
	}
	var movies, shows, other int
	var dropped bool
	out := make([]core.RatingKey, 0, min(len(keys), rowItems*3))
	for _, k := range keys {
		switch k.Kind() {
		case core.KindMovie:
			if movies >= rowItems {
				dropped = true
				continue
			}
			movies++
		case core.KindShow:
			if shows >= rowItems {
				dropped = true
				continue
			}
			shows++
		default:
			if other >= rowItems {
				dropped = true
				continue
			}
			other++
		}
		out = append(out, k)
	}
	return out, dropped
}

// homeIndexWait bounds how long a page waits for the catalogue index's
// first build before it serves a live row from its last build.
const homeIndexWait = 300 * time.Millisecond

// homeRowWait bounds how long a single collection row may block a page's
// row assembly before its build finishes in the background.
const homeRowWait = 500 * time.Millisecond

// LayoutRow serves a collection or plugin list a Recommendations page
// places as a row: a collection by public id, or a plugin list by
// core.PluginListRowID, read directly with no collection behind it.
// Private ownership and viewer content limits apply; the page row supplies
// placement and schedule.
func (s *Service) LayoutRow(ctx context.Context, user *core.User, hc core.HubContext, id string) (*core.CollectionRow, error) {
	if strings.HasPrefix(strings.TrimSpace(id), "plugin:") {
		return s.pluginListRow(ctx, user, id)
	}
	row, err := s.rowByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if !visible(row, user) {
		return nil, core.ErrNotFound
	}
	rctx, rcancel := context.WithTimeout(ctx, homeRowWait)
	// A live row is evaluated on request, but a page does not wait out the
	// catalogue index's first build (it reads the whole catalogue): past
	// homeIndexWait it serves the row's last build until the index is ready.
	live := true
	if row.spec.Refresh == RefreshLive {
		live = s.idx.readyWithin(ctx, homeIndexWait) != nil
	}
	keys, err := s.serve(rctx, row, user, live)
	rcancel()
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, nil
	}
	items, scoped, more, err := layoutRowTitles(ctx, keys, row.spec.MediaType, func(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
		return s.memberTitles(ctx, keys, false)
	})
	if err != nil {
		return nil, err
	}
	hub := core.Hub{ID: "collection." + row.publicID(), Title: row.spec.Name, Style: "shelf", PreviewOnFocus: row.spec.PreviewOnFocus, RankedTop10: row.spec.RankedTop10, Promoted: true, Items: items, More: more, Key: row.key(), Context: "hub.home.collection"}
	switch row.spec.MediaType {
	case MediaMovie:
		hub.Type = core.TypeMovie
	case MediaShow:
		hub.Type = core.TypeShow
	default:
		if isPluginMediaType(row.spec.MediaType) {
			hub.Type = core.MediaType(row.spec.MediaType)
		}
	}
	return &core.CollectionRow{Hub: hub, CollectionID: row.publicID(), Scoped: scoped}, nil
}

// layoutRowTitles hydrates the union of the windows requested by the page.
func layoutRowTitles(ctx context.Context, keys []core.RatingKey, media string, load func(context.Context, []core.RatingKey) ([]core.Title, error)) ([]core.Title, *core.ScopedCollectionItems, bool, error) {
	scopes, ok := core.CollectionRowScopesFrom(ctx)
	if !ok {
		page, dropped := rowPageKeys(keys, media)
		items, err := load(ctx, page)
		return items, nil, dropped || len(keys) > len(items), err
	}
	selected, err := scopes.Select(ctx, keys, rowItems)
	if err != nil {
		return nil, nil, false, err
	}
	var page []core.RatingKey
	var more bool
	if scopes.IncludeDefault {
		page, more = rowPageKeys(keys, media)
	}
	union := make([]core.RatingKey, 0, len(page)+len(selected.Keys))
	seen := make(map[core.RatingKey]bool, cap(union))
	for _, window := range [][]core.RatingKey{page, selected.Keys} {
		for _, key := range window {
			if !seen[key] {
				seen[key] = true
				union = append(union, key)
			}
		}
	}
	titles, err := load(ctx, union)
	if err != nil {
		return nil, nil, false, err
	}
	byKey := make(map[core.RatingKey]core.Title, len(titles))
	for _, title := range titles {
		byKey[title.Key] = title
	}
	items := titlesForRowKeys(page, byKey)
	scoped := &core.ScopedCollectionItems{
		Titles:    titlesForRowKeys(selected.Keys, byKey),
		Libraries: make(map[core.LibraryID][]core.RatingKey, len(scopes.Libraries)),
	}
	for i, id := range scopes.Libraries {
		scoped.Libraries[id] = selected.Scopes[i]
	}
	return items, scoped, more || len(page) > len(items), nil
}

func titlesForRowKeys(keys []core.RatingKey, byKey map[core.RatingKey]core.Title) []core.Title {
	out := make([]core.Title, 0, len(keys))
	for _, key := range keys {
		if title, ok := byKey[key]; ok {
			out = append(out, title)
		}
	}
	return out
}
