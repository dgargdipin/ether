package core

import "slices"

// ProviderCandidateLimit is the maximum number of keys returned by the
// catalogue's bounded provider lookup. A full result may have more matches.
const ProviderCandidateLimit = 32

type CandidateOutcome uint8

const (
	CandidatesMissing CandidateOutcome = iota
	CandidatesUnique
	CandidatesAmbiguous
	CandidatesConflict
	CandidatesTruncated
)

// IntersectProviderCandidates resolves independent provider evidence without
// changing the adapter's slices. Empty results contribute no evidence.
func IntersectProviderCandidates(sets ...[]RatingKey) (RatingKey, CandidateOutcome) {
	for _, keys := range sets {
		if len(keys) >= ProviderCandidateLimit {
			return 0, CandidatesTruncated
		}
	}
	var matches []RatingKey
	for _, keys := range sets {
		if len(keys) == 0 {
			continue
		}
		if matches == nil {
			matches = slices.Clone(keys)
			continue
		}
		matches = slices.DeleteFunc(matches, func(key RatingKey) bool { return !slices.Contains(keys, key) })
		if len(matches) == 0 {
			return 0, CandidatesConflict
		}
	}
	switch len(matches) {
	case 0:
		return 0, CandidatesMissing
	case 1:
		return matches[0], CandidatesUnique
	default:
		return 0, CandidatesAmbiguous
	}
}
