package catalog

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// GuideArtwork matches a local movie or show by exact name and optional year.
// Count namesakes even when they have no artwork, so an undated airing cannot
// borrow an image from a different edition. The title index bounds each probe.
func (c *Catalog) GuideArtwork(ctx context.Context, title string, year int, kind core.MediaType) (poster, backdrop string, err error) {
	kinds := []core.MediaType{kind}
	if kind == "" {
		kinds = []core.MediaType{core.TypeMovie, core.TypeShow}
	}
	title = strings.ToLower(strings.TrimSpace(title))
	d := store.DialectOf(c.db)
	found := false
	for _, k := range kinds {
		query, args := guideArtworkQuery(d, k, title, year)
		rows, err := c.db.QueryContext(ctx, query, args...)
		if err != nil {
			return "", "", err
		}
		for rows.Next() {
			var adult int
			if err := rows.Scan(&poster, &backdrop, &adult); err != nil {
				rows.Close()
				return "", "", err
			}
			if found || adult != 0 {
				rows.Close()
				return "", "", nil
			}
			found = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return "", "", err
		}
	}
	return poster, backdrop, nil
}

func guideArtworkQuery(d store.Dialect, kind core.MediaType, title string, year int) (string, []any) {
	const selectArtwork = "SELECT poster, backdrop, adult FROM catalog_titles WHERE "
	yearFilter := ""
	unfoldedYearFilter := ""
	args := []any{kind, title}
	if year > 0 {
		yearFilter = " AND year=?"
		unfoldedYearFilter = " AND +year=?"
		args = append(args, year)
	}
	if d == store.SQLite && !store.IsASCII(title) {
		// Folded and not-yet-backfilled rows are disjoint. Give each arm
		// its own lookup so the type or year index cannot drive the unfolded arm.
		return selectArtwork + "type=? AND title_fold=?" + yearFilter +
				" UNION ALL " + selectArtwork + "+type=? AND title_fold IS NULL AND title GLOB '" +
				store.SQLiteNonASCIIGlob + "' AND unicode_lower(title)=?" + unfoldedYearFilter + " LIMIT 2",
			append(args, args...)
	}
	return selectArtwork + "type=? AND LOWER(title)=?" + yearFilter + " LIMIT 2", args
}
