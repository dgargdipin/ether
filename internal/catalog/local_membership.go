package catalog

import (
	"context"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func localLibrarySource(f core.Filter) string {
	if len(f.CatalogueSources) == 1 && core.IsLocalCatalogueSource(f.CatalogueSources[0]) {
		return f.CatalogueSources[0]
	}
	return ""
}

func ownedLibrarySource(f core.Filter) bool {
	return arrLibrarySource(f) != "" || localLibrarySource(f) != ""
}

func parseLocalLibrarySource(source string) (int64, bool) {
	if !core.IsLocalCatalogueSource(source) {
		return 0, false
	}
	raw := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(source), "local:"), "local_")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func (c *Catalog) localChildKeys(kind core.MediaType, oneShow bool) string {
	d := store.DialectOf(c.db)
	fromFiles := func(from, alias, match string) string {
		if d == store.Postgres {
			return "SELECT child.key FROM " + from + " CROSS JOIN LATERAL (SELECT " + alias +
				".key FROM catalog_titles " + alias + " WHERE " + match + " OFFSET 0) child"
		}
		return "SELECT " + alias + ".key FROM " + from + " CROSS JOIN catalog_titles " + alias + " WHERE " + match
	}
	if oneShow {
		if kind == core.TypeSeason {
			const head = `WITH files AS MATERIALIZED (
 SELECT DISTINCT lf.title_key AS show_key, lfe.season
 FROM local_files lf
 JOIN local_roots lr ON lr.id=lf.root_id
 JOIN local_file_episodes lfe ON lfe.file_id=lf.id
 WHERE lr.library_id=? AND lf.match_state='matched' AND lf.title_key<>0 AND lf.title_key=?
) `
			return head + fromFiles("files lf", "s", "s.type='season' AND s.show_key=lf.show_key AND s.season=lf.season")
		}
		const head = `WITH files AS MATERIALIZED (
 SELECT DISTINCT lf.title_key AS show_key, lfe.season, lfe.episode
 FROM local_files lf
 JOIN local_roots lr ON lr.id=lf.root_id
 JOIN local_file_episodes lfe ON lfe.file_id=lf.id
 WHERE lr.library_id=? AND lf.match_state='matched' AND lf.title_key<>0 AND lf.title_key=?
) `
		return head + fromFiles("files lf", "e", "e.type='episode' AND e.show_key=lf.show_key AND e.season=lf.season AND e.episode=lf.episode")
	}
	if kind == core.TypeSeason {
		const head = `WITH files AS MATERIALIZED (
 SELECT DISTINCT lf.title_key AS show_key, lfe.season
 FROM libraries_catalogue_members lcm
 JOIN local_files lf ON lf.title_key=lcm.key AND lf.match_state='matched' AND lf.title_key<>0
 JOIN local_roots lr ON lr.id=lf.root_id AND lr.library_id=?
 JOIN local_file_episodes lfe ON lfe.file_id=lf.id
 WHERE lcm.source_id=? AND lcm.key>? AND lcm.key<?
) `
		return head + fromFiles("files lf", "s", "s.type='season' AND s.show_key=lf.show_key AND s.season=lf.season")
	}
	const head = `WITH files AS MATERIALIZED (
 SELECT DISTINCT lf.title_key AS show_key, lfe.season, lfe.episode
 FROM libraries_catalogue_members lcm
 JOIN local_files lf ON lf.title_key=lcm.key AND lf.match_state='matched' AND lf.title_key<>0
 JOIN local_roots lr ON lr.id=lf.root_id AND lr.library_id=?
 JOIN local_file_episodes lfe ON lfe.file_id=lf.id
 WHERE lcm.source_id=? AND lcm.key>? AND lcm.key<?
) `
	return head + fromFiles("files lf", "e", "e.type='episode' AND e.show_key=lf.show_key AND e.season=lf.season AND e.episode=lf.episode")
}

func localChildMatched(alias string, kind core.MediaType) string {
	match := "lfe.season=" + alias + ".season"
	if kind != core.TypeSeason {
		match += " AND lfe.episode=" + alias + ".episode"
	}
	return "EXISTS (SELECT 1 FROM local_files lf JOIN local_roots lr ON lr.id=lf.root_id JOIN local_file_episodes lfe ON lfe.file_id=lf.id" +
		" WHERE lr.library_id=? AND lf.match_state='matched' AND lf.title_key<>0 AND lf.title_key=" + alias + ".show_key AND " + match + ")"
}

func (c *Catalog) localStoredChildCondition(alias string, f core.Filter, kind core.MediaType) (string, []any, bool) {
	source := localLibrarySource(f)
	libID, ok := parseLocalLibrarySource(source)
	if !ok {
		return "", nil, false
	}
	if f.IncludeKeys != nil {
		return localChildMatched(alias, kind), []any{libID}, true
	}
	storageKey := core.CatalogueSourceStorageKey(core.LocalCatalogueSource(core.LibraryID(libID)))
	return c.keySubqueryCondition(alias+".key", c.localChildKeys(kind, false)),
		[]any{libID, storageKey, showKeyStart, showKeyEnd}, true
}

func localLibraryMatchSQL(libraryScope string) string {
	const matched = `(
		(t.type IN ('movie','show') AND EXISTS (
			SELECT 1 FROM local_roots lr
			JOIN local_files lf ON lf.root_id=lr.id
			WHERE lr.library_id=l.id AND lf.match_state='matched' AND lf.title_key<>0 AND lf.title_key=t.key
		)) OR (t.type='season' AND EXISTS (
			SELECT 1 FROM local_roots lr
			JOIN local_files lf ON lf.root_id=lr.id
			JOIN local_file_episodes lfe ON lfe.file_id=lf.id
			WHERE lr.library_id=l.id AND lf.match_state='matched' AND lf.title_key<>0 AND lf.title_key=t.show_key AND lfe.season=t.season
		)) OR (t.type='episode' AND EXISTS (
			SELECT 1 FROM local_roots lr
			JOIN local_files lf ON lf.root_id=lr.id
			JOIN local_file_episodes lfe ON lfe.file_id=lf.id
			WHERE lr.library_id=l.id AND lf.match_state='matched' AND lf.title_key<>0 AND lf.title_key=t.show_key AND lfe.season=t.season AND lfe.episode=t.episode
		))
	)`
	return "(SELECT 1 FROM libraries l WHERE l.deleted=0 AND l.source='local-folders'" + libraryScope + " AND " + matched + ")"
}

func (c *Catalog) localLibraryMatched(ctx context.Context, key core.RatingKey, libraryScope string, args []any) bool {
	var one int
	q := "SELECT 1 FROM catalog_titles t WHERE t.key=? AND t.adult=0 AND EXISTS " + localLibraryMatchSQL(libraryScope)
	return c.db.QueryRowContext(ctx, q, append([]any{key}, args...)...).Scan(&one) == nil
}
