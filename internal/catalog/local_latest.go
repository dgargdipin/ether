package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// localLatestSource names the Local folders library whose "latest" page (a
// movie or series page newest first by date added) can walk the library's
// membership in date order (internal/localmix keeps each local membership
// row's copy of its title's type and date added). It is empty for every
// other page, and until the projection's online backfill is recorded: those
// read the library's members and sort them, as before.
func (c *Catalog) localLatestSource(ctx context.Context, q core.BrowseQuery) string {
	if q.Sort != core.SortAdded || !q.Desc || len(q.SecondarySorts) != 0 || len(q.SortTerms) != 0 || q.SortLastViewed ||
		q.AfterKey != 0 || q.ListRows != nil || (q.Filter.Type != core.TypeMovie && q.Filter.Type != core.TypeShow) ||
		q.Filter.ManualLibraryID != 0 || q.Filter.LocalFileAdded {
		return ""
	}
	source := localLibrarySource(q.Filter)
	library, ok := parseLocalLibrarySource(source)
	if !ok || source != core.LocalCatalogueSource(core.LibraryID(library)) {
		return ""
	}
	if applied, err := store.Applied(ctx, c.db, core.LocalCatalogueLatestComponent, core.LocalCatalogueLatestVersion); err != nil || !applied {
		return ""
	}
	return source
}

// browseLocalLatestPage walks one library's members of typ newest first,
// in the order of the title column the page sorts by (released_ts for a
// movie, show_added_ts for a series), and reads each candidate's title
// row for where. It stops at the page's LIMIT: the read follows the page,
// not the size of the library. notAfter, when nonzero, is a date the
// predicates already keep the date added from passing (a page of released
// titles only), so the walk starts there instead of reading through the
// library's upcoming titles first.
func (c *Catalog) browseLocalLatestPage(ctx context.Context, source string, typ core.MediaType, notAfter int64, where string, args []any, offset, limit int) ([]core.Title, error) {
	pageArgs := []any{source, string(typ)}
	bound := " AND m.title_added_ts IS NOT NULL"
	if notAfter != 0 {
		bound = " AND m.title_added_ts<=?"
		pageArgs = append(pageArgs, notAfter)
	}
	pageArgs = append(append(pageArgs, args...), limit, offset)
	filter := `
		WHERE m.source_id=? AND m.source_id LIKE 'local:%' AND m.title_type=?` + bound + ` AND (` + where + `)
		ORDER BY m.title_added_ts DESC, m.key ASC LIMIT ? OFFSET ?`
	if store.DialectOf(c.db) != store.Postgres {
		from := "libraries_catalogue_members m" + c.indexedBy("local_catalogue_latest") + " CROSS JOIN catalog_titles t ON t.key=m.key"
		page := `SELECT m.key AS page_key, m.title_added_ts AS page_added FROM ` + from + filter
		query := `SELECT ` + prefixedCols("result") + ` FROM (` + page + `) p
		JOIN catalog_titles result ON result.key=p.page_key ORDER BY p.page_added DESC, p.page_key ASC`
		return c.queryPagedTitles(ctx, query, pageArgs...)
	}
	// PostgreSQL may still sort the whole library when its statistics make
	// the predicates look selective: an unwatched page's anti-join against
	// the viewer's history is estimated to leave a row or two, so a sort
	// looks cheaper than the ordered walk, and the page then reads every
	// member. Disallow the sort for this one read, as releaseKeys does, so
	// the walk follows the index and stops at LIMIT; then read the page's
	// titles by key.
	tx, err := c.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SET LOCAL enable_sort = off"); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT m.key FROM libraries_catalogue_members m CROSS JOIN LATERAL
		(SELECT * FROM catalog_titles WHERE key=m.key OFFSET 0) t`+filter, pageArgs...)
	if err != nil {
		return nil, err
	}
	var keys []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return nil, err
		}
		keys = append(keys, key)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if err := tx.Rollback(); err != nil {
		return nil, err
	}
	return c.titlesInKeyOrder(ctx, keys)
}
