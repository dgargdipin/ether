package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// AddExplicitTitle adds the title to the same source a collection uses for
// titles picked by hand. The normal demand build applies the collection rules.
func AddExplicitTitle(ctx context.Context, tx *sql.Tx, id string, key core.RatingKey) (int64, error) {
	var collectionID int64
	var raw string
	field, value := "slug", any(id)
	if n, err := strconv.ParseInt(id, 10, 64); err == nil {
		field, value = "id", n
	}
	err := tx.QueryRowContext(ctx, `SELECT id,spec_json FROM collections_specs WHERE `+field+`=? AND builtin=0 AND owner_user_id=0`, value).Scan(&collectionID, &raw)
	if err != nil {
		if err == sql.ErrNoRows {
			err = core.ErrNotFound
		}
		return 0, err
	}
	var spec core.CollectionSpec
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		return 0, err
	}
	if spec.WatchOrder && key.Kind() != core.KindMovie && key.Kind() != core.KindEpisode {
		return 0, core.ErrUnsupported
	}
	expected := "movie"
	if key.Kind() == core.KindShow {
		expected = "show"
	}
	allowed := spec.MediaType == expected ||
		(spec.MediaType == "mixed" && (len(spec.ContentScope) == 0 || slices.Contains(spec.ContentScope, "all") || slices.Contains(spec.ContentScope, expected)))
	if !allowed {
		return 0, core.ErrUnsupported
	}
	found := false
	for i := range spec.Sources {
		source := &spec.Sources[i]
		if source.Kind != "titles" {
			continue
		}
		if slices.Contains(source.Keys, key.String()) {
			return collectionID, nil
		}
		source.Keys = append(source.Keys, key.String())
		found = true
		break
	}
	if !found {
		spec.Sources = append(spec.Sources, core.CollectionSource{Kind: "titles", Keys: []string{key.String()}})
	}
	data, err := json.Marshal(spec)
	if err != nil {
		return 0, err
	}
	now := time.Now().Unix()
	args := append(specDocumentArgs(string(data)), now, now, collectionID, raw)
	res, err := tx.ExecContext(ctx, `UPDATE collections_specs SET `+specDocumentColumns+`,build_hash='',changed_at=?,updated_at=? WHERE id=? AND spec_json=?`, args...)
	if err != nil {
		return 0, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return 0, core.ErrNotAvailable
	}
	return collectionID, nil
}
