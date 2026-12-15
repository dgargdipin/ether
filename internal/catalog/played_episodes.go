package catalog

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// LIMIT keeps PostgreSQL's lookups correlated with the viewer's rows.
// PostgreSQL can reorder ordinary joins and walk the catalogue first.
func postgresEpisodeKeyJoins(keyExpr string) string {
	return ` CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=` + keyExpr + ` LIMIT 1) e
		CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=e.show_key LIMIT 1) t`
}

func (c *Catalog) playedEpisodesFrom() string {
	if store.DialectOf(c.db) == store.Postgres {
		return ` FROM state_watch w` + postgresEpisodeKeyJoins("w.rating_key") + `
		WHERE w.user_id=? AND w.view_count>0 AND `
	}
	// Keep the viewer's watch rows as SQLite's outer loop.
	return ` FROM state_watch w CROSS JOIN catalog_titles e INNER JOIN catalog_titles t ON t.key=e.show_key
		WHERE w.user_id=? AND w.view_count>0 AND e.key=w.rating_key AND `
}

// PlayedEpisodesByLastViewed pages a viewer's played episodes, most recently
// played first (or least recently first), whose series and episode pass the
// browse filter show. It joins the viewer's watch rows to the catalogue so
// both the sort and the page follow the viewer's own history, never the
// library; the SQL carries the viewer's exclusions, so a page costs the
// viewer's played set, not the catalogue's size. Only episodes with a view
// (view_count>0) are returned. showKey, when nonzero, restricts to one
// series. Ties break by key, so the order is total.
func (c *Catalog) PlayedEpisodesByLastViewed(ctx context.Context, show core.Filter, userID int64, showKey core.RatingKey, desc bool, offset, limit int) ([]core.Title, error) {
	if show.IncludeKeys != nil && len(show.IncludeKeys) == 0 {
		return nil, nil
	}
	where, args, err := c.playedEpisodesWhere(ctx, show, showKey)
	if err != nil {
		return nil, err
	}
	order := "CASE WHEN w.last_viewed_at>0 THEN 0 ELSE 1 END, w.last_viewed_at ASC"
	if desc {
		order = "w.last_viewed_at DESC"
	}
	q := `SELECT ` + prefixedCols("e") + `, w.last_viewed_at` + c.playedEpisodesFrom() + where + `
		ORDER BY ` + order + `, e.key ASC LIMIT ? OFFSET ?`
	a := append([]any{userID}, args...)
	a = append(a, limit, max(offset, 0))
	return c.queryHistoryTitles(ctx, true, q, a...)
}

// CountPlayedEpisodes counts the viewer's played episodes matching the
// series and episode predicates in show, restricted to one series when
// showKey is nonzero. Its cost follows the viewer's played set.
func (c *Catalog) CountPlayedEpisodes(ctx context.Context, show core.Filter, userID int64, showKey core.RatingKey) (int, error) {
	if show.IncludeKeys != nil && len(show.IncludeKeys) == 0 {
		return 0, nil
	}
	where, args, err := c.playedEpisodesWhere(ctx, show, showKey)
	if err != nil {
		return 0, err
	}
	var total int
	a := append([]any{userID}, args...)
	conn, err := store.ReadConn(ctx, c.metadataReader(ctx))
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	err = conn.QueryRowContext(ctx, `SELECT COUNT(*)`+c.playedEpisodesFrom()+where, a...).Scan(&total)
	return total, err
}

// playedEpisodesWhere is storedEpisodesWhere plus the viewer's play (the
// caller adds w.view_count>0) and an optional single-series restriction.
func (c *Catalog) playedEpisodesWhere(ctx context.Context, show core.Filter, showKey core.RatingKey) (string, []any, error) {
	if err := c.ensureCatalogueSources(ctx, show); err != nil {
		return "", nil, err
	}
	show = c.viewerPaging(ctx, show)
	where, args, err := c.storedEpisodesWhere(show)
	if err != nil {
		return "", nil, err
	}
	if showKey != 0 {
		where += " AND t.key=?"
		args = append(args, showKey)
	}
	return where, args, nil
}
