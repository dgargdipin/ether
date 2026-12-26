package store

import (
	"regexp"
	"strings"
)

// MigrationScript describes one registered migration as an upgrade treats it
// on each engine. Tests use it to hold new migrations to the rule that
// nothing reads or writes rows in proportion to a table before the server
// listens.
type MigrationScript struct {
	Component string
	Version   int
	// Released migrations are the ones the database held before the upgrade.
	// What an upgrade does with a migration is said of the others.
	Released bool

	// Statements is the SQLite script split at its top-level semicolons,
	// with every trigger kept whole. It runs in one transaction before the
	// server listens, unless one of the three fields below is set. Of a
	// migration an online open splits, it is the statements other than the
	// plain indexes built after listening (sqlite_online_split.go).
	Statements []string
	// Chunked migrations run in chunks, and only the first of them before
	// the server listens.
	Chunked bool
	// Coded migrations are applied by Go code in place of the script.
	Coded bool
	// IndexOnly migrations create and drop plain indexes and nothing else,
	// and nothing the upgrade applies after them names one of those indexes
	// or takes away what one of them is built on. An online upgrade builds
	// them after the server listens.
	IndexOnly bool

	// Postgres is the PostgreSQL script split at its top-level semicolons.
	// It runs in the upgrade transaction before the server listens, unless
	// one of the two fields below is set. For a migration split by an online
	// open, it contains only the startup statements (postgres_online_split.go).
	Postgres []string
	// PostgresCoded migrations are applied by Go code in place of the script.
	PostgresCoded bool
	// PostgresDeferred migrations are finished after the server listens
	// (RunDeferredPostgresIndexes): the backfills that run in chunks, the
	// rest of their components and of the components registered after
	// those, and the indexes that are built without locking their table.
	PostgresDeferred bool
}

// MigrationScripts lists every registered migration in the order a database
// applies them, as the upgrade of a database that holds each component at
// its version in since treats it. A component that since leaves out is new
// to that database.
func MigrationScripts(since map[string]int) []MigrationScript {
	ms := registered()
	_, chunked := splitPostgresChunkMigrations(ms)
	postgresSplits := postgresSplitPlan(ms)
	late := make(map[migrationVersion]bool, len(chunked))
	for _, m := range chunked {
		late[migrationVersion{m.component, m.version}] = true
	}
	var left []migration
	for _, m := range ms {
		if m.version > since[m.component] {
			left = append(left, m)
		}
	}
	out := make([]MigrationScript, 0, len(ms))
	for _, m := range ms {
		script := MigrationScript{
			Component: m.component, Version: m.version,
			Released:         m.version <= since[m.component],
			Statements:       topLevelStatements(m.sqlFor(SQLite)),
			Chunked:          m.sqliteChunk != nil,
			Coded:            m.sqliteApply != nil,
			Postgres:         sqlStatements(m.sqlFor(Postgres)),
			PostgresCoded:    m.pgApply != nil,
			PostgresDeferred: late[migrationVersion{m.component, m.version}] || len(deferredPostgresIndexes(m)) != 0,
		}
		if !script.Released {
			if split, ok := postgresSplits[migrationVersion{m.component, m.version}]; ok {
				script.Postgres = sqlStatements(split.schema)
			}
			// An online upgrade applies an index-only migration in its place
			// when one it has left to apply was written to run after it
			// (admit).
			left = left[1:]
			ops := onlineIndexOps(m)
			script.IndexOnly = len(ops) != 0 && !keepsItsPlace(m, ops, left)
			// A split migration runs only its other statements before
			// listening (sqlite_online_split.go).
			if split, ok := sqliteSplitOf(m); ok && !keepsItsPlace(m, split.ops, left) {
				script.Statements = split.schema
			}
		}
		out = append(out, script)
	}
	return out
}

var createTriggerStatement = regexp.MustCompile(`(?is)^CREATE\s+(TEMP\s+|TEMPORARY\s+)?TRIGGER\b`)

// topLevelStatements is sqlStatements with the statements of each trigger
// put back together.
func topLevelStatements(script string) []string {
	pieces := sqlStatements(script)
	out := make([]string, 0, len(pieces))
	for i := 0; i < len(pieces); i++ {
		statement := pieces[i]
		if createTriggerStatement.MatchString(statement) {
			for i+1 < len(pieces) && !strings.EqualFold(pieces[i], "END") {
				i++
				statement += "; " + pieces[i]
			}
		}
		out = append(out, statement)
	}
	return out
}
