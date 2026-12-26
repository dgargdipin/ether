package availability

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Service) hasPlaybackPin(key core.RatingKey) bool {
	pins, ok := s.d.Validator.(interface{ HasPlaybackPin(core.RatingKey) bool })
	return ok && pins.HasPlaybackPin(key)
}

// GatedEpisodes identifies aired episodes eligible for a metadata-only slot
// in an explicit episode list. Discovery still requires release evidence.
func (s *Service) GatedEpisodes(ctx context.Context, items []core.Title) []core.Title {
	now := s.now()
	var aired []core.Title
	for _, ep := range items {
		if ep.Type == core.TypeEpisode && !ep.Released.IsZero() && ep.IsReleased(now) {
			aired = append(aired, ep)
		}
	}
	available := s.FilterDiscovery(core.WithPublishedAvailability(ctx), aired)
	if len(available) == len(aired) {
		return nil
	}
	seen := make(map[core.RatingKey]bool, len(available))
	for _, ep := range available {
		seen[ep.Key] = true
	}
	var waiting []core.Title
	for _, ep := range aired {
		if !seen[ep.Key] {
			waiting = append(waiting, ep)
		}
	}
	return waiting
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
	publishedRead := core.PublishedAvailability(ctx) || frontend.CalendarArtwork(ctx)
	var published map[core.RatingKey]core.PublishedDiscoveryEvidence
	if reader, ok := s.d.Catalog.(publishedEvidenceReader); ok && s.hasGateTable && publishedRead {
		var releaseKeys []core.RatingKey
		for _, t := range releases {
			if input.needsEvidence(t) && !input.upcomingMovie(t) {
				releaseKeys = append(releaseKeys, t.Key)
			}
		}
		if len(keys)+len(releaseKeys) > 0 {
			if f, err := s.pagingFilterFor(ctx, core.Filter{Type: core.TypeShow}, input); err == nil {
				if evidence, err := s.readPublishedEvidence(ctx, reader, keys, releaseKeys, f, input); err == nil {
					published = evidence
				}
			}
		}
	}
	for _, t := range s.filterReleaseDiscovery(ctx, releases, input, published) {
		allowed[t.Key] = true
	}
	if published != nil {
		for _, show := range shows {
			allowed[show.Key] = !show.Adult && show.IsReleased(input.now) && published[show.Key].Admitted
		}
	} else if c, ok := s.d.Catalog.(interface {
		PublishedDiscoveryShows(context.Context, []core.RatingKey, core.Filter) (map[core.RatingKey]bool, error)
	}); len(shows) > 0 && ok && (noTVFeed || s.hasGateTable && publishedRead) {
		filter, err := s.pagingFilterFor(ctx, core.Filter{Type: core.TypeShow}, input)
		if err == nil {
			visible, _ := c.PublishedDiscoveryShows(ctx, keys, filter)
			for _, show := range shows {
				allowed[show.Key] = !show.Adult && show.IsReleased(input.now) && visible[show.Key]
			}
		}
	} else if len(shows) > 0 {
		if reader, ok := s.d.Catalog.(interface {
			ShowsWithSettledDiscoveryEpisode(context.Context, []core.RatingKey, time.Time) (map[core.RatingKey]bool, error)
		}); ok && !noTVFeed {
			cutoff := input.episodeGateCutoff
			if cutoff.IsZero() {
				cutoff = initialEpisodeGateCutoff(input.now)
			}
			if cutoff.After(input.now) {
				cutoff = input.now
			}
			if settled, err := reader.ShowsWithSettledDiscoveryEpisode(ctx, keys, cutoff); err == nil {
				remaining := shows[:0]
				keys = keys[:0]
				for _, show := range shows {
					if !show.Adult && show.IsReleased(input.now) && show.Key.Kind() == core.KindShow && settled[show.Key] {
						allowed[show.Key] = true
						continue
					}
					remaining = append(remaining, show)
					keys = append(keys, show.Key)
				}
				shows = remaining
			}
		}
		children := map[core.RatingKey][]core.Title{}
		var err error
		if c, ok := s.d.Catalog.(interface {
			CachedDiscoveryEpisodes(context.Context, []core.RatingKey) (map[core.RatingKey][]core.Title, error)
		}); ok && len(keys) > 0 {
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
			for _, ep := range s.filterReleaseDiscovery(ctx, episodes, input, nil) {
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
