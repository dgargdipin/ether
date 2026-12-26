package store

import (
	"database/sql"
	"strings"
)

// PlanOnce returns query in a form that SQLite plans without looking at the
// values bound to it. When a plan may depend on a bound value, SQLite plans
// the statement again on the first step after every bind, so running a
// prepared statement costs as much as preparing it. That is a poor trade for
// a long statement that fixes its own join order: a search spent most of its
// time there.
//
// The unary plus changes no value and no index a comparison can use. It only
// hides the parameter from the planner. A statement that needs a partial
// index chosen by a bound value must not use it.
func PlanOnce(db *sql.DB, query string) string {
	if DialectOf(db) == Postgres || strings.IndexByte(query, '?') < 0 {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + len(query)/32)
	for _, seg := range splitSQL(query) {
		if seg.code {
			b.WriteString(strings.ReplaceAll(seg.text, "?", "+?"))
		} else {
			b.WriteString(seg.text)
		}
	}
	return b.String()
}
