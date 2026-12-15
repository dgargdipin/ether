package localmedia

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/braedonsaunders/ether/internal/store"
)

const (
	personalOrderKey = 3 + iota
	personalOrderName
	personalOrderNameDesc
	personalOrderRuntime
	personalOrderRuntimeDesc
	personalOrderIndex
	personalOrderIndexDesc
)

func secondaryRankRows(dialect store.Dialect, condition string, ranked bool) string {
	from := fmt.Sprintf(`
	FROM local_personal_entries e
	JOIN local_personal_search doc ON doc.key=%s
	LEFT JOIN local_files file ON file.id=e.entry_id AND e.kind=1
	LEFT JOIN local_personal p ON p.file_id=e.entry_id AND e.kind=1
	LEFT JOIN local_personal_folders f ON f.id=e.entry_id AND e.kind=0
	LEFT JOIN local_personal_folders parent ON parent.library_id=e.library_id AND parent.path=COALESCE(p.parent_path,f.parent_path)
	LEFT JOIN local_personal_search parent_doc ON parent_doc.key=parent.id+%d`, personalRankRatingKey("e"), rankFolderBase)
	return secondaryRankProjection(dialect, personalRankRows, from, condition, ranked)
}

func secondaryRankProjection(dialect store.Dialect, target, from, condition string, ranked bool) string {
	hexNumber := func(col string) string { return "printf('%016x'," + col + ")" }
	hexText := func(col string) string { return "lower(hex(" + col + "))" }
	if dialect == store.Postgres {
		hexNumber = func(col string) string { return "lpad(to_hex(CAST(" + col + " AS BIGINT)),16,'0')" }
		hexText = func(col string) string { return "encode(convert_to(" + col + ",'UTF8'),'hex')" }
	}
	parentKey := fmt.Sprintf("COALESCE(parent.id+%d,0)", rankFolderBase)
	runtime := "COALESCE(file.personal_runtime,0)"
	rank := "0"
	if ranked {
		rank = "1"
	}
	return fmt.Sprintf(`
	INSERT INTO %[9]s(library_id,scope,kind,coverage,ordering,sort_key,entry_id,ranked)
	SELECT e.library_id,e.scope,e.kind,c.coverage,o.ordering,
		(CASE o.ordering
		WHEN 3 THEN ''
		WHEN 4 THEN doc.sort_asc||'!'
		WHEN 5 THEN doc.sort_desc||'g'
		WHEN 6 THEN CASE WHEN %[1]s>0 THEN '0'||%[2]s ELSE '1' END
		WHEN 7 THEN CASE WHEN %[1]s>0 THEN '0'||%[3]s ELSE '1' END
		WHEN 8 THEN %[4]s||'!'||%[5]s||doc.sort_asc||'!'
		WHEN 9 THEN COALESCE(parent_doc.fold_desc,'')||'g'||%[6]s||doc.sort_desc||'g'
		END)||%[7]s,e.entry_id,%[8]s
	%[10]s
	CROSS JOIN (SELECT 0 AS coverage UNION ALL SELECT 1) c
	CROSS JOIN (SELECT 3 AS ordering UNION ALL SELECT 4 UNION ALL SELECT 5 UNION ALL SELECT 6 UNION ALL SELECT 7 UNION ALL SELECT 8 UNION ALL SELECT 9) o
	WHERE (c.coverage=0 OR e.direct=1) %[11]s
	ON CONFLICT DO NOTHING;`, runtime, hexNumber(runtime), hexNumber("9223372036854775807-("+runtime+")"),
		hexText("COALESCE(parent_doc.folded,'')"), hexNumber(parentKey), hexNumber("9223372036854775807-"+parentKey),
		hexNumber("doc.key"), rank, target, from, condition)
}

func secondaryRankSchema(dialect store.Dialect) string {
	entry := ` AND e.kind=NEW.kind AND e.entry_id=NEW.entry_id AND e.scope=NEW.scope`
	doc := ` AND e.kind=NEW.kind AND e.entry_id=NEW.entry_id`
	refresh := `DELETE FROM local_personal_rank_rows WHERE ordering>=3 AND kind=NEW.kind AND entry_id=NEW.entry_id;`
	duration := `DELETE FROM local_personal_rank_rows WHERE ordering IN (6,7) AND kind=1 AND entry_id=NEW.id;`
	return `ALTER TABLE local_files ADD COLUMN personal_runtime BIGINT NOT NULL DEFAULT 0;` +
		personalRankTrigger(dialect, personalEntriesTable, "INSERT", "secondary_sort", secondaryRankRows(dialect, entry, false)) +
		personalRankTrigger(dialect, personalSearchTable, "INSERT", "secondary_sort", secondaryRankRows(dialect, doc, false)) +
		personalRankTriggerWhen(dialect, personalSearchTable, "UPDATE", "secondary_sort_update",
			"OLD.sort_asc<>NEW.sort_asc OR OLD.folded<>NEW.folded OR OLD.library_id<>NEW.library_id", refresh+secondaryRankRows(dialect, doc, false)) +
		personalRankTriggerWhen(dialect, "local_files", "UPDATE OF personal_runtime", "secondary_duration",
			"OLD.personal_runtime<>NEW.personal_runtime", duration+
				secondaryRankRows(dialect, " AND e.kind=1 AND e.entry_id=NEW.id AND o.ordering IN (6,7)", false))
}

func migrateSecondaryRanks(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	if _, err := tx.ExecContext(ctx, secondaryRankSchema(dialect)); err != nil {
		return err
	}
	return rebuildSecondaryRanks(ctx, tx, dialect)
}

func rebuildSecondaryRanks(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	// Validate probes in Go, using the same decoder as personal title projection.
	var after int64
	for {
		rows, err := tx.QueryContext(ctx, `SELECT f.id,f.probe FROM local_files f JOIN local_personal p ON p.file_id=f.id
			WHERE f.id>? AND f.probe IS NOT NULL ORDER BY f.id LIMIT 1000`, after)
		if err != nil {
			return err
		}
		type value struct {
			id    int64
			probe string
		}
		var batch []value
		for rows.Next() {
			var v value
			if err := rows.Scan(&v.id, &v.probe); err != nil {
				_ = rows.Close()
				return err
			}
			batch = append(batch, v)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
		for _, v := range batch {
			if d := probeDuration(v.probe); d > 0 {
				if _, err := tx.ExecContext(ctx, `UPDATE local_files SET personal_runtime=? WHERE id=?`, d, v.id); err != nil {
					return err
				}
			}
			after = v.id
		}
		if len(batch) < 1000 {
			break
		}
	}
	return backfillSecondaryRanks(ctx, tx, dialect)
}

func backfillSecondaryRanks(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	// Duration may already have been projected by the probe trigger.
	// Remove the partial set before loading each order in bulk.
	if _, err := tx.ExecContext(ctx, `UPDATE local_personal_rank_rows SET ranked=0 WHERE ordering>=3;
		DELETE FROM local_personal_rank_rows WHERE ordering>=3;
		DELETE FROM local_personal_rank_counts WHERE ordering>=3;
		DELETE FROM local_personal_rank_watch WHERE ordering>=3;
		DELETE FROM local_personal_rank_favorite WHERE ordering>=3;`+secondaryRankRows(dialect, "", true)); err != nil {
		return err
	}
	if err := rebuildPersonalRankCounts(ctx, tx, "ordering>=3"); err != nil {
		return err
	}
	if err := rebuildPersonalWatchOrders(ctx, tx, dialect, " AND r.ordering>=3"); err != nil {
		return err
	}
	return rebuildPersonalFavoriteOrders(ctx, tx, dialect, " AND r.ordering>=3")
}
