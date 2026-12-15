package store

import "fmt"

// ViewerRevisionTriggers advances per-viewer counters in the source write's
// transaction. All arguments are migration-owned SQL identifiers or expressions.
// An ownership change invalidates both viewers. updateWhen, when supplied,
// lists the other changes to track on an update.
func ViewerRevisionTriggers(d Dialect, source, revision, columns, values, increment, updateWhen string) string {
	bump := func(row string) string {
		return fmt.Sprintf(`INSERT INTO %s(user_id,%s) VALUES(%s.user_id,%s)
		ON CONFLICT(user_id) DO UPDATE SET %s;`, revision, columns, row, values, increment)
	}
	moved := "OLD.user_id <> NEW.user_id"
	if updateWhen != "" {
		updateWhen = moved + " OR (" + updateWhen + ")"
	}
	old, new := bump("OLD"), bump("NEW")
	if d == Postgres {
		if updateWhen == "" {
			updateWhen = "TRUE"
		}
		return fmt.Sprintf(`
CREATE FUNCTION %[1]s() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF TG_OP = 'DELETE' THEN
		%[3]s
	ELSIF TG_OP = 'INSERT' THEN
		%[4]s
	ELSE
		IF %[5]s THEN %[3]s END IF;
		IF %[6]s THEN %[4]s END IF;
	END IF;
	RETURN NULL;
END; $$;
CREATE TRIGGER %[1]s AFTER INSERT OR UPDATE OR DELETE ON %[2]s FOR EACH ROW EXECUTE FUNCTION %[1]s();
`, revision+"_change", source, old, new, moved, updateWhen)
	}
	if updateWhen != "" {
		updateWhen = " WHEN " + updateWhen
	}
	return fmt.Sprintf(`
CREATE TRIGGER %[1]s_insert AFTER INSERT ON %[2]s BEGIN %[3]s END;
CREATE TRIGGER %[1]s_delete AFTER DELETE ON %[2]s BEGIN %[4]s END;
CREATE TRIGGER %[1]s_update AFTER UPDATE ON %[2]s%[5]s BEGIN %[3]s END;
CREATE TRIGGER %[1]s_move AFTER UPDATE ON %[2]s WHEN %[6]s BEGIN %[4]s END;
`, revision, source, new, old, updateWhen, moved)
}

// RegisterViewerRevision installs a local generation for a table with a
// user_id owner. Existing rows start at generation zero without a backfill.
func RegisterViewerRevision(component string, version int, source, revision, updateWhen string) {
	const schema = ` (user_id BIGINT PRIMARY KEY, generation BIGINT NOT NULL);`
	migration := func(d Dialect) string {
		return "CREATE TABLE " + revision + schema +
			ViewerRevisionTriggers(d, source, revision, "generation", "1", "generation="+revision+".generation+1", updateWhen)
	}
	Register(component, version, migration(SQLite))
	RegisterDialect(component, version, Postgres, migration(Postgres))
	RegisterLocalTable(revision)
	RegisterViewerTable(component, revision, "user_id", ViewerMergeDrop)
}
