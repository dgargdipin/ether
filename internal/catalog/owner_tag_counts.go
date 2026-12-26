package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const ownerTagCountBackfill = `INSERT INTO catalog_owner_tag_counts(tag,n)
 SELECT ot.tag, COUNT(*) FROM catalog_owner_tags ot JOIN catalog_titles t ON t.key=ot.key GROUP BY ot.tag;`

func init() {
	const component = "catalog_owner_tag_counts"
	store.RegisterAfter(component, "catalog")
	// The counts read every tagged title, so a backfill sets each tag's
	// exact count after the server listens; the triggers keep the deltas
	// meanwhile, and OwnerTagCounts counts the tags directly until then.
	schema := `CREATE TABLE catalog_owner_tag_counts(tag TEXT PRIMARY KEY, n BIGINT NOT NULL);
CREATE INDEX catalog_owner_tag_counts_order ON catalog_owner_tag_counts(n DESC,tag) WHERE n>0;` + store.BackfillPending(ownerTagCountsBackfill)
	const upsert = ` ON CONFLICT(tag) DO UPDATE SET n=catalog_owner_tag_counts.n+excluded.n;`
	tagDelta := func(row, delta string) string {
		return `INSERT INTO catalog_owner_tag_counts(tag,n) SELECT ` + row + `.tag,` + delta +
			` FROM catalog_titles WHERE key=` + row + `.key` + upsert
	}
	titleDelta := func(row, delta string) string {
		return `INSERT INTO catalog_owner_tag_counts(tag,n) SELECT tag,` + delta +
			` FROM catalog_owner_tags WHERE key=` + row + `.key ORDER BY tag` + upsert
	}
	store.Register(component, 1, schema+`
CREATE TRIGGER catalog_owner_tag_counts_tag_insert AFTER INSERT ON catalog_owner_tags BEGIN `+tagDelta("NEW", "1")+` END;
CREATE TRIGGER catalog_owner_tag_counts_tag_delete AFTER DELETE ON catalog_owner_tags BEGIN `+tagDelta("OLD", "-1")+` END;
CREATE TRIGGER catalog_owner_tag_counts_tag_update AFTER UPDATE ON catalog_owner_tags
 WHEN OLD.key IS NOT NEW.key OR OLD.tag IS NOT NEW.tag
 BEGIN `+tagDelta("OLD", "-1")+tagDelta("NEW", "1")+` END;
CREATE TRIGGER catalog_owner_tag_counts_title_insert AFTER INSERT ON catalog_titles BEGIN `+titleDelta("NEW", "1")+` END;
CREATE TRIGGER catalog_owner_tag_counts_title_delete AFTER DELETE ON catalog_titles BEGIN `+titleDelta("OLD", "-1")+` END;
CREATE TRIGGER catalog_owner_tag_counts_title_update AFTER UPDATE OF key ON catalog_titles
 WHEN OLD.key IS NOT NEW.key BEGIN `+titleDelta("OLD", "-1")+titleDelta("NEW", "1")+` END;`)
	store.RegisterDialect(component, 1, store.Postgres, schema+`
CREATE FUNCTION catalog_owner_tag_counts_tag() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 IF TG_OP<>'INSERT' THEN
  PERFORM 1 FROM catalog_titles WHERE key=OLD.key FOR SHARE;
  `+tagDelta("OLD", "-1")+`
 END IF;
 IF TG_OP<>'DELETE' THEN
  PERFORM 1 FROM catalog_titles WHERE key=NEW.key FOR SHARE;
  `+tagDelta("NEW", "1")+`
 END IF;
 RETURN NULL; END $$;
CREATE FUNCTION catalog_owner_tag_counts_title() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 IF TG_OP<>'INSERT' THEN `+titleDelta("OLD", "-1")+` END IF;
 IF TG_OP<>'DELETE' THEN `+titleDelta("NEW", "1")+` END IF;
 RETURN NULL; END $$;
CREATE TRIGGER catalog_owner_tag_counts_tag AFTER INSERT OR DELETE ON catalog_owner_tags
 FOR EACH ROW EXECUTE FUNCTION catalog_owner_tag_counts_tag();
CREATE TRIGGER catalog_owner_tag_counts_tag_update AFTER UPDATE ON catalog_owner_tags
 FOR EACH ROW WHEN (OLD.key IS DISTINCT FROM NEW.key OR OLD.tag IS DISTINCT FROM NEW.tag)
 EXECUTE FUNCTION catalog_owner_tag_counts_tag();
CREATE TRIGGER catalog_owner_tag_counts_title AFTER INSERT OR DELETE ON catalog_titles
 FOR EACH ROW EXECUTE FUNCTION catalog_owner_tag_counts_title();
CREATE TRIGGER catalog_owner_tag_counts_title_update AFTER UPDATE OF key ON catalog_titles
 FOR EACH ROW WHEN (OLD.key IS DISTINCT FROM NEW.key) EXECUTE FUNCTION catalog_owner_tag_counts_title();`)
	store.RegisterBackfill(ownerTagCountsBackfill, component, 1, ownerTagCountsChunk(false), ownerTagCountsChunk(true))
	store.RegisterLocalTable("catalog_owner_tag_counts")
	store.RegisterRestore(component, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error { return rebuildOwnerTagCounts(ctx, tx) }, nil
	}, "catalog_owner_tag_counts")
}

const ownerTagCountsBackfill = "catalog_owner_tag_counts_backfill"

// ownerTagCountsTags is the most tags one chunk counts.
const ownerTagCountsTags = 200

// ownerTagCountsChunk replaces the counts of the next tags with exact
// counts. The cursor is the last tag counted, as JSON.
func ownerTagCountsChunk(pg bool) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		after, where := "", "1=1"
		var args []any
		if cursor != "" {
			if err := json.Unmarshal([]byte(cursor), &after); err != nil {
				return "", false, fmt.Errorf("catalog: owner tag count cursor %q: %w", cursor, err)
			}
			where, args = "tag>?", []any{after}
		}
		limit := store.ChunkRows(ctx, ownerTagCountsTags)
		rows, err := tx.QueryContext(ctx, "SELECT DISTINCT tag FROM catalog_owner_tags WHERE "+where+" ORDER BY tag LIMIT ?", append(args, limit)...)
		if err != nil {
			return "", false, err
		}
		var tags []any
		for rows.Next() {
			var tag string
			if err := rows.Scan(&tag); err != nil {
				rows.Close()
				return "", false, err
			}
			tags = append(tags, tag)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return "", false, err
		}
		if len(tags) == 0 {
			return cursor, true, nil
		}
		in := strings.TrimSuffix(strings.Repeat("?,", len(tags)), ",")
		if pg {
			// A concurrent delta must land wholly before or after the
			// count. Every delta upserts its tag's count row, so the chunk
			// holds those rows, in tag order as the title deltas take
			// them, never a table: a delta already written is committed
			// before the count below reads (each statement reads afresh),
			// and one written after waits and adds to the exact count.
			if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_owner_tag_counts(tag,n)
 SELECT tag,0 FROM catalog_owner_tags WHERE tag IN (`+in+`) GROUP BY tag ORDER BY tag ON CONFLICT(tag) DO NOTHING`, tags...); err != nil {
				return "", false, err
			}
			if _, err := tx.ExecContext(ctx, `SELECT 1 FROM catalog_owner_tag_counts WHERE tag IN (`+in+`) ORDER BY tag FOR UPDATE`, tags...); err != nil {
				return "", false, err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_owner_tag_counts(tag,n)
 SELECT ot.tag, COUNT(*) FROM catalog_owner_tags ot JOIN catalog_titles t ON t.key=ot.key WHERE ot.tag IN (`+in+`) GROUP BY ot.tag
 ON CONFLICT(tag) DO UPDATE SET n=excluded.n`, tags...); err != nil {
			return "", false, err
		}
		// A tag with no catalogued title keeps no count.
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_owner_tag_counts SET n=0 WHERE tag IN (`+in+`) AND NOT EXISTS
 (SELECT 1 FROM catalog_owner_tags ot JOIN catalog_titles t ON t.key=ot.key WHERE ot.tag=catalog_owner_tag_counts.tag)`, tags...); err != nil {
			return "", false, err
		}
		next, err := json.Marshal(tags[len(tags)-1])
		if err != nil {
			return "", false, err
		}
		return string(next), len(tags) < limit, nil
	}
}

func rebuildOwnerTagCounts(ctx context.Context, db execer) error {
	if _, err := db.ExecContext(ctx, `DELETE FROM catalog_owner_tag_counts`); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, ownerTagCountBackfill)
	return err
}
