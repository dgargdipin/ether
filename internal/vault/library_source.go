package vault

import (
	"context"
	"database/sql"
	"maps"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// The source label of a title is the first matching release in the selected
// direction. Store both representatives and all kind/health filter variants
// so a page can seek directly into title rows, including filtered pages.
const librarySourceTable = "vault_library_source_titles"

func librarySourceSort(source string) string {
	return `COALESCE(
 (SELECT sort_key FROM vault_library_source_names n WHERE n.source=` + source + `),
 CASE WHEN ` + source + `='' THEN '' WHEN ` + source + `='owner:upload' THEN 'uploaded'
 WHEN ` + source + `='` + LegacyAliasIndexer + `' THEN 'legacy cache'
 WHEN ` + source + ` LIKE 'import:%' THEN 'imported' ELSE 'removed indexer' END)`
}

func librarySourceRebuild(where string) string {
	return `INSERT INTO vault_library_source_titles
 (descending,kind_filter,health_filter,title_group,source_sort_key,release_key)
 SELECT * FROM (WITH members AS (
 SELECT key,kind,health,` + libraryTitleKey + ` AS title_group,` + librarySourceSort("vault_releases.source") + ` AS source_sort_key
 FROM vault_releases WHERE dead=0` + where + `
), filtered AS (
 SELECT key,title_group,source_sort_key,
  CASE WHEN k.on_filter=1 THEN kind ELSE '' END AS kind_filter,
  CASE WHEN h.on_filter=1 THEN health ELSE -1 END AS health_filter
 FROM members CROSS JOIN (SELECT 0 AS on_filter UNION ALL SELECT 1) k
 CROSS JOIN (SELECT 0 AS on_filter UNION ALL SELECT 1) h
), ranked AS (
 SELECT *,row_number() OVER (
  PARTITION BY title_group,kind_filter,health_filter ORDER BY source_sort_key,key
 ) AS first_source,row_number() OVER (
  PARTITION BY title_group,kind_filter,health_filter ORDER BY source_sort_key DESC,key DESC
 ) AS last_source FROM filtered
)
 SELECT 0,kind_filter,health_filter,title_group,source_sort_key,key FROM ranked WHERE first_source=1
 UNION ALL
 SELECT 1,kind_filter,health_filter,title_group,source_sort_key,key FROM ranked WHERE last_source=1) source_rows`
}

// An insert can only replace a representative with the new release. Compare
// its eight sort/filter variants against the stored winners instead of
// re-ranking every release in the title group after each insert.
func sqliteLibrarySourceInsertTrigger() string {
	group := strings.ReplaceAll(titleKeyExpression, "@", "new.")
	return `
DROP TRIGGER vault_library_source_insert;
CREATE TRIGGER vault_library_source_insert AFTER INSERT ON vault_releases WHEN new.dead=0
BEGIN
 INSERT INTO vault_library_source_titles
  (descending,kind_filter,health_filter,title_group,source_sort_key,release_key)
 SELECT d.enabled,CASE WHEN k.enabled=1 THEN new.kind ELSE '' END,
  CASE WHEN h.enabled=1 THEN new.health ELSE -1 END,
  candidate.title_group,candidate.source_sort_key,new.key
 FROM (SELECT ` + group + ` AS title_group,` + librarySourceSort("new.source") + ` AS source_sort_key) candidate
 CROSS JOIN (SELECT 0 AS enabled UNION ALL SELECT 1) d
 CROSS JOIN (SELECT 0 AS enabled UNION ALL SELECT 1) k
 CROSS JOIN (SELECT 0 AS enabled UNION ALL SELECT 1) h
 WHERE true
 ON CONFLICT(title_group,descending,kind_filter,health_filter) DO UPDATE SET
  source_sort_key=excluded.source_sort_key,release_key=excluded.release_key
 WHERE (excluded.descending=0 AND (excluded.source_sort_key,excluded.release_key) <
  (vault_library_source_titles.source_sort_key,vault_library_source_titles.release_key))
 OR (excluded.descending=1 AND (excluded.source_sort_key,excluded.release_key) >
  (vault_library_source_titles.source_sort_key,vault_library_source_titles.release_key));
END;`
}

func init() {
	schema := `
CREATE TABLE vault_library_source_names(source TEXT PRIMARY KEY,sort_key TEXT NOT NULL);
CREATE TABLE vault_library_source_titles (
 descending INTEGER NOT NULL,kind_filter TEXT NOT NULL,health_filter INTEGER NOT NULL,
 title_group TEXT NOT NULL,source_sort_key TEXT NOT NULL,release_key TEXT NOT NULL,
 PRIMARY KEY (title_group,descending,kind_filter,health_filter)
);
CREATE INDEX vault_library_source_seek ON vault_library_source_titles
 (descending,kind_filter,health_filter,source_sort_key,title_group);
`
	oldKey := strings.ReplaceAll(titleKeyExpression, "@", "old.")
	newKey := strings.ReplaceAll(titleKeyExpression, "@", "new.")
	oldGroup := "title_group=" + oldKey
	newGroup := "title_group=" + newKey
	remove := "DELETE FROM " + librarySourceTable + " WHERE " + oldGroup + ";"
	refresh := "DELETE FROM " + librarySourceTable + " WHERE " + newGroup + ";" +
		librarySourceRebuild(" AND "+libraryTitleKey+"="+newKey) + ";"
	rebuildOld := librarySourceRebuild(" AND "+libraryTitleKey+"="+oldKey) + ";"
	rebuildPrevious := librarySourceRebuild(" AND "+libraryTitleKey+"="+oldKey+" AND "+oldKey+"<>"+newKey) + ";"
	changed := `old.dead<>new.dead OR old.kind<>new.kind OR old.health<>new.health
 OR old.source<>new.source OR ` + oldKey + "<>" + newKey
	// The titles are filled after the server listens (library_backfill.go).
	store.Register("vault", 13, schema+store.BackfillPending(librarySourceBackfill)+`
CREATE TRIGGER vault_library_source_insert AFTER INSERT ON vault_releases WHEN new.dead=0
BEGIN `+refresh+` END;
CREATE TRIGGER vault_library_source_delete AFTER DELETE ON vault_releases WHEN old.dead=0
BEGIN `+remove+rebuildOld+` END;
CREATE TRIGGER vault_library_source_update AFTER UPDATE ON vault_releases WHEN `+changed+`
BEGIN `+remove+rebuildPrevious+refresh+` END;
`)
	store.RegisterDialect("vault", 13, store.Postgres, schema+store.BackfillPending(librarySourceBackfill)+`
CREATE FUNCTION vault_refresh_library_source() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF NOT (`+changed+`) THEN RETURN NULL; END IF;
 END IF;
 PERFORM id FROM vault_library_stats WHERE id=1 FOR UPDATE;
 IF TG_OP='DELETE' THEN `+remove+rebuildOld+` ELSE
  IF TG_OP='UPDATE' THEN `+remove+rebuildPrevious+` END IF;
  `+refresh+`
 END IF;
 RETURN NULL;
END;
$$;
CREATE TRIGGER vault_library_source_change AFTER INSERT OR UPDATE OR DELETE ON vault_releases
 FOR EACH ROW EXECUTE FUNCTION vault_refresh_library_source();
`)
	store.RegisterLocalTable(librarySourceTable)
	store.RegisterRestore("vault_library_source", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+librarySourceTable); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, librarySourceRebuild(""))
			return err
		}, nil
	}, librarySourceTable)
}

// Re-rank each affected title once. In particular, a bulk import can add
// thousands of releases to the same title in a single statement.
func postgresLibrarySourceTriggers() string {
	oldKey := strings.ReplaceAll(titleKeyExpression, "@", "o.")
	newKey := strings.ReplaceAll(titleKeyExpression, "@", "n.")
	oldGroups := "SELECT " + oldKey + " FROM old_releases AS o WHERE o.dead=0"
	newGroups := "SELECT " + newKey + " FROM new_releases AS n WHERE n.dead=0"
	match := `o.key=n.key AND (o.dead,o.kind,o.health,o.source,` + oldKey + `)
  IS NOT DISTINCT FROM (n.dead,n.kind,n.health,n.source,` + newKey + `)`
	updatedGroups := oldGroups + " AND NOT EXISTS (SELECT 1 FROM new_releases AS n WHERE " + match + ")" +
		" UNION " + newGroups + " AND NOT EXISTS (SELECT 1 FROM old_releases AS o WHERE " + match + ")"
	refresh := func(groups string) string {
		return "DELETE FROM " + librarySourceTable + " WHERE title_group IN (" + groups + ");" +
			librarySourceRebuild(" AND "+libraryTitleKey+" IN ("+groups+")") + ";"
	}
	return `
DROP TRIGGER vault_library_source_change ON vault_releases;
CREATE OR REPLACE FUNCTION vault_refresh_library_source() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF NOT EXISTS (` + updatedGroups + `) THEN RETURN NULL; END IF;
 END IF;
 -- Take the same lock as the stats and source-name writers before reading
 -- the release groups, so their representatives include concurrent commits.
 PERFORM id FROM vault_library_stats WHERE id=1 FOR UPDATE;
 IF TG_OP='INSERT' THEN
  ` + refresh(newGroups) + `
 ELSIF TG_OP='DELETE' THEN
  ` + refresh(oldGroups) + `
 ELSE
  ` + refresh(updatedGroups) + `
 END IF;
 RETURN NULL;
END;
$$;
CREATE TRIGGER vault_library_source_insert AFTER INSERT ON vault_releases
 REFERENCING NEW TABLE AS new_releases FOR EACH STATEMENT EXECUTE FUNCTION vault_refresh_library_source();
CREATE TRIGGER vault_library_source_delete AFTER DELETE ON vault_releases
 REFERENCING OLD TABLE AS old_releases FOR EACH STATEMENT EXECUTE FUNCTION vault_refresh_library_source();
CREATE TRIGGER vault_library_source_update AFTER UPDATE ON vault_releases
 REFERENCING OLD TABLE AS old_releases NEW TABLE AS new_releases
 FOR EACH STATEMENT EXECUTE FUNCTION vault_refresh_library_source();
`
}

// SetLibrarySourceNames runs on source configuration writes. Renames only
// rebuild titles that have releases from the changed sources. Names this
// process already applied cost no statement, and unchanged names are found
// with one read outside a write transaction.
func (v *library) SetLibrarySourceNames(ctx context.Context, names map[string]string) error {
	names = maps.Clone(names)
	v.sourceNamesMu.Lock()
	defer v.sourceNamesMu.Unlock()
	if v.sourceNames != nil && maps.Equal(v.sourceNames, names) {
		return nil
	}
	changed, err := librarySourceNameChanges(ctx, v.DB, names)
	if err != nil {
		return err
	}
	if len(changed) > 0 {
		err = v.write(ctx, func(tx *sql.Tx) error { return v.applyLibrarySourceNames(ctx, tx, names) })
	}
	if err == nil {
		v.sourceNames = names
		if v.sourceNames == nil {
			v.sourceNames = map[string]string{}
		}
	}
	return err
}

// librarySourceNameChanges returns the stored sort keys names changes: a
// source's new key, or "" for a source no longer named.
func librarySourceNameChanges(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, names map[string]string) (map[string]string, error) {
	names = maps.Clone(names)
	rows, err := q.QueryContext(ctx, "SELECT source,sort_key FROM vault_library_source_names")
	if err != nil {
		return nil, err
	}
	changed := make(map[string]string)
	for rows.Next() {
		var id, previous string
		if err := rows.Scan(&id, &previous); err != nil {
			rows.Close()
			return nil, err
		}
		if next := strings.ToLower(strings.TrimSpace(names[id])); next != previous {
			changed[id] = next
		}
		delete(names, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for id, name := range names {
		if key := strings.ToLower(strings.TrimSpace(name)); key != "" {
			changed[id] = key
		}
	}
	return changed, nil
}

func (v *library) applyLibrarySourceNames(ctx context.Context, tx *sql.Tx, names map[string]string) error {
	if store.DialectOf(v.DB) == store.Postgres {
		if _, err := tx.ExecContext(ctx, "SELECT id FROM vault_library_stats WHERE id=1 FOR UPDATE"); err != nil {
			return err
		}
	}
	changed, err := librarySourceNameChanges(ctx, tx, names)
	if err != nil || len(changed) == 0 {
		return err
	}
	for id, key := range changed {
		if key == "" {
			_, err = tx.ExecContext(ctx, "DELETE FROM vault_library_source_names WHERE source=?", id)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO vault_library_source_names(source,sort_key) VALUES(?,?)
 ON CONFLICT(source) DO UPDATE SET sort_key=excluded.sort_key`, id, key)
		}
		if err != nil {
			return err
		}
		groups := "(SELECT " + libraryTitleKey + " FROM vault_releases WHERE source=? AND dead=0)"
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+librarySourceTable+" WHERE title_group IN "+groups, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, librarySourceRebuild(" AND "+libraryTitleKey+" IN "+groups), id); err != nil {
			return err
		}
	}
	return nil
}

func (v *library) listLibraryBySource(ctx context.Context, q ListQuery, cur *listCursor, limit int) (ListPageResult, error) {
	dir, cmp := "ASC", ">"
	if q.Desc {
		dir, cmp = "DESC", "<"
	}
	health := -1
	if q.Health != nil {
		health = int(*q.Health)
	}
	where := "descending=? AND kind_filter=? AND health_filter=?"
	args := []any{flag(q.Desc), q.Kind, health}
	if cur != nil {
		where += " AND (source_sort_key,title_group) " + cmp + " (?,?)"
		args = append(args, cur.Str, cur.Key)
	}
	order := "source_sort_key " + dir + ",title_group " + dir
	cols := "r." + strings.ReplaceAll(columns, ",", ",r.")
	query := "SELECT " + cols + ",s.title_group,s.source_sort_key,r.library_name FROM (SELECT title_group,source_sort_key,release_key FROM " +
		librarySourceTable + " WHERE " + where + " ORDER BY " + order + " LIMIT ?) s " +
		"JOIN vault_releases r ON r.key=s.release_key ORDER BY " + order
	return v.queryLibraryTitles(ctx, q, SortSource, limit, query, append(args, limit+1)...)
}
