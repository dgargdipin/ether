package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const shelfCountBackfill = `
INSERT INTO plugin_shelf_item_count(kind,item_ref,total)
	SELECT 'part',item_ref,COUNT(*) FROM plugin_item_parts GROUP BY item_ref;
INSERT INTO plugin_shelf_item_count(kind,item_ref,total)
	SELECT 'member',m.item_ref,COUNT(*) FROM plugin_item_members m
	JOIN plugin_items i ON i.item_ref=m.member_ref GROUP BY m.item_ref;
`

const lockShelfCountRows = " ON CONFLICT(kind,item_ref) DO UPDATE SET total=plugin_shelf_item_count.total;"

func init() {
	store.Register("plugin_shelf_projection_order", 2, "CREATE INDEX plugin_item_members_reverse ON plugin_item_members(member_ref,item_ref);")
	store.RegisterDialect("plugin_shelf_projection_order", 2, store.Postgres, `CREATE INDEX plugin_item_members_reverse ON plugin_item_members(member_ref COLLATE "C",item_ref);`)
	const triggerVersion = 85
	store.RegisterAfterVersion(shelfProjectionBackfill, 2, "pluginitems", triggerVersion)
	store.Register(shelfProjectionBackfill, 2, "")
	store.RegisterPostgresChunks(shelfProjectionBackfill, 2, backfillShelfItemCountChunk)
	store.RegisterSQLiteChunks(shelfProjectionBackfill, 2, backfillShelfItemCountSQLiteChunk)
	store.Register("pluginitems", 79, shelfCountSchema(store.SQLite))
	store.RegisterDialect("pluginitems", 79, store.Postgres, shelfCountSchema(store.Postgres))
	store.Register("pluginitems", triggerVersion, "")
	store.RegisterDialect("pluginitems", triggerVersion, store.Postgres, shelfCountTriggers(store.Postgres))
	store.RegisterLocalTable("plugin_shelf_item_count")
	store.RegisterRestore("pluginitems_shelf_item_count", func(ctx context.Context, tx *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "DELETE FROM plugin_shelf_item_count;"+shelfCountBackfill)
			return err
		}, nil
	}, "plugin_shelf_item_count")
}

func backfillShelfItemCountChunk(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	refs, err := shelfProjectionItemPage(ctx, tx, cursor, false)
	if err != nil || len(refs) == 0 {
		return cursor, len(refs) == 0, err
	}
	encoded, err := json.Marshal(refs)
	if err != nil {
		return cursor, false, err
	}
	const wanted = "SELECT value COLLATE \"C\" AS item_ref FROM jsonb_array_elements_text(CAST(? AS JSONB))"
	// Take the same tally row locks as the delta triggers before reading
	// the source. The next statement sees everything committed before the
	// locks, while a pending delta applies after the exact count is set.
	if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_shelf_item_count(kind,item_ref,total)
		SELECT kind,item_ref,0 FROM (`+wanted+`) wanted
		CROSS JOIN (VALUES ('member'),('part')) kinds(kind) ORDER BY item_ref,kind`+lockShelfCountRows,
		string(encoded)); err != nil {
		return cursor, false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_shelf_item_count(kind,item_ref,total)
		SELECT c.kind,w.item_ref,c.total FROM (`+wanted+`) w
		CROSS JOIN LATERAL (
			SELECT 'part' AS kind,COUNT(*) AS total FROM plugin_item_parts p WHERE p.item_ref=w.item_ref
			UNION ALL
			SELECT 'member',COUNT(*) FROM plugin_item_members m JOIN plugin_items i ON i.item_ref=m.member_ref WHERE m.item_ref=w.item_ref
		) c ORDER BY w.item_ref,c.kind
		ON CONFLICT(kind,item_ref) DO UPDATE SET total=excluded.total`, string(encoded)); err != nil {
		return cursor, false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM plugin_shelf_item_count WHERE item_ref IN (`+wanted+`) AND kind IN ('member','part') AND total=0`,
		string(encoded)); err != nil {
		return cursor, false, err
	}
	return refs[len(refs)-1], false, nil
}

// backfillShelfItemCountSQLiteChunk counts one page of items exactly: their
// parts first, then their live list members. SQLite has one writer, so the
// count replaces whatever the delta triggers left for these items, and a
// later delta applies to an exact total.
func backfillShelfItemCountSQLiteChunk(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	kind, table := "part", "plugin_item_parts"
	after, members := strings.CutPrefix(cursor, "member:")
	if members {
		kind, table = "member", "plugin_item_members"
	} else {
		after = strings.TrimPrefix(cursor, "part:")
	}
	last, err := shelfProjectionRefPage(ctx, tx, table, after)
	if err != nil {
		return cursor, false, err
	}
	if last == "" {
		if members {
			return cursor, true, nil
		}
		return "member:", false, nil
	}
	count := "SELECT 'part',item_ref,COUNT(*) FROM plugin_item_parts WHERE item_ref>? AND item_ref<=? GROUP BY item_ref"
	if members {
		count = `SELECT 'member',m.item_ref,COUNT(*) FROM plugin_item_members m
			JOIN plugin_items i ON i.item_ref=m.member_ref WHERE m.item_ref>? AND m.item_ref<=? GROUP BY m.item_ref`
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM plugin_shelf_item_count WHERE kind=? AND item_ref>? AND item_ref<=?", kind, after, last); err != nil {
		return cursor, false, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO plugin_shelf_item_count(kind,item_ref,total) "+count, after, last); err != nil {
		return cursor, false, err
	}
	return kind + ":" + last, false, nil
}

func shelfCountSchema(d store.Dialect) string {
	ref := "TEXT"
	if d == store.Postgres {
		ref = `TEXT COLLATE "C"`
	}
	ddl := `
CREATE TABLE plugin_shelf_item_count (
	kind TEXT NOT NULL, item_ref ` + ref + ` NOT NULL, total BIGINT NOT NULL,
	PRIMARY KEY(kind,item_ref)
);
`
	return ddl + shelfCountTriggers(d)
}

func shelfCountTriggers(d store.Dialect) string {
	memberRef := "member_ref"
	if d == store.Postgres {
		memberRef += ` COLLATE "C"`
	}

	const prefix = "INSERT INTO plugin_shelf_item_count(kind,item_ref,total) "
	const update = " ON CONFLICT(kind,item_ref) DO UPDATE SET total=plugin_shelf_item_count.total+excluded.total;"
	const clear = "DELETE FROM plugin_shelf_item_count WHERE kind="
	const liveNew = "EXISTS(SELECT 1 FROM plugin_items WHERE item_ref=NEW.member_ref)"
	const liveOld = "EXISTS(SELECT 1 FROM plugin_items WHERE item_ref=OLD.member_ref)"
	partAdd := prefix + "VALUES('part',NEW.item_ref,1)" + update
	partRemove := "UPDATE plugin_shelf_item_count SET total=total-1 WHERE kind='part' AND item_ref=OLD.item_ref;" +
		clear + "'part' AND item_ref=OLD.item_ref AND total=0;"
	memberAdd := prefix + "SELECT 'member',NEW.item_ref,1 WHERE " + liveNew + update
	memberRemove := "UPDATE plugin_shelf_item_count SET total=total-1 WHERE kind='member' AND item_ref=OLD.item_ref AND " + liveOld + ";" +
		clear + "'member' AND item_ref=OLD.item_ref AND total=0;"
	if d == store.Postgres {
		// Serialize a deletion even before its baseline has been counted.
		// The chunk replaces the interim delta with the exact source count.
		partRemove = prefix + "VALUES('part',OLD.item_ref,-1)" + update +
			clear + "'part' AND item_ref=OLD.item_ref AND total=0;"
		memberRemove = prefix + "SELECT 'member',OLD.item_ref,-1 WHERE " + liveOld + update +
			clear + "'member' AND item_ref=OLD.item_ref AND total=0;"
	}
	activateWhere := memberRef + "=NEW.item_ref"
	activate := ""
	if d == store.Postgres {
		// A parent can reappear behind the cursor. Initialize its own
		// counts from any surviving children after locking both tallies
		// so a concurrent child delta cannot be overwritten by the recount.
		activate = prefix + "VALUES('member',NEW.item_ref,0),('part',NEW.item_ref,0)" + lockShelfCountRows +
			prefix + `
			SELECT 'member',NEW.item_ref,COUNT(*) FROM plugin_item_members m
				JOIN plugin_items i ON i.item_ref=m.member_ref WHERE m.item_ref=NEW.item_ref
			UNION ALL
			SELECT 'part',NEW.item_ref,COUNT(*) FROM plugin_item_parts p WHERE p.item_ref=NEW.item_ref
			ON CONFLICT(kind,item_ref) DO UPDATE SET total=excluded.total;
			DELETE FROM plugin_shelf_item_count WHERE item_ref=NEW.item_ref AND kind IN ('member','part') AND total=0;`
		activateWhere += " AND item_ref<>NEW.item_ref"
	}
	activate += prefix + "SELECT 'member',item_ref,COUNT(*) FROM plugin_item_members WHERE " + activateWhere + " GROUP BY item_ref ORDER BY item_ref" + update
	deactivate := prefix + "SELECT 'member',item_ref,-COUNT(*) FROM plugin_item_members WHERE " + memberRef + "=OLD.item_ref GROUP BY item_ref ORDER BY item_ref" + update +
		clear + "'member' AND total=0 AND item_ref IN (SELECT item_ref FROM plugin_item_members WHERE " + memberRef + "=OLD.item_ref);"

	var ddl string
	for _, trigger := range []struct{ table, event, name, when, body string }{
		{"plugin_item_parts", "INSERT", "shelf_count_add", "", partAdd},
		{"plugin_item_parts", "DELETE", "shelf_count_delete", "", partRemove},
		{"plugin_item_parts", "UPDATE OF item_ref", "shelf_count_move", triggerColumnsChanged(d == store.Postgres, "item_ref"), partRemove + partAdd},
		{"plugin_item_members", "INSERT", "shelf_count_add", "", memberAdd},
		{"plugin_item_members", "DELETE", "shelf_count_delete", "", memberRemove},
		{"plugin_item_members", "UPDATE OF item_ref,member_ref", "shelf_count_move", triggerColumnsChanged(d == store.Postgres, "item_ref,member_ref"), memberRemove + memberAdd},
		{"plugin_items", "INSERT", "shelf_count_activate", "", activate},
		{"plugin_items", "DELETE", "shelf_count_deactivate", "", deactivate},
	} {
		ddl += collectionDerivedTrigger(d, trigger.table, trigger.event, trigger.name, trigger.when, trigger.body)
	}
	return ddl
}

// ShelfItemCounts reads part counts for partRefs and live list-member counts
// for memberRefs. Missing tally rows mean the item has no children.
func (s *Service) ShelfItemCounts(ctx context.Context, memberRefs, partRefs []core.ItemRef) (members, parts map[core.ItemRef]int, err error) {
	if len(memberRefs) == 0 && len(partRefs) == 0 {
		return nil, nil, nil
	}
	ready, err := s.shelfProjectionReady(ctx, 2)
	if err != nil {
		return nil, nil, err
	}
	pg := store.DialectOf(s.db) == store.Postgres
	var queries []string
	var args []any
	for _, count := range []struct {
		kind   string
		refs   []core.ItemRef
		source string
	}{
		{"member", memberRefs, "plugin_item_members m JOIN plugin_items i ON i.item_ref=m.member_ref WHERE m.item_ref=wanted.item_ref"},
		{"part", partRefs, "plugin_item_parts p WHERE p.item_ref=wanted.item_ref"},
	} {
		if len(count.refs) == 0 {
			continue
		}
		set, arg := memberRefSource(pg, count.refs)
		wanted := "(" + set + ") wanted"
		kind := "'" + count.kind + "'"
		var query string
		if !ready {
			// The projection is still being filled. Count the selected
			// items from their source rows until the backfill is complete.
			query = "SELECT " + kind + ",wanted.item_ref,(SELECT COUNT(*) FROM " + count.source + ") FROM " + wanted
		} else if pg {
			query = "SELECT counts.* FROM " + wanted + " CROSS JOIN LATERAL (" +
				"SELECT kind,item_ref,total FROM plugin_shelf_item_count WHERE kind=" + kind + " AND item_ref=wanted.item_ref LIMIT 1) counts"
		} else {
			// Drive from the requested refs and seek the full primary key.
			query = "SELECT c.kind,c.item_ref,c.total FROM " + wanted + " CROSS JOIN plugin_shelf_item_count c" +
				" ON c.kind=" + kind + " AND c.item_ref=wanted.item_ref"
		}
		queries = append(queries, query)
		args = append(args, arg)
	}
	rows, err := s.catalogueReader(ctx).QueryContext(ctx, strings.Join(queries, " UNION ALL "), args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	members, parts = make(map[core.ItemRef]int), make(map[core.ItemRef]int)
	for rows.Next() {
		var kind string
		var ref core.ItemRef
		var count int
		if err := rows.Scan(&kind, &ref, &count); err != nil {
			return nil, nil, err
		}
		if kind == "member" {
			members[ref] = count
		} else {
			parts[ref] = count
		}
	}
	return members, parts, rows.Err()
}
