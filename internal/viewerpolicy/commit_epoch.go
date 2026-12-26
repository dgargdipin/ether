package viewerpolicy

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// PostgreSQL markers are folded into the exported epoch. SQLite has
	// no marker table, so a live copy must not compare it.
	store.RegisterLocalTable("viewer_policy_pending")
	store.Register("viewer_policy", 12, "SELECT 1;")
	store.RegisterSQLiteApply("viewer_policy", 12, func(ctx context.Context, tx *sql.Tx) error {
		// This counter also coordinates sign-in with a Plex friend sync.
		// The auth_users and identity triggers track actual access changes.
		if _, err := tx.ExecContext(ctx, sqliteDropAll("auth_membership_epoch")); err != nil {
			return err
		}
		if err := sqliteGuardUnchangedUpdates(ctx, tx); err != nil {
			return err
		}
		var present int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='auth_users'`).Scan(&present); err != nil || present == 0 {
			return err
		}
		_, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS viewer_policy_auth_users_update; `+
			effectiveUpdate("auth_users", authPolicyColumns+", stream_limit", store.SQLite))
		return err
	})

	// Statement transition tables contain matched rows, including no-op
	// updates such as the write used to serialize membership changes.
	// EXCEPT ALL compares only rows in the statement and preserves multiplicity.
	//
	// A transaction queues one publication. Its deferred trigger advances the
	// durable epoch just before commit, so bulk imports don't hold the epoch
	// row while doing catalogue work. Rollback (including to a savepoint)
	// removes both the queue entry and any advance. No queue rows persist.
	store.RegisterDialect("viewer_policy", 12, store.Postgres, `
CREATE TABLE IF NOT EXISTS viewer_policy_pending (transaction_id BIGINT PRIMARY KEY);
CREATE OR REPLACE FUNCTION viewer_policy_publish_pending() RETURNS trigger LANGUAGE plpgsql AS $f$
BEGIN
 UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1;
 DELETE FROM viewer_policy_pending WHERE transaction_id=NEW.transaction_id;
 RETURN NULL;
END $f$;
DROP TRIGGER IF EXISTS viewer_policy_publish_pending ON viewer_policy_pending;
CREATE CONSTRAINT TRIGGER viewer_policy_publish_pending AFTER INSERT ON viewer_policy_pending
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION viewer_policy_publish_pending();

CREATE OR REPLACE FUNCTION viewer_policy_advance() RETURNS void LANGUAGE plpgsql AS $f$
BEGIN
 IF current_setting('ether.viewer_policy_advanced', true) IS DISTINCT FROM 'on' THEN
  INSERT INTO viewer_policy_pending(transaction_id) VALUES(txid_current());
  PERFORM set_config('ether.viewer_policy_advanced', 'on', true);
 END IF;
END $f$;

CREATE OR REPLACE FUNCTION viewer_policy_bump_updated() RETURNS trigger LANGUAGE plpgsql AS $f$
BEGIN
 IF current_setting('ether.viewer_policy_advanced', true) IS DISTINCT FROM 'on'
    AND EXISTS (SELECT to_jsonb(n) FROM n EXCEPT ALL SELECT to_jsonb(o) FROM o) THEN
  PERFORM viewer_policy_advance();
 END IF;
 RETURN NULL;
END $f$;
`+pgGuard("auth_membership_epoch", `
DROP TRIGGER IF EXISTS viewer_policy_auth_membership_epoch ON auth_membership_epoch;
DROP TRIGGER IF EXISTS viewer_policy_auth_membership_epoch_insert ON auth_membership_epoch;
DROP TRIGGER IF EXISTS viewer_policy_auth_membership_epoch_update ON auth_membership_epoch;
DROP TRIGGER IF EXISTS viewer_policy_auth_membership_epoch_delete ON auth_membership_epoch;
`)+pgGuard("auth_users", `DROP TRIGGER IF EXISTS viewer_policy_auth_users_update ON auth_users; `+
		effectiveUpdate("auth_users", authPolicyColumns+", stream_limit", store.Postgres)))
}

// Pending markers are visible with the policy change in the same snapshot.
func init() {
	store.Register("viewer_policy", 14, `CREATE VIEW viewer_policy_generation AS SELECT id,generation FROM viewer_policy_epoch;`)
	store.RegisterDialect("viewer_policy", 14, store.Postgres, `
CREATE VIEW viewer_policy_generation AS
 SELECT id,generation+(SELECT COUNT(*) FROM viewer_policy_pending) AS generation FROM viewer_policy_epoch;

CREATE OR REPLACE FUNCTION viewer_policy_publish_pending() RETURNS trigger LANGUAGE plpgsql
SET client_min_messages TO notice AS $f$
BEGIN
 -- Policy writers can commit concurrently. A receipt publication takes
 -- SHARE on this table and therefore fences both markers and direct bumps.
 LOCK TABLE viewer_policy_epoch IN ROW EXCLUSIVE MODE;
 RAISE NOTICE USING ERRCODE = 'ET042', MESSAGE = 'Ether viewer policy commit pending';
 RETURN NULL;
END $f$;
`)
	store.Register("viewer_policy", 15, "")
	store.RegisterDialect("viewer_policy", 15, store.Postgres, `
CREATE OR REPLACE FUNCTION viewer_policy_fold_pending(batch_limit INTEGER) RETURNS INTEGER LANGUAGE plpgsql AS $f$
DECLARE
 claimed BIGINT[];
BEGIN
 SELECT ARRAY(
  SELECT transaction_id FROM viewer_policy_pending
  ORDER BY transaction_id LIMIT batch_limit FOR UPDATE SKIP LOCKED
 ) INTO claimed;
 IF cardinality(claimed)=0 THEN
  RETURN 0;
 END IF;
 DELETE FROM viewer_policy_pending WHERE transaction_id=ANY(claimed);
 UPDATE viewer_policy_epoch SET generation=generation+cardinality(claimed) WHERE id=1;
 RETURN cardinality(claimed);
END $f$;
`)
}

// FoldPendingCommits transfers committed policy markers into the base epoch.
// Run it in a background autocommit statement, outside policy writers.
func FoldPendingCommits(ctx context.Context, db *sql.DB, limit int) (int, error) {
	var count int
	err := db.QueryRowContext(ctx, `SELECT viewer_policy_fold_pending(?)`, limit).Scan(&count)
	return count, err
}

// Only replace the remaining unconditional SQLite UPDATE triggers. The
// existing fact-specific guards and removed collection cache triggers keep
// their own semantics. Column discovery runs once during migration.
func sqliteGuardUnchangedUpdates(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT tbl_name, name FROM sqlite_master WHERE type='trigger'
		AND name='viewer_policy_' || tbl_name || '_update'
		AND lower(sql) LIKE lower('% AFTER UPDATE ON ' || tbl_name || ' BEGIN UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1; END%')`)
	if err != nil {
		return err
	}
	type updateTrigger struct{ table, name string }
	var triggers []updateTrigger
	for rows.Next() {
		var trigger updateTrigger
		if err := rows.Scan(&trigger.table, &trigger.name); err != nil {
			rows.Close()
			return err
		}
		triggers = append(triggers, trigger)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, trigger := range triggers {
		var changed string
		if err := tx.QueryRowContext(ctx, `SELECT group_concat('OLD."' || replace(name,'"','""') ||
			'" IS NOT NEW."' || replace(name,'"','""') || '"',' OR ') FROM pragma_table_info(?)`, trigger.table).Scan(&changed); err != nil {
			return err
		}
		name := `"` + strings.ReplaceAll(trigger.name, `"`, `""`) + `"`
		table := `"` + strings.ReplaceAll(trigger.table, `"`, `""`) + `"`
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("DROP TRIGGER %s; CREATE TRIGGER %s AFTER UPDATE ON %s WHEN %s BEGIN %s END;",
			name, name, table, changed, sqliteBump)); err != nil {
			return err
		}
	}
	return nil
}
