package resolver

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("resolver", 15, `SELECT 1;`)
	store.RegisterApply("resolver", 15, reconsiderRangedPackRejections)
}

func reconsiderRangedPackRejections(ctx context.Context, tx *sql.Tx) error {
	// Legacy rejections share a table with owner blocks and carry no reason.
	// Retry only episode rejections whose release name could have inflated
	// the expected runtime, preserving explicit blocks.
	rows, err := tx.QueryContext(ctx, `
SELECT r.rating_key, r.release_id, r.release_json
FROM resolver_rejected r
WHERE NOT EXISTS (SELECT 1 FROM resolver_bad b WHERE b.release_id=r.release_id AND b.manual=1)`)
	if err != nil {
		return err
	}
	defer rows.Close()

	retry := make(map[core.RatingKey][]string)
	for rows.Next() {
		var key core.RatingKey
		var id, payload string
		if err := rows.Scan(&key, &id, &payload); err != nil {
			return err
		}
		if key.Kind() != core.KindEpisode {
			continue
		}
		var release core.Release
		if json.Unmarshal([]byte(payload), &release) == nil && len(releaseparse.Parse(release.Name).Episodes) > 1 {
			retry[key] = append(retry[key], id)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for key, ids := range retry {
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `DELETE FROM resolver_rejected WHERE rating_key=? AND release_id=?`, key, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM resolver_availability WHERE rating_key=? AND available=0`, key); err != nil {
			return err
		}
	}
	return nil
}
