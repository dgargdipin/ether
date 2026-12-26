package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type IPTVKindMatches struct {
	Kind            string
	Listed, Matched int
}

type IPTVCatalogueMatches struct {
	Keys         []core.RatingKey
	TitlesByType map[string]int
	Kinds        []IPTVKindMatches
}

// MatchIPTVCatalogue joins the indexed provider entries with their catalogue
// titles in the database, retaining the distinction between titles and entries.
func MatchIPTVCatalogue(ctx context.Context, db *sql.DB, providerID string) (IPTVCatalogueMatches, error) {
	notAdult := iptvNotProviderAdultSQL(store.DialectOf(db))
	rows, err := db.QueryContext(ctx, `
		SELECT DISTINCT t.key, t.type
		FROM xtream_vod v
		JOIN catalog_titles t
		  ON t.tmdb_id = v.tmdb
		 AND t.type = CASE v.kind WHEN 'series' THEN 'show' ELSE 'movie' END
		WHERE v.provider = ? AND v.tmdb > 0 AND t.adult = 0 AND `+notAdult, providerID)
	if err != nil {
		return IPTVCatalogueMatches{}, err
	}
	defer rows.Close()
	var matches IPTVCatalogueMatches
	matchedTitlesByKind := map[string]int{"movie": 0, "show": 0}
	for rows.Next() {
		var key core.RatingKey
		var mediaType string
		if err := rows.Scan(&key, &mediaType); err != nil {
			return IPTVCatalogueMatches{}, err
		}
		if key == 0 {
			continue
		}
		matches.Keys = append(matches.Keys, key)
		matchedTitlesByKind[mediaType]++
	}
	if err := rows.Err(); err != nil {
		return IPTVCatalogueMatches{}, err
	}
	_ = rows.Close()

	countRows, err := db.QueryContext(ctx, `
		SELECT v.kind,
		       COUNT(*) AS total,
		       COALESCE(SUM(CASE WHEN `+notAdult+` AND v.tmdb > 0 AND EXISTS (
		           SELECT 1 FROM catalog_titles t
		           WHERE t.tmdb_id = v.tmdb
		             AND t.type = CASE v.kind WHEN 'series' THEN 'show' ELSE 'movie' END
		             AND t.adult = 0
		       ) THEN 1 ELSE 0 END), 0) AS matched_entries
		FROM xtream_vod v
		WHERE v.provider = ?
		GROUP BY v.kind`, providerID)
	if err != nil {
		return IPTVCatalogueMatches{}, err
	}
	defer countRows.Close()
	for countRows.Next() {
		var count IPTVKindMatches
		if err := countRows.Scan(&count.Kind, &count.Listed, &count.Matched); err != nil {
			return IPTVCatalogueMatches{}, err
		}
		matches.Kinds = append(matches.Kinds, count)
	}
	matches.TitlesByType = matchedTitlesByKind
	return matches, countRows.Err()
}

func iptvNotProviderAdultSQL(d store.Dialect) string {
	var extracted string
	if d == store.Postgres {
		extracted = `v.data::jsonb->>'is_adult'`
	} else {
		extracted = `CAST(json_extract(v.data,'$.is_adult') AS TEXT)`
	}
	return `v.is_adult = 0 AND CASE WHEN v.data LIKE '{%' THEN TRIM(LOWER(COALESCE(` + extracted + `,''))) ELSE '' END NOT IN ('1','true','yes','on')`
}
