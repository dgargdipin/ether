package resolver

import (
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

const dailyShowTTL = 30 * 24 * time.Hour

type dailyShowCache struct {
	mu    sync.Mutex
	shows *lru.Cache[core.RatingKey, time.Time]
}

func (c *dailyShowCache) known(req core.SearchRequest, now func() time.Time) bool {
	if now == nil || !req.CanSearchByAirDate() || req.ArrTitleKey == 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.shows == nil {
		return false
	}
	expires, ok := c.shows.Get(req.ArrTitleKey)
	return ok && now().Before(expires)
}

// EpisodeDateIdentified reports whether title has a date-search hint from
// catalogue metadata or recently observed search results.
func (s *Service) EpisodeDateIdentified(title *core.Title) bool {
	if title == nil {
		return false
	}
	req := searchRequestFor(title)
	return req.CanSearchByAirDate() && (req.Daily || s.dailyShows.known(req, s.now))
}

func (c *dailyShowCache) observe(req core.SearchRequest, rows []core.Release, now func() time.Time) {
	if now == nil || !req.CanSearchByAirDate() || req.ArrTitleKey == 0 {
		return
	}
	// A dated release from another episode can establish a series naming
	// pattern. Bare episode counts alone do not establish an alternate order.
	for _, rel := range rows {
		if date, dated := releaseparse.DailyEpisodeDate(rel.Info, req); !dated ||
			(len(rel.Info.Episodes) > 0 && (len(rel.Info.Seasons) == 0 || releaseparse.DailyEpisodeDateMatches(date, req.Released))) ||
			!numberingTitleMatches(rel, req) ||
			!releaseparse.SeriesYearMatches(episodeSeriesYearFor(rel, nil, req), req.Year) {
			continue
		}
		c.mu.Lock()
		if c.shows == nil {
			c.shows = lru.New[core.RatingKey, time.Time](lru.Options[core.RatingKey, time.Time]{MaxEntries: 4096})
		}
		c.shows.Add(req.ArrTitleKey, now().Add(dailyShowTTL))
		c.mu.Unlock()
		return
	}
}

// withBroadcastEpisodes reads schedule evidence once per ranking pass, and
// only when the result set has a dated candidate close enough to use it.
func (s *Service) withBroadcastEpisodes(ctx context.Context, req core.SearchRequest, rels []core.Release) core.SearchRequest {
	if req.BroadcastEpisodes == nil && s.broadcastEpisodes != nil && req.ArrTitleKey != 0 && req.CanSearchByAirDate() {
		for _, rel := range rels {
			if date, dated := releaseparse.ReleaseBroadcastDate(rel, req); dated && releaseparse.DailyEpisodeDateMatches(date, req.Released) {
				req.BroadcastEpisodes = s.broadcastEpisodes(ctx, req)
				break
			}
		}
	}
	return req
}

// BroadcastReleaseMatch rechecks a dated source at playback time against
// current catalogue facts and the same numbering policy used by ranking.
func (s *Service) BroadcastReleaseMatch(ctx context.Context, title *core.Title, rel core.Release) (time.Time, string) {
	req := searchRequestFor(title)
	if _, dated := releaseparse.ReleaseBroadcastDate(rel, req); !dated {
		return time.Time{}, ""
	}
	req.Daily = req.Daily || s.dailyShows.known(req, s.now)
	req = s.numberedRequest(ctx, req, true)
	req = s.withBroadcastEpisodes(ctx, req, []core.Release{rel})
	return releaseparse.BroadcastMatch(rel, req)
}
