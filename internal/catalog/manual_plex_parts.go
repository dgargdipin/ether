package catalog

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/partids"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const component = "catalog_manual_plex_parts"
	store.RegisterAfter(component, "catalog", "plex_release_parts")
	// Publishing every attached source is proportional to the library, so
	// it runs after the server listens, in chunks. A source not reached yet
	// has no stored Part, as before the migration.
	store.Register(component, 1, store.BackfillPending(component+"_backfill"))
	store.RegisterBackfill(component+"_backfill", component, 1, attachedPartsChunk, attachedPartsChunk)
	store.RegisterRestore(component, func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if store.RestoreSourceVersion(ctx, component) == 0 {
			return backfillAttachedParts, nil
		}
		return nil, nil
	})
}

// attachedPartsRows is the most attached sources one chunk publishes.
const attachedPartsRows = 200

func backfillAttachedParts(ctx context.Context, tx *sql.Tx) error {
	cursor := ""
	for {
		next, done, err := attachedPartsChunk(ctx, tx, cursor)
		if err != nil || done {
			return err
		}
		cursor = next
	}
}

func attachedPartsChunk(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	var after core.RatingKey
	if cursor != "" {
		parsed, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil {
			return "", false, err
		}
		after = core.RatingKey(parsed)
	}
	limit := store.ChunkRows(ctx, attachedPartsRows)
	rows, err := tx.QueryContext(ctx, `SELECT key FROM catalog_manual_sources WHERE key>? ORDER BY key LIMIT ?`, after, limit)
	if err != nil {
		return "", false, err
	}
	var keys []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return "", false, err
		}
		keys = append(keys, key)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return "", false, err
	}
	for _, key := range keys {
		if err := publishAttachedPartForKey(ctx, tx, key); err != nil {
			return "", false, err
		}
	}
	if len(keys) < limit {
		return "", true, nil
	}
	return strconv.FormatInt(int64(keys[len(keys)-1]), 10), false, nil
}

func publishAttachedPartForKey(ctx context.Context, tx *sql.Tx, key core.RatingKey) error {
	var src core.ManualTitleSource
	err := tx.QueryRowContext(ctx, `SELECT plugin,kind,ref FROM catalog_manual_sources WHERE key=?`, key).Scan(&src.Plugin, &src.Kind, &src.Ref)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return partids.Publish(ctx, tx, key, []string{partids.AttachedReleaseID(src)})
}
