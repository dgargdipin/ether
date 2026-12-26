package watchlist

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type homeMediaKey struct{}
type homeLibraryKey struct{}

func WithHomeLibrary(ctx context.Context, library core.LibraryID) context.Context {
	return context.WithValue(ctx, homeLibraryKey{}, library)
}

// WithHomeMedia restricts the saved-title feed before applying its row window.
func WithHomeMedia(ctx context.Context, media core.MediaType) context.Context {
	return context.WithValue(ctx, homeMediaKey{}, media)
}

const watchlistHomeSchema = `
CREATE TABLE watchlist_home_items (
 user_id BIGINT NOT NULL, item_key BIGINT NOT NULL, media TEXT NOT NULL,
 title TEXT NOT NULL, source_order TEXT NOT NULL, ordinal BIGINT NOT NULL,
 added BIGINT NOT NULL, available BIGINT NOT NULL, ready INTEGER NOT NULL,
 PRIMARY KEY(user_id,item_key)
);
CREATE INDEX watchlist_home_recent ON watchlist_home_items(user_id,ready,added DESC,source_order,ordinal,item_key);
CREATE INDEX watchlist_home_media_recent ON watchlist_home_items(user_id,ready,media,added DESC,source_order,ordinal,item_key);`

const watchlistHomeBackfill = "watchlist_home_page_backfill"

// watchlistHomeRows is the most saved items one backfill chunk reads.
const watchlistHomeRows = 2000

var homePageChunks = map[store.Dialect]string{}

func watchlistHomeChunk(d store.Dialect) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		r, err := store.NextKeyRange(ctx, tx, "watchlist_items", "w", "user_id,item_key,source", cursor, watchlistHomeRows)
		if err != nil {
			return "", false, err
		}
		if d == store.Postgres {
			// The triggers rewrite a title's row when one of its saved
			// items changes; hold the range's items still meanwhile.
			if _, err := tx.ExecContext(ctx, "SELECT 1 FROM watchlist_items w WHERE "+r.Where+" ORDER BY user_id,item_key,source FOR SHARE", r.Args...); err != nil {
				return "", false, err
			}
		}
		_, err = tx.ExecContext(ctx, strings.Replace(homePageChunks[d], "$range", r.Where, 1), r.Args...)
		return r.Next, r.Last, err
	}
}

func init() {
	store.RegisterAfter("watchlist_home_page", "watchlist")
	store.RegisterBackfill(watchlistHomeBackfill, "watchlist_home_page", 1, watchlistHomeChunk(store.SQLite), watchlistHomeChunk(store.Postgres))
	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		media := "CASE WHEN json_valid(w.title) THEN json_extract(w.title,'$.type') END"
		var mediaFunction string
		if dialect == store.Postgres {
			media = "watchlist_home_media(w.title)"
			// PostgreSQL 14 has no SQL/JSON validity predicate. Catch data
			// errors from parsing and extracting the type in one place.
			mediaFunction = `CREATE OR REPLACE FUNCTION watchlist_home_media(title TEXT) RETURNS TEXT
 LANGUAGE plpgsql IMMUTABLE STRICT AS $$
BEGIN
 RETURN CAST(title AS JSON)->>'type';
EXCEPTION WHEN data_exception THEN
 RETURN NULL;
END; $$;`
		}
		const source = "CASE WHEN w.source_ordinal IS NOT NULL THEN w.source ELSE '' END"
		const order = "w.added DESC," + source + ",COALESCE(w.source_ordinal,-1),w.source"
		const available = `COALESCE((SELECT MIN(x.available) FROM watchlist_items x
		 WHERE x.user_id=w.user_id AND x.item_key=w.item_key AND x.available>0),0)`
		base := `SELECT w.user_id,w.item_key,COALESCE(` + media + `,''),w.title,` + source + `,
 COALESCE(w.source_ordinal,-1),w.added,` + available + `,CASE WHEN ` + available + `>0 THEN 1 ELSE 0 END FROM watchlist_items w`
		refresh := func(row string) string {
			match := "user_id=" + row + ".user_id AND item_key=" + row + ".item_key"
			return " DELETE FROM watchlist_home_items WHERE " + match + "; INSERT INTO watchlist_home_items " +
				base + " WHERE w.user_id=" + row + ".user_id AND w.item_key=" + row + ".item_key ORDER BY " + order + " LIMIT 1;"
		}
		var triggers, dropTriggers string
		if dialect == store.SQLite {
			dropTriggers = `DROP TRIGGER watchlist_home_insert;
DROP TRIGGER watchlist_home_delete;
DROP TRIGGER watchlist_home_update;`
			triggers = `CREATE TRIGGER watchlist_home_insert AFTER INSERT ON watchlist_items BEGIN ` + refresh("NEW") + ` END;
CREATE TRIGGER watchlist_home_delete AFTER DELETE ON watchlist_items BEGIN ` + refresh("OLD") + ` END;
CREATE TRIGGER watchlist_home_update AFTER UPDATE OF user_id,item_key,source,title,source_ordinal,added,available ON watchlist_items BEGIN ` +
				refresh("OLD") + refresh("NEW") + ` END;`
		} else {
			dropTriggers = `DROP TRIGGER watchlist_home_change ON watchlist_items;
DROP FUNCTION update_watchlist_home();`
			triggers = `CREATE FUNCTION update_watchlist_home() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP <> 'INSERT' THEN ` + refresh("OLD") + ` END IF;
 IF TG_OP <> 'DELETE' THEN ` + refresh("NEW") + ` END IF;
 RETURN NULL;
END; $$;
CREATE TRIGGER watchlist_home_change AFTER INSERT OR DELETE OR UPDATE OF user_id,item_key,source,title,source_ordinal,added,available
 ON watchlist_items FOR EACH ROW EXECUTE FUNCTION update_watchlist_home();`
		}
		// The page is filled after the server listens, in chunks of saved
		// items; until then Home reads the saved items as v0.4.1 did.
		chunkInsert := `INSERT INTO watchlist_home_items ` + base + `
 WHERE $range AND w.source=(SELECT first.source FROM watchlist_items first WHERE first.user_id=w.user_id AND first.item_key=w.item_key
 ORDER BY first.added DESC,CASE WHEN first.source_ordinal IS NOT NULL THEN first.source ELSE '' END,
 COALESCE(first.source_ordinal,-1),first.source LIMIT 1) ON CONFLICT(user_id,item_key) DO NOTHING`
		homePageChunks[dialect] = chunkInsert
		store.RegisterDialect("watchlist_home_page", 1, dialect, watchlistHomeSchema+mediaFunction+triggers+store.BackfillPending(watchlistHomeBackfill))
		store.RegisterDialect("watchlist_home_page", 2, dialect, mediaFunction+dropTriggers+triggers)
	}
}

// homeItems reads the leading unique saved titles in display order. The
// separate availability lanes keep one split shelf from crowding out the other.
func (s *Service) homeItems(ctx context.Context, viewer *core.User, limit int, rowLibraries []core.LibraryID) ([]Item, error) {
	if ready, err := store.Applied(ctx, s.db, watchlistHomeBackfill, 1); err != nil {
		return nil, err
	} else if !ready {
		// The page is still being filled after an upgrade: read the saved
		// items as v0.4.1 did.
		return s.itemsForUser(ctx, viewer.ID, viewer, 0, true)
	}
	media, _ := ctx.Value(homeMediaKey{}).(core.MediaType)
	var predicates []string
	var filters []any
	switch media {
	case core.TypeMovie:
		predicates = append(predicates, "media=?")
		filters = append(filters, media)
	case core.TypeShow:
		// Match SectionView: TV sections include saved seasons and episodes.
		predicates = append(predicates, "media IN (?,?,?)")
		filters = append(filters, core.TypeShow, core.TypeSeason, core.TypeEpisode)
	}
	if s.o.HomeMembership != nil {
		scoped, _ := ctx.Value(homeLibraryKey{}).(core.LibraryID)
		groups := [][]core.LibraryID{rowLibraries}
		if scoped != 0 {
			groups = append(groups, []core.LibraryID{scoped})
		}
		for _, group := range groups {
			var matching []string
			for _, library := range group {
				predicate, args, err := s.o.HomeMembership(ctx, library)
				if err != nil {
					return nil, err
				}
				if predicate == "" {
					predicate = "1=1"
				}
				matching = append(matching, "("+predicate+")")
				filters = append(filters, args...)
			}
			if len(matching) > 0 {
				predicates = append(predicates, "EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=watchlist_home_items.item_key AND ("+strings.Join(matching, " OR ")+"))")
			}
		}
	}
	where := ""
	if len(predicates) > 0 {
		where = " AND " + strings.Join(predicates, " AND ")
	}
	var args []any
	lane := func(ready int) string {
		args = append(args, viewer.ID, ready)
		args = append(args, filters...)
		args = append(args, limit)
		return `SELECT title,added,available,source_order,ordinal,item_key FROM watchlist_home_items
 WHERE user_id=? AND ready=?` + where + ` ORDER BY added DESC,source_order,ordinal,item_key LIMIT ?`
	}
	query := `WITH waiting AS (` + lane(0) + `),ready AS (` + lane(1) + `)
 SELECT title,added,available FROM (SELECT * FROM waiting UNION ALL SELECT * FROM ready) rows_in_order
 ORDER BY added DESC,source_order,ordinal,item_key`
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var read []Item
	for rows.Next() {
		var item Item
		var raw string
		var added, available int64
		if err := rows.Scan(&raw, &added, &available); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &item.Title); err != nil {
			continue
		}
		item.AddedAt = time.Unix(added, 0)
		if available > 0 {
			item.AvailableAt = time.Unix(available, 0)
		}
		read = append(read, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The page's titles are checked against one read of policy evidence.
	return s.allowedItems(ctx, viewer, read), nil
}
