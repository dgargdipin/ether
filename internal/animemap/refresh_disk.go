package animemap

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
)

const cacheFileName = "animemap-v1.json"

type diskSnapshot struct {
	Version int                  `json:"version"`
	Feeds   *[feedCount]diskFeed `json:"feeds,omitempty"`

	// Version 1 kept only the merged index.
	SavedAt    int64              `json:"savedAt,omitempty"`
	Shows      map[int64][]entry  `json:"shows,omitempty"`
	Movies     map[int64][]entry  `json:"movies,omitempty"`
	TVDBShows  map[int64][]entry  `json:"tvdbShows,omitempty"`
	IMDBMovies map[string][]entry `json:"imdbMovies,omitempty"`
}

type diskFeed struct {
	Source      [sha256.Size]byte `json:"source"`
	LastSuccess time.Time         `json:"lastSuccess"`
	LastAttempt time.Time         `json:"lastAttempt"`
	Failed      bool              `json:"failed,omitempty"`
	Records     []diskRecord      `json:"records,omitempty"`
}

type diskRecord struct {
	entry
	TMDBTV        []int64  `json:"tmdbTV,omitempty"`
	TMDBMovies    []int64  `json:"tmdbMovies,omitempty"`
	TVDB          []int64  `json:"tvdb,omitempty"`
	IMDB          []string `json:"imdb,omitempty"`
	HasSeason     bool     `json:"hasSeason,omitempty"`
	HasOffset     bool     `json:"hasOffset,omitempty"`
	HasTVDBSeason bool     `json:"hasTVDBSeason,omitempty"`
	HasTVDBOffset bool     `json:"hasTVDBOffset,omitempty"`
}

func (s *Service) cacheFilePath() string {
	return filepath.Join(s.opts.CacheDir, cacheFileName)
}

func (s *Service) diskLimit() int64 {
	// One bounded snapshot holds the parsed contributions from three feeds.
	return min(max(s.opts.MaxBytes, defaultMaxBytes), (math.MaxInt64-1)/feedCount) * feedCount
}

func (s *Service) loadDiskLocked() {
	if s.idx.Load() != nil || s.opts.CacheDir == "" || s.diskChecked {
		return
	}
	s.diskChecked = true
	f, err := os.Open(s.cacheFilePath())
	if err != nil {
		return
	}
	defer f.Close()
	limit := s.diskLimit()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return
	}
	var snap diskSnapshot
	if json.Unmarshal(data, &snap) != nil {
		return
	}

	switch snap.Version {
	case 1:
		idx := &index{generation: 1, shows: snap.Shows, movies: snap.Movies, tvdbShows: snap.TVDBShows, imdbMovies: snap.IMDBMovies}
		if snap.SavedAt <= 0 || !hasMappings(idx) {
			return
		}
		for i := range s.feeds {
			s.feeds[i].retryAt = time.Unix(snap.SavedAt, 0).Add(s.opts.TTL)
		}
		// Legacy snapshots cannot prove coverage of the configured feeds.
		idx.buildTitleIDs()
		s.idx.Store(idx)
		s.legacy = true
	case 2:
		configs := s.feedConfigs()
		if snap.Feeds == nil || snap.Feeds[primaryFeed].Source != sha256.Sum256([]byte(configs[primaryFeed].url)) ||
			snap.Feeds[primaryFeed].LastSuccess.IsZero() || len(snap.Feeds[primaryFeed].Records) == 0 {
			return
		}
		for i, saved := range snap.Feeds {
			if configs[i].url == "" || sha256.Sum256([]byte(configs[i].url)) != saved.Source {
				continue
			}
			state := feedState{lastSuccess: saved.LastSuccess, lastAttempt: saved.LastAttempt}
			if saved.Failed {
				state.fail(saved.LastAttempt, errors.New("previous dataset refresh failed"))
			} else if !state.lastSuccess.IsZero() {
				state.retryAt = state.lastSuccess.Add(s.opts.TTL)
			}
			for _, rec := range saved.Records {
				state.records = append(state.records, &rawRecord{
					names: rec.Names, episodes: rec.EpisodeCount, ids: rec.IDs, kind: rec.Kind,
					tmdb: providerCoordinates{
						seriesIDs: rec.TMDBTV, season: rec.Season, hasSeason: rec.HasSeason,
						offset: rec.Offset, hasOffset: rec.HasOffset,
					},
					tvdb: providerCoordinates{
						seriesIDs: rec.TVDB, season: rec.TVDBSeason, hasSeason: rec.HasTVDBSeason,
						offset: rec.TVDBOffset, hasOffset: rec.HasTVDBOffset,
					},
					tmdbMovies: rec.TMDBMovies, imdb: rec.IMDB, fribb: rec.Fribb,
				})
			}
			s.feeds[i] = state
		}
		idx := indexFromFeeds(s.feeds)
		idx.asOf = snapshotDate(configs, s.feeds)
		if hasMappings(idx) {
			idx.generation = 1
			s.idx.Store(idx)
		} else {
			s.feeds = [feedCount]feedState{}
		}
	}
}

func (s *Service) writeDiskCache(feeds [feedCount]feedState) error {
	var snapshots [feedCount]diskFeed
	configs := s.feedConfigs()
	for i, feed := range feeds {
		saved := diskFeed{
			Source: sha256.Sum256([]byte(configs[i].url)), LastSuccess: feed.lastSuccess, LastAttempt: feed.lastAttempt, Failed: feed.err != nil,
			Records: make([]diskRecord, 0, len(feed.records)),
		}
		for _, rec := range feed.records {
			saved.Records = append(saved.Records, diskRecord{
				entry: entry{
					Names: rec.names, EpisodeCount: rec.episodes, IDs: rec.ids, Kind: rec.kind,
					Season: rec.tmdb.season, Offset: rec.tmdb.offset, TVDBSeason: rec.tvdb.season, TVDBOffset: rec.tvdb.offset, Fribb: rec.fribb,
				},
				TMDBTV: rec.tmdb.seriesIDs, TMDBMovies: rec.tmdbMovies, TVDB: rec.tvdb.seriesIDs, IMDB: rec.imdb,
				HasSeason: rec.tmdb.hasSeason, HasOffset: rec.tmdb.hasOffset, HasTVDBSeason: rec.tvdb.hasSeason, HasTVDBOffset: rec.tvdb.hasOffset,
			})
		}
		snapshots[i] = saved
	}
	data, err := json.Marshal(diskSnapshot{Version: 2, Feeds: &snapshots})
	if err != nil {
		return err
	}
	if int64(len(data)) > s.diskLimit() {
		return fmt.Errorf("animemap: snapshot exceeds %d bytes", s.diskLimit())
	}
	if err := os.MkdirAll(s.opts.CacheDir, 0o755); err != nil {
		return err
	}
	return atomicfile.Write(s.cacheFilePath(), data, 0o644)
}
