package plexmeta

import "github.com/braedonsaunders/ether/internal/plexguid"

// RatingSQL is the catalogue SQL helper for Plex viewer limits.
// Catalog calls HideExceeding instead of naming plexmeta_titles itself.
type RatingSQL struct{}

// HideExceeding is true unless a cached overlay for keyColumn exceeds the
// given level AND that overlay's guid still matches the verified
// plex:// mapping. A remapped title is ignored so a stale adult rating
// cannot hide it.
func (RatingSQL) HideExceeding(keyColumn string, maxRank int) (string, []any) {
	verified, cutoff := plexguid.VerifiedMappingSQL("p.rating_key", "p.guid")
	return `NOT EXISTS (SELECT 1 FROM plexmeta_titles p WHERE p.rating_key=` + keyColumn + ` AND p.rating_level>? AND ` + verified + ` LIMIT 1 OFFSET 0)`, []any{maxRank, cutoff}
}
