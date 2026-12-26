package pluginitems

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const collectionEntriesDDL = `
CREATE INDEX IF NOT EXISTS plugin_collection_source_ref ON plugin_collection_items(source_ref);
CREATE INDEX IF NOT EXISTS plugin_collection_rating_level ON plugin_collection_items(collection_id,library_id,rating_level,item_ref) WHERE live=1;
`

func applyCollectionEntries(dialect store.Dialect, ddl string) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		for _, column := range []struct{ name, decl string }{{"source_ref", "TEXT NOT NULL DEFAULT ''"}, {"part_key", "BIGINT NOT NULL DEFAULT 0"}, {"part_title", "TEXT NOT NULL DEFAULT ''"}, {"rating_level", "INTEGER NOT NULL DEFAULT 0"}} {
			if !hasColumnTx(ctx, tx, dialect, "plugin_collection_items", column.name) {
				if _, err := tx.ExecContext(ctx, "ALTER TABLE plugin_collection_items ADD COLUMN "+column.name+" "+column.decl); err != nil {
					return err
				}
			}
		}
		if dialect == store.Postgres {
			if err := analyzePostgresBackfill(ctx, tx, "plugin_items", "plugin_collection_items"); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE plugin_collection_items AS r SET source_ref=r.item_ref,
			rating_level=COALESCE((SELECT i.rating_level FROM plugin_items i WHERE i.item_ref=r.item_ref),0) WHERE r.source_ref=''`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, ddl)
		return err
	}
}

const collectionEntryTallyAdd = `
INSERT INTO plugin_collection_tallies(collection_id,library_id,level,root,total)
SELECT collection_id,library_id,level,CASE WHEN parent_ref='' THEN 1 ELSE 0 END,COUNT(*)
FROM plugin_collection_items WHERE source_ref=NEW.item_ref AND live=1
GROUP BY collection_id,library_id,level,CASE WHEN parent_ref='' THEN 1 ELSE 0 END
ON CONFLICT(collection_id,library_id,level,root) DO UPDATE SET total=plugin_collection_tallies.total+excluded.total;
`
const collectionEntryTallySubtract = `
UPDATE plugin_collection_tallies SET total=total-(
 SELECT COUNT(*) FROM plugin_collection_items r WHERE r.source_ref=OLD.item_ref AND r.live=1
 AND r.collection_id=plugin_collection_tallies.collection_id AND r.library_id=plugin_collection_tallies.library_id
 AND r.level=plugin_collection_tallies.level AND CASE WHEN r.parent_ref='' THEN 1 ELSE 0 END=plugin_collection_tallies.root
) WHERE collection_id IN (SELECT collection_id FROM plugin_collection_items WHERE source_ref=OLD.item_ref AND live=1);
`

var updateCollectionEntry = collectionEntryUpdate("")

func collectionEntryUpdate(extraAssignments string) string {
	return fmt.Sprintf(`UPDATE plugin_collection_items SET
    library_id=NEW.library_id,level=NEW.level,parent_ref=NEW.parent_ref,
    sort_title=CASE WHEN part_key=0 THEN NEW.sort_title ELSE sort_title END,
    added_at=NEW.added_at,released=NEW.released,year=NEW.year,rating=NEW.rating,
    idx=CASE WHEN part_key=0 THEN NEW.idx ELSE idx END,rating_level=NEW.rating_level,
    live=CASE WHEN part_key>0 AND part_key<%d AND NOT EXISTS(SELECT 1 FROM plugin_item_parts p WHERE p.seq=part_key-%d) THEN 0 ELSE 1 END%s
    WHERE source_ref=NEW.item_ref;`, core.PluginKeyOffset+core.PluginKeyMaxSeq, core.PluginKeyOffset, extraAssignments)
}

const deleteCollectionEntry = `UPDATE plugin_collection_items SET live=0 WHERE source_ref=OLD.item_ref;`

func sqlitePickedCollectionInsert(update string) string {
	return `
DROP TRIGGER IF EXISTS plugin_collection_item_insert;
CREATE TRIGGER plugin_collection_item_insert AFTER INSERT ON plugin_items
WHEN EXISTS(SELECT 1 FROM plugin_collection_items WHERE source_ref=NEW.item_ref)
BEGIN ` + update + collectionEntryTallyAdd + ` END;
`
}

func postgresCollectionEntrySync(update string) string {
	return `
CREATE OR REPLACE FUNCTION plugin_sync_collection_item() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='DELETE' THEN ` + collectionEntryTallySubtract + deleteCollectionEntry + `
    ELSE
        IF TG_OP='UPDATE' THEN ` + collectionEntryTallySubtract + ` END IF;
        ` + update + collectionEntryTallyAdd + `
    END IF;
    RETURN NULL;
END;
$$;
`
}

func init() {
	ddl := collectionEntriesDDL
	for _, col := range []string{"sort_title", "added_at", "released", "year", "rating", "idx"} {
		ddl += fmt.Sprintf("CREATE INDEX IF NOT EXISTS plugin_collection_rating_%s ON plugin_collection_items(collection_id,library_id,rating_level,%s,item_ref) WHERE live=1;\n", col, col)
	}
	const columns = collectionItemSortColumns + ", rating_level"
	sqliteTriggers := `
DROP TRIGGER IF EXISTS plugin_collection_item_insert;
DROP TRIGGER IF EXISTS plugin_collection_item_update;
DROP TRIGGER IF EXISTS plugin_collection_item_delete;
CREATE TRIGGER plugin_collection_item_insert AFTER INSERT ON plugin_items BEGIN ` + updateCollectionEntry + collectionEntryTallyAdd + ` END;
CREATE TRIGGER plugin_collection_item_update AFTER UPDATE OF ` + columns + ` ON plugin_items BEGIN ` + collectionEntryTallySubtract + updateCollectionEntry + collectionEntryTallyAdd + ` END;
CREATE TRIGGER plugin_collection_item_delete AFTER DELETE ON plugin_items BEGIN ` + collectionEntryTallySubtract + deleteCollectionEntry + ` END;
`
	pgTriggers := postgresCollectionEntrySync(updateCollectionEntry) + `
DROP TRIGGER IF EXISTS plugin_collection_item_sync ON plugin_items;
CREATE TRIGGER plugin_collection_item_sync AFTER INSERT OR UPDATE OF ` + columns + ` OR DELETE ON plugin_items
    FOR EACH ROW EXECUTE FUNCTION plugin_sync_collection_item();
`
	store.Register("pluginitems", 39, `SELECT 1;`)
	store.RegisterSQLiteApply("pluginitems", 39, applyCollectionEntries(store.SQLite, ddl+sqliteTriggers))
	store.RegisterPostgresApply("pluginitems", 39, applyCollectionEntries(store.Postgres, ddl+pgTriggers))
	// Most catalogue rows are not picked. An indexed probe avoids entering
	// projection and tally updates for those rows.
	const hasOldPick = `EXISTS(SELECT 1 FROM plugin_collection_items WHERE source_ref=OLD.item_ref)`
	store.Register("pluginitems", 51, "SELECT 1;")
	store.RegisterDialect("pluginitems", 51, store.SQLite, sqlitePickedCollectionInsert(updateCollectionEntry)+`
DROP TRIGGER IF EXISTS plugin_collection_item_update;
DROP TRIGGER IF EXISTS plugin_collection_item_delete;
CREATE TRIGGER plugin_collection_item_update AFTER UPDATE OF `+columns+` ON plugin_items
WHEN `+hasOldPick+` BEGIN `+collectionEntryTallySubtract+updateCollectionEntry+collectionEntryTallyAdd+` END;
CREATE TRIGGER plugin_collection_item_delete AFTER DELETE ON plugin_items
WHEN `+hasOldPick+` BEGIN `+collectionEntryTallySubtract+deleteCollectionEntry+` END;
`)
	store.RegisterLocalTable("plugin_collection_terms")
	store.RegisterRestore("plugin_collection_terms", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			return backfillCollectionTerms(ctx, tx, store.RestoreDialect(ctx))
		}, nil
	}, "plugin_collection_terms")
}

// Stored part resolution may rename or remove a previously picked chapter.
// Update its ordered row and tally in the same part transaction.
func (s *Service) refreshPickedStoredPartsTx(ctx context.Context, tx *sql.Tx, ref core.ItemRef) error {
	rows, err := tx.QueryContext(ctx, `SELECT collection_id,part_key,library_id,level,parent_ref,live
		FROM plugin_collection_items WHERE source_ref=? AND part_key>? AND part_key<?`,
		ref, core.PluginKeyOffset, core.PluginKeyOffset+core.PluginKeyMaxSeq)
	if err != nil {
		return err
	}
	type entry struct {
		collection, key, library int64
		level, parent            string
		live                     int
	}
	var picks []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.collection, &e.key, &e.library, &e.level, &e.parent, &e.live); err != nil {
			rows.Close()
			return err
		}
		picks = append(picks, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(picks) == 0 {
		return err
	}
	for _, pick := range picks {
		var title string
		var index int
		err := tx.QueryRowContext(ctx, `SELECT name,part_index FROM plugin_item_parts WHERE item_ref=? AND seq=?`,
			ref, pick.key-core.PluginKeyOffset).Scan(&title, &index)
		live := 1
		if errors.Is(err, sql.ErrNoRows) {
			live = 0
		} else if err != nil {
			return err
		}
		if title == "" {
			title = fmt.Sprintf("Part %d", index+1)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE plugin_collection_items SET part_title=?,sort_title=?,idx=?,live=?
			WHERE collection_id=? AND part_key=? AND source_ref=?`, title, SortTitle(title), index+1, live, pick.collection, pick.key, ref); err != nil {
			return err
		}
		if delta := live - pick.live; delta != 0 {
			root := store.BoolInt(pick.parent == "")
			if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_collection_tallies(collection_id,library_id,level,root,total) VALUES(?,?,?,?,?)
				ON CONFLICT(collection_id,library_id,level,root) DO UPDATE SET total=plugin_collection_tallies.total+excluded.total`,
				pick.collection, pick.library, pick.level, root, delta); err != nil {
				return err
			}
		}
	}
	if err := markShelfAdmissionRef(ctx, tx, ref); err != nil {
		return err
	}
	return s.refreshPickedPartPostings(ctx, tx, ref)
}

// Republished declarations can change chapter metadata without changing the
// parent search document. Preserve both kinds of saved chapter key.
func refreshRepublishedPicks(ctx context.Context, tx *sql.Tx, item core.KindItem) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.collection_id,r.part_key,r.part_title,r.live,r.library_id,r.level,r.parent_ref,
		p.part_index,p.source FROM plugin_collection_items r
		LEFT JOIN plugin_item_parts p ON p.item_ref=r.source_ref AND p.seq=r.part_key-?
		WHERE r.source_ref=? AND r.part_key>0`, core.PluginKeyOffset, item.Ref)
	if err != nil {
		return false, err
	}
	type pick struct {
		collection, key, library int64
		title, level, parent     string
		live                     int
		index                    sql.NullInt64
		source                   sql.NullString
	}
	var picks []pick
	for rows.Next() {
		var p pick
		if err := rows.Scan(&p.collection, &p.key, &p.title, &p.live, &p.library, &p.level, &p.parent, &p.index, &p.source); err != nil {
			rows.Close()
			return false, err
		}
		picks = append(picks, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(picks) == 0 {
		return false, err
	}
	parts := core.ExtractKindItemPartsFromItem(item)
	changed := false
	for _, p := range picks {
		_, index, synthetic := core.RatingKey(p.key).PluginPart()
		if !synthetic {
			if !p.index.Valid || p.source.String != "hint" {
				continue
			}
			index = int(p.index.Int64)
		}
		title, live := p.title, 0
		if index < len(parts) {
			title, live = parts[index].Name, 1
			if title == "" {
				title = fmt.Sprintf("Part %d", index+1)
			}
		}
		if !synthetic && live == 1 {
			if _, err := tx.ExecContext(ctx, `UPDATE plugin_item_parts SET name=? WHERE item_ref=? AND seq=? AND name<>?`,
				title, item.Ref, p.key-core.PluginKeyOffset, title); err != nil {
				return false, err
			}
		}
		if p.title == title && p.live == live {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE plugin_collection_items SET part_title=?,sort_title=?,idx=?,live=?
			WHERE collection_id=? AND item_ref=?`, title, SortTitle(title), index+1, live, p.collection, core.RatingKey(p.key).String()); err != nil {
			return false, err
		}
		if delta := live - p.live; delta != 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_collection_tallies(collection_id,library_id,level,root,total) VALUES(?,?,?,?,?)
				ON CONFLICT(collection_id,library_id,level,root) DO UPDATE SET total=plugin_collection_tallies.total+excluded.total`,
				p.collection, p.library, p.level, store.BoolInt(p.parent == ""), delta); err != nil {
				return false, err
			}
		}
		changed = true
	}
	if changed {
		return true, markShelfAdmissionRef(ctx, tx, item.Ref)
	}
	return false, nil
}

func markShelfAdmissionRef(ctx context.Context, tx *sql.Tx, ref core.ItemRef) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO plugin_shelf_admission_dirty(library_id,item_ref)
		SELECT library_id,item_ref FROM plugin_items WHERE item_ref=? ON CONFLICT DO NOTHING`, ref)
	return err
}

func (s *Service) refreshPickedPartPostings(ctx context.Context, tx *sql.Tx, ref core.ItemRef) error {
	if store.DialectOf(s.db) == store.Postgres {
		if _, err := tx.ExecContext(ctx, `DELETE FROM plugin_collection_terms WHERE source_ref=?`, ref); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, pgCollectionTermsInsert(`r.source_ref=? AND r.live=1`), ref)
		return err
	}
	return refreshSQLiteCollectionTerms(ctx, tx, ref)
}

func init() {
	ddl := ""
	for _, col := range []string{"sort_title", "added_at", "released", "year", "rating", "idx"} {
		ddl += fmt.Sprintf("CREATE INDEX IF NOT EXISTS plugin_collection_score_%s ON plugin_collection_items(collection_id,library_id,score_band,%s,item_ref) WHERE live=1;\n", col, col)
	}
	const refresh = `UPDATE plugin_collection_items SET score_band=CASE WHEN NEW.rating<CAST(NEW.rating AS INTEGER)
		THEN CAST(NEW.rating AS INTEGER)-1 ELSE CAST(NEW.rating AS INTEGER) END
		WHERE collection_id=NEW.collection_id AND item_ref=NEW.item_ref;`
	const sqlite = `
CREATE TRIGGER IF NOT EXISTS plugin_collection_score_insert AFTER INSERT ON plugin_collection_items BEGIN ` + refresh + ` END;
CREATE TRIGGER IF NOT EXISTS plugin_collection_score_update AFTER UPDATE OF rating ON plugin_collection_items
WHEN OLD.rating<>NEW.rating BEGIN ` + refresh + ` END;
`
	const pg = `
CREATE OR REPLACE FUNCTION plugin_collection_sync_score() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	` + refresh + `
	RETURN NULL;
END;
$$;
DROP TRIGGER IF EXISTS plugin_collection_score_insert ON plugin_collection_items;
CREATE TRIGGER plugin_collection_score_insert AFTER INSERT ON plugin_collection_items FOR EACH ROW EXECUTE FUNCTION plugin_collection_sync_score();
DROP TRIGGER IF EXISTS plugin_collection_score_update ON plugin_collection_items;
CREATE TRIGGER plugin_collection_score_update AFTER UPDATE OF rating ON plugin_collection_items
FOR EACH ROW WHEN(OLD.rating<>NEW.rating) EXECUTE FUNCTION plugin_collection_sync_score();
`
	store.Register("pluginitems", 44, `SELECT 1;`)
	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		apply := func(ctx context.Context, tx *sql.Tx) error {
			if !hasColumnTx(ctx, tx, dialect, "plugin_collection_items", "score_band") {
				if _, err := tx.ExecContext(ctx, `ALTER TABLE plugin_collection_items ADD COLUMN score_band INTEGER NOT NULL DEFAULT 0`); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE plugin_collection_items SET score_band=CASE WHEN rating<CAST(rating AS INTEGER)
				THEN CAST(rating AS INTEGER)-1 ELSE CAST(rating AS INTEGER) END`); err != nil {
				return err
			}
			triggers := sqlite
			if dialect == store.Postgres {
				triggers = pg
			}
			_, err := tx.ExecContext(ctx, ddl+triggers)
			return err
		}
		if dialect == store.SQLite {
			store.RegisterSQLiteApply("pluginitems", 44, apply)
		} else {
			store.RegisterPostgresApply("pluginitems", 44, apply)
		}
	}
}
