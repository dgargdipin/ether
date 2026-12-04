package catalog

import (
	"container/heap"
	"slices"
)

const maxSearchPostingWork = 65_536

type searchPostingGroup [][]uint32

func (g searchPostingGroup) size() int {
	var n int
	for _, list := range g {
		n += len(list)
	}
	return n
}

// searchPostingHeap is the current head of each word completing the rarest
// query term. Every list and the merged output are ordered by title standing.
type searchPostingHeap [][]uint32

func (h searchPostingHeap) Len() int           { return len(h) }
func (h searchPostingHeap) Less(i, j int) bool { return h[i][0] < h[j][0] }
func (h searchPostingHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *searchPostingHeap) Push(x any)        { *h = append(*h, x.([]uint32)) }
func (h *searchPostingHeap) Pop() any {
	n := len(*h) - 1
	x := (*h)[n]
	(*h)[n] = nil
	*h = (*h)[:n]
	return x
}

func (h *searchPostingHeap) next() uint32 {
	title := (*h)[0][0]
	if len((*h)[0]) == 1 {
		heap.Pop(h)
	} else {
		(*h)[0] = (*h)[0][1:]
		heap.Fix(h, 0)
	}
	return title
}

// collectSearchPostings intersects the mandatory terms without allocating
// book-keeping for all titles. Probe the rarest group first, then check each
// candidate against the other terms' sorted posting lists.
func collectSearchPostings(groups []searchPostingGroup, into map[uint32]struct{}) {
	if len(groups) == 0 {
		return
	}
	first, least := 0, groups[0].size()
	for i, group := range groups[1:] {
		if n := group.size(); n < least {
			first, least = i+1, n
		}
	}
	if least == 0 {
		return
	}
	h := make(searchPostingHeap, 0, len(groups[first]))
	for _, list := range groups[first] {
		if len(list) > 0 {
			h = append(h, list)
		}
	}
	heap.Init(&h)
	var last uint32
	haveLast := false
	work := 0
	for len(h) > 0 && work < maxSearchPostingWork && len(into) < searchMaxCandidates {
		title := h.next()
		work++
		if haveLast && title == last {
			continue
		}
		last, haveLast = title, true
		if _, exists := into[title]; exists {
			continue
		}
		if searchPostingMatch(groups, first, title, &work) {
			into[title] = struct{}{}
		}
	}
}

func searchPostingMatch(groups []searchPostingGroup, first int, title uint32, work *int) bool {
	for i, group := range groups {
		if i == first {
			continue
		}
		found := false
		for _, list := range group {
			if *work >= maxSearchPostingWork {
				return false
			}
			*work++
			if _, ok := slices.BinarySearch(list, title); ok {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
