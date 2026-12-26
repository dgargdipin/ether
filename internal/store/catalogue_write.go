package store

import (
	"context"
	"database/sql"
)

// LockCatalogueShows acquires PostgreSQL parent locks before a transaction
// writes titles or their projections. titleKeys resolve the stored parents
// of existing rows. showKeys also include parents of new or moved rows.
func LockCatalogueShows(ctx context.Context, tx *sql.Tx, showKeys, titleKeys []int64) (int64, error) {
	return LockCatalogueTitles(ctx, tx, nil, showKeys, titleKeys)
}

// LockCatalogueTitles includes explicit title rows in the same ordered lock
// statement as their show's rows. Alias repair also uses it for movies.
func LockCatalogueTitles(ctx context.Context, tx *sql.Tx, keys, showKeys, titleKeys []int64) (int64, error) {
	if len(keys) == 0 && len(showKeys) == 0 && len(titleKeys) == 0 {
		return 0, nil
	}
	result, err := tx.ExecContext(ctx, `SELECT key FROM catalog_titles WHERE key IN (
		SELECT unnest(?::bigint[])
		UNION ALL
		SELECT key FROM catalog_titles WHERE type='show' AND key IN (
			SELECT unnest(?::bigint[])
			UNION ALL
			SELECT CASE WHEN type='show' THEN key ELSE show_key END FROM catalog_titles
			WHERE key=ANY(?::bigint[]) AND type IN ('show','season','episode')
		)
	) ORDER BY key FOR UPDATE`, keys, showKeys, titleKeys)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
