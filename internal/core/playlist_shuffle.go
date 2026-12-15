package core

import (
	"math/bits"
	"slices"
)

// PlaylistShufflePage maps a bounded range in the shuffled order to original
// playlist ordinals. A selected occurrence, if any, is swapped into slot zero.
func PlaylistShufflePage(total int, seed uint64, selected, offset, limit int) []int {
	if total == 0 || offset >= total || limit <= 0 {
		return nil
	}
	width := bits.Len(uint(total - 1))
	mask := uint64(1)<<width - 1
	permute := func(index int) int {
		// These operations are bijective on the enclosing power of two.
		// Cycle walking restricts that bijection to actual playlist slots.
		x := uint64(index)
		for {
			x = (x + seed) & mask
			x ^= x >> 13
			x = (x * ((seed >> 32) | 1)) & mask
			x ^= x >> 7
			x = (x * 0x9e3779b97f4a7c15) & mask
			x ^= x >> 3
			if x < uint64(total) {
				return int(x)
			}
		}
	}
	first := permute(0)
	page := make([]int, min(limit, total-offset))
	for i := range page {
		slot := offset + i
		ordinal := permute(slot)
		if selected >= 0 {
			switch {
			case slot == 0:
				ordinal = selected
			case ordinal == selected:
				ordinal = first
			}
		}
		page[i] = ordinal
	}
	return page
}

// ShufflePlaylistWindow selects a page from an already loaded playlist.
func ShufflePlaylistWindow(pl *Playlist, start RatingKey, seed uint64, limit int) (*Playlist, []int, int, error) {
	selected := -1
	if start != 0 {
		selected = slices.Index(pl.Items, start)
		if selected < 0 {
			return nil, nil, 0, ErrNotFound
		}
	}
	order := PlaylistShufflePage(len(pl.Items), seed, selected, 0, limit)
	window := *pl
	window.Items = make([]RatingKey, len(order))
	for i, index := range order {
		window.Items[i] = pl.Items[index]
	}
	return &window, order, len(pl.Items) - len(order), nil
}
