package catalog

import (
	"context"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// ArtworkProviderKeys returns all stored movie or show matches for a page of
// provider IDs. The caller can refuse ambiguous matches without refreshing.
func (c *Catalog) ArtworkProviderKeys(ctx context.Context, provider string, kind core.MediaType, ids []int64) (map[int64][]core.RatingKey, error) {
	out := make(map[int64][]core.RatingKey)
	if len(ids) == 0 {
		return out, nil
	}
	column := "tmdb_id"
	if provider == "tvdb" {
		column = "tvdb"
	}
	source, arg := store.IntegerKeyRows(store.DialectOf(c.db), ids)
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), `SELECT t.`+column+`,t.key FROM catalog_titles t
		WHERE t.type=? AND t.adult=0 AND t.`+column+` IN (`+source+`) ORDER BY t.key`, string(kind), arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var key core.RatingKey
		if err := rows.Scan(&id, &key); err != nil {
			return nil, err
		}
		// Two results already prove ambiguity.
		if len(out[id]) < 2 {
			out[id] = append(out[id], key)
		}
	}
	return out, rows.Err()
}

type ArtworkAiredCoordinate struct {
	Show    core.RatingKey
	Season  int
	Episode int
}

type ArtworkAiredMatch struct {
	Key  core.RatingKey
	TMDB int64
}

// ArtworkAiredKeys reads catalogue coordinates before episode presentation
// applies a viewer's alternate order. A zero episode requests the season.
func (c *Catalog) ArtworkAiredKeys(ctx context.Context, requested []ArtworkAiredCoordinate) (map[ArtworkAiredCoordinate][]ArtworkAiredMatch, error) {
	out := make(map[ArtworkAiredCoordinate][]ArtworkAiredMatch)
	if len(requested) == 0 {
		return out, nil
	}
	args := make([][3]int64, len(requested))
	for i, pos := range requested {
		args[i] = [3]int64{int64(pos.Show), int64(pos.Season), int64(pos.Episode)}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	source := `SELECT CAST(json_extract(value,'$[0]') AS BIGINT),CAST(json_extract(value,'$[1]') AS INTEGER),CAST(json_extract(value,'$[2]') AS INTEGER) FROM json_each(?)`
	if store.DialectOf(c.db) == store.Postgres {
		source = `SELECT CAST(value->>0 AS BIGINT),CAST(value->>1 AS INTEGER),CAST(value->>2 AS INTEGER) FROM json_array_elements(CAST(? AS JSON))`
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), `WITH wanted(show_key,season,episode) AS (`+source+`)
		SELECT w.show_key,w.season,w.episode,t.key,t.tmdb_id FROM wanted w
		JOIN catalog_titles t ON t.show_key=w.show_key AND t.season=w.season AND t.adult=0
			AND (w.episode=0 AND t.type='season' OR w.episode>0 AND t.type='episode' AND t.episode=w.episode)`, string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pos ArtworkAiredCoordinate
		var match ArtworkAiredMatch
		if err := rows.Scan(&pos.Show, &pos.Season, &pos.Episode, &match.Key, &match.TMDB); err != nil {
			return nil, err
		}
		out[pos] = append(out[pos], match)
	}
	return out, rows.Err()
}
