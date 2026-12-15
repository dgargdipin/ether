package state

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/braedonsaunders/ether/internal/store"
)

// CompletedWatchRowsSQL is the stable input to derived completion indexes.
const CompletedWatchRowsSQL = "SELECT user_id,rating_key FROM state_watch WHERE view_count>0"

// InstallCompletionProjectionTx installs transactional maintenance for a
// derived index. The projection statements receive OLD or NEW watch rows.
func InstallCompletionProjectionTx(ctx context.Context, tx *sql.Tx, dialect store.Dialect, name, admitNew, removeOld string, include func(string) string) error {
	const changed = "NEW.user_id<>OLD.user_id OR NEW.rating_key<>OLD.rating_key OR (NEW.view_count>0)<>(OLD.view_count>0)"
	for _, t := range []struct{ suffix, event, when, body string }{
		{"add", "INSERT", "NEW.view_count>0 AND (" + include("NEW") + ")", admitNew},
		{"remove", "DELETE", "OLD.view_count>0 AND (" + include("OLD") + ")", removeOld},
		{"update_remove", "UPDATE", "OLD.view_count>0 AND (" + changed + ") AND (" + include("OLD") + ")", removeOld},
		{"update_write", "UPDATE", "NEW.view_count>0 AND (" + changed + ") AND (" + include("NEW") + ")", admitNew},
	} {
		trigger := "state_watch_" + name + "_" + t.suffix
		ddl := fmt.Sprintf("DROP TRIGGER IF EXISTS %[1]s; CREATE TRIGGER %[1]s AFTER %[2]s ON state_watch WHEN (%[3]s) BEGIN %[4]s END;",
			trigger, t.event, t.when, t.body)
		if dialect == store.Postgres {
			ddl = fmt.Sprintf(`CREATE OR REPLACE FUNCTION %[1]s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN %[4]s RETURN NULL; END; $$;
				DROP TRIGGER IF EXISTS %[1]s ON state_watch;
				CREATE TRIGGER %[1]s AFTER %[2]s ON state_watch FOR EACH ROW WHEN (%[3]s) EXECUTE FUNCTION %[1]s();`,
				trigger, t.event, t.when, t.body)
		}
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	return nil
}
