package catalog

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// StoredPlaylistPage pages a static playlist in authored order when all its
// entries are covered by the caller's indexed admission filters. Mixed-source
// and custom-policy playlists can still use their full visibility resolver.
func (c *Catalog) StoredPlaylistPage(ctx context.Context, userID int64, key core.RatingKey, filters []core.Filter, offset, limit int) (core.Page, bool, error) {
	var clauses []string
	var args []any
	for _, filter := range filters {
		where, bind, err := c.browseWhereMode(ctx, c.viewerPaging(ctx, filter), true)
		if err != nil {
			return core.Page{}, false, err
		}
		clauses = append(clauses, "("+where+")")
		args = append(args, bind...)
	}
	if len(clauses) == 0 {
		return core.Page{}, false, nil
	}
	snapshot := &sql.TxOptions{ReadOnly: true}
	if store.DialectOf(c.db) == store.Postgres {
		snapshot.Isolation = sql.LevelRepeatableRead
	}
	tx, err := c.db.BeginTx(ctx, snapshot)
	if err != nil {
		return core.Page{}, false, err
	}
	defer tx.Rollback()

	const membership = ` FROM state_playlist_items m
	WHERE m.playlist_id=(SELECT id FROM state_playlists WHERE id=? AND user_id=? AND smart=0)`
	bind := []any{key.TMDB(), userID}
	var total, first, last int
	var unsupported bool
	err = tx.QueryRowContext(ctx, "SELECT COUNT(*),COALESCE(MIN(position),0),COALESCE(MAX(position),-1),"+
		"EXISTS (SELECT 1"+membership+" AND NOT EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=m.rating_key AND t.show_key=0 AND ("+
		strings.Join(clauses, " OR ")+") LIMIT 1 OFFSET 0) LIMIT 1)"+membership,
		append(append(append([]any(nil), bind...), args...), bind...)...).Scan(&total, &first, &last, &unsupported)
	if err != nil || unsupported {
		return core.Page{}, false, err
	}

	page := core.Page{Total: total}
	if offset >= total {
		return page, true, tx.Commit()
	}
	// Dense positions allow a direct seek. With gaps, page by ordinal.
	query := "SELECT m.rating_key,m.item_id,(SELECT COUNT(*) FROM state_playlist_items prior WHERE prior.playlist_id=m.playlist_id AND prior.rating_key=m.rating_key AND prior.position<m.position)" + membership
	if first == 0 && last == total-1 {
		query += " AND m.position>=? ORDER BY m.position LIMIT ?"
		bind = append(bind, offset, limit)
	} else {
		query += " ORDER BY m.position LIMIT ? OFFSET ?"
		bind = append(bind, limit, offset)
	}
	rows, err := tx.QueryContext(ctx, query, bind...)
	if err != nil {
		return core.Page{}, true, err
	}
	defer rows.Close()
	var keys []core.RatingKey
	for rows.Next() {
		var item core.RatingKey
		var id int64
		var occurrence int
		if err := rows.Scan(&item, &id, &occurrence); err != nil {
			return core.Page{}, true, err
		}
		keys = append(keys, item)
		page.PlaylistItemIDs = append(page.PlaylistItemIDs, id)
		page.PlaylistOccurrences = append(page.PlaylistOccurrences, occurrence)
	}
	if err := rows.Err(); err != nil {
		return core.Page{}, true, err
	}
	if err := rows.Close(); err != nil {
		return core.Page{}, true, err
	}
	if err := tx.Commit(); err != nil {
		return core.Page{}, true, err
	}
	titles, err := c.titlesInKeyOrderMode(ctx, keys, false)
	if err != nil {
		return core.Page{}, true, err
	}
	byKey := make(map[core.RatingKey]core.Title, len(titles))
	for _, title := range titles {
		byKey[title.Key] = title
	}
	for _, key := range keys {
		title, ok := byKey[key]
		if !ok {
			// The title disappeared after the ordinal read. Re-establish
			// visible ordinals and entry IDs through the legacy resolver.
			return core.Page{}, false, nil
		}
		page.Items = append(page.Items, title)
	}
	return page, true, nil
}
