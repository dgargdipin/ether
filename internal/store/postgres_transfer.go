package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

type postgresTransferSchemaKey struct{}

// PostgresTransferConflict identifies an object the owner must resolve before
// a move or restore can proceed. Name comes from the inspected schema.
type PostgresTransferConflict struct{ Name string }

func (e *PostgresTransferConflict) Error() string {
	return fmt.Sprintf("PostgreSQL object %s conflicts with the transfer", e.Name)
}

func postgresTransferSchema(ctx context.Context, q queryer) (string, error) {
	var schema string
	err := q.QueryRowContext(ctx, `SELECT COALESCE(current_schema(),'')`).Scan(&schema)
	if err == nil && schema == "" {
		err = errors.New("store: the PostgreSQL target schema does not exist")
	}
	return schema, err
}

func postgresTransferName(schema, table string) string {
	return quoteIdent(schema) + "." + quoteIdent(table)
}

func postgresTransferTable(name string) bool {
	switch name {
	case "schema_migrations", freshInstallMarker, logicalRestoreState, logicalRestoreIndexes,
		logicalImportReceipts, moveStateTable, moveTablesTable, moveKeysTable:
		return true
	}
	return postgresTransferTables[name]
}

func checkPostgresTransferTarget(ctx context.Context, q queryer) (string, error) {
	schema, err := postgresTransferSchema(ctx, q)
	if err != nil {
		return "", err
	}
	rows, err := q.QueryContext(ctx, `SELECT c.relname,c.relkind='r' AND NOT EXISTS(
		SELECT 1 FROM pg_inherits i WHERE i.inhparent=c.oid OR i.inhrelid=c.oid) AND NOT EXISTS(
		SELECT 1 FROM pg_depend d WHERE d.classid='pg_class'::regclass AND d.objid=c.oid
			AND d.refclassid='pg_extension'::regclass AND d.deptype='e')
		FROM pg_class c WHERE c.relnamespace=current_schema()::regnamespace ORDER BY c.relname`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var first string
	var ledger bool
	for rows.Next() {
		var name string
		var ordinary bool
		if err := rows.Scan(&name, &ordinary); err != nil {
			return "", err
		}
		if !postgresTransferTable(name) {
			continue
		}
		if !ordinary {
			return "", transferCollision(schema, name)
		}
		if name == "schema_migrations" {
			ledger = true
		} else if first == "" {
			first = name
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if !ledger {
		if first != "" {
			return "", transferCollision(schema, first)
		}
		return schema, nil
	}
	var shape string
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(string_agg(attname||':'||
		format_type(atttypid,atttypmod), ',' ORDER BY attnum),'') FROM pg_attribute
		WHERE attrelid=to_regclass(?) AND attnum>0 AND NOT attisdropped`, postgresTransferName(schema, "schema_migrations")).Scan(&shape); err != nil {
		return "", err
	}
	if shape != "component:text,version:bigint" {
		return "", transferCollision(schema, "schema_migrations")
	}
	receipts, err := appliedMigrations(ctx, q)
	if err != nil {
		return "", err
	}
	for name, version := range KnownMigrations() {
		if receipts[name] > 0 && receipts[name] <= version {
			if err := checkPostgresTransferLinks(ctx, q); err != nil {
				return "", err
			}
			return schema, checkPostgresTransferTriggers(ctx, q)
		}
	}
	return "", transferCollision(schema, "schema_migrations")
}

func transferCollision(schema, name string) error {
	return fmt.Errorf("target has no matching Ether migration records: %w", &PostgresTransferConflict{Name: postgresTransferName(schema, name)})
}

// CheckPostgresTransferDestination checks whether a destination can run
// Ether's migrations, before the move opens it for writes.
func CheckPostgresTransferDestination(ctx context.Context, db *sql.DB) error {
	_, err := checkPostgresTransferDestination(ctx, db)
	return err
}

func checkPostgresTransferDestination(ctx context.Context, q queryer) (string, error) {
	schema, err := checkPostgresTransferTarget(ctx, q)
	if err != nil {
		return "", err
	}
	return schema, checkPendingTransferNames(ctx, q, schema)
}

var transferTableDDL = regexp.MustCompile(`(?is)^(CREATE|DROP|ALTER)\s+(?:UNLOGGED\s+)?TABLE\s+(?:IF\s+(?:NOT\s+)?EXISTS\s+)?"?([a-z_][a-z_0-9]*)"?(?:\s+RENAME\s+TO\s+"?([a-z_][a-z_0-9]*)"?)?`)

// The current allowlist deliberately omits retired tables. An earlier
// migration can still need a name during setup, even if it later drops
// the table. Protect any such name occupied independently of that history.
func checkPendingTransferNames(ctx context.Context, q queryer, schema string) error {
	rows, err := q.QueryContext(ctx, `SELECT relname FROM pg_class WHERE relnamespace=current_schema()::regnamespace
		AND relkind IN ('r','p','f','v','m')`)
	if err != nil {
		return err
	}
	defer rows.Close()
	occupied := map[string]bool{}
	var ledger bool
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		if name == "schema_migrations" {
			ledger = true
		}
		occupied[name] = true
	}
	if err := rows.Err(); err != nil || len(occupied) == 0 {
		return err
	}
	applied := map[string]bool{}
	if ledger {
		receipts, err := migrationList(ctx, q)
		if err != nil {
			return err
		}
		for _, receipt := range receipts {
			applied[receipt] = true
		}
	}
	created := map[string]bool{}
	for _, step := range pendingFor(ctx) {
		recorded := applied[step.component+"/"+strconv.Itoa(step.version)]
		for _, stmt := range sqlStatements(step.sqlFor(Postgres)) {
			ddl := transferTableDDL.FindStringSubmatch(stmt)
			if ddl == nil {
				continue
			}
			name, renamed := strings.ToLower(ddl[2]), strings.ToLower(ddl[3])
			if !recorded && ((occupied[name] && !created[name]) || (renamed != "" && occupied[renamed] && !created[renamed])) {
				if renamed != "" && occupied[renamed] && !created[renamed] {
					name = renamed
				}
				return fmt.Errorf("a pending Ether migration needs this name: %w", &PostgresTransferConflict{Name: postgresTransferName(schema, name)})
			}
			switch strings.ToUpper(ddl[1]) {
			case "CREATE":
				created[name] = true
			case "DROP":
				delete(created, name)
			case "ALTER":
				if renamed != "" {
					created[renamed] = created[name]
					delete(created, name)
				}
			}
		}
	}
	return nil
}

// A move and a restore also replace individual seed rows. Check incoming
// links before those deletes can invoke a foreign table's referential action.
func checkPostgresTransferLinks(ctx context.Context, q queryer) error {
	rows, err := q.QueryContext(ctx, `SELECT c.relname,p.relname,c.relnamespace=p.relnamespace,n.nspname
		FROM pg_constraint f JOIN pg_class c ON c.oid=f.conrelid JOIN pg_class p ON p.oid=f.confrelid
		JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE f.contype='f' AND p.relnamespace=current_schema()::regnamespace`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var child, parent, schema string
		var local bool
		if err := rows.Scan(&child, &parent, &local, &schema); err != nil {
			return err
		}
		if postgresTransferTables[parent] && (!local || !postgresTransferTables[child]) {
			return linkedPostgresTable(postgresTransferName(schema, child))
		}
	}
	return rows.Err()
}

func linkedPostgresTable(name string) error {
	return fmt.Errorf("another program's table is linked to Ether: %w", &PostgresTransferConflict{Name: name})
}

func checkPostgresTransferTriggers(ctx context.Context, q queryer) error {
	rows, err := q.QueryContext(ctx, `SELECT c.relname,t.tgname FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid
		WHERE c.relnamespace=current_schema()::regnamespace AND NOT t.tgisinternal AND t.tgenabled<>'D'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var table, name string
		if err := rows.Scan(&table, &name); err != nil {
			return err
		}
		if postgresTransferTables[table] && name != moveAccountTrigger && !postgresTransferTriggers[table+":"+name] {
			return fmt.Errorf("another program's trigger is attached to Ether: %w", &PostgresTransferConflict{Name: postgresTransferName(table, name)})
		}
	}
	return rows.Err()
}

func restrictPostgresTransfer(err error, table string) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "0A000" || pgErr.Code == "2BP01") {
		return errors.Join(linkedPostgresTable(table), err)
	}
	return err
}
