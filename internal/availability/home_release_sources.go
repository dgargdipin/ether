package availability

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
)

const homeReleaseSourcesBackfill = "availability_home_release_sources_backfill"

// homeReleaseSourceRows is the most observations one backfill chunk reads.
const homeReleaseSourceRows = 500

func init() {
	const component = "availability_home_release_sources"
	store.RegisterAfter(component, "availability", "catalog_home_release_sources")
	// Reading every observation is proportional to the library, so it runs
	// after the server listens, in chunks. A movie not reached yet is judged
	// as v0.4.1 judged it, without its observed home release.
	store.Register(component, 1, store.BackfillPending(homeReleaseSourcesBackfill))
	store.RegisterBackfill(homeReleaseSourcesBackfill, component, 1,
		homeReleaseSourcesChunk(store.SQLite), homeReleaseSourcesChunk(store.Postgres))
}

// Older observations already hold their original names, even if they were
// never checked. Import them once using the same source parser as new
// results, skipping movies still awaiting their home release as the
// publication check (availability_movie_publication) does.
func homeReleaseSourcesChunk(d store.Dialect) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		var last struct {
			ID     string `json:"id"`
			Key    int64  `json:"key"`
			Source string `json:"source"`
		}
		where := ""
		var args []any
		if cursor != "" {
			if err := json.Unmarshal([]byte(cursor), &last); err != nil {
				return "", false, err
			}
			where = "WHERE (id,rating_key,source_id)>(?,?,?) "
			args = []any{last.ID, last.Key, last.Source}
		}
		limit := store.ChunkRows(ctx, homeReleaseSourceRows)
		rows, err := tx.QueryContext(ctx, `SELECT rating_key,id,source_id,name FROM availability_releases `+where+
			`ORDER BY id,rating_key,source_id LIMIT ?`, append(args, limit)...)
		if err != nil {
			return "", false, err
		}
		var keys []int64
		count := 0
		for rows.Next() {
			var name string
			if err := rows.Scan(&last.Key, &last.ID, &last.Source, &name); err != nil {
				rows.Close()
				return "", false, err
			}
			key := core.RatingKey(last.Key)
			if key.Kind() == core.KindMovie && releasepolicy.IsHomeVideoSource(releaseparse.Parse(name).Source) {
				keys = append(keys, last.Key)
			}
			count++
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return "", false, err
		}
		keys, err = withoutPendingMovies(ctx, tx, d, keys)
		if err != nil {
			return "", false, err
		}
		ratingKeys := make([]core.RatingKey, len(keys))
		for i, key := range keys {
			ratingKeys[i] = core.RatingKey(key)
		}
		if _, err := insertHomeReleaseSources(ctx, tx, ratingKeys); err != nil {
			return "", false, err
		}
		if count < limit {
			return "", true, nil
		}
		next, err := json.Marshal(last)
		return string(next), false, err
	}
}

type homeReleaseWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func insertHomeReleaseSources(ctx context.Context, db homeReleaseWriter, keys []core.RatingKey) (int64, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	args := make([]any, 0, len(keys))
	for _, key := range keys {
		args = append(args, key)
	}
	values := strings.TrimSuffix(strings.Repeat("(?),", len(keys)), ",")
	res, err := db.ExecContext(ctx, "INSERT INTO catalog_home_release_sources(key) VALUES "+values+" ON CONFLICT(key) DO NOTHING", args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Service) acceptObservedHomeReleases(ctx context.Context, keys []core.RatingKey, accepted map[core.RatingKey]bool) {
	if len(keys) == 0 {
		return
	}
	source, encoded := s.discoveryKeys(keys)
	rows, err := s.db.QueryContext(ctx, "SELECT key FROM catalog_home_release_sources WHERE key IN ("+source+")", encoded)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if rows.Scan(&key) == nil {
			accepted[key] = true
		}
	}
}
