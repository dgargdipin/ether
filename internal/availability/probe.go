package availability

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// acceptDigitalReleases admits movies whose known home release date has
// passed. Playable mode uses it as optional date evidence; digital mode
// applies the whole catalogue rule through acceptDigitalMovies.
func (s *Service) acceptDigitalReleases(ctx context.Context, keys []core.RatingKey, now time.Time, offsetDays int, acceptable map[core.RatingKey]bool) {
	h, ok := s.d.Catalog.(interface {
		HomeReleases(context.Context, []core.RatingKey) (map[core.RatingKey]time.Time, error)
	})
	if !ok {
		return
	}
	got, err := h.HomeReleases(ctx, keys)
	if err != nil {
		return
	}
	for k, at := range got {
		if !at.IsZero() && !catalog.HomeReleaseAdmission(at, offsetDays).After(now) {
			acceptable[k] = true
		}
	}
}

// acceptDigitalMovies applies digital mode's one release rule,
// catalog.MovieHomeReleaseAdmitted, which the catalogue gate and every SQL
// page also use: a known home date decides, and an older movie with none is
// admitted by cinema age. A found home release also counts. Dates are read
// in bulk because some summaries omit them.
func (s *Service) acceptDigitalMovies(ctx context.Context, keys []core.RatingKey, titles map[core.RatingKey]*core.Title, input discoverySnapshot, acceptable map[core.RatingKey]bool) {
	if len(keys) == 0 {
		return
	}
	s.acceptObservedHomeReleases(ctx, keys, acceptable)
	h, ok := s.d.Catalog.(interface {
		HomeReleases(context.Context, []core.RatingKey) (map[core.RatingKey]time.Time, error)
	})
	if !ok {
		return
	}
	dates, err := h.HomeReleases(ctx, keys)
	if err != nil {
		return
	}
	for _, key := range keys {
		title := titles[key]
		date, stored := dates[key]
		if !stored && title.HomeReleaseChecked {
			date = title.HomeReleased
		}
		if catalog.MovieHomeReleaseAdmitted(title, date, input.now, input.availability.HomeReleaseOffsetDays) {
			acceptable[key] = true
		}
	}
}

// WatchlistEvidence reads evidence accumulated by the release feeds and actual
// playback. Saving or syncing an item does not schedule a title search.
func (s *Service) WatchlistEvidence(ctx context.Context, title *core.Title) (ready, handled bool, err error) {
	input := s.discoverySnapshot()
	kind := hiddenMovies
	if title.Type == core.TypeEpisode {
		kind = hiddenShows
	}
	if !input.availability.Monitor || input.availability.ModeFor(kind) != config.ModePlayable || !s.hasGateTable {
		return false, false, nil
	}
	if s.visibleGateKeys(ctx, input.gatePolicy, []core.RatingKey{title.Key})[title.Key] {
		return true, true, nil
	}
	// Older releases are outside this gate. Let the watchlist try its
	// existing cached release path for them.
	return false, input.needsEvidence(*title), nil
}
