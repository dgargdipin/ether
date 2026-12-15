package experience

import (
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func adjacentTitles(items []core.Title, q frontend.ItemQuery) (core.Page, error) {
	return titlePage(items, q)
}

func startingTitles(items []core.Title, q frontend.ItemQuery) (core.Page, error) {
	return titlePage(items, q)
}

// titlePage applies authorization-independent paging after filtering and order.
func titlePage(items []core.Title, q frontend.ItemQuery) (core.Page, error) {
	start, end, total, err := titlePageBounds(items, q)
	if err != nil {
		return core.Page{}, err
	}
	return core.Page{Items: items[start:end], Total: total}, nil
}

func titlePageBounds(items []core.Title, q frontend.ItemQuery) (start, end, total int, err error) {
	lo, hi := 0, len(items)
	if q.AdjacentTo != 0 || q.StartAt != 0 {
		anchor := q.StartAt
		if q.AdjacentTo != 0 {
			anchor = q.AdjacentTo
		}
		index := slices.IndexFunc(items, func(title core.Title) bool { return title.Key == anchor })
		if index < 0 {
			return 0, 0, 0, core.ErrNotFound
		}
		lo = index
		if q.AdjacentTo != 0 {
			lo, hi = max(index-1, 0), min(index+2, len(items))
		}
	}
	total = hi - lo
	start = lo + min(max(q.Offset, 0), total)
	end = hi
	if q.Limit > 0 {
		end = start + min(q.Limit, hi-start)
	}
	return start, end, total, nil
}
