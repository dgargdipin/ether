package catalog

import (
	"github.com/braedonsaunders/ether/internal/store"
)

// knownReleaseSQL is the predicate for a stored release instant.
// released_ts stores Unix seconds. At zero, release_epoch distinguishes
// an actual Unix epoch release from an unknown date. release_known is
// generated from both fields so queries and partial indexes agree.
//
// Unaliased. Qualify it (t.release_known=1) when the table has an alias.
// "Already aired" is knownReleaseSQL plus released_ts<=?. released_ts>0 is
// not that test. catalog_titles_episode_recent, the newest-first walk, and
// the no-episode series fallback must use this same predicate.
const knownReleaseSQL = `release_known=1`

// indexedBy pins a SQLite query to an index. PostgreSQL has no INDEXED BY
// clause.
// A zero-value Catalog is used by SQLite migration and restore callbacks,
// which run without a live catalog.
func (c *Catalog) indexedBy(index string) string {
	if store.DialectOf(c.db) == store.Postgres {
		return ""
	}
	if serving, retired := retiredTitleIndexes[index]; retired {
		index = serving
	}
	if missing := c.titleIndexesMissing.Load(); index == "" || missing != nil && (*missing)[index] {
		return ""
	}
	return " INDEXED BY " + index + " "
}
