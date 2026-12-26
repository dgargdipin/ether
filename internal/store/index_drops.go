package store

import (
	"regexp"
	"slices"
)

// IndexDrop is an index a registered migration drops by name: in its
// statements, its SQLite schema changes or RegisterPostgresIndexDrop.
// CreatedBy lists the components whose registered statements create an
// index of that name; it is empty when none does (Go code built it).
type IndexDrop struct {
	Component string
	Version   int
	Index     string
	CreatedBy []string
}

var (
	createIndexName = regexp.MustCompile(`(?i)\bCREATE\s+(?:UNIQUE\s+)?INDEX\s+(?:CONCURRENTLY\s+)?(?:IF\s+NOT\s+EXISTS\s+)?"?([A-Za-z_][A-Za-z_0-9]*)"?`)
	dropIndexName   = regexp.MustCompile(`(?i)\bDROP\s+INDEX\s+(?:CONCURRENTLY\s+)?(?:IF\s+EXISTS\s+)?"?([A-Za-z_][A-Za-z_0-9]*)"?`)
)

// RegisteredIndexDrops lists every index a registered migration drops, with
// the components that create it. An index another component created must
// be dropped in a new version of that component: an older node of a
// cluster tells only from the ledger that a newer release changed a
// component's schema (schemaCurrent), and otherwise rebuilds what the
// newer release dropped. Retired indexes (RetireIndexes) are left out: they
// go together, in a new version of a component the older node knows, and one
// component ahead of it is enough for it to rebuild nothing (schemaCurrent).
func RegisteredIndexDrops() []IndexDrop {
	ms := registered()
	statements := func(m migration) []string {
		out := []string{m.sql, m.sqliteSchema}
		for _, d := range []Dialect{SQLite, Postgres} {
			out = append(out, m.overrides[d])
		}
		return out
	}
	creators := map[string][]string{}
	for _, m := range ms {
		for _, text := range statements(m) {
			for _, match := range createIndexName.FindAllStringSubmatch(text, -1) {
				if !slices.Contains(creators[match[1]], m.component) {
					creators[match[1]] = append(creators[match[1]], m.component)
				}
			}
		}
	}
	var out []IndexDrop
	for _, m := range ms {
		if m.retires {
			continue
		}
		dropped := slices.Clone(m.pgIndexDrops)
		for _, text := range statements(m) {
			for _, match := range dropIndexName.FindAllStringSubmatch(text, -1) {
				dropped = append(dropped, match[1])
			}
		}
		slices.Sort(dropped)
		for _, name := range slices.Compact(dropped) {
			out = append(out, IndexDrop{Component: m.component, Version: m.version, Index: name, CreatedBy: creators[name]})
		}
	}
	return out
}
