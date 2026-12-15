package experience

import (
	"cmp"
	"container/heap"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// browseTimeCompare compares only the primary sort key. Each source already
// uses its own deterministic order within a timestamp.
func browseTimeCompare(a, b core.Title, q frontend.ItemQuery) int {
	var order int
	if q.Sort.IsLastViewed() {
		aTime, bTime := max(a.LastViewedSortAt, 0), max(b.LastViewedSortAt, 0)
		if (aTime == 0) != (bTime == 0) {
			return cmp.Compare(bTime, aTime)
		}
		order = cmp.Compare(aTime, bTime)
	} else {
		order = a.UpdatedAt.Compare(b.UpdatedAt)
	}
	if q.Desc {
		return -order
	}
	return order
}

type browseTimePrefix struct {
	source string
	items  []core.Title
}

type browseTimeHeap struct {
	prefixes []browseTimePrefix
	query    frontend.ItemQuery
}

func (h browseTimeHeap) Len() int { return len(h.prefixes) }
func (h browseTimeHeap) Less(i, j int) bool {
	a, b := h.prefixes[i], h.prefixes[j]
	if order := browseTimeCompare(a.items[0], b.items[0], h.query); order != 0 {
		return order < 0
	}
	// Break equal timestamps by library ID, then preserve that library’s row order.
	return a.source < b.source
}
func (h browseTimeHeap) Swap(i, j int) { h.prefixes[i], h.prefixes[j] = h.prefixes[j], h.prefixes[i] }
func (h *browseTimeHeap) Push(prefix any) {
	h.prefixes = append(h.prefixes, prefix.(browseTimePrefix))
}
func (h *browseTimeHeap) Pop() any {
	last := len(h.prefixes) - 1
	prefix := h.prefixes[last]
	h.prefixes[last] = browseTimePrefix{}
	h.prefixes = h.prefixes[:last]
	return prefix
}

func mergeBrowseTimePrefixes(prefixes []browseTimePrefix, q frontend.ItemQuery, limit int) []core.Title {
	h := browseTimeHeap{prefixes: prefixes, query: q}
	heap.Init(&h)
	out := []core.Title{}
	seen := make(map[core.RatingKey]bool)
	for len(out) < limit && h.Len() > 0 {
		prefix := &h.prefixes[0]
		item := prefix.items[0]
		if !q.IndexedOnly || !seen[item.Key] {
			out = append(out, item)
			if q.IndexedOnly {
				seen[item.Key] = true
			}
		}
		prefix.items = prefix.items[1:]
		if len(prefix.items) == 0 {
			heap.Pop(&h)
		} else {
			heap.Fix(&h, 0)
		}
	}
	return out
}

// SortBrowseTimes orders assembled titles using the same keys as the time merge.
func SortBrowseTimes(items []core.Title, q frontend.ItemQuery) {
	slices.SortStableFunc(items, func(a, b core.Title) int { return browseTimeCompare(a, b, q) })
}
