package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("collections", "personalize")
	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		store.RegisterDialect("collections", 19, dialect, "SELECT 1;")
	}
	store.RegisterSQLiteApply("collections", 19, func(ctx context.Context, tx *sql.Tx) error {
		return migrateCollectionVisibility(ctx, tx, store.SQLite)
	})
	store.RegisterPostgresApply("collections", 19, func(ctx context.Context, tx *sql.Tx) error {
		return migrateCollectionVisibility(ctx, tx, store.Postgres)
	})
	const indexes = `
DROP INDEX collections_specs_browse_mode;
DROP INDEX collections_specs_browse_display;
DROP INDEX IF EXISTS collections_specs_personal_reads;
DROP INDEX collections_card_name;
ALTER TABLE collections_specs DROP COLUMN enabled;
CREATE INDEX collections_specs_browse_mode ON collections_specs (browse_mode,browse_type);
CREATE INDEX collections_specs_browse_display ON collections_specs (builtin DESC,browse_anchor,browse_rank,id);
CREATE INDEX collections_specs_personal_reads ON collections_specs(owner_user_id,id) WHERE browse_mode<>0;
`
	store.RegisterDialect("collections", 20, store.SQLite, `DROP TRIGGER IF EXISTS viewer_policy_collections_specs_update;`+indexes+`
CREATE INDEX collections_card_name ON collections_specs
	(json_extract(spec_json, '$.name') COLLATE NOCASE, id) WHERE browse_mode<>0 AND owner_user_id=0;`)
	store.RegisterDialect("collections", 20, store.Postgres, `DROP TRIGGER IF EXISTS viewer_policy_collections_specs_update ON collections_specs;`+indexes+`
CREATE INDEX collections_card_name ON collections_specs
	(LOWER(spec_json::jsonb->>'name') COLLATE "C", id) WHERE browse_mode<>0 AND owner_user_id=0;`)
}

func migrateCollectionVisibility(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,slug,spec_json,enabled FROM collections_specs`)
	if err != nil {
		return err
	}
	type update struct {
		id  int64
		doc string
	}
	var updates []update
	hidden := map[string]bool{}
	for rows.Next() {
		var id int64
		var slug, raw string
		var enabled int
		if err := rows.Scan(&id, &slug, &raw, &enabled); err != nil {
			rows.Close()
			return err
		}
		if enabled == 0 {
			hidden[idString(id)] = true
			if slug != "" {
				hidden[slug] = true
			}
		}
		var doc map[string]json.RawMessage
		if json.Unmarshal([]byte(raw), &doc) != nil || doc == nil {
			continue // the collection reader already skips damaged documents
		}
		_, hadEnabled := doc["enabled"]
		if enabled != 0 && !hadEnabled {
			continue
		}
		delete(doc, "enabled")
		if enabled == 0 {
			doc["browseInApps"] = json.RawMessage("false")
			// Older installations still have their placements inside the spec.
			delete(doc, "targets")
		}
		b, err := json.Marshal(doc)
		if err != nil {
			rows.Close()
			return err
		}
		updates = append(updates, update{id, string(b)})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, u := range updates {
		if _, err := tx.ExecContext(ctx, `UPDATE collections_specs SET `+specDocumentColumns+` WHERE id=?`, append(specDocumentArgs(u.doc), u.id)...); err != nil {
			return err
		}
	}
	if len(hidden) == 0 {
		return nil
	}
	if exists, err := migrationTableExists(ctx, tx, dialect, "personalize_pages"); err != nil {
		return err
	} else if exists {
		if err := pruneCollectionPageRows(ctx, tx, func(src core.RowSource) bool {
			return src.Kind == core.RowSourceCollection && hidden[src.Params["collection"]]
		}); err != nil {
			return err
		}
	}
	if exists, err := migrationTableExists(ctx, tx, dialect, "personalize_meta"); err != nil || !exists {
		return err
	}
	return pruneLegacyCollectionRows(ctx, tx, hidden)
}

func migrationTableExists(ctx context.Context, tx *sql.Tx, dialect store.Dialect, table string) (bool, error) {
	query := `SELECT 1 FROM sqlite_master WHERE type='table' AND name=?`
	if dialect == store.Postgres {
		query = `SELECT 1 WHERE to_regclass(?) IS NOT NULL`
	}
	var exists int
	err := tx.QueryRowContext(ctx, query, table).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// Older upgrades still have a Home layout waiting to be imported into pages.
func pruneLegacyCollectionRows(ctx context.Context, tx *sql.Tx, ids map[string]bool) error {
	const key = "rows-pages-v1-backup"
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT v FROM personalize_meta WHERE k=?`, key).Scan(&raw); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	var layout pageDocument
	if err := json.Unmarshal([]byte(raw), &layout); err != nil {
		return nil // the legacy importer cannot place rows from an unreadable layout
	}
	prune := func(pagesJSON json.RawMessage) (json.RawMessage, error) {
		var pages []pageDocument
		if pagesJSON == nil {
			return nil, nil
		}
		if err := json.Unmarshal(pagesJSON, &pages); err != nil {
			return nil, err
		}
		for _, page := range pages {
			var rows []pageDocument
			if page["rows"] == nil {
				continue
			}
			if err := json.Unmarshal(page["rows"], &rows); err != nil {
				return nil, err
			}
			rows = slices.DeleteFunc(rows, func(row pageDocument) bool {
				var name string
				_ = json.Unmarshal(row["row"], &name)
				name = strings.TrimSpace(name)
				for _, prefix := range []string{"home.", "movie.", "tv."} {
					name = strings.TrimPrefix(name, prefix)
				}
				for _, prefix := range []string{"collection:", "collection."} {
					if id, ok := strings.CutPrefix(name, prefix); ok {
						return ids[id]
					}
				}
				return false
			})
			page["rows"], _ = json.Marshal(rows)
		}
		return json.Marshal(pages)
	}
	if pages := layout["global"]; pages != nil {
		var err error
		if layout["global"], err = prune(pages); err != nil {
			return err
		}
	}
	if rawViewers := layout["viewers"]; rawViewers != nil {
		var viewers []pageDocument
		if err := json.Unmarshal(rawViewers, &viewers); err != nil {
			return err
		}
		for _, viewer := range viewers {
			if pages := viewer["pages"]; pages != nil {
				var err error
				if viewer["pages"], err = prune(pages); err != nil {
					return err
				}
			}
		}
		layout["viewers"], _ = json.Marshal(viewers)
	}
	b, err := json.Marshal(layout)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE personalize_meta SET v=? WHERE k=?`, string(b), key)
	return err
}
