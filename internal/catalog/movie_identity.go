package catalog

import (
	"context"
	"database/sql"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// MovieTitleConflict looks for a different stored movie with the exact release
// name and year. The name index keeps this local and avoids scanning titles.
// A known name for the wanted movie takes precedence over the other movie.
func (c *Catalog) MovieTitleConflict(ctx context.Context, wanted core.RatingKey, name string, year int) (bool, error) {
	norm := releaseparse.NormalizeTitle(name)
	if wanted.Kind() != core.KindMovie || year <= 0 || norm == "" {
		return false, nil
	}
	var title, original, english string
	err := c.db.QueryRowContext(ctx, `
SELECT wanted.title, wanted.original_title, wanted.english_title
FROM catalog_titles wanted
WHERE wanted.key=? AND wanted.type='movie' AND EXISTS (
    SELECT 1 FROM catalog_release_names n
    CROSS JOIN catalog_titles other
    WHERE n.name=? AND other.key=n.key AND other.type='movie' AND other.year=? AND other.key<>wanted.key
)`, wanted, norm, year).Scan(&title, &original, &english)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if releaseparse.TitlesMatch(name, title) || releaseparse.TitlesMatch(name, original) || releaseparse.TitlesMatch(name, english) {
		return false, nil
	}
	rows, err := c.db.QueryContext(ctx, `SELECT title FROM catalog_alt_titles WHERE key=?`, wanted)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var alt string
		if err := rows.Scan(&alt); err != nil {
			return false, err
		}
		if releaseparse.TitlesMatch(name, alt) {
			return false, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return true, nil
}
