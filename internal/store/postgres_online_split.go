package store

import (
	"context"
	"database/sql"
	"regexp"
	"strings"
)

// Online upgrades on PostgreSQL.
//
// A PostgreSQL server that opens an existing database (Options
// DeferPostgresIndexes) applies its pending migrations in one transaction
// before it listens. What in a migration follows the size of the data is
// left out of that transaction and finished after the server listens, as
// SQLite's online upgrade does (online_upgrade.go):
//
//   - A plain CREATE INDEX on a table the migration does not create itself
//     is built after listening, CREATE INDEX CONCURRENTLY under a name of
//     its own, by RunDeferredPostgresIndexes, which renames it and records
//     the migration in one short transaction. CONCURRENTLY lets every
//     writer carry on while it reads the table, which is why PostgreSQL
//     needs no table swap (sqlite_table_swap.go).
//   - The rest of the migration, its tables, columns, functions, triggers
//     and views, runs before listening, once: a row in
//     schema_migration_progress (postgresSplitBegun) says it did, and the
//     migration is recorded in schema_migrations only when its indexes are
//     in. A restart, or an offline open, finds the row and builds only the
//     indexes.
//
// A migration keeps its place, applied whole before listening, when its
// script or a later one was written to run after the indexes exist: one
// names an index (a DROP, a rename, a comment), or drops or renames the
// table or a column an index is built on (keepsItsPlace). A unique index
// is never left out: writers rely on it for conflicts the moment it is
// declared. The release guard (TestUpgradeFromReleaseWorkBeforeListening
// IsConstantPostgres) fails what still grows with the library.

// postgresSplitBegun is the cursor of a split migration whose part before
// listening has run.
const postgresSplitBegun = "schema"

var (
	postgresCreateTable = regexp.MustCompile(`(?is)^CREATE\s+(?:UNLOGGED\s+)?TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?"?([A-Za-z_][A-Za-z_0-9]*)"?`)
	postgresDropIndex   = regexp.MustCompile(`(?is)^DROP\s+INDEX\s+(?:IF\s+EXISTS\s+)?"?([A-Za-z_][A-Za-z_0-9]*)"?\s*$`)
)

// postgresSplit is a migration an online open applies in two parts.
type postgresSplit struct {
	// schema is the script of the part before listening, "" when there is
	// none (an index-only migration).
	schema  string
	indexes []upgradeIndex
}

// postgresSplitOf reads m's PostgreSQL script as the part an online open
// applies before listening and the index work it leaves for afterwards: the
// plain indexes it builds on tables it does not create, and the indexes it
// drops. followers holds, in lower case, what each later migration runs
// before listening (postgresSplitPlan). ok is false when m is applied whole.
func postgresSplitOf(m migration, followers []string) (split postgresSplit, ok bool) {
	if m.pgApply != nil || m.pgChunk != nil || m.pgTrigram != nil || len(m.pgIndexDrops) != 0 || len(deferredPostgresIndexes(m)) != 0 {
		return postgresSplit{}, false
	}
	statements := sqlStatements(m.sqlFor(Postgres))
	created := map[string]bool{}
	for _, statement := range statements {
		if match := postgresCreateTable.FindStringSubmatch(statement); match != nil {
			created[strings.ToLower(match[1])] = true
		}
	}
	type kept struct {
		statement string
		drop      string // the index a DROP INDEX names
	}
	var schema []kept
	var ops []onlineIndexOp
	built := map[string]bool{}
	for _, statement := range statements {
		if match := upgradeIndexDDL.FindStringSubmatch(statement); match != nil {
			shape := indexShape("ON " + match[3])
			table := indexTable(shape)
			if table != "" && !created[strings.ToLower(table)] {
				name := strings.ToLower(match[2])
				if built[name] {
					return postgresSplit{}, false
				}
				built[name] = true
				ops = append(ops, onlineIndexOp{name: match[2], shape: shape, table: table})
				split.indexes = append(split.indexes, upgradeIndex{name: match[2], definition: match[3], optional: match[1] != ""})
				continue
			}
		}
		k := kept{statement: statement}
		if match := postgresDropIndex.FindStringSubmatch(statement); match != nil {
			k.drop = strings.ToLower(match[1])
		}
		schema = append(schema, k)
	}
	if len(ops) == 0 {
		return postgresSplit{}, false
	}
	// A DROP INDEX of a name the migration builds again is the replacement
	// of that index: the old one serves until the new one takes its name.
	// Any other DROP INDEX follows the builds, after listening too, so that
	// an index this migration or an earlier one put in, and a later one
	// replaces, serves until its replacement is there.
	var rest []string
	for _, k := range schema {
		switch {
		case k.drop != "" && built[k.drop]:
			for i := range split.indexes {
				if strings.EqualFold(split.indexes[i].name, k.drop) {
					split.indexes[i].replace = true
				}
			}
		case k.drop != "":
			ops = append(ops, onlineIndexOp{name: k.drop, drop: true})
			split.indexes = append(split.indexes, upgradeIndex{name: k.drop, drop: true})
		default:
			rest = append(rest, k.statement)
		}
	}
	split.schema = strings.Join(rest, ";\n")
	if split.schema != "" {
		split.schema += ";"
	}
	// Neither what runs before listening nor what a later migration runs
	// then may need the indexes, or the absence of the dropped ones.
	if scriptsNeedIndexes(ops, append([]string{strings.ToLower(split.schema)}, followers...)) {
		return postgresSplit{}, false
	}
	return split, true
}

// scriptsNeedIndexes is keepsItsPlace over scripts in lower case.
func scriptsNeedIndexes(ops []onlineIndexOp, scripts []string) bool {
	for _, script := range scripts {
		if script == "" {
			continue
		}
		for _, op := range ops {
			if mentionsIdentifier(script, strings.ToLower(op.name)) {
				return true
			}
		}
		for _, change := range tableChanges(script) {
			for _, op := range ops {
				if op.drop || !strings.EqualFold(op.table, change.table) {
					continue
				}
				if change.column == "" || mentionsIdentifier(op.shape, change.column) {
					return true
				}
			}
		}
	}
	return false
}

// postgresSplitPlan decides which of all, the registered migrations in
// their order, an online open splits. It reads the registry alone, so the
// open and RunDeferredPostgresIndexes decide alike. Each migration is held
// to what the ones after it run before listening: all of a migration that
// is applied whole, only the first part of a split one, and nothing of one
// an online open leaves whole to RunDeferredPostgresIndexes (the optional
// index sets and index drops, and every migration of a chunked component
// and of the components registered after one), which finishes migrations
// in their order.
func postgresSplitPlan(all []migration) map[migrationVersion]postgresSplit {
	_, chunked := splitPostgresChunkMigrations(all)
	late := make(map[migrationVersion]bool, len(chunked))
	for _, m := range chunked {
		late[migrationVersion{m.component, m.version}] = true
	}
	splits := map[migrationVersion]postgresSplit{}
	before := make([]string, len(all))
	for i := len(all) - 1; i >= 0; i-- {
		m := all[i]
		key := migrationVersion{m.component, m.version}
		if late[key] || len(deferredPostgresIndexes(m)) != 0 {
			continue
		}
		// A SQLite-only retirement has no PostgreSQL schema dependencies.
		// Its SQLite DROP names must not keep PostgreSQL builds before listen.
		if m.retires && len(m.pgIndexDrops) == 0 {
			continue
		}
		if split, ok := postgresSplitOf(m, before[i+1:]); ok {
			splits[key] = split
			before[i] = strings.ToLower(split.schema)
			continue
		}
		before[i] = strings.ToLower(m.sqlFor(Postgres) + "\n;\n" + m.sqliteNames())
	}
	return splits
}

// postgresSplitsBegun reads the split migrations whose part before
// listening has run.
func postgresSplitsBegun(ctx context.Context, q Querier) (map[migrationVersion]bool, error) {
	var exists bool
	if err := q.QueryRowContext(ctx, `SELECT to_regclass('schema_migration_progress') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT component, version FROM schema_migration_progress WHERE cursor=?`, postgresSplitBegun)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	begun := map[migrationVersion]bool{}
	for rows.Next() {
		var v migrationVersion
		if err := rows.Scan(&v.component, &v.version); err != nil {
			return nil, err
		}
		begun[v] = true
	}
	return begun, rows.Err()
}

// beginPostgresSplit runs the part of a split migration before listening and
// marks it as run, in the open's transaction.
func beginPostgresSplit(ctx context.Context, tx *sql.Tx, m migration, split postgresSplit) error {
	if split.schema != "" {
		if _, err := tx.ExecContext(ctx, split.schema); err != nil {
			return err
		}
	}
	if err := ensurePostgresMigrationProgress(ctx, tx); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO schema_migration_progress(component,version,cursor) VALUES(?,?,?)
		ON CONFLICT(component,version) DO UPDATE SET cursor=excluded.cursor`, m.component, m.version, postgresSplitBegun)
	return err
}

// finishPostgresSplitInline builds the indexes of a split migration whose
// part before listening has run, in tx, and records it: what an offline
// open does with a migration an online one began.
func finishPostgresSplitInline(ctx context.Context, tx *sql.Tx, m migration, split postgresSplit) error {
	for _, index := range split.indexes {
		// A build after listening that was cut off leaves its own name.
		if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS `+upgradeIndexName(index.name)); err != nil {
			return err
		}
		create := `CREATE INDEX `
		if index.optional {
			create = `CREATE INDEX IF NOT EXISTS `
		}
		if index.replace || index.drop {
			if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS `+index.name); err != nil {
				return err
			}
		}
		if index.drop {
			continue
		}
		if _, err := tx.ExecContext(ctx, create+index.name+` ON `+index.definition); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM schema_migration_progress WHERE component=? AND version=?`, m.component, m.version)
	return err
}
