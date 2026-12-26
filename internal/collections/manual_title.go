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
	return AddExplicitTitles(ctx, tx, id, []core.RatingKey{key})
}

// AddExplicitTitles adds a batch to the collection's existing hand-picked source.
func AddExplicitTitles(ctx context.Context, tx *sql.Tx, id string, keys []core.RatingKey) (int64, error) {
	if len(keys) == 0 {
		return 0, core.ErrUnsupported
	}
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
	for _, key := range keys {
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
	}
	index := slices.IndexFunc(spec.Sources, func(source core.CollectionSource) bool {
		return source.Kind == "titles"
	})
	if index < 0 {
		index = len(spec.Sources)
		spec.Sources = append(spec.Sources, core.CollectionSource{Kind: "titles"})
	}
	source := &spec.Sources[index]
	seen := make(map[string]bool, len(source.Keys))
	for _, key := range source.Keys {
		seen[key] = true
	}
	addedKeys := make(map[core.RatingKey]bool, len(keys))
	before := len(source.Keys)
	for _, key := range keys {
		addedKeys[key] = true
		if name := key.String(); !seen[name] {
			source.Keys = append(source.Keys, name)
			seen[name] = true
		}
	}
	beforeExclude := len(spec.ExcludeKeys)
	if beforeExclude > 0 {
		spec.ExcludeKeys = slices.DeleteFunc(spec.ExcludeKeys, func(raw string) bool {
			key, err := core.ParseRatingKey(raw)
			return err == nil && addedKeys[key]
		})
		if len(spec.ExcludeKeys) == 0 {
			spec.ExcludeKeys = nil
		}
	}
	if len(source.Keys) == before && len(spec.ExcludeKeys) == beforeExclude {
		return collectionID, nil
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
