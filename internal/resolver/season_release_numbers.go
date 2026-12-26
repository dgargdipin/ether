package resolver

import (
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

type seasonReleaseKey struct {
	show   core.RatingKey
	order  core.EpisodeOrder
	season int
}

type seasonReleaseNumbers struct {
	lowest     int
	highest    int
	seasonWide bool
	expires    time.Time
}

func (n *seasonReleaseNumbers) merge(other seasonReleaseNumbers) {
	if other.highest == 0 {
		return
	}
	if n.lowest == 0 || other.lowest < n.lowest {
		n.lowest = other.lowest
	}
	n.highest = max(n.highest, other.highest)
	n.seasonWide = n.seasonWide || other.seasonWide
}

// rememberSeasonReleaseNumbers summarizes already returned search rows before
// ranking drops other episodes.
func (s *Service) rememberSeasonReleaseNumbers(req core.SearchRequest, rows []core.Release) {
	if req.Type != core.TypeEpisode || req.ArrTitleKey == 0 || req.ManualQuery != "" || req.ReleaseAliasesOnly {
		return
	}
	numbers := observedSeasonReleaseNumbers(req, rows)
	if numbers.highest == 0 {
		return
	}
	numbers.seasonWide = req.Episode == 0
	key := seasonReleaseKey{req.ArrTitleKey, req.EffectiveEpisodeOrder(), req.Season}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.seasonReleaseNumbers[key]
	if now.Before(old.expires) {
		numbers.merge(old)
		if numbers.lowest == old.lowest && numbers.highest == old.highest && numbers.seasonWide == old.seasonWide {
			return
		}
	}
	if s.seasonReleaseNumbers == nil {
		s.seasonReleaseNumbers = make(map[seasonReleaseKey]seasonReleaseNumbers)
	}
	boundMap(s.seasonReleaseNumbers, maxSearchCache, func(entry seasonReleaseNumbers) bool { return !now.Before(entry.expires) })
	numbers.expires = now.Add(s.searchTTL())
	s.seasonReleaseNumbers[key] = numbers
}

func observedSeasonReleaseNumbers(req core.SearchRequest, rows []core.Release) seasonReleaseNumbers {
	var numbers seasonReleaseNumbers
	for _, r := range rows {
		info := r.Info
		if len(info.Seasons) == 0 {
			info = releaseparse.Parse(r.Name)
		}
		if len(info.Seasons) != 1 || info.Seasons[0] != req.Season || info.FullSeason ||
			info.CourRelative || len(info.Episodes) == 0 || r.GrantedLocalFile() {
			continue
		}
		if !releaseparse.YearMatches(releaseparse.EpisodeSeriesYear(r.Name, info.Year), req.Year) {
			continue
		}
		r.Info = info
		if !numberingTitleMatches(r, req) {
			continue
		}
		lo, hi := slices.Min(info.Episodes), slices.Max(info.Episodes)
		if lo > 0 {
			numbers.merge(seasonReleaseNumbers{lowest: lo, highest: hi})
		}
	}
	return numbers
}

// HighestKnownSeasonReleaseEpisode reads only the search summary and the
// candidates already carried by this resolution.
func (s *Service) HighestKnownSeasonReleaseEpisode(t *core.Title, res *core.Resolution) int {
	req := searchRequestFor(t)
	if req.ManualQuery != "" {
		return 0
	}
	key := seasonReleaseKey{req.ArrTitleKey, req.EffectiveEpisodeOrder(), req.Season}
	s.mu.RLock()
	entry := s.seasonReleaseNumbers[key]
	s.mu.RUnlock()
	numbers := observedSeasonReleaseNumbers(req, res.Alternates)
	numbers.merge(observedSeasonReleaseNumbers(req, []core.Release{res.Release}))
	if s.now().Before(entry.expires) {
		numbers.merge(entry)
	}
	// An episode-specific search may only return the requested number,
	// regardless of how the rest of the season is released.
	if !numbers.seasonWide && numbers.lowest == numbers.highest {
		return 0
	}
	return numbers.highest
}
