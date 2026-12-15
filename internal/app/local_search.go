package app

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// localTMDBSearch is the real identify.Searcher over Ether's TMDB
// client, plus the season/episode checker that breaks same-name show ties.
type localTMDBSearch struct {
	client *tmdb.Client
}

type localSearchScopeKey struct{}

type localSearchScope struct {
	layout   localEpisodeLookup
	enriched map[enrichKey]enrichment
	seasons  map[seasonKey]*tmdb.SeasonDetails
}

func beginLocalSearchScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, localSearchScopeKey{}, &localSearchScope{
		enriched: make(map[enrichKey]enrichment),
		seasons:  make(map[seasonKey]*tmdb.SeasonDetails),
	})
}

type enrichKey struct {
	tmdb int64
	tv   bool
}

type seasonKey struct {
	tmdb   int64
	season int
}

type enrichment struct {
	altTitles []string
	imdb      string
	tvdb      int64
}

const (
	localSearchCacheMax = 4096
	localSearchEnrich   = 5  // candidates per query worth a details read
	localSearchCap      = 10 // candidates handed to the scorer
)

func newLocalTMDBSearch(client *tmdb.Client) *localTMDBSearch {
	return &localTMDBSearch{client: client}
}

func (s *localTMDBSearch) available() bool { return s != nil && s.client != nil && s.client.HasKey() }

// Search implements identify.Searcher. A year-filtered search runs
// first; when it finds little, an unfiltered one joins in, because a
// folder year can sit a festival or a regional release away from
// TMDB's primary year.
func (s *localTMDBSearch) Search(ctx context.Context, query string, year int, kind string) ([]identify.Candidate, error) {
	if !s.available() || strings.TrimSpace(query) == "" {
		return nil, nil
	}
	var out []identify.Candidate
	seen := map[int64]bool{}
	score := func(c identify.Candidate) float64 { return identify.TitleScore(query, year, kind, c) }
	years := []int{year}
	if year > 0 {
		years = append(years, 0)
	}
	for _, y := range years {
		cands, err := s.searchYear(ctx, query, y, kind)
		if err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			continue
		}
		credible := false
		for i, c := range cands {
			if c.IDs.TMDB <= 0 || seen[c.IDs.TMDB] {
				continue
			}
			seen[c.IDs.TMDB] = true
			if i < localSearchEnrich {
				s.enrich(ctx, &c)
			}
			out = append(out, c)
			credible = credible || (c.Year == year && score(c) >= identify.ConfidenceBar)
		}
		if credible {
			break
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return score(out[i]) > score(out[j]) })
	if len(out) > localSearchCap {
		out = out[:localSearchCap]
	}
	return out, nil
}

func (s *localTMDBSearch) searchYear(ctx context.Context, query string, year int, kind string) ([]identify.Candidate, error) {
	switch kind {
	case "tv":
		page, err := s.client.SearchTVByYear(ctx, query, 1, year)
		if err != nil {
			return nil, err
		}
		out := make([]identify.Candidate, 0, len(page.Results))
		for _, show := range page.Results {
			out = append(out, identify.Candidate{
				IDs: identify.IDs{TMDB: show.ID}, Title: show.Name,
				OriginalTitle: show.OriginalName, Year: tmdbYear(show.FirstAirDate), Kind: "tv",
			})
		}
		return out, nil
	default:
		page, err := s.client.SearchMoviesByYear(ctx, query, 1, year)
		if err != nil {
			return nil, err
		}
		out := make([]identify.Candidate, 0, len(page.Results))
		for _, movie := range page.Results {
			out = append(out, identify.Candidate{
				IDs: identify.IDs{TMDB: movie.ID}, Title: movie.Title,
				OriginalTitle: movie.OriginalTitle, Year: tmdbYear(movie.ReleaseDate), Kind: "movie",
			})
		}
		return out, nil
	}
}

func tmdbYear(date string) int {
	if len(date) < 4 {
		return 0
	}
	year, err := strconv.Atoi(date[:4])
	if err != nil {
		return 0
	}
	return year
}

// enrich adds alternative titles and the other databases' ids from a
// details read. Foreign and working titles are how several hundred
// real-library files name their films, so they matter to scoring.
// Failures just leave the search result as it was.
func (s *localTMDBSearch) enrich(ctx context.Context, c *identify.Candidate) {
	key := enrichKey{tmdb: c.IDs.TMDB, tv: c.Kind == "tv"}
	scope, _ := ctx.Value(localSearchScopeKey{}).(*localSearchScope)
	var e enrichment
	var ok bool
	if scope != nil {
		e, ok = scope.enriched[key]
	}
	if !ok {
		var err error
		e, err = s.fetchEnrichment(ctx, key)
		if err == nil && scope != nil {
			if len(scope.enriched) >= localSearchCacheMax {
				clear(scope.enriched)
			}
			scope.enriched[key] = e
		}
	}
	c.AltTitles = append(c.AltTitles, e.altTitles...)
	if c.IDs.IMDB == "" {
		c.IDs.IMDB = e.imdb
	}
	if c.IDs.TVDB == 0 {
		c.IDs.TVDB = e.tvdb
	}
}

func (s *localTMDBSearch) fetchEnrichment(ctx context.Context, key enrichKey) (enrichment, error) {
	var out enrichment
	collect := func(titles *tmdb.AltTitles, translations *tmdb.Translations) {
		seen := map[string]bool{}
		add := func(t string) {
			t = strings.TrimSpace(t)
			if t != "" && !seen[strings.ToLower(t)] {
				seen[strings.ToLower(t)] = true
				out.altTitles = append(out.altTitles, t)
			}
		}
		if titles != nil {
			for _, t := range titles.Titles {
				add(t.Title)
			}
			for _, t := range titles.Results {
				add(t.Title)
			}
		}
		if translations != nil {
			for _, t := range translations.Translations {
				add(t.Data.Title)
				add(t.Data.Name)
			}
		}
		if len(out.altTitles) > 24 {
			out.altTitles = out.altTitles[:24]
		}
	}
	if key.tv {
		d, err := s.client.TVDetails(ctx, key.tmdb)
		if err != nil {
			return out, err
		}
		collect(d.AlternativeTitles, d.Translations)
		if d.ExternalIDs != nil {
			out.imdb, out.tvdb = d.ExternalIDs.IMDBID, d.ExternalIDs.TVDBID
		}
		return out, nil
	}
	d, err := s.client.MovieDetails(ctx, key.tmdb)
	if err != nil {
		return out, err
	}
	collect(d.AlternativeTitles, d.Translations)
	out.imdb = d.IMDBID
	if d.ExternalIDs != nil {
		if out.imdb == "" {
			out.imdb = d.ExternalIDs.IMDBID
		}
		out.tvdb = d.ExternalIDs.TVDBID
	}
	return out, nil
}

// EpisodeExists implements identify.EpisodeChecker over TMDB season
// data, cached per show and season. A 404 season is a known absence;
// any other failure is unknown and stays uncached.
func (s *localTMDBSearch) EpisodeExists(ctx context.Context, ids identify.IDs, season, episode int) (bool, bool) {
	if !s.available() || ids.TMDB <= 0 || season < 0 {
		return false, false
	}
	d, err := s.seasonDetails(ctx, ids.TMDB, season)
	if err != nil {
		return false, errors.Is(err, core.ErrNotFound)
	}
	for _, ep := range d.Episodes {
		if ep.EpisodeNumber == episode {
			return true, true
		}
	}
	return false, d.Episodes != nil
}

func (s *localTMDBSearch) seasonDetails(ctx context.Context, id int64, season int) (*tmdb.SeasonDetails, error) {
	key := seasonKey{tmdb: id, season: season}
	scope, _ := ctx.Value(localSearchScopeKey{}).(*localSearchScope)
	if scope != nil {
		if d, ok := scope.seasons[key]; ok {
			if d == nil {
				return nil, core.ErrNotFound
			}
			return d, nil
		}
	}
	d, err := s.client.SeasonDetails(ctx, id, season)
	if scope != nil && ((err == nil && d.Episodes != nil) || errors.Is(err, core.ErrNotFound)) {
		if len(scope.seasons) >= localSearchCacheMax {
			clear(scope.seasons)
		}
		if err != nil {
			d = nil
		}
		scope.seasons[key] = d
	}
	return d, err
}

// ExpectedRuntime reads the known runtime for an automatic folder match.
// The TMDB client caches the details also used by search and materialization.
func (s *localTMDBSearch) ExpectedRuntime(ctx context.Context, p localmedia.Proposal) time.Duration {
	id := p.Candidates[0].TMDB
	if !s.available() || id <= 0 {
		return 0
	}
	if p.Kind == "movie" {
		if d, err := s.client.MovieDetails(ctx, id); err == nil {
			return time.Duration(d.Runtime) * time.Minute
		}
		return 0
	}
	if p.Season < 0 || len(p.Episodes) == 0 {
		return 0
	}
	d, err := s.seasonDetails(ctx, id, p.Season)
	if err != nil {
		return 0
	}
	var total time.Duration
	for _, number := range p.Episodes {
		var runtime time.Duration
		for _, ep := range d.Episodes {
			if ep.EpisodeNumber == number && ep.Runtime != nil {
				runtime = time.Duration(*ep.Runtime) * time.Minute
				break
			}
		}
		if runtime <= 0 {
			return 0
		}
		total += runtime
	}
	return total
}
