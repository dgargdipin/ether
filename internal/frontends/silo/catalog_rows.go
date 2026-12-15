package silo

import (
	"net/http"
	"net/url"
	"slices"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
)

func unsupportedRowFilters(q url.Values, query frontend.ItemQuery) bool {
	return query.Filter.Group != nil || q.Get("person_id") != "" || q.Get("q") != "" || q.Get("name_prefix") != "" ||
		q.Has("genre") || q.Has("content_rating") || q.Get("sort") != "" || q.Get("order") != "" || q.Get("group") != ""
}

func catalogRowExact(row frontend.Row, count int) bool {
	return !row.ScanTruncated && (!row.More || row.RankedTop10 && count >= 10)
}

func rowHasTitleFilters(query frontend.ItemQuery) bool {
	return len(query.Types) != 0 || len(query.UnservedTypes) != 0 || query.Filter.YearFrom != 0 || query.Filter.YearTo != 0
}

func rowTitleMatches(title frontend.Title, query frontend.ItemQuery) bool {
	return len(query.UnservedTypes) == 0 && (!query.CatalogueOnly || !title.Key.IsPluginKey()) &&
		(len(query.Types) == 0 || slices.Contains(query.Types, title.Type)) &&
		(query.Filter.YearFrom == 0 || title.Year >= query.Filter.YearFrom) &&
		(query.Filter.YearTo == 0 || title.Year <= query.Filter.YearTo)
}

// Row providers expose prefixes of their laid-out membership. Expand an
// incomplete prefix on demand within a fixed work bound. Only emit a
// continuation when we have actually seen a matching item beyond the page.
func readCatalogRowWindow(offset, limit int, read func(int) ([]frontend.Title, bool, error), query frontend.ItemQuery) ([]frontend.Title, bool, error) {
	want := offset + limit + 1
	previous := -1
	for fetch := min(want, maxCatalogRowItems); ; fetch = min(fetch*2, maxCatalogRowItems) {
		titles, exact, err := read(fetch)
		if err != nil {
			return nil, false, err
		}
		count := len(titles)
		// Slice deletion mutates its backing array. The reader may retain it.
		if rowHasTitleFilters(query) {
			titles = slices.DeleteFunc(slices.Clone(titles), func(title frontend.Title) bool {
				return !rowTitleMatches(title, query)
			})
		}
		if exact || len(titles) >= want || fetch == maxCatalogRowItems || count == previous {
			return titles, exact, nil
		}
		previous = count
	}
}

func (i *instance) nowAvailablePage(r *http.Request, v *frontend.Viewer, query frontend.ItemQuery, offset, limit int) (frontend.Page, bool, error) {
	titles, exact, err := readCatalogRowWindow(offset, limit, func(fetch int) ([]frontend.Title, bool, error) {
		rows, err := i.nowAvailableRows(r, v, fetch)
		if err != nil {
			return nil, false, err
		}
		titles, exact := readyShelfTitles(rows)
		return titles, exact, nil
	}, query)
	if err != nil {
		return frontend.Page{}, false, err
	}
	items := paging.Slice(titles, offset, limit)
	return frontend.Page{Items: items, Total: len(titles), TotalExact: exact}, offset+len(items) < len(titles), nil
}
