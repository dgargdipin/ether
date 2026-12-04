package resolver

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// A series year in a release name disambiguates shows that share a title
// (a reboot, a remake, a namesake); it is not proof of identity on its own.
// Indexers often list a show under the wrong year. A release whose year
// differs from the show's is rejected only when that year names a different
// show with the same title. Otherwise the year is the indexer's mistake: the
// release is accepted and ranks after correctly-labelled releases of the
// same resolution. This mirrors how Sonarr treats a year in a release title.

// seriesYearTTL bounds how long a catalogue answer is reused.
const seriesYearTTL = 24 * time.Hour

// maxSeriesYearLookups bounds catalogue lookups for one ranking pass.
const maxSeriesYearLookups = 4

type seriesYearVerdict struct {
	conflict bool
	at       time.Time
}

type seriesYears struct {
	mu   sync.Mutex
	seen map[string]seriesYearVerdict
}

func seriesYearKey(show core.RatingKey, year int) string {
	return strconv.FormatInt(int64(show), 10) + "/" + strconv.Itoa(year)
}

// prepareSeriesYears answers, before ranking, whether each differing series
// year among the results names another show. Lookups run once per show and
// year (cached), never per release; failures stay unanswered and reject.
func (s *Service) prepareSeriesYears(ctx context.Context, t *core.Title, sreq core.SearchRequest, results []core.Release) {
	if s.seriesYearConflict == nil || t == nil || sreq.Type != core.TypeEpisode || sreq.Year == 0 || t.ShowKey == 0 || sreq.ManualQuery != "" {
		return
	}
	years := map[int]bool{}
	for _, rel := range results {
		y := releaseparse.EpisodeSeriesYear(rel.Name, rel.Info.Year)
		if !releaseparse.SeriesYearMatches(y, sreq.Year) && !longRunningEpisodeYear(rel, t, sreq, y) {
			years[y] = true
		}
	}
	now := s.now()
	lookups := 0
	for y := range years {
		key := seriesYearKey(t.ShowKey, y)
		s.years.mu.Lock()
		v, ok := s.years.seen[key]
		s.years.mu.Unlock()
		if ok && now.Sub(v.at) < seriesYearTTL {
			continue
		}
		if lookups == maxSeriesYearLookups {
			break
		}
		lookups++
		lctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		conflict, err := s.seriesYearConflict(lctx, t.ShowKey, sreq.Title, y)
		if err == nil && !conflict && sreq.EnglishTitle != "" && !releaseparse.TitlesMatch(sreq.EnglishTitle, sreq.Title) {
			conflict, err = s.seriesYearConflict(lctx, t.ShowKey, sreq.EnglishTitle, y)
		}
		cancel()
		if err != nil {
			if debuggate.Enabled(ctx, s.log) {
				s.log.Debug("series year lookup failed; keeping the year check", "show", t.ShowKey, "year", y, "outcome", logredact.ErrorKind(err))
			}
			continue
		}
		s.years.mu.Lock()
		if s.years.seen == nil {
			s.years.seen = map[string]seriesYearVerdict{}
		}
		if len(s.years.seen) > 4096 {
			for k, old := range s.years.seen {
				if now.Sub(old.at) >= seriesYearTTL {
					delete(s.years.seen, k)
				}
			}
		}
		s.years.seen[key] = seriesYearVerdict{conflict: conflict, at: now}
		s.years.mu.Unlock()
	}
}

// seriesYearAccepted reports a differing series year the catalogue showed
// names no other show. Unknown answers keep the year check.
func (s *Service) seriesYearAccepted(show core.RatingKey, year int) bool {
	s.years.mu.Lock()
	defer s.years.mu.Unlock()
	v, ok := s.years.seen[seriesYearKey(show, year)]
	return ok && !v.conflict && s.now().Sub(v.at) < seriesYearTTL
}

// longRunningEpisodeYear recognizes release labels that keep the year a
// distributor picked up a series. The exact, late numbered episode and a
// distinctive catalogue title are required before discounting that year.
func longRunningEpisodeYear(rel core.Release, t *core.Title, req core.SearchRequest, year int) bool {
	if req.Type != core.TypeEpisode || req.Year <= 0 || year <= req.Year ||
		req.Released.IsZero() || year > req.Released.Year() || req.Released.Year()-req.Year < 3 ||
		req.Season != 1 || req.Episode < 100 || rel.Info.FullSeason ||
		len(rel.Info.Seasons) != 1 || rel.Info.Seasons[0] != req.Season ||
		len(rel.Info.Episodes) != 1 || rel.Info.Episodes[0] != req.Episode ||
		releaseparse.TitleTooGeneric(rel.Info.Title) {
		return false
	}
	if _, conflict := releaseparse.CompareTitleIDs(rel.ReportedTitleIDs(), req.IDs); conflict {
		return false
	}
	if rel.Info.AirDate != "" && !releaseparse.EpisodeMatchesAirDate(rel.Info, req.Released) {
		return false
	}
	for _, title := range expectedTitlesFor(t, req) {
		if !releaseparse.TitleTooGeneric(title) && releaseparse.TitlesMatch(rel.Info.Title, title) {
			return true
		}
	}
	return false
}

// seriesYearGuessed reports an episode release accepted despite a series
// year that differs from the show's.
func seriesYearGuessed(rel core.Release, sreq core.SearchRequest) bool {
	return sreq.Type == core.TypeEpisode && !releaseparse.SeriesYearMatches(releaseparse.EpisodeSeriesYear(rel.Name, rel.Info.Year), sreq.Year)
}

// hasSeriesNamesake asks only on use and caches bounded catalogue answers.
func (s *Service) hasSeriesNamesake(ctx context.Context, t *core.Title, req core.SearchRequest) bool {
	if s.seriesNamesake == nil || t == nil {
		return false
	}
	if s.hasSeriesNamesakeTitle(ctx, t.ShowKey, req.Title, req.Year) {
		return true
	}
	if req.EnglishTitle != "" && !releaseparse.TitlesMatch(req.EnglishTitle, req.Title) {
		return s.hasSeriesNamesakeTitle(ctx, t.ShowKey, req.EnglishTitle, req.Year)
	}
	return false
}

func (s *Service) hasSeriesNamesakeTitle(ctx context.Context, showKey core.RatingKey, title string, year int) bool {
	if title == "" {
		return false
	}
	key := "namesake/" + seriesYearKey(showKey, year) + "/" + title
	now := s.now()
	s.years.mu.Lock()
	v, ok := s.years.seen[key]
	s.years.mu.Unlock()
	if ok && now.Sub(v.at) < seriesYearTTL {
		return v.conflict
	}
	if core.LocalResponse(ctx) {
		return false
	}
	lookup, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	found, err := s.seriesNamesake(lookup, showKey, title, year)
	if err != nil {
		return false
	}
	s.years.mu.Lock()
	if s.years.seen == nil {
		s.years.seen = map[string]seriesYearVerdict{}
	}
	if len(s.years.seen) >= 4096 {
		clear(s.years.seen)
	}
	s.years.seen[key] = seriesYearVerdict{conflict: found, at: now}
	s.years.mu.Unlock()
	return found
}
