package catalog

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("catalog", 93, "SELECT 1;")
	store.RegisterSQLiteApply("catalog", 93, func(ctx context.Context, tx *sql.Tx) error {
		return migrateReleaseEpoch(ctx, tx, false)
	})
	store.RegisterPostgresApply("catalog", 93, func(ctx context.Context, tx *sql.Tx) error {
		return migrateReleaseEpoch(ctx, tx, true)
	})
}

// Replace the generated predicate while keeping the current index definitions,
// including indexes installed by optional catalogue migrations.
func migrateReleaseEpoch(ctx context.Context, tx *sql.Tx, postgres bool) error {
	query := `SELECT type,name,sql FROM sqlite_schema
		WHERE (type='index' AND tbl_name IN ('catalog_titles','catalog_titles_keep') AND instr(lower(sql),'release_known')>0)
			OR (type='trigger' AND (instr(lower(sql),'release_known')>0 OR name GLOB 'catalog_*_tally_*'
			OR name GLOB 'catalog_show_episodes_*')) ORDER BY rowid`
	column := "INTEGER GENERATED ALWAYS AS (CASE WHEN released_ts<>0 OR release_epoch=1 THEN 1 ELSE 0 END) VIRTUAL"
	if postgres {
		// Deparse only objects belonging to this schema. Other schemas can
		// change concurrently while their old OIDs are visible to this query.
		query = `WITH local_indexes AS MATERIALIZED (
			SELECT i.indexrelid AS oid, quote_ident(n.nspname)||'.'||quote_ident(c.relname) AS name
			FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid JOIN pg_namespace n ON n.oid=c.relnamespace
			WHERE i.indrelid='catalog_titles'::regclass
		), local_triggers AS MATERIALIZED (
			SELECT t.oid, t.tgname, quote_ident(t.tgname)||' ON '||quote_ident(n.nspname)||'.'||quote_ident(c.relname) AS name
			FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid JOIN pg_namespace n ON n.oid=c.relnamespace
			WHERE n.nspname=current_schema() AND NOT t.tgisinternal
		)
		SELECT 'index', name, pg_get_indexdef(oid) FROM local_indexes
			WHERE position('release_known' in pg_get_indexdef(oid))>0
		UNION ALL
		SELECT 'trigger', name, pg_get_triggerdef(oid) FROM local_triggers
			WHERE position('release_known' in pg_get_triggerdef(oid))>0
				OR tgname IN ('catalog_browse_tally_title_update','catalog_stats_tally_title_update')
		ORDER BY 1,2`
		column = "BIGINT GENERATED ALWAYS AS (CASE WHEN released_ts<>0 OR release_epoch=1 THEN 1 ELSE 0 END) STORED"
	}
	// Stage the columns later catalogue migrations fill from other rows
	// before release_known changes, so this rewrite fills them too.
	seeding := &pgSeeding{}
	var seedClauses []string
	if postgres {
		var err error
		if seeding, seedClauses, err = preparePGSeeds(ctx, tx, pgRewriteSeeds()); err != nil {
			return err
		}
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	type schemaObject struct{ kind, name, ddl string }
	var objects []schemaObject
	for rows.Next() {
		var object schemaObject
		if err := rows.Scan(&object.kind, &object.name, &object.ddl); err != nil {
			rows.Close()
			return err
		}
		objects = append(objects, object)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, object := range objects {
		name := object.name
		if !postgres {
			name = `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
		}
		if _, err := tx.ExecContext(ctx, "DROP "+object.kind+" "+name); err != nil {
			return err
		}
	}
	tables := []string{"catalog_titles"}
	if !postgres {
		shadow, err := schemaSQL(ctx, tx, "table", tierKeepTable)
		if err != nil {
			return err
		}
		if shadow != "" {
			tables = append(tables, tierKeepTable)
		}
	}
	for _, table := range tables {
		rewrite := " ADD COLUMN release_known " + column
		if table == "catalog_titles" && len(seedClauses) > 0 {
			rewrite += ", " + strings.Join(seedClauses, ", ")
		}
		for _, stmt := range []string{
			" ADD COLUMN release_epoch INTEGER NOT NULL DEFAULT 0",
			" DROP COLUMN release_known",
			rewrite,
		} {
			if _, err := tx.ExecContext(ctx, "ALTER TABLE "+table+stmt); err != nil {
				return err
			}
		}
	}
	if err := seeding.finish(ctx, tx); err != nil {
		return err
	}
	if len(tables) > 1 {
		cols, err := titleColumns(ctx, tx, "catalog_titles")
		if err != nil {
			return err
		}
		for _, stmt := range tierCaptureSQL(cols) {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
	}
	for _, object := range objects {
		if _, err := tx.ExecContext(ctx, epochAwareTriggerSQL(object.ddl)); err != nil {
			return err
		}
	}
	if postgres {
		for _, name := range []string{
			"catalog_rank_fn", "catalog_show_episodes_count", "catalog_browse_tally_title",
			"catalog_browse_tally_genre", "catalog_stats_tally_title", "catalog_stats_tally_home",
			"catalog_season_sort_change",
		} {
			var ddl sql.NullString
			if err := tx.QueryRowContext(ctx, `SELECT pg_get_functiondef(to_regprocedure(?))`, name+"()").Scan(&ddl); err != nil {
				return err
			}
			if ddl.Valid {
				if _, err := tx.ExecContext(ctx, epochAwareTriggerSQL(ddl.String)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Existing catalogue triggers use the stored timestamp directly. Account for
// knownness changes even when the timestamp stays zero during an update.
func epochAwareTriggerSQL(ddl string) string {
	return strings.NewReplacer(
		"OLD.released_ts <> 0", "OLD.release_known = 1",
		"NEW.released_ts <> 0", "NEW.release_known = 1",
		"old.released_ts <> 0", "old.release_known = 1",
		"new.released_ts <> 0", "new.release_known = 1",
		"OLD.released_ts<>0", "OLD.release_known=1",
		"NEW.released_ts<>0", "NEW.release_known=1",
		"old.released_ts<>0", "old.release_known=1",
		"new.released_ts<>0", "new.release_known=1",
		"t.released_ts<>0", "t.release_known=1",
		"OLD.released_ts IS NOT NEW.released_ts", "OLD.released_ts IS NOT NEW.released_ts OR OLD.release_known IS NOT NEW.release_known",
		"OLD.released_ts,OLD.adult", "OLD.released_ts,OLD.release_known,OLD.adult",
		"NEW.released_ts,NEW.adult", "NEW.released_ts,NEW.release_known,NEW.adult",
		"NULLIF(catalog_titles.released_ts,0)", "CASE WHEN catalog_titles.release_known=1 THEN catalog_titles.released_ts END",
	).Replace(ddl)
}
