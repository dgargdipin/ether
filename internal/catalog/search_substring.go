package catalog

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// appendSubstringKeys retains library search's literal matching for names
// written without spaces. The gram finds matching words even when a query
// starts in the middle of a title word. A zero limit returns the complete
// key set for callers that apply library eligibility and paging in SQL.
func (ix *titleIndex) appendSubstringKeys(q searchQuery, movie, show bool, keys []core.RatingKey, scores map[core.RatingKey]float64, visible func(uint32) bool, limit int) []core.RatingKey {
	if limit > 0 && len(keys) >= limit || len(q.words) != 1 || len(q.runes) == 0 || !slices.ContainsFunc(q.runes, isUnspacedSearchRune) {
		return keys
	}
	var gram uint64
	switch len(q.runes) {
	case 1:
		gram = shortSubstringGram(q.runes[0], 0)
	case 2:
		gram = shortSubstringGram(q.runes[0], q.runes[1])
	default:
		gram = uint64(q.runes[0])<<42 | uint64(q.runes[1])<<21 | uint64(q.runes[2])
	}
	words, ok := ix.lx.gram(gram)
	if !ok {
		return keys
	}
	var postings searchPostingGroup
	var previous uint32
	if limit > 0 {
		words = words[:min(len(words), searchPrefixWords)]
	}
	for i, word := range words {
		if i > 0 && word == previous {
			continue
		}
		previous = word
		if strings.Contains(ix.lx.key(int(word)), q.join) {
			postings = append(postings, ix.wordPosting(int(word)))
		}
	}
	matches := make(map[uint32]struct{})
	if limit > 0 {
		collectSearchPostings([]searchPostingGroup{postings}, matches)
	} else {
		for _, posting := range postings {
			for _, title := range posting {
				matches[title] = struct{}{}
			}
		}
	}
	for title := range matches {
		if !visible(title) {
			continue
		}
		if ix.kinds[title] == titleKindMovie && !movie || ix.kinds[title] == titleKindShow && !show {
			continue
		}
		key := core.RatingKey(ix.keys[title])
		if _, seen := scores[key]; !seen {
			keys = append(keys, key)
			scores[key] = 0.50 + popularityPrior(float64(ix.pops[title]), int(ix.votes[title]))
			if limit > 0 && len(keys) == limit {
				break
			}
		}
	}
	return keys
}
