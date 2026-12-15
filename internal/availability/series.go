package availability

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

func (s *Service) hasPlaybackPin(key core.RatingKey) bool {
	pins, ok := s.d.Validator.(interface{ HasPlaybackPin(core.RatingKey) bool })
	return ok && pins.HasPlaybackPin(key)
}

// A first-day series is a navigation container, not release evidence itself.
// Use the same episode gate as its children, without fetching their metadata.
func (s *Service) filterDiscovery(ctx context.Context, items []core.Title, input discoverySnapshot) []core.Title {
	noTVFeed := input.usesReleaseDate(core.TypeEpisode)
	var shows, releases []core.Title
	allowed := map[core.RatingKey]bool{}
	var keys []core.RatingKey
	for _, t := range items {
		if !t.Adult && s.hasPlaybackPin(t.Key) && (!noTVFeed || t.Type != core.TypeShow) {
			allowed[t.Key] = true
			continue
		}
		if t.Type == core.TypeShow && input.needsEvidence(t) {
			shows = append(shows, t)
			keys = append(keys, t.Key)
		} else {
			releases = append(releases, t)
		}
	}
	for _, t := range s.filterReleaseDiscovery(ctx, releases, input) {
		allowed[t.Key] = true
	}
	if c, ok := s.d.Catalog.(interface {
		PublishedDiscoveryShows(context.Context, []core.RatingKey, core.Filter) (map[core.RatingKey]bool, error)
	}); len(shows) > 0 && ok && (noTVFeed || s.hasGateTable && core.PublishedAvailability(ctx)) {
		filter, err := s.PagingFilter(ctx, core.Filter{Type: core.TypeShow})
		if err == nil {
			visible, _ := c.PublishedDiscoveryShows(ctx, keys, filter)
			for _, show := range shows {
				allowed[show.Key] = !show.Adult && show.IsReleased(input.now) && visible[show.Key]
			}
		}
	} else if len(shows) > 0 {
		children := map[core.RatingKey][]core.Title{}
		var err error
		if c, ok := s.d.Catalog.(interface {
			CachedDiscoveryEpisodes(context.Context, []core.RatingKey) (map[core.RatingKey][]core.Title, error)
		}); ok {
			children, err = c.CachedDiscoveryEpisodes(ctx, keys)
		}
		var episodes []core.Title
		parents := map[core.RatingKey]core.RatingKey{}
		for _, show := range shows {
			if err != nil || show.Adult || !show.IsReleased(input.now) || show.Key.Kind() != core.KindShow {
				continue
			}
			eps := children[show.Key]
			settled := noTVFeed && !show.Released.After(input.now.Add(-showEvidence))
			if settled && ((!show.LastAirDate.IsZero() && !show.LastAirDate.After(input.now)) ||
				(show.LastAirDate.IsZero() && len(eps) == 0 && show.LeafCount > 0)) {
				allowed[show.Key] = true
				continue
			}
			if !noTVFeed && len(eps) == 0 && !show.Key.Allocated() && show.IDs.TMDB > 0 && show.IDs.TMDB < 100_000_000 &&
				(show.EpisodeOrder.Source == "" || show.EpisodeOrder.Source == core.MetadataTMDB && show.EpisodeOrder.Kind == core.OrderAired) {
				// Feed-first premiere evidence: this is only an S01E01 matching
				// descriptor. It creates no catalogue item or playable endpoint.
				// Once episodes are mirrored their own dates take precedence.
				eps = []core.Title{{Key: core.EpisodeKey(show.IDs.TMDB, 1, 1), Type: core.TypeEpisode,
					Season: 1, Episode: 1, Released: show.Released, Language: show.Language}}
			}
			for _, ep := range eps {
				aired := !ep.Adult && ep.IsReleased(input.now) && (!noTVFeed || !ep.Released.IsZero())
				if !ep.Adult && (!noTVFeed || aired) && s.hasPlaybackPin(ep.Key) {
					allowed[show.Key] = true
				}
				if !aired {
					continue
				}
				if settled {
					allowed[show.Key] = true
					break
				}
				ep.ShowKey, ep.ShowIDs = show.Key, show.IDs
				ep.ShowTitle, ep.ShowOriginalTitle, ep.ShowYear = show.Title, show.OriginalTitle, show.Year
				if ep.ShowEpisodeCount == 0 && show.LeafCount > 0 {
					ep.ShowEpisodeCount = show.LeafCount
				}
				if ep.Language == "" {
					ep.Language = show.Language
				}
				episodes = append(episodes, ep)
				parents[ep.Key] = show.Key
			}
		}
		if noTVFeed {
			keys := make([]core.RatingKey, 0, len(episodes))
			for _, ep := range episodes {
				keys = append(keys, ep.Key)
			}
			evidence := s.visibleGateKeys(ctx, input.gatePolicy, keys)
			for _, ep := range episodes {
				if evidence[ep.Key] || !s.hasGateTable && s.hasPlayableObservation(ctx, ep.Key) {
					allowed[parents[ep.Key]] = true
				}
			}
		} else {
			for _, ep := range s.filterReleaseDiscovery(ctx, episodes, input) {
				allowed[parents[ep.Key]] = true
			}
		}
	}
	out := make([]core.Title, 0, len(items))
	for _, t := range items {
		if allowed[t.Key] {
			out = append(out, t)
		}
	}
	return out
}
