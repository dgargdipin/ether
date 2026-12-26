package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("collections_title_match", "collections")
	store.Register("collections_title_match", 1, `
CREATE INDEX IF NOT EXISTS collections_members_title_match ON collections_members(key);
`)
	// PostgreSQL: collections_members_title_match is the same index as collections_members_title; every write
	// to the table kept both. PostgreSQL takes no index hints, so it goes,
	// concurrently and after the server listens on a populated database.
	store.RegisterPostgresIndexDrop("collections_title_match", 2, "collections_members_title_match")
}

// RekeyTitle moves explicit title sources and materialized members. The returned
// collection IDs can be invalidated after the caller commits.
func RekeyTitle(ctx context.Context, tx *sql.Tx, dialect store.Dialect, from, to core.RatingKey, ranges []core.TitleKeyRange) ([]int64, error) {
	if err := lockCollectionSpecWrites(ctx, tx, dialect); err != nil {
		return nil, err
	}
	const direct = `SELECT spec_id FROM collections_members WHERE key=?
		UNION SELECT spec_id FROM collections_title_refs WHERE title_key=?`
	query := `SELECT id,spec_json,TRUE FROM collections_specs WHERE id IN (` + direct + `) ORDER BY id`
	args := []any{int64(from), from.String()}
	// Lock the whole set before the first UPDATE takes the release projection
	// lock, including specs touched only by the member-key range updates.
	if dialect == store.Postgres {
		rangeJSON, err := json.Marshal(ranges)
		if err != nil {
			return nil, err
		}
		if len(ranges) == 0 {
			rangeJSON = []byte("[]")
		}
		query = `WITH direct AS (` + direct + `), affected AS (
			SELECT spec_id FROM direct
			UNION SELECT m.spec_id
			FROM jsonb_to_recordset(CAST(? AS jsonb)) AS r("First" BIGINT,"Last" BIGINT)
			JOIN collections_members m ON m.key BETWEEN r."First" AND r."Last"
		)
		SELECT s.id,s.spec_json,s.id IN (SELECT spec_id FROM direct)
		FROM collections_specs s WHERE s.id IN (SELECT spec_id FROM affected)
		ORDER BY s.id FOR UPDATE OF s`
		args = append(args, string(rangeJSON))
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type specRow struct {
		id  int64
		raw string
	}
	var affected []specRow
	for rows.Next() {
		var row specRow
		var rewriteSpec bool
		if err := rows.Scan(&row.id, &row.raw, &rewriteSpec); err != nil {
			return nil, err
		}
		if rewriteSpec {
			affected = append(affected, row)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	ids := make([]int64, 0, len(affected))
	for _, row := range affected {
		var spec core.CollectionSpec
		if err := json.Unmarshal([]byte(row.raw), &spec); err != nil {
			return nil, err
		}
		raw := row.raw
		dirty := false
		for i := range spec.Sources {
			source := &spec.Sources[i]
			if source.Kind != "titles" || !slices.Contains(source.Keys, from.String()) {
				continue
			}
			for j, key := range source.Keys {
				if key == from.String() {
					source.Keys[j] = to.String()
				}
			}
			var seen bool
			source.Keys = slices.DeleteFunc(source.Keys, func(key string) bool {
				if key != to.String() {
					return false
				}
				duplicate := seen
				seen = true
				return duplicate
			})
			dirty = true
		}
		if slices.Contains(spec.ExcludeKeys, from.String()) {
			for j, key := range spec.ExcludeKeys {
				if key == from.String() {
					spec.ExcludeKeys[j] = to.String()
				}
			}
			var seen bool
			spec.ExcludeKeys = slices.DeleteFunc(spec.ExcludeKeys, func(key string) bool {
				if key != to.String() {
					return false
				}
				duplicate := seen
				seen = true
				return duplicate
			})
			dirty = true
		}
		if dirty {
			encoded, err := json.Marshal(spec)
			if err != nil {
				return nil, err
			}
			raw = string(encoded)
		}
		res, err := tx.ExecContext(ctx, `UPDATE collections_specs SET `+specDocumentColumns+`,build_hash='',changed_at=?
			WHERE id=? AND spec_json=?`, append(specDocumentArgs(raw), time.Now().Unix(), row.id, row.raw)...)
		if err != nil {
			return nil, err
		}
		if updated, err := res.RowsAffected(); err != nil || updated != 1 {
			return nil, core.ErrNotAvailable
		}
		// Preserve the chosen entry's position unless the destination was
		// already in the collection.
		if _, err := tx.ExecContext(ctx, `DELETE FROM collections_members WHERE spec_id=? AND key=?
			AND EXISTS (SELECT 1 FROM collections_members WHERE spec_id=? AND key=?)`, row.id, int64(from), row.id, int64(to)); err != nil {
			return nil, err
		}
		ids = append(ids, row.id)
	}
	for _, r := range ranges {
		if _, err := tx.ExecContext(ctx, `UPDATE collections_members SET key=key+? WHERE key BETWEEN ? AND ?`, r.Delta, r.First, r.Last); err != nil {
			return nil, err
		}
	}
	return ids, nil
}
