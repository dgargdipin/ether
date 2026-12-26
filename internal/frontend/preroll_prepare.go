package frontend

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	prerollWait = 150 * time.Millisecond
	// Playback can keep preparing during a trailer, using its usual source
	// timeout. This outer bound also covers the adapter's selection lookup.
	prerollPreparationTimeout = 90 * time.Second
)

// PreparePreroll starts the feature while the adapter collects its clips.
// The returned check waits only for the remainder of the pre-roll budget.
// Even after that budget, the main play can join the same source flight.
func PreparePreroll(ctx context.Context, prepare func(context.Context) error) func() bool {
	deadline := time.Now().Add(prerollWait)
	result := startPrerollPreparation(context.WithoutCancel(ctx), prepare)
	return func() bool {
		select {
		case err := <-result:
			return !core.PrerollSourceFailed(err)
		default:
		}
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		select {
		case err := <-result:
			return !core.PrerollSourceFailed(err)
		case <-timer.C:
			return true
		case <-ctx.Done():
			return true
		}
	}
}

// PreparePrerollAsync starts preparation and returns an immediate status check.
func PreparePrerollAsync(ctx context.Context, prepare func(context.Context) error) func() bool {
	result := startPrerollPreparation(ctx, prepare)
	return func() bool {
		select {
		case err := <-result:
			return !core.PrerollSourceFailed(err)
		default:
			return true
		}
	}
}

func startPrerollPreparation(ctx context.Context, prepare func(context.Context) error) <-chan error {
	result := make(chan error, 1)
	go func() {
		work, cancel := context.WithTimeout(ctx, prerollPreparationTimeout)
		defer cancel()
		result <- prepare(core.WithPrerollPreparation(work))
	}()
	return result
}

func PrerollPreparation(ctx context.Context) bool {
	return core.PrerollPreparation(ctx)
}

// SameTrailerTitle matches a movie across catalogues or libraries.
func SameTrailerTitle(feature, candidate Title) bool {
	a, b := feature.IDs, candidate.IDs
	return feature.Key == candidate.Key ||
		(a.TMDB != 0 && a.TMDB == b.TMDB) ||
		(a.IMDB != "" && a.IMDB == b.IMDB) ||
		(a.TVDB != 0 && a.TVDB == b.TVDB)
}

// SelectCinemaTrailers picks ready clips from a bounded list of authorized
// movies. The callbacks load extras on demand and keep playback policy in
// the caller.
func SelectCinemaTrailers(ctx context.Context, feature Title, titles []Title, limit int,
	watched func(int, Title) bool, load func(int, Title) []Extra, ready func(RatingKey) bool,
) []Extra {
	limit = min(limit, MaxExtras)
	if limit <= 0 {
		return nil
	}
	var out []Extra
	var selected []Title
	checked := make(map[RatingKey]bool)
	clips := make(map[RatingKey]bool)
	for i, title := range titles {
		if len(out) >= limit || len(checked) >= 12 || ctx.Err() != nil {
			break
		}
		if title.Type != TypeMovie || checked[title.Key] || SameTrailerTitle(feature, title) || watched(i, title) {
			continue
		}
		if slices.ContainsFunc(selected, func(movie Title) bool { return SameTrailerTitle(movie, title) }) {
			continue
		}
		checked[title.Key] = true
		for _, clip := range load(i, title) {
			if clip.Key == 0 || clips[clip.Key] || clip.ClientOnly || clip.ParentKey == feature.Key ||
				(clip.Kind != "trailer" && clip.Kind != "teaser") || !ready(clip.Key) {
				continue
			}
			out = append(out, clip)
			selected = append(selected, title)
			clips[clip.Key] = true
			break
		}
	}
	return out
}
