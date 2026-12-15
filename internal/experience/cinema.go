package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// CinemaCandidate is one movie already authorized for the viewer.
type CinemaCandidate struct {
	Title   core.Title
	Extras  []frontend.Extra
	Watched bool
}

// SelectCinemaTrailers picks up to limit trailers of other unwatched movies.
// It checks at most twelve candidates, matching cinema-trailer selection:
// the feature itself, non-movies, and watched titles are skipped, and each
// movie contributes its first playable trailer or teaser.
func SelectCinemaTrailers(feature core.RatingKey, candidates []CinemaCandidate, limit int) []frontend.Extra {
	titles := make([]core.Title, len(candidates))
	for i, candidate := range candidates {
		titles[i] = candidate.Title
	}
	return frontend.SelectCinemaTrailers(context.Background(), core.Title{Key: feature}, titles, limit,
		func(i int, _ core.Title) bool { return candidates[i].Watched },
		func(i int, _ core.Title) []frontend.Extra { return candidates[i].Extras },
		func(core.RatingKey) bool { return true },
	)
}
