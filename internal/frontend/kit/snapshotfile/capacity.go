package snapshotfile

import (
	"sort"
	"time"
)

// Victim is an entry the caller can evict immediately.
type Victim[T any] struct {
	Value    T
	Bytes    int64
	LastUsed time.Time
}

// Plan picks the oldest reclaimable entries needed to meet both targets.
// The caller owns candidates and keeps the store locked through publication.
func Plan[T any](candidates []Victim[T], slots int, bytes int64) ([]T, bool) {
	var selected []T
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].LastUsed.Before(candidates[j].LastUsed)
	})
	for _, v := range candidates {
		if slots <= 0 && bytes <= 0 {
			break
		}
		selected = append(selected, v.Value)
		slots--
		bytes -= v.Bytes
	}
	if slots > 0 || bytes > 0 {
		return nil, false
	}
	return selected, true
}
