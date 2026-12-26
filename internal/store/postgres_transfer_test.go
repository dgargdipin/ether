package store

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"testing"
)

func TestPostgresMoveRefusesNamesBeforeMigrating(t *testing.T) {
	for _, name := range []string{"libraries", "schema_migrations"} {
		t.Run(name, func(t *testing.T) {
			target := moveTestTarget(t)
			ctx := t.Context()
			src, err := Open(ctx, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			db, err := OpenPostgresMonitor(target)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.ExecContext(ctx, "CREATE TABLE "+name+
				"(version text PRIMARY KEY); INSERT INTO "+name+" VALUES('external')"); err != nil {
				t.Fatal(err)
			}
			move, err := OpenOnlineMove(ctx, OnlineMoveOptions{Source: src, TargetURL: target})
			if move != nil {
				move.Close()
			}
			var conflict *PostgresTransferConflict
			if !errors.As(err, &conflict) || !strings.Contains(conflict.Name, name) {
				t.Fatalf("same-name table should refuse before migrations: %v", err)
			}
			var row string
			if err := db.QueryRowContext(ctx, "SELECT version FROM "+name).Scan(&row); err != nil || row != "external" {
				t.Fatalf("the existing record changed: %q, %v", row, err)
			}
			if has := onlineCount(t, db, `SELECT COUNT(*) FROM pg_class WHERE relnamespace=current_schema()::regnamespace AND relname='storetest_settings'`); has != 0 {
				t.Fatal("refusal wrote Ether migrations to the target")
			}
		})
	}
}

func TestPostgresRestoreBatchesKeepForeignKeysTogether(t *testing.T) {
	pgURL(t)
	db := OpenTest(t)
	ctx := t.Context()
	tables := []string{"storetest_child"}
	for i := 0; i < restoreStepTables; i++ {
		tables = append(tables, fmt.Sprintf("independent_%d", i))
	}
	tables = append(tables, "storetest_links")
	batches, err := restoreTableBatches(ctx, db, tables)
	if err != nil {
		t.Fatal(err)
	}
	if len(batches) != 2 || len(batches[0]) != restoreStepTables || len(batches[1]) != 2 ||
		batches[1][0] != "storetest_child" || batches[1][1] != "storetest_links" {
		t.Fatalf("linked tables split across restore batches: %v", batches)
	}
}

func TestPostgresTransferPendingMigrationCollisions(t *testing.T) {
	pgURL(t)
	ctx := t.Context()
	db := OpenTest(t)
	schema, err := postgresTransferSchema(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, statement string
	}{
		{"before_create", "CREATE TABLE before_create(id integer)"},
		{"libraries", "CREATE TABLE libraries(id integer)"},
		{"before_drop", "DROP TABLE IF EXISTS before_drop"},
		{"before_rename", "ALTER TABLE known_old_name RENAME TO before_rename"},
		{"rename_source", "ALTER TABLE rename_source RENAME TO new_name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := db.ExecContext(ctx, "CREATE TABLE "+tc.name+
				"(id int PRIMARY KEY); INSERT INTO "+tc.name+" VALUES (17)"); err != nil {
				t.Fatal(err)
			}
			regMu.Lock()
			saved := migrations
			migrations = append(append([]migration(nil), saved...), migration{
				component: "zz_transfer_collision", version: 1, sql: tc.statement,
			})
			regMu.Unlock()
			defer func() {
				regMu.Lock()
				migrations = saved
				regMu.Unlock()
			}()
			if err := checkPendingTransferNames(ctx, db, schema); err == nil || !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("pending migration did not identify the name it needs: %v", err)
			}
			if got := onlineCount(t, db, "SELECT id FROM "+tc.name); got != 17 {
				t.Fatalf("preflight changed an unrelated row: %d", got)
			}
		})
	}
}

func TestPostgresRestoreLeavesOtherTablesAlone(t *testing.T) {
	const invalid = `{"format":"ether-logical","version":1,"dialect":"postgres","migrations":{}}
{"table":"unknown_audit","columns":["id"],"types":["integer"]}
[1]
{"end":true,"tables":1,"rows":1}
`
	pgURL(t)
	source := OpenTest(t)
	seedLogical(t, source)
	var dump bytes.Buffer
	if err := ExportLogical(t.Context(), source, &dump); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"already-present", "added-after-interruption", "referencing-ether", "trigger-on-ether"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			db := OpenTest(t)
			if mode != "already-present" {
				stop := SimulateRestoreCrash(t)
				err := ImportLogical(ctx, db, strings.NewReader(invalid))
				stop()
				if err == nil || !strings.Contains(err.Error(), "unknown_audit") {
					t.Fatalf("failed to interrupt after the restore began: %v", err)
				}
			}
			foreign := "other_app"
			create := "CREATE TABLE other_app (id int PRIMARY KEY); INSERT INTO other_app VALUES (17)"
			if mode == "referencing-ether" {
				sibling, err := OpenPostgresMonitor(moveTestTarget(t))
				if err != nil {
					t.Fatal(err)
				}
				defer sibling.Close()
				schema, err := postgresTransferSchema(ctx, sibling)
				if err != nil {
					t.Fatal(err)
				}
				foreign = postgresTransferName(schema, "notes")
				create = fmt.Sprintf("CREATE TABLE %s (id int PRIMARY KEY, u bigint REFERENCES storetest_links(id) ON DELETE CASCADE); INSERT INTO %s VALUES (17,NULL)", foreign, foreign)
			}
			if _, err := db.ExecContext(ctx, create); err != nil {
				t.Fatal(err)
			}
			if mode == "trigger-on-ether" {
				if _, err := db.ExecContext(ctx, `CREATE FUNCTION external_cleanup() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN DELETE FROM other_app; RETURN NULL; END $$;
					CREATE TRIGGER external_cleanup AFTER TRUNCATE ON storetest_links FOR EACH STATEMENT EXECUTE FUNCTION external_cleanup()`); err != nil {
					t.Fatal(err)
				}
			}
			err := ImportLogical(ctx, db, bytes.NewReader(dump.Bytes()))
			switch mode {
			case "referencing-ether":
				if err == nil || !strings.Contains(err.Error(), "notes") || !strings.Contains(err.Error(), "linked to Ether") {
					t.Fatalf("refusal should name the linked table: %v", err)
				}
			case "trigger-on-ether":
				if err == nil || !strings.Contains(err.Error(), "external_cleanup") {
					t.Fatalf("refusal should name the linked trigger: %v", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				checkLogical(t, db)
			}
			var row int
			if err := db.QueryRowContext(ctx, "SELECT id FROM "+foreign).Scan(&row); err != nil || row != 17 {
				t.Fatalf("unrelated row changed: %d, %v", row, err)
			}
		})
	}
}

func TestAbortOnlineMoveStopsSourceCaptureWithTargetGone(t *testing.T) {
	f := newMoveFixture(t, 1)
	ctx := t.Context()
	move, err := OpenOnlineMove(ctx, OnlineMoveOptions{Source: f.src, TargetURL: f.target})
	if err != nil {
		t.Fatal(err)
	}
	move.Close()
	if _, err := f.src.ExecContext(ctx, `UPDATE move_parent SET v=42 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if n := onlineCount(t, f.src, "SELECT COUNT(*) FROM "+moveJournal); n == 0 {
		t.Fatal("the interrupted source did not record a change")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	gone := &url.URL{Scheme: "postgresql", Host: fmt.Sprintf("127.0.0.1:%d", port), Path: "/disposable", RawQuery: "sslmode=disable&connect_timeout=2"}
	if err := AbortOnlineMove(ctx, f.src, gone.String(), quietOnlineLog()); err == nil {
		t.Fatal("expected the configured test endpoint to be down")
	}
	if installed, err := MoveCaptureInstalled(ctx, f.src); err != nil || installed {
		t.Fatalf("source kept recording after terminal abort: %v, %v", installed, err)
	}
	if n := onlineCount(t, f.src, "SELECT COUNT(*) FROM "+moveJournal); n != 0 {
		t.Fatalf("discarded attempt left %d source records", n)
	}
	var val float64
	if err := f.src.QueryRowContext(ctx, "SELECT v FROM move_parent WHERE id=1").Scan(&val); err != nil || val != 42 {
		t.Fatalf("abort lost source data: %v, %v", val, err)
	}
}

func TestPostgresMoveAbortDoesNotMigrate(t *testing.T) {
	f := newMoveFixture(t, 1)
	ctx := t.Context()
	target := moveTestTarget(t)
	db, err := sql.Open(PostgresDriverName, target)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := AbortOnlineMove(ctx, f.src, target, quietOnlineLog()); err != nil {
		t.Fatal(err)
	}
	if has := onlineCount(t, db, `SELECT COUNT(*) FROM pg_class WHERE relnamespace=current_schema()::regnamespace AND relname='schema_migrations'`); has != 0 {
		t.Fatal("terminal cleanup ran the target's migrations")
	}
}
