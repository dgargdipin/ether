package stats

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/namematch"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const schema = `CREATE TABLE stats_history_labels (
		dimension TEXT NOT NULL, label TEXT NOT NULL, folded TEXT, plays BIGINT NOT NULL,
		PRIMARY KEY(dimension,label));`
	var seed strings.Builder
	for _, dim := range historyDimensions {
		seed.WriteString(`INSERT INTO stats_history_labels(dimension,label,plays)
			SELECT '` + dim.name + `', ` + dim.expression("") + `, COUNT(*) FROM stats_plays GROUP BY 2;`)
	}
	sqlite := schema + seed.String() + sqliteHistoryLabelTriggers()
	postgres := `LOCK TABLE stats_plays IN SHARE ROW EXCLUSIVE MODE;` + schema + seed.String() + postgresHistoryLabelTriggers()
	store.Register("stats", 33, sqlite)
	store.RegisterDialect("stats", 33, store.Postgres, postgres)
	store.RegisterSQLiteApply("stats", 33, applyHistoryLabels(sqlite))
	store.RegisterPostgresApply("stats", 33, applyHistoryLabels(postgres))
	// Logical restores populate the dictionary through the play triggers.
	store.RegisterLocalTable("stats_history_labels")
}

func applyHistoryLabels(schema string) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, schema); err != nil {
			return err
		}
		type label struct{ dimension, value string }
		rows, err := tx.QueryContext(ctx, `SELECT dimension,label FROM stats_history_labels`)
		if err != nil {
			return err
		}
		var labels []label
		for rows.Next() {
			var row label
			if err := rows.Scan(&row.dimension, &row.value); err != nil {
				rows.Close()
				return err
			}
			labels = append(labels, row)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, `UPDATE stats_history_labels SET folded=? WHERE dimension=? AND label=?`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, row := range labels {
			if _, err := stmt.ExecContext(ctx, namematch.Fold(row.value), row.dimension, row.value); err != nil {
				return err
			}
		}
		return nil
	}
}

const addHistoryLabel = ` ON CONFLICT(dimension,label) DO UPDATE SET plays=stats_history_labels.plays+excluded.plays;`

func sqliteHistoryLabelTriggers() string {
	var insert, remove, update strings.Builder
	var fields, changed []string
	for _, dim := range historyDimensions {
		oldLabel, newLabel := dim.expression("OLD."), dim.expression("NEW.")
		different := oldLabel + `<>` + newLabel
		add := `INSERT INTO stats_history_labels(dimension,label,plays) SELECT '` + dim.name + `',` + newLabel + `,1 WHERE `
		oldKey := ` WHERE dimension='` + dim.name + `' AND label=` + oldLabel
		subtract := func(condition string) string {
			return `UPDATE stats_history_labels SET plays=plays-1` + oldKey + condition + `;` +
				`DELETE FROM stats_history_labels` + oldKey + ` AND plays=0` + condition + `;`
		}
		insert.WriteString(add + `1=1` + addHistoryLabel)
		remove.WriteString(subtract(""))
		update.WriteString(add + different + addHistoryLabel + subtract(` AND `+different))
		fields = append(fields, dim.fields...)
		changed = append(changed, different)
	}
	return `CREATE TRIGGER stats_history_labels_insert AFTER INSERT ON stats_plays BEGIN ` + insert.String() + ` END;
CREATE TRIGGER stats_history_labels_delete AFTER DELETE ON stats_plays BEGIN ` + remove.String() + ` END;
CREATE TRIGGER stats_history_labels_update AFTER UPDATE OF ` + strings.Join(fields, ",") + ` ON stats_plays
WHEN ` + strings.Join(changed, " OR ") + ` BEGIN ` + update.String() + ` END;`
}

func postgresHistoryLabelTriggers() string {
	var insert, remove, update strings.Builder
	var fields, changed []string
	for _, dim := range historyDimensions {
		key := dim.expression("")
		name := `'` + dim.name + `'`
		insert.WriteString(`INSERT INTO stats_history_labels(dimension,label,plays) SELECT ` + name + `,` + key + `,COUNT(*) FROM added GROUP BY 2 ORDER BY 2` + addHistoryLabel)
		remove.WriteString(`PERFORM stats_history_label_adjust(` + name + `, label, -uses) FROM (SELECT ` + key + ` AS label, COUNT(*) AS uses FROM removed GROUP BY 1 ORDER BY 1) AS labels;`)
		oldLabel, newLabel := dim.expression("OLD."), dim.expression("NEW.")
		add := `PERFORM stats_history_label_adjust(` + name + `,` + newLabel + `,1);`
		subtract := `PERFORM stats_history_label_adjust(` + name + `,` + oldLabel + `,-1);`
		update.WriteString(`IF ` + oldLabel + `<` + newLabel + ` THEN ` + subtract + add + `
			ELSIF ` + oldLabel + `>` + newLabel + ` THEN ` + add + subtract + ` END IF;`)
		fields = append(fields, dim.fields...)
		changed = append(changed, oldLabel+`<>`+newLabel)
	}
	return `CREATE FUNCTION stats_history_label_adjust(kind TEXT, value TEXT, delta BIGINT) RETURNS void LANGUAGE plpgsql AS $$ BEGIN
		IF delta>0 THEN INSERT INTO stats_history_labels(dimension,label,plays) VALUES(kind,value,delta)` + addHistoryLabel + `
		ELSE UPDATE stats_history_labels SET plays=plays+delta WHERE dimension=kind AND label=value;
		DELETE FROM stats_history_labels WHERE dimension=kind AND label=value AND plays=0;
		END IF;
	END $$;
	CREATE FUNCTION stats_history_labels_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN ` + insert.String() + ` RETURN NULL; END $$;
	CREATE FUNCTION stats_history_labels_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN ` + remove.String() + ` RETURN NULL; END $$;
	CREATE FUNCTION stats_history_labels_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN ` + update.String() + ` RETURN NULL; END $$;
	CREATE FUNCTION stats_history_labels_truncate() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		TRUNCATE stats_history_labels; RETURN NULL;
	END $$;
	CREATE TRIGGER stats_history_labels_insert AFTER INSERT ON stats_plays
	REFERENCING NEW TABLE AS added FOR EACH STATEMENT EXECUTE FUNCTION stats_history_labels_insert();
	CREATE TRIGGER stats_history_labels_delete AFTER DELETE ON stats_plays
	REFERENCING OLD TABLE AS removed FOR EACH STATEMENT EXECUTE FUNCTION stats_history_labels_delete();
	CREATE TRIGGER stats_history_labels_update AFTER UPDATE OF ` + strings.Join(fields, ",") + ` ON stats_plays FOR EACH ROW
	WHEN (` + strings.Join(changed, " OR ") + `) EXECUTE FUNCTION stats_history_labels_update();
	CREATE TRIGGER stats_history_labels_truncate AFTER TRUNCATE ON stats_plays FOR EACH STATEMENT EXECUTE FUNCTION stats_history_labels_truncate();`
}
