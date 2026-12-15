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

// indexedBy pins a SQLite query on catalog_titles to index (" INDEXED BY
// index "). PostgreSQL has no INDEXED BY clause; the same predicate selects
// the index there. While the tier migration swaps catalog_titles the pinned
// indexes are rebuilt under their names, and queries go unpinned.
func (c *Catalog) indexedBy(index string) string {
	if c.db == nil || store.DialectOf(c.db) == store.Postgres || c.tier.hintsOff.Load() {
		return ""
	}
	if c.titleIndexesSwapped.Load() {
		for _, s := range titleIndexSwaps {
			if s.old == index {
				index = s.replacement
				break
			}
		}
	}
	if index == "" {
		return ""
	}
	return " INDEXED BY " + index + " "
}
