package markers

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func (s *Service) CanWarmMarkers(title core.Title) bool {
	introDB, imdb, _, _ := s.remoteMarkerIDs(title)
	return introDB.tmdb > 0 || imdb != ""
}

func (s *Service) WarmMarkers(title core.Title, info core.MediaInfo) []<-chan struct{} {
	if info.UnmappedEpisodeTimeline || info.Estimated || info.Duration <= 0 {
		return nil
	}
	introDB, imdb, season, episode := s.remoteMarkerIDs(title)
	var done []<-chan struct{}
	if introDB.tmdb > 0 {
		done = append(done, s.warmIntroDB(title.Key, info, introDB))
	}
	if imdb != "" {
		done = append(done, s.warm(title.Key, info.Duration, SkipDBSource, func(ctx context.Context) {
			s.warmSkipDB(ctx, title.Key, info.Duration, imdb, season, episode)
		}))
	}
	return done
}

type introDBTarget struct {
	tmdb            int64
	season, episode int
}

func introDBTargetForKey(key core.RatingKey) introDBTarget {
	return introDBTarget{key.TMDB(), key.Season(), key.Episode()}
}

func (s *Service) remoteMarkerIDs(title core.Title) (introDB introDBTarget, imdb string, season, episode int) {
	if s == nil || s.o.DB == nil || (title.Key.Kind() != core.KindMovie && title.Key.Kind() != core.KindEpisode) {
		return
	}
	tmdb := title.IDs.TMDB
	imdb = title.IDs.IMDB
	if title.Key.Kind() == core.KindEpisode {
		tmdb = title.ShowIDs.TMDB
		imdb = title.ShowIDs.IMDB
		season, episode = title.Season, title.Episode
		if episode <= 0 {
			season, episode = title.Key.Season(), title.Key.Episode()
		}
		if season <= 0 || episode <= 0 {
			imdb = ""
		}
	}
	enabled, _, intro, credits := s.lookup()
	if enabled && (intro || credits) {
		introDB = introDBTargetForKey(title.Key)
		if introDB.tmdb <= 0 && (title.Key.Kind() == core.KindMovie || episode > 0) {
			introDB = introDBTarget{tmdb, season, episode}
		}
	}
	if !s.skipDBEnabled() {
		imdb = ""
		return
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(imdb, "tt"), 10, 64)
	if !strings.HasPrefix(imdb, "tt") || err != nil || n == 0 {
		imdb = ""
	}
	return
}

func (s *Service) warmSkipDB(ctx context.Context, key core.RatingKey, duration time.Duration, imdb string, season, episode int) {
	cfg := s.o.Config()
	if !cfg.SkipDB {
		return
	}
	var cached bool
	err := s.o.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM markers_plugin_cache WHERE rating_key=? AND runtime_ms=? AND source=? AND expires_at>?)`, int64(key), duration.Milliseconds(), SkipDBSource, s.o.Now().Unix()).Scan(&cached)
	if err != nil || cached {
		return
	}
	ranges, err := FetchSkipDB(ctx, "", cfg.SkipDBAPIKey, imdb, season, episode, duration)
	if err != nil || len(ranges) == 0 {
		return
	}
	if err := s.PutPlugin(ctx, key, duration, SkipDBSource, ranges); err != nil {
		s.logOnce(slog.LevelWarn, key, "skipdb-put", "skipdb marker cache write failed", "key", key, "err", err)
	}
}
