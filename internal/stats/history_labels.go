package stats

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const historyLabelsBackfill = "stats_history_labels_backfill"

// The dictionary counts every play, so it is filled after the server
// listens, in ranges of play IDs. The triggers count a change only to a play
// the fill has already counted (covered), so each play is counted once;
// historySearch reads the plays themselves until the fill is done.
const historyLabelFill = `CREATE TABLE stats_history_labels_fill(id INTEGER PRIMARY KEY, last TEXT, done INTEGER NOT NULL);
INSERT INTO stats_history_labels_fill(id,last,done) VALUES(1,NULL,0);`

// historyLabelCovered says the fill has counted the play with ID id.
func historyLabelCovered(id string) string {
	return `COALESCE((SELECT done=1 OR last>=` + id + ` FROM stats_history_labels_fill WHERE id=1),1=0)`
}

func init() {
	const schema = `CREATE TABLE stats_history_labels (
		dimension TEXT NOT NULL, label TEXT NOT NULL, folded TEXT, plays BIGINT NOT NULL,
		PRIMARY KEY(dimension,label));`
	pending := store.BackfillPending(historyLabelsBackfill)
	store.Register("stats", 33, schema+historyLabelFill+sqliteHistoryLabelTriggers()+pending)
	store.RegisterDialect("stats", 33, store.Postgres, schema+historyLabelFill+postgresHistoryLabelTriggers()+pending)
	store.RegisterBackfill(historyLabelsBackfill, "stats", 33, historyLabelsChunk(false), historyLabelsChunk(true))
	// Logical restores populate the dictionary through the play triggers.
	store.RegisterLocalTable("stats_history_labels")
	store.RegisterLocalTable("stats_history_labels_fill")
}

// historyLabelsChunk counts the labels of the next range of plays and
// moves the fill's watermark past it in the same transaction.
func historyLabelsChunk(pg bool) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		if pg {
			// A play written during the count lands wholly before or after
			// it: the triggers share the backfill's hold while it is owed
			// (store.BackfillHold), and the chunk takes it. No table is held.
			if err := store.HoldBackfill(ctx, tx, historyLabelsBackfill); err != nil {
				return "", false, err
			}
		}
		r, err := store.NextKeyRange(ctx, tx, "stats_plays", "p", "id", cursor, 2000)
		if err != nil {
			return "", false, err
		}
		for _, dim := range historyDimensions {
			if _, err := tx.ExecContext(ctx, `INSERT INTO stats_history_labels(dimension,label,plays)
			SELECT '`+dim.name+`', `+dim.expression("p.")+`, COUNT(*) FROM stats_plays p WHERE `+r.Where+` GROUP BY 2 ORDER BY 2`+addHistoryLabel, r.Args...); err != nil {
				return "", false, err
			}
		}
		if r.Last {
			_, err = tx.ExecContext(ctx, `UPDATE stats_history_labels_fill SET done=1 WHERE id=1`)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE stats_history_labels_fill SET last=? WHERE id=1`, r.Args[len(r.Args)-1])
		}
		return r.Next, r.Last, err
	}
}

const addHistoryLabel = ` ON CONFLICT(dimension,label) DO UPDATE SET plays=stats_history_labels.plays+excluded.plays;`

func sqliteHistoryLabelTriggers() string {
	newCovered, oldCovered := historyLabelCovered("NEW.id"), historyLabelCovered("OLD.id")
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
	return `CREATE TRIGGER stats_history_labels_insert AFTER INSERT ON stats_plays WHEN ` + newCovered + ` BEGIN ` + insert.String() + ` END;
CREATE TRIGGER stats_history_labels_delete AFTER DELETE ON stats_plays WHEN ` + oldCovered + ` BEGIN ` + remove.String() + ` END;
CREATE TRIGGER stats_history_labels_update AFTER UPDATE OF ` + strings.Join(fields, ",") + ` ON stats_plays
WHEN (` + strings.Join(changed, " OR ") + `) AND ` + newCovered + ` BEGIN ` + update.String() + ` END;`
}

func postgresHistoryLabelTriggers() string {
	var insert, remove, update strings.Builder
	var fields, changed []string
	for _, dim := range historyDimensions {
		key := dim.expression("")
		name := `'` + dim.name + `'`
		insert.WriteString(`INSERT INTO stats_history_labels(dimension,label,plays) SELECT ` + name + `,` + key + `,COUNT(*) FROM added WHERE ` + historyLabelCovered("added.id") + ` GROUP BY 2 ORDER BY 2` + addHistoryLabel)
		remove.WriteString(`PERFORM stats_history_label_adjust(` + name + `, label, -uses) FROM (SELECT ` + key + ` AS label, COUNT(*) AS uses FROM removed WHERE ` + historyLabelCovered("removed.id") + ` GROUP BY 1 ORDER BY 1) AS labels;`)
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
	CREATE FUNCTION stats_history_labels_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN ` + store.BackfillHold(historyLabelsBackfill) + insert.String() + ` RETURN NULL; END $$;
	CREATE FUNCTION stats_history_labels_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN ` + store.BackfillHold(historyLabelsBackfill) + remove.String() + ` RETURN NULL; END $$;
	CREATE FUNCTION stats_history_labels_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN ` + store.BackfillHold(historyLabelsBackfill) + `
		IF NOT ` + historyLabelCovered("NEW.id") + ` THEN RETURN NULL; END IF;
		` + update.String() + ` RETURN NULL; END $$;
	CREATE FUNCTION stats_history_labels_truncate() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		TRUNCATE stats_history_labels; UPDATE stats_history_labels_fill SET done=1 WHERE id=1; RETURN NULL;
	END $$;
	CREATE TRIGGER stats_history_labels_insert AFTER INSERT ON stats_plays
	REFERENCING NEW TABLE AS added FOR EACH STATEMENT EXECUTE FUNCTION stats_history_labels_insert();
	CREATE TRIGGER stats_history_labels_delete AFTER DELETE ON stats_plays
	REFERENCING OLD TABLE AS removed FOR EACH STATEMENT EXECUTE FUNCTION stats_history_labels_delete();
	CREATE TRIGGER stats_history_labels_update AFTER UPDATE OF ` + strings.Join(fields, ",") + ` ON stats_plays FOR EACH ROW
	WHEN (` + strings.Join(changed, " OR ") + `) EXECUTE FUNCTION stats_history_labels_update();
	CREATE TRIGGER stats_history_labels_truncate AFTER TRUNCATE ON stats_plays FOR EACH STATEMENT EXECUTE FUNCTION stats_history_labels_truncate();`
}
