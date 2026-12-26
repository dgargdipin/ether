package experience

import (
	"context"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// ColdHomeRows fills a neutral Home that has no ranked shelves left after policy
// filtering. Plex does not call it. Ordering follows date added: a movie or
// episode uses its own release or air date, and a series or season uses its
// latest aired episode. The page defaults to 50 and never exceeds 100.
func ColdHomeRows(ctx context.Context, viewer *core.User, libraries []Library, visibility Visibility, limit int, excluded []core.RatingKey, browse func(context.Context, core.BrowseQuery) (core.Page, error), personalRecent func(context.Context, *core.User, core.LibraryID, int, []core.RatingKey) ([]core.Title, error)) ([]frontend.Row, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if viewer == nil || browse == nil {
		return nil, core.ErrNotAvailable
	}
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 100)
	filtered := func(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
		q.Filter.ExcludeKeys = excluded
		return browse(ctx, q)
	}
	var rows []frontend.Row
	for _, library := range libraries {
		if !SectionAllowed(viewer, library.ID) {
			continue
		}
		var items []core.Title
		var more bool
		var err error
		switch library.Type {
		case core.TypeHomeVideo:
			if personalRecent == nil {
				continue
			}
			items, err = personalRecent(ctx, viewer, core.LibraryID(library.ID), limit+1, excluded)
			more = len(items) > limit
			items = items[:min(len(items), limit)]
		case "", core.TypeMovie, core.TypeShow:
			items, more, err = RecentlyAdded(ctx, viewer, library.Type, limit, visibility, filtered)
		default:
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(items) == 0 {
			continue
		}
		row := frontend.Row{ID: "library.recent." + strconv.Itoa(library.ID), Kind: "recentlyAdded", Purpose: frontend.RowRecentlyAdded, Title: "Recently Added " + library.Name, TitleMessage: rowtext.Template("Recently Added {library}", "library", library.Name), More: more}
		for i := range items {
			item := items[i]
			row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &item})
		}
		rows = append(rows, row)
	}
	return rows, nil
}
