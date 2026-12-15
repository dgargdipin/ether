package snapshotcache

import (
	"slices"
	"time"
)

// Candidate describes the capacity freed by removing one cache slot.
type Candidate[K comparable] struct {
	Key         K
	Used        time.Time
	Reclaimable int64
	Active      bool
}

// PlanEviction returns the oldest eligible victims needed to cover both
// deficits. The caller accounts for any replacement credit first and applies
// the whole plan under its lock. Candidates are left unchanged.
func PlanEviction[K comparable](slotsNeeded int, bytesNeeded int64, candidates []Candidate[K]) ([]K, bool) {
	if slotsNeeded <= 0 && bytesNeeded <= 0 {
		return nil, true
	}

	eligible := make([]Candidate[K], 0, len(candidates))
	for _, candidate := range candidates {
		if !candidate.Active {
			eligible = append(eligible, candidate)
		}
	}
	slices.SortFunc(eligible, func(a, b Candidate[K]) int {
		return a.Used.Compare(b.Used)
	})

	var victims []K
	for _, candidate := range eligible {
		if slotsNeeded <= 0 && candidate.Reclaimable == 0 {
			continue
		}
		victims = append(victims, candidate.Key)
		slotsNeeded--
		bytesNeeded -= candidate.Reclaimable
		if slotsNeeded <= 0 && bytesNeeded <= 0 {
			return victims, true
		}
	}
	return nil, false
}
