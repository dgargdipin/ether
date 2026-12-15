package plexwatch

import (
	"context"
	"database/sql"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func episodeAt(ctx context.Context, db *sql.DB, show, parent core.RatingKey, season, episode int, allocated bool) (key core.RatingKey, err error) {
	if !allocated {
		return core.EpisodeKey(show.TMDB(), season, episode), nil
	}
	err = db.QueryRowContext(ctx, `SELECT key FROM catalog_allocated_child WHERE show_key=? AND kind=? AND season=? AND episode=? AND parent_key=? ORDER BY key LIMIT 1`,
		show, core.KindEpisode, season, episode, parent).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}

type airedEpisode struct {
	key             core.RatingKey
	season, episode int
}

func (s *Servers) regularAiredEpisodes(ctx context.Context, shows []core.RatingKey) (map[core.RatingKey][]airedEpisode, error) {
	out := make(map[core.RatingKey][]airedEpisode, len(shows))
	ac, ok := s.catalog.(airedShowCatalog)
	if !ok {
		return out, nil
	}
	aired, err := ac.AiredShowEpisodes(ctx, shows)
	if err != nil {
		return nil, err
	}
	for show, keys := range aired {
		seen := make(map[core.RatingKey]bool, len(keys))
		for _, key := range keys {
			if seen[key] {
				continue
			}
			seen[key] = true
			_, _, season, episode, err := store.ChildCoordinates(ctx, s.db, key)
			if err != nil {
				return nil, err
			}
			if season > 0 && episode > 0 {
				out[show] = append(out[show], airedEpisode{key, season, episode})
			}
		}
	}
	return out, nil
}
