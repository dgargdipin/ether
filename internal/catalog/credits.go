package catalog

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("catalog", 108, `ALTER TABLE catalog_titles ADD COLUMN played_credits_scene TEXT NOT NULL DEFAULT '';`)
}

// RecordPlayedCreditsScene stores positive evidence from playback. A generic
// match must not replace a named scene from an earlier play.
func (c *Catalog) RecordPlayedCreditsScene(ctx context.Context, key core.RatingKey, scene string) error {
	switch scene {
	case "mid", "post", "both", "unknown":
	default:
		return nil
	}
	result, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET played_credits_scene=?
		WHERE key=? AND type='movie' AND played_credits_scene<>?
		AND (?<>'unknown' OR played_credits_scene='')`, scene, int64(key), scene, scene)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err == nil && count > 0 {
		c.writeGen.Add(1)
	}
	return nil
}

// CreditsPage reads credits evidence for a page without hydrating full titles.
func (c *Catalog) CreditsPage(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.CreditsEvidence, error) {
	out := make(map[core.RatingKey]core.CreditsEvidence, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	query := keyedTitleRows(c.db, "t.key, t.played_credits_scene, COALESCE(LOWER(TRIM(k.keyword)),'')",
		" LEFT JOIN catalog_keywords k ON k.key=t.key AND LOWER(TRIM(k.keyword)) IN ('duringcreditsstinger','aftercreditsstinger')",
		"t.type='movie'")
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query, ratingKeyJSON(keys))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var local, keyword string
		if err := rows.Scan(&key, &local, &keyword); err != nil {
			return nil, err
		}
		evidence := out[key]
		evidence.Played = local
		evidence.Mid = evidence.Mid || keyword == "duringcreditsstinger"
		evidence.Post = evidence.Post || keyword == "aftercreditsstinger"
		out[key] = evidence
	}
	return out, rows.Err()
}
