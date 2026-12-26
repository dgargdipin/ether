package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

const collectionIndexDDL = `
CREATE TABLE IF NOT EXISTS plugin_collection_items (
    collection_id BIGINT NOT NULL,
    item_ref TEXT NOT NULL,
    library_id BIGINT NOT NULL,
    level TEXT NOT NULL,
    parent_ref TEXT NOT NULL,
    sort_title TEXT NOT NULL,
    added_at BIGINT NOT NULL,
    released BIGINT NOT NULL,
    year BIGINT NOT NULL,
    rating DOUBLE PRECISION NOT NULL,
    idx BIGINT NOT NULL,
    live INTEGER NOT NULL,
    PRIMARY KEY (collection_id, item_ref)
);
CREATE INDEX IF NOT EXISTS plugin_collection_ref_order ON plugin_collection_items(collection_id,library_id,item_ref) WHERE live=1;
CREATE INDEX IF NOT EXISTS plugin_collection_item_ref ON plugin_collection_items(item_ref);
CREATE TABLE IF NOT EXISTS plugin_collection_tallies (
    collection_id BIGINT NOT NULL,
    library_id BIGINT NOT NULL,
    level TEXT NOT NULL,
    root INTEGER NOT NULL,
    total BIGINT NOT NULL,
    PRIMARY KEY (collection_id,library_id,level,root)
);
CREATE TABLE IF NOT EXISTS plugin_collection_revisions (
    collection_id BIGINT PRIMARY KEY,
    revision BIGINT NOT NULL
);
`

const collectionTallyAdd = `
INSERT INTO plugin_collection_tallies(collection_id,library_id,level,root,total)
SELECT collection_id,library_id,level,CASE WHEN parent_ref='' THEN 1 ELSE 0 END,1
FROM plugin_collection_items WHERE item_ref=NEW.item_ref AND live=1
ON CONFLICT(collection_id,library_id,level,root) DO UPDATE SET total=plugin_collection_tallies.total+1;
`
const collectionTallySubtract = `
UPDATE plugin_collection_tallies SET total=total-1
WHERE (collection_id,library_id,level,root) IN (
    SELECT collection_id,library_id,level,CASE WHEN parent_ref='' THEN 1 ELSE 0 END
    FROM plugin_collection_items WHERE item_ref=OLD.item_ref AND live=1
);
`

const collectionTallyRebuildSQL = `INSERT INTO plugin_collection_tallies(collection_id,library_id,level,root,total)
	SELECT collection_id,library_id,level,CASE WHEN parent_ref='' THEN 1 ELSE 0 END,COUNT(*) FROM plugin_collection_items`
const collectionTallyGroupSQL = ` GROUP BY collection_id,library_id,level,CASE WHEN parent_ref='' THEN 1 ELSE 0 END`

const collectionItemUpdate = `UPDATE plugin_collection_items
    SET library_id=NEW.library_id, level=NEW.level, parent_ref=NEW.parent_ref,
        sort_title=NEW.sort_title, added_at=NEW.added_at, released=NEW.released,
        year=NEW.year, rating=NEW.rating, idx=NEW.idx, live=1
    WHERE item_ref=NEW.item_ref;`

const collectionItemDelete = `UPDATE plugin_collection_items SET live=0 WHERE item_ref=OLD.item_ref;`
const collectionItemSortColumns = "library_id, level, parent_ref, sort_title, added_at, released, year, rating, idx"

func init() {
	// Version 37 formerly created the anchor tables. Version 39 replaces
	// the invalidation triggers on both engines before version 50 drops them.
	store.Register("pluginitems", 37, "SELECT 1;")
	store.Register("pluginitems", 50, `
DROP TABLE IF EXISTS plugin_collection_anchors;
DROP TABLE IF EXISTS plugin_collection_anchor_state;
`)
	store.Register("pluginitems", 36, `CREATE INDEX IF NOT EXISTS plugin_collection_ref_order ON plugin_collection_items(collection_id,library_id,item_ref) WHERE live=1;`)
	ddl := collectionIndexDDL
	for _, col := range []string{"sort_title", "added_at", "released", "year", "rating", "idx"} {
		for _, dir := range []string{"asc", "desc"} {
			ddl += fmt.Sprintf("CREATE INDEX IF NOT EXISTS plugin_collection_%s_%s ON plugin_collection_items(collection_id,library_id,%s %s,item_ref) WHERE live=1;\n", col, dir, col, dir)
		}
	}
	ddl += `CREATE INDEX IF NOT EXISTS plugin_collection_levels ON plugin_collection_items(collection_id,library_id,level,parent_ref) WHERE live=1;`
	const sqliteTriggers = `
DROP TRIGGER IF EXISTS plugin_collection_item_insert;
DROP TRIGGER IF EXISTS plugin_collection_item_update;
DROP TRIGGER IF EXISTS plugin_collection_item_delete;
CREATE TRIGGER plugin_collection_item_insert AFTER INSERT ON plugin_items BEGIN ` + collectionItemUpdate + collectionTallyAdd + ` END;
CREATE TRIGGER plugin_collection_item_update AFTER UPDATE OF ` + collectionItemSortColumns + ` ON plugin_items BEGIN ` + collectionTallySubtract + collectionItemUpdate + collectionTallyAdd + ` END;
CREATE TRIGGER plugin_collection_item_delete AFTER DELETE ON plugin_items BEGIN ` + collectionTallySubtract + collectionItemDelete + ` END;
`
	const pgTriggers = `
CREATE OR REPLACE FUNCTION plugin_sync_collection_item() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        ` + collectionTallySubtract + collectionItemDelete + `
    ELSE
        IF TG_OP = 'UPDATE' THEN
            ` + collectionTallySubtract + `
        END IF;
        ` + collectionItemUpdate + collectionTallyAdd + `
    END IF;
    RETURN NULL;
END;
$$;
DROP TRIGGER IF EXISTS plugin_collection_item_sync ON plugin_items;
CREATE TRIGGER plugin_collection_item_sync AFTER INSERT OR UPDATE OF ` + collectionItemSortColumns + ` OR DELETE ON plugin_items
    FOR EACH ROW EXECUTE FUNCTION plugin_sync_collection_item();
`
	pgDDL := strings.NewReplacer("item_ref TEXT", `item_ref TEXT COLLATE "C"`, "sort_title TEXT", `sort_title TEXT COLLATE "C"`).Replace(ddl)
	store.Register("pluginitems", 33, ddl+sqliteTriggers)
	store.RegisterDialect("pluginitems", 33, store.Postgres, pgDDL+pgTriggers)
	// Refresh trigger bodies on workspaces that already applied revision 33.
	store.Register("pluginitems", 38, sqliteTriggers)
	store.RegisterDialect("pluginitems", 38, store.Postgres, pgTriggers)
	store.RegisterLocalTable("plugin_collection_tallies")
	store.RegisterRestore("plugin_collection_tallies", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			clear := "DELETE FROM plugin_collection_tallies"
			if store.RestoreDialect(ctx) == store.Postgres {
				clear = "TRUNCATE plugin_collection_tallies"
			}
			if _, err := tx.ExecContext(ctx, clear); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, collectionTallyRebuildSQL+` WHERE live=1`+collectionTallyGroupSQL)
			return err
		}, nil
	}, "plugin_collection_tallies")
}

// ReplaceCollectionItemsTx is the item-only form used by store callers.
func (s *Service) ReplaceCollectionItemsTx(ctx context.Context, tx *sql.Tx, id int64, refs []core.ItemRef) error {
	picks := make([]core.CollectionItemPick, len(refs))
	for n, ref := range refs {
		picks[n].Ref = ref
	}
	return s.ReplaceCollectionPicksTx(ctx, tx, id, picks)
}

// ReplaceCollectionPicksTx publishes one ordered scope for items and parts,
// in the transaction that stores the collection's shared membership.
func (s *Service) ReplaceCollectionPicksTx(ctx context.Context, tx *sql.Tx, id int64, picks []core.CollectionItemPick) error {
	if err := s.StageCollectionPicksTx(ctx, tx, id, picks); err != nil {
		return err
	}
	return maintainShelfAdmissions(ctx, tx, store.DialectOf(s.db))
}

// StageCollectionPicksTx is used by the collection writer, which calls the
// shelf maintenance hook once after all membership and label changes.
func (s *Service) StageCollectionPicksTx(ctx context.Context, tx *sql.Tx, id int64, picks []core.CollectionItemPick) error {
	return stageCollectionPicksTx(ctx, tx, store.DialectOf(s.db), id, picks)
}

func stageCollectionPicksTx(ctx context.Context, tx *sql.Tx, dialect store.Dialect, id int64, picks []core.CollectionItemPick) error {
	prior, err := collectionShelfMembers(ctx, tx, id)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_collection_rank_builds VALUES(?) ON CONFLICT DO NOTHING`, id); err != nil {
		return err
	}
	for _, table := range []string{"plugin_collection_fields", "plugin_collection_terms", "plugin_collection_items", "plugin_collection_tallies"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE collection_id=?", id); err != nil {
			return err
		}
	}
	if len(picks) > 0 {
		type entry struct {
			Ref   string `json:"ref"`
			Key   int64  `json:"key"`
			Title string `json:"title"`
			Sort  string `json:"sort"`
			Index int    `json:"idx"`
		}
		records := make([]entry, 0, len(picks))
		for _, p := range picks {
			title := p.Title
			if p.Part > 0 && title == "" {
				title = fmt.Sprintf("Part %d", p.Index)
			}
			records = append(records, entry{string(p.Ref), int64(p.Part), title, SortTitle(title), p.Index})
		}
		raw, err := json.Marshal(records)
		if err != nil {
			return err
		}
		isPG := dialect == store.Postgres
		refs := `SELECT json_extract(value,'$.ref') AS item_ref,json_extract(value,'$.key') AS part_key,
			json_extract(value,'$.title') AS part_title,json_extract(value,'$.sort') AS part_sort,json_extract(value,'$.idx') AS part_index FROM json_each(?)`
		if isPG {
			refs = `SELECT r.ref AS item_ref,r.key AS part_key,r.title AS part_title,r.sort AS part_sort,r.idx AS part_index
				FROM jsonb_to_recordset(CAST(? AS jsonb)) AS r(ref text,key bigint,title text,sort text,idx bigint)`
		}
		from := collectionItemJoin(isPG, "("+refs+") r")
		if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_collection_items
			(collection_id,item_ref,source_ref,part_key,part_title,library_id,level,parent_ref,sort_title,added_at,released,year,rating,idx,rating_level,live,updated_at,track_order,rating_key)
			SELECT ?,CASE WHEN r.part_key=0 THEN i.item_ref ELSE CAST(r.part_key AS TEXT) END,
			  i.item_ref,r.part_key,r.part_title,i.library_id,i.level,i.parent_ref,
			  CASE WHEN r.part_key=0 THEN i.sort_title ELSE r.part_sort END,
			  i.added_at,i.released,i.year,i.rating,CASE WHEN r.part_key=0 THEN i.idx ELSE r.part_index END,i.rating_level,1,i.updated_at,i.track_order,
			  `+memberKeySQL(true)+` FROM `+from+
			` WHERE TRUE ON CONFLICT(collection_id,item_ref) DO NOTHING`, id, string(raw)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, collectionFieldRebuild+" AND r.collection_id=?", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, collectionTallyRebuildSQL+` WHERE collection_id=? AND live=1`+collectionTallyGroupSQL, id); err != nil {
			return err
		}
		if err := rebuildCollectionTerms(ctx, tx, dialect, id); err != nil {
			return err
		}
	}
	if err := rebuildCollectionFacets(ctx, tx, dialect, true); err != nil {
		return err
	}
	if err := rebuildCollectionRankBuckets(ctx, tx, dialect, id, true); err != nil {
		return err
	}
	current, err := collectionShelfMembers(ctx, tx, id)
	if err != nil {
		return err
	}
	changed := make(map[string]struct{})
	for ref, member := range current {
		if old, ok := prior[ref]; !ok || old != member {
			changed[member.source] = struct{}{}
			if ok {
				changed[old.source] = struct{}{}
			}
		}
		delete(prior, ref)
	}
	for _, old := range prior {
		changed[old.source] = struct{}{}
	}
	if len(changed) != 0 {
		keys := make([]core.ItemRef, 0, len(changed))
		for ref := range changed {
			keys = append(keys, core.ItemRef(ref))
		}
		values, bind := memberRefSource(dialect == store.Postgres, keys)
		if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_shelf_admission_dirty(library_id,item_ref)
			SELECT library_id,item_ref FROM plugin_items WHERE item_ref IN (`+values+`)
			ORDER BY library_id,item_ref ON CONFLICT DO NOTHING`, bind); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO plugin_collection_revisions(collection_id,revision) VALUES(?,1)
		ON CONFLICT(collection_id) DO UPDATE SET revision=plugin_collection_revisions.revision+1`, id)
	return err
}

func collectionEntryJoin(isPG bool, from string) string {
	if isPG {
		return from + " CROSS JOIN LATERAL (SELECT * FROM plugin_items WHERE item_ref=r.source_ref LIMIT 1) i"
	}
	return from + " CROSS JOIN plugin_items i INDEXED BY sqlite_autoindex_plugin_items_1 ON i.item_ref=r.source_ref"
}

const collectionPartKeySQL = "r.part_key"

func memberKeySQL(collection bool) string {
	if collection {
		return collectionRatingKeySQL(collectionPartKeySQL, "i.seq")
	}
	return pluginRatingKeySQL("i.seq")
}

// memberCursorRef matches the collection index tie-breaker. It is only
// used in cursors, so a numeric member token never becomes an action ref.
func memberCursorRef(item core.KindItem) string {
	id := item.Identity()
	if id.PartKey != 0 {
		return id.PartKey.String()
	}
	return string(id.SourceRef)
}

func collectionProjectedCols(cols string) string {
	return strings.NewReplacer("i.seq", "CASE WHEN "+collectionPartKeySQL+"=0 THEN i.seq ELSE -"+collectionPartKeySQL+" END",
		"i.title", "CASE WHEN r.part_key=0 THEN i.title ELSE r.part_title END", "i.sort_title", "r.sort_title", "i.idx", "r.idx", "i.track_order", "r.track_order").Replace(cols)
}

// CollectionPart resolves only an explicitly picked part, using the
// collection's primary key and the same source policies as its browse page.
func (s *Service) CollectionPart(ctx context.Context, collectionID int64, libraryID core.LibraryID, partKey core.RatingKey, policy, scopePolicy *libraryfilter.Filter) (core.KindItem, error) {
	if collectionID <= 0 || !partKey.IsPluginKey() {
		return core.KindItem{}, core.ErrNotFound
	}
	condition, args := collectionPredicate(collectionID, libraryID)
	var where strings.Builder
	where.WriteString(condition + " AND r.item_ref=? AND " + collectionPartKeySQL + "=?")
	args = append(args, partKey.String(), int64(partKey))
	for _, filter := range []*libraryfilter.Filter{policy, scopePolicy} {
		if err := s.appendVisibility(ctx, &where, &args, libraryID, filter, false); err != nil {
			return core.KindItem{}, err
		}
	}
	from := collectionEntryJoin(store.DialectOf(s.db) == store.Postgres, "plugin_collection_items r")
	items, err := s.queryItems(ctx, "SELECT "+collectionProjectedCols(prefixedItemCols("i."))+" FROM "+from+" WHERE "+where.String(), args, true)
	if err != nil {
		return core.KindItem{}, err
	}
	if len(items) == 0 {
		return core.KindItem{}, core.ErrNotFound
	}
	return items[0], nil
}

func (s *Service) CollectionRevision(ctx context.Context, id int64) (int64, error) {
	var revision int64
	err := s.catalogueReader(ctx).QueryRowContext(ctx, `SELECT revision FROM plugin_collection_revisions WHERE collection_id=?`, id).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return revision, err
}

func collectionItemJoin(isPG bool, from string) string {
	if isPG {
		return from + " CROSS JOIN LATERAL (SELECT * FROM plugin_items WHERE item_ref=r.item_ref LIMIT 1) i"
	}
	return from + " CROSS JOIN plugin_items i INDEXED BY sqlite_autoindex_plugin_items_1 ON i.item_ref=r.item_ref"
}

func collectionIndexTable(isPG bool, orderBy string) string {
	from := "plugin_collection_items r"
	if !isPG {
		index := "plugin_collection_ref_order"
		if strings.HasPrefix(orderBy, "i.rating_key ") {
			index = "plugin_collection_rating_key_page"
		} else if strings.Contains(orderBy, ",") {
			fields := strings.Fields(orderBy)
			column := strings.TrimPrefix(fields[0], "i.")
			index = "plugin_collection_" + column + "_asc"
			if (column == "released" || column == "updated_at" || column == "track_order") && fields[1] == "DESC," {
				index = "plugin_collection_" + column + "_desc"
			}
		}
		from += " INDEXED BY " + index
	}
	return from
}

func collectionIndexSource(isPG bool, orderBy string) string {
	if orderBy == "" {
		return collectionEntryJoin(isPG, "plugin_collection_items r")
	}
	return collectionEntryJoin(isPG, collectionIndexTable(isPG, orderBy))
}

func collectionPredicate(collectionID int64, libraryID core.LibraryID) (string, []any) {
	return "r.collection_id=? AND r.library_id=? AND r.live=1", []any{collectionID, int64(libraryID)}
}

func (s *Service) collectionBrowseTally(ctx context.Context, q BrowseQuery, parentRef, level string) (browseTallyInfo, error) {
	if parentRef != "" || q.ProjectedVisibility != "" || !q.ProjectedReleaseOldest.IsZero() ||
		!q.Policy.Passive() || !q.ScopePolicy.Passive() || !q.TabPolicy.Passive() || q.Hidden ||
		q.PersonID > 0 || q.Watched != nil || q.MaxContentRating != "" || len(q.ExcludeKeys) > 0 || q.ReleaseFrom != nil ||
		hasActiveFacets(q.Facets) || hasActiveFacets(q.AllFacets) || hasActiveFacets(q.ExcludeFacets) ||
		hasActiveAnyGroups(q.AnyGroups) || len(q.Empty) > 0 || hasActiveExcludeQuery(q.ExcludeQuery) {
		return browseTallyInfo{}, nil
	}
	query := `SELECT COALESCE(SUM(total),0) FROM plugin_collection_tallies WHERE collection_id=? AND library_id=?`
	args := []any{q.CollectionID, int64(q.LibraryID)}
	switch {
	case len(q.Levels) > 0:
		query += " AND level IN (" + store.Placeholders(len(q.Levels)) + ")"
		for _, lv := range q.Levels {
			args = append(args, strings.TrimSpace(lv))
		}
	case level != "":
		query += " AND level=?"
		args = append(args, level)
	case !q.AnyLevel:
		query += " AND root=1"
	}
	var tally browseTallyInfo
	err := s.catalogueReader(ctx).QueryRowContext(ctx, query, args...).Scan(&tally.total)
	tally.totalExact = err == nil
	return tally, err
}

// CollectionKindLibraries reads build tallies in scope order without
// resolving each member for the console's collection source picker.
func (s *Service) CollectionKindLibraries(ctx context.Context, ids []int64) (map[int64][]core.LibraryID, error) {
	out := make(map[int64][]core.LibraryID)
	for chunk := range store.Chunks(ids, 400) {
		args := make([]any, len(chunk))
		for n, id := range chunk {
			args[n] = id
		}
		rows, err := s.catalogueReader(ctx).QueryContext(ctx, `SELECT collection_id,library_id FROM plugin_collection_tallies
			WHERE total>0 AND collection_id IN (`+store.Placeholders(len(chunk))+`) GROUP BY collection_id,library_id`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var library core.LibraryID
			if err := rows.Scan(&id, &library); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = append(out[id], library)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// appendExcludedMemberKeys uses the same member identity as watch state,
// comparing ordinary keys as sequences so the item column stays unwrapped.
func appendExcludedMemberKeys(where *strings.Builder, args *[]any, keys []core.RatingKey, collection bool) {
	var seqs, parts []string
	var partArgs []any
	for _, key := range keys {
		if seq := key.PluginSeq(); seq > 0 {
			seqs = append(seqs, "?")
			*args = append(*args, seq)
		}
		if collection && key.IsPluginKey() {
			parts = append(parts, "?")
			partArgs = append(partArgs, int64(key))
		}
	}
	if len(seqs) > 0 {
		if collection {
			where.WriteString(" AND (" + collectionPartKeySQL + ">0 OR i.seq NOT IN (" + strings.Join(seqs, ",") + "))")
		} else {
			where.WriteString(" AND i.seq NOT IN (" + strings.Join(seqs, ",") + ")")
		}
	}
	if len(parts) > 0 {
		where.WriteString(" AND " + collectionPartKeySQL + " NOT IN (" + strings.Join(parts, ",") + ")")
		*args = append(*args, partArgs...)
	}
}
