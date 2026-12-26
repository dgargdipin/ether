package store

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
)

// Split migrations on SQLite.
//
// An online open (online_upgrade.go) builds an index-only migration after
// the server listens. A migration that also adds a column, a table or a
// trigger, and builds a plain index on a table it does not create, is split
// the same way PostgreSQL splits it (postgres_online_split.go):
//
//   - Its other statements run before listening, once, in one transaction
//     that also marks it begun (a schema_migration_progress row whose cursor
//     is sqliteSplitBegun).
//   - Its plain indexes are an index-only step (onlineIndexes) that builds
//     them after listening, through a table swap when the table is large
//     (sqlite_table_swap.go), and records the migration once they are in.
//   - A restart finds the row and leaves out the part already run. An
//     offline open of a begun migration builds the indexes inline.
//
// The migration keeps its place, applied whole, when its own other
// statements or a later migration name one of the indexes or take away what
// one is built on (keepsItsPlace), and when it waits for an earlier step
// that is not index-only. It also keeps it when one of its other statements
// reads or writes rows and may need an index to do so without reading the
// table whole: the statement names a table one of the indexes is on, or it
// writes a table with a trigger, declared in the migration or already in
// the database, that names one (sqliteSplitRowsNeedIndexes). A unique index is never left out: writers rely on
// it for conflicts the moment it is declared.

// sqliteSplitBegun is the cursor of a split migration whose part before
// listening has run. It is PostgreSQL's (postgresSplitBegun): a database is
// only ever opened by one engine.
const sqliteSplitBegun = postgresSplitBegun

// sqliteSplit is a migration an online open applies in two parts.
type sqliteSplit struct {
	schema []string // the statements run before listening, triggers whole
	ops    []onlineIndexOp
	// written lists, in lower case, the tables the row statements of
	// schema write; "" stands for a statement whose table is not read
	// from its text.
	written []string
}

var (
	splitRowStatement = regexp.MustCompile(`(?is)^\s*(INSERT|UPDATE|DELETE|REPLACE|WITH|SELECT)\b`)
	splitWrittenTable = regexp.MustCompile(`(?is)^\s*(?:INSERT(?:\s+OR\s+[a-z]+)?\s+INTO|REPLACE\s+INTO|UPDATE(?:\s+OR\s+[a-z]+)?|DELETE\s+FROM)\s+"?([A-Za-z_][A-Za-z_0-9]*)"?`)
	splitTriggerTable = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:TEMP\s+|TEMPORARY\s+)?TRIGGER\s+(?:IF\s+NOT\s+EXISTS\s+)?"?[A-Za-z_][A-Za-z_0-9]*"?\s+.*?\bON\s+"?([A-Za-z_][A-Za-z_0-9]*)"?`)
)

// mentionsIndexedTable reports whether text, in lower case, names a table
// one of ops is built on.
func mentionsIndexedTable(text string, ops []onlineIndexOp) bool {
	for _, op := range ops {
		if !op.drop && mentionsIdentifier(text, strings.ToLower(op.table)) {
			return true
		}
	}
	return false
}

// sqliteSplitRowsNeedIndexes reports whether a row statement of the part
// before listening may need one of the split indexes: through a trigger
// already in the database on a table it writes. What the migration itself
// declares is read by sqliteSplitOf.
func sqliteSplitRowsNeedIndexes(ctx context.Context, q queryer, split sqliteSplit) (bool, error) {
	for _, table := range split.written {
		query, args := `SELECT COALESCE(sql,'') FROM main.sqlite_schema WHERE type='trigger'`, []any{}
		if table != "" {
			query, args = query+` AND tbl_name=? COLLATE NOCASE`, []any{table}
		}
		rows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			return false, err
		}
		for rows.Next() {
			var body string
			if err := rows.Scan(&body); err != nil {
				rows.Close()
				return false, err
			}
			if mentionsIndexedTable(strings.ToLower(body), split.ops) {
				rows.Close()
				return true, nil
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return false, err
		}
	}
	return false, nil
}

// sqliteSplitOf reads m's SQLite script as the part an online open applies
// before listening and the plain indexes it builds on tables it does not
// create. ok is false when m is index-only, applied by Go code, chunked, or
// builds no such index, or when its own other statements need one of them.
func sqliteSplitOf(m migration) (split sqliteSplit, ok bool) {
	if m.sqliteApply != nil || m.sqliteChunk != nil || m.sqliteRepair != nil || len(m.sqliteIndexes) != 0 ||
		m.sqliteSchema != "" || onlineIndexOps(m) != nil {
		return sqliteSplit{}, false
	}
	statements := topLevelStatements(m.sqlFor(SQLite))
	created := map[string]bool{}
	for _, statement := range statements {
		if match := postgresCreateTable.FindStringSubmatch(statement); match != nil {
			created[strings.ToLower(match[1])] = true
		}
	}
	built := map[string]bool{}
	for _, statement := range statements {
		if match := onlineCreateIndex.FindStringSubmatch(statement); match != nil {
			shape := indexShape(match[3])
			table := indexTable(shape)
			if table != "" && !created[strings.ToLower(table)] {
				name := strings.ToLower(match[2])
				if built[name] {
					return sqliteSplit{}, false
				}
				built[name] = true
				split.ops = append(split.ops, onlineIndexOp{
					name: match[2], sql: "CREATE INDEX IF NOT EXISTS " + match[2] + " " + match[3],
					strict: match[1] == "", shape: shape, table: table,
				})
				continue
			}
		}
		split.schema = append(split.schema, statement)
	}
	if len(split.ops) == 0 || scriptsNeedIndexes(split.ops, []string{strings.ToLower(strings.Join(split.schema, ";\n"))}) {
		return sqliteSplit{}, false
	}
	// Row statements, and the triggers the migration puts on what they
	// write, must not read a table the indexes are on.
	triggers := map[string][]string{}
	for _, statement := range split.schema {
		if match := splitTriggerTable.FindStringSubmatch(statement); match != nil {
			table := strings.ToLower(match[1])
			triggers[table] = append(triggers[table], strings.ToLower(statement))
		}
	}
	for _, statement := range split.schema {
		if !splitRowStatement.MatchString(statement) {
			continue
		}
		if mentionsIndexedTable(strings.ToLower(statement), split.ops) {
			return sqliteSplit{}, false
		}
		target := ""
		if match := splitWrittenTable.FindStringSubmatch(statement); match != nil {
			target = strings.ToLower(match[1])
		}
		split.written = append(split.written, target)
		for table, bodies := range triggers {
			if target != "" && table != target {
				continue
			}
			for _, body := range bodies {
				if mentionsIndexedTable(body, split.ops) {
					return sqliteSplit{}, false
				}
			}
		}
	}
	return split, true
}

// sqliteSplitBegunFor reports whether the part of m before listening has
// run: an online open began it as a split migration.
func sqliteSplitBegunFor(ctx context.Context, q queryer, m migration) (bool, error) {
	var exists bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE type='table' AND name='schema_migration_progress')`).Scan(&exists); err != nil || !exists {
		return false, err
	}
	var cursor string
	err := q.QueryRowContext(ctx, `SELECT cursor FROM schema_migration_progress WHERE component=? AND version=?`,
		m.component, m.version).Scan(&cursor)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return cursor == sqliteSplitBegun, err
}

// finishRetiredSplit records a migration that an earlier release began in two
// parts and whose second part, its indexes, is retired: nothing of it is left
// to do, and its first part must not run again. It reports whether m was one.
func finishRetiredSplit(ctx context.Context, tx *sql.Tx, m migration) (bool, error) {
	if begun, err := sqliteSplitBegunFor(ctx, tx, m); err != nil || !begun {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM schema_migration_progress WHERE component=? AND version=?`, m.component, m.version); err != nil {
		return false, err
	}
	return true, recordSQLiteMigration(ctx, tx, m)
}

// beginSQLiteSplit runs the part of a split migration before listening and
// marks it begun, in one transaction.
func beginSQLiteSplit(ctx context.Context, db *sql.DB, m migration, split sqliteSplit) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := dropSwapsHolding(ctx, tx, createdIndexNames(m)); err != nil {
		return err
	}
	for _, statement := range split.schema {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, createMigrationProgress); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migration_progress(component,version,cursor) VALUES(?,?,?)
		ON CONFLICT(component,version) DO UPDATE SET cursor=excluded.cursor`, m.component, m.version, sqliteSplitBegun); err != nil {
		return err
	}
	if err := analyseNewIndexes(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// finishSQLiteSplitInline builds, in tx, the indexes of a split migration
// whose part before listening has run, and clears its mark: what an offline
// open does with a migration an online one began. The caller records it.
func finishSQLiteSplitInline(ctx context.Context, tx *sql.Tx, m migration, split sqliteSplit) error {
	if err := dropSwapsHolding(ctx, tx, createdIndexNames(m)); err != nil {
		return err
	}
	done, err := indexOpsDone(ctx, tx, split.ops)
	if err != nil {
		return err
	}
	for i, op := range split.ops {
		if done[i] {
			continue
		}
		if _, err := tx.ExecContext(ctx, op.sql); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM schema_migration_progress WHERE component=? AND version=?`, m.component, m.version)
	return err
}
