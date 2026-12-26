package experience

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// SameDayUnavailable preserves the release-evidence check used for next-up.
func SameDayUnavailable(ctx context.Context, title *core.Title, now time.Time, filter func(context.Context, []core.Title) []core.Title, source core.AvailabilitySource) bool {
	if title == nil || title.Type != core.TypeEpisode || title.Released.IsZero() {
		return false
	}
	if filter != nil {
		return len(filter(ctx, []core.Title{*title})) == 0
	}
	if age := now.Sub(title.Released); age < 0 || age >= 24*time.Hour {
		return false
	}
	if source != nil {
		known, available := source.Available(ctx, title.Key)
		return known && !available
	}
	return false
}

// BatchSameDayUnavailable applies the same evidence rule to a candidate set.
// Titles absent from the set can still be checked during a successor walk.
func BatchSameDayUnavailable(ctx context.Context, titles []core.Title, filter func(context.Context, []core.Title) []core.Title, fallback func(*core.Title) bool) func(*core.Title) bool {
	if filter == nil {
		return fallback
	}
	var candidates []core.Title
	known := make(map[core.RatingKey]bool, len(titles))
	for _, title := range titles {
		if title.Type == core.TypeEpisode && !title.Released.IsZero() && !known[title.Key] {
			known[title.Key] = true
			candidates = append(candidates, title)
		}
	}
	available := make(map[core.RatingKey]bool, len(candidates))
	if len(candidates) > 0 {
		for _, title := range filter(ctx, candidates) {
			available[title.Key] = true
		}
	}
	return func(title *core.Title) bool {
		if title == nil || title.Type != core.TypeEpisode || title.Released.IsZero() {
			return false
		}
		if known[title.Key] {
			return !available[title.Key]
		}
		return fallback(title)
	}
}
