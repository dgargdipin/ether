package store

import (
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Retired indexes.
//
// An index costs every save of its table, disk space and upgrade time, so
// one that no page needs is retired. The migrations that created it stay as
// they were released: what changes is how they are read. sqlFor leaves out
// every statement that creates or drops a retired index, so a database that
// never had it never builds it, and the rest of the migration and its
// receipt are what they always were. RetireIndexes registers the migration
// that drops the copy an existing database holds, one index per step.
//
// Go code that creates an index passes its script through WithoutRetired.

// RetiredIndex is an index Ether no longer keeps.
type RetiredIndex struct {
	Name string
	// Only limits the retirement to one engine, "" for both. Two indexes
	// can be the same on SQLite and differ in collation on PostgreSQL.
	Only Dialect
}

// The retired names have a lock of their own: registration reads scripts
// (sqlFor) while it holds regMu.
var (
	retiredIndexMu sync.RWMutex
	retiredIndexes = map[Dialect]map[string]bool{SQLite: {}, Postgres: {}}
)

// RetireIndexes retires indexes and registers component's migration version
// that drops them. The component must be one the previous release already
// had: an older node of a cluster then sees the schema ahead of it and does
// not build them again (schemaCurrent).
func RetireIndexes(component string, version int, indexes ...RetiredIndex) {
	if len(indexes) == 0 || version < 2 {
		panic("store: RetireIndexes requires an index and a component the previous release had")
	}
	drops := map[Dialect][]string{}
	retiredIndexMu.Lock()
	for _, index := range indexes {
		if !postgresIndexIdent.MatchString(index.Name) {
			retiredIndexMu.Unlock()
			panic("store: RetireIndexes: invalid index name " + index.Name)
		}
		for _, d := range []Dialect{SQLite, Postgres} {
			if index.Only != "" && index.Only != d {
				continue
			}
			if retiredIndexes[d][index.Name] {
				retiredIndexMu.Unlock()
				panic("store: index " + index.Name + " is already retired")
			}
			retiredIndexes[d][index.Name] = true
			drops[d] = append(drops[d], index.Name)
		}
	}
	retiredIndexMu.Unlock()
	script := func(d Dialect) string {
		if len(drops[d]) == 0 {
			return "SELECT 1;"
		}
		return "DROP INDEX IF EXISTS " + strings.Join(drops[d], ";\nDROP INDEX IF EXISTS ") + ";"
	}
	Register(component, version, script(SQLite))
	RegisterDialect(component, version, Postgres, script(Postgres))
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		if migrations[i].component == component && migrations[i].version == version {
			migrations[i].pgIndexDrops = slices.Clone(drops[Postgres])
			migrations[i].retires = true
			return
		}
	}
}

// IndexRetired reports whether the index is retired on dialect d.
func IndexRetired(d Dialect, name string) bool {
	retiredIndexMu.RLock()
	defer retiredIndexMu.RUnlock()
	return retiredIndexes[d][name]
}

var indexStatementStart = regexp.MustCompile(`(?i)\b(?:CREATE\s+(?:UNIQUE\s+)?|DROP\s+)INDEX\s+(?:CONCURRENTLY\s+)?(?:IF\s+(?:NOT\s+)?EXISTS\s+)?"?([A-Za-z_][A-Za-z_0-9]*)"?`)

// retiredScripts remembers what WithoutRetired answered: planning an upgrade
// reads every migration's script many times.
var retiredScripts sync.Map // retiredScript -> string

type retiredScript struct {
	dialect Dialect
	script  string
}

// WithoutRetired is script without the statements that create or drop an
// index retired on d. Everything else in it stays byte for byte. The names
// are registered by init functions, before anything asks.
func WithoutRetired(d Dialect, script string) string {
	key := retiredScript{d, script}
	if out, ok := retiredScripts.Load(key); ok {
		return out.(string)
	}
	out := withoutRetired(d, script)
	retiredScripts.Store(key, out)
	return out
}

func withoutRetired(d Dialect, script string) string {
	var out strings.Builder
	rest, changed := script, false
	for {
		match := indexStatementStart.FindStringSubmatchIndex(rest)
		if match == nil {
			break
		}
		if !IndexRetired(d, rest[match[2]:match[3]]) {
			out.WriteString(rest[:match[1]])
			rest = rest[match[1]:]
			continue
		}
		changed = true
		out.WriteString(rest[:match[0]])
		rest = afterStatement(rest[match[1]:])
	}
	if !changed {
		return script
	}
	out.WriteString(rest)
	if len(sqlStatements(out.String())) == 0 {
		return "SELECT 1;"
	}
	return out.String()
}

// afterStatement is what follows the statement text begins inside: a
// semicolon in a literal or a comment does not end it.
func afterStatement(text string) string {
	at := 0
	for _, part := range splitSQL(text) {
		if part.code {
			if i := strings.IndexByte(part.text, ';'); i >= 0 {
				return text[at+i+1:]
			}
		}
		at += len(part.text)
	}
	return ""
}
