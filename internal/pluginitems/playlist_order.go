package pluginitems

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const playlistOrderDDL = `
CREATE TABLE IF NOT EXISTS plugin_playlist_order (
    playlist_ref TEXT NOT NULL,
    position BIGINT NOT NULL,
    member_ref TEXT NOT NULL,
    sort_title TEXT NOT NULL,
    added_at BIGINT NOT NULL,
    released BIGINT NOT NULL,
    year BIGINT NOT NULL,
    rating DOUBLE PRECISION NOT NULL,
    idx BIGINT NOT NULL,
    rating_level INTEGER NOT NULL,
    live INTEGER NOT NULL,
    PRIMARY KEY(playlist_ref,position)
);
CREATE INDEX IF NOT EXISTS plugin_playlist_order_member ON plugin_playlist_order(member_ref);
CREATE TABLE IF NOT EXISTS plugin_playlist_order_ready (playlist_ref TEXT PRIMARY KEY);
`

const updatePlaylistOrder = `UPDATE plugin_playlist_order SET sort_title=NEW.sort_title,
 added_at=NEW.added_at,released=NEW.released,year=NEW.year,rating=NEW.rating,idx=NEW.idx,
 rating_level=NEW.rating_level,live=1 WHERE member_ref=NEW.item_ref;`
const deletePlaylistOrder = `UPDATE plugin_playlist_order SET live=0 WHERE member_ref=OLD.item_ref;`

func init() {
	ddl := playlistOrderDDL
	for _, col := range []string{"sort_title", "added_at", "released", "year", "rating", "idx", "position"} {
		ddl += fmt.Sprintf("CREATE INDEX IF NOT EXISTS plugin_playlist_order_%s ON plugin_playlist_order(playlist_ref,%s,position) WHERE live=1;\n", col, col)
		ddl += fmt.Sprintf("CREATE INDEX IF NOT EXISTS plugin_playlist_rating_%s ON plugin_playlist_order(playlist_ref,rating_level,%s,position) WHERE live=1;\n", col, col)
	}
	const sqliteTriggers = `
CREATE TRIGGER IF NOT EXISTS plugin_playlist_order_insert AFTER INSERT ON plugin_items BEGIN ` + updatePlaylistOrder + ` END;
CREATE TRIGGER IF NOT EXISTS plugin_playlist_order_update AFTER UPDATE OF ` + collectionItemSortColumns + `,rating_level ON plugin_items BEGIN ` + updatePlaylistOrder + ` END;
CREATE TRIGGER IF NOT EXISTS plugin_playlist_order_delete AFTER DELETE ON plugin_items BEGIN ` + deletePlaylistOrder + ` END;
`
	const pgTriggers = `
CREATE OR REPLACE FUNCTION plugin_sync_playlist_order() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN ` + deletePlaylistOrder + `
 ELSE ` + updatePlaylistOrder + `
 END IF;
 RETURN NULL;
END;
$$;
DROP TRIGGER IF EXISTS plugin_sync_playlist_order ON plugin_items;
CREATE TRIGGER plugin_sync_playlist_order AFTER INSERT OR UPDATE OF ` + collectionItemSortColumns + `,rating_level OR DELETE ON plugin_items
FOR EACH ROW EXECUTE FUNCTION plugin_sync_playlist_order();
`
	store.Register("pluginitems", 41, ddl+sqliteTriggers)
	store.RegisterDialect("pluginitems", 41, store.Postgres, ddl+pgTriggers)
}

const playlistOrderInsert = `INSERT INTO plugin_playlist_order
(playlist_ref,position,member_ref,sort_title,added_at,released,year,rating,idx,rating_level,live)
SELECT m.item_ref,m.position,m.member_ref,COALESCE(i.sort_title,''),COALESCE(i.added_at,0),
COALESCE(i.released,0),COALESCE(i.year,0),COALESCE(i.rating,0),COALESCE(i.idx,0),COALESCE(i.rating_level,0),
CASE WHEN i.item_ref IS NULL THEN 0 ELSE 1 END
FROM plugin_item_members m LEFT JOIN plugin_items i ON i.item_ref=m.member_ref WHERE `

func syncPlaylistOrderTx(ctx context.Context, tx *sql.Tx, ref core.ItemRef, count int) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM plugin_playlist_order WHERE playlist_ref=? AND position>=?`, ref, count); err != nil {
		// Replay fixtures may still be on an older schema; normal storage is migrated.
		return err
	}
	if count > 0 {
		if _, err := tx.ExecContext(ctx, playlistOrderInsert+`m.item_ref=? ON CONFLICT(playlist_ref,position) DO UPDATE SET
			member_ref=excluded.member_ref,sort_title=excluded.sort_title,added_at=excluded.added_at,released=excluded.released,year=excluded.year,
			rating=excluded.rating,idx=excluded.idx,rating_level=excluded.rating_level,live=excluded.live`, ref); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO plugin_playlist_order_ready(playlist_ref) VALUES(?) ON CONFLICT DO NOTHING`, ref)
	return err
}

// Existing lists are backfilled in transactions independent of schema
// migration. Reads retain the exact edge-join path until a list is ready.
func (s *Service) backfillPlaylistOrder() {
	defer close(s.playlistOrderDone)
	ctx := s.bgCtx
	var after string
	for ctx.Err() == nil {
		var ref core.ItemRef
		err := s.db.QueryRowContext(ctx, `SELECT item_ref FROM plugin_item_members WHERE item_ref>? ORDER BY item_ref LIMIT 1`, after).Scan(&ref)
		if errors.Is(err, sql.ErrNoRows) {
			return
		}
		if err != nil {
			return
		}
		after = string(ref)
		var ready bool
		if err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plugin_playlist_order_ready WHERE playlist_ref=?)`, ref).Scan(&ready); err != nil {
			return
		}
		if ready {
			continue
		}
		for pos := -1; ; {
			var end int
			err = s.db.QueryRowContext(ctx, `SELECT MAX(position) FROM (SELECT position FROM plugin_item_members
				WHERE item_ref=? AND position>? ORDER BY position LIMIT 2048) boundaries HAVING COUNT(*)>0`, ref, pos).Scan(&end)
			if errors.Is(err, sql.ErrNoRows) {
				break
			}
			if err != nil {
				return
			}
			if _, err = s.db.ExecContext(ctx, playlistOrderInsert+`m.item_ref=? AND m.position>? AND m.position<=?
				ON CONFLICT(playlist_ref,position) DO NOTHING`, ref, pos, end); err != nil {
				return
			}
			pos = end
		}
		if _, err = s.db.ExecContext(ctx, `INSERT INTO plugin_playlist_order_ready(playlist_ref) VALUES(?) ON CONFLICT DO NOTHING`, ref); err != nil {
			return
		}
	}
}
