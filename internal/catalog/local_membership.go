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
		" WHERE lr.library_id=? AND lf.match_state='matched' AND lf.title_key<>0 AND lf.title_key=" + alias + ".show_key AND " + match + " LIMIT 1 OFFSET 0)"
}

func (c *Catalog) localStoredChildCondition(alias string, f core.Filter, kind core.MediaType) (string, []any, bool) {
	source := localLibrarySource(f)
	libID, ok := parseLocalLibrarySource(source)
	if !ok {
		return "", nil, false
	}
	if f.IncludeKeys != nil || f.SearchVisibility {
		return localChildMatched(alias, kind), []any{libID}, true
	}
	storageKey := core.CatalogueSourceStorageKey(core.LocalCatalogueSource(core.LibraryID(libID)))
	return c.keySubqueryCondition(alias+".key", c.localChildKeys(kind, false)),
		[]any{libID, storageKey, showKeyStart, showKeyEnd}, true
}

// localLibraryMatchSQL probes files by the requested title or show key.
// Each OFFSET keeps PostgreSQL from flattening the correlated lookup into
// a join that can start with all libraries, roots, or episode mappings.
func localLibraryMatchSQL(libraryScope string) string {
	return `(t.type IN ('movie','show','season','episode') AND EXISTS (
		SELECT 1 FROM local_files lf
		WHERE lf.match_state='matched' AND lf.title_key<>0
		AND lf.title_key=CASE WHEN t.type IN ('season','episode') THEN t.show_key ELSE t.key END
		AND CASE
			WHEN t.type='season' THEN EXISTS (
				SELECT 1 FROM local_file_episodes lfe WHERE lfe.file_id=lf.id AND lfe.season=t.season
				LIMIT 1 OFFSET 0
			)
			WHEN t.type='episode' THEN EXISTS (
				SELECT 1 FROM local_file_episodes lfe WHERE lfe.file_id=lf.id AND lfe.season=t.season AND lfe.episode=t.episode
				LIMIT 1 OFFSET 0
			)
			ELSE TRUE
		END
		AND EXISTS (
			SELECT 1 FROM local_roots lr WHERE lr.id=lf.root_id AND EXISTS (
				SELECT 1 FROM libraries l WHERE l.id=lr.library_id AND l.deleted=0` + libraryScope + `
				LIMIT 1 OFFSET 0
			) LIMIT 1 OFFSET 0
		) LIMIT 1 OFFSET 0
	))`
}

func (c *Catalog) localLibraryMatched(ctx context.Context, key core.RatingKey, libraryScope string, args []any) bool {
	var one int
	q := "SELECT 1 FROM catalog_titles t WHERE t.key=? AND t.adult=0 AND " + localLibraryMatchSQL(libraryScope)
	return c.db.QueryRowContext(ctx, q, append([]any{key}, args...)...).Scan(&one) == nil
}

// OwnedShowEpisodeKeys returns each show's owned episode keys grouped by season
// for one local-folder or Arr library source in a single batched query.
func (c *Catalog) OwnedShowEpisodeKeys(ctx context.Context, source string, shows []core.RatingKey) (map[core.RatingKey]map[int][]core.RatingKey, error) {
	out := make(map[core.RatingKey]map[int][]core.RatingKey)
	if len(shows) == 0 {
		return out, nil
	}
	seen := make(map[core.RatingKey]bool, len(shows))
	uniq := make([]core.RatingKey, 0, len(shows))
	for _, k := range shows {
		if k != 0 && !seen[k] {
			seen[k] = true
			uniq = append(uniq, k)
		}
	}
	if len(uniq) == 0 {
		return out, nil
	}
	query, args := c.ownedShowEpisodeSQL(source, uniq)
	if query == "" {
		return out, nil
	}
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var showKey, epKey core.RatingKey
		var season int
		if err := rows.Scan(&showKey, &season, &epKey); err != nil {
			return nil, err
		}
		seasons := out[showKey]
		if seasons == nil {
			seasons = make(map[int][]core.RatingKey)
			out[showKey] = seasons
		}
		seasons[season] = append(seasons[season], epKey)
	}
	return out, rows.Err()
}

func (c *Catalog) ownedShowEpisodeSQL(source string, shows []core.RatingKey) (string, []any) {
	d := store.DialectOf(c.db)
	var query string
	var args []any
	if libID, ok := parseLocalLibrarySource(source); ok {
		keyFilter, keyArgs := c.keyMembership("lf.title_key", false, shows)
		args = append([]any{libID}, keyArgs...)
		head := `WITH files AS MATERIALIZED (
 SELECT DISTINCT lf.title_key AS show_key, lfe.season, lfe.episode
 FROM local_files lf
 JOIN local_roots lr ON lr.id=lf.root_id
 JOIN local_file_episodes lfe ON lfe.file_id=lf.id
 WHERE lr.library_id=? AND lf.match_state='matched' AND ` + keyFilter + `
) `
		if d == store.Postgres {
			query = head + `SELECT DISTINCT child.show_key, child.season, child.key FROM files lf CROSS JOIN LATERAL (
 SELECT e.show_key, e.season, e.key FROM catalog_titles e
 WHERE e.type='episode' AND e.adult=0 AND e.show_key=lf.show_key AND e.season=lf.season AND e.episode=lf.episode
 OFFSET 0) child`
		} else {
			query = head + `SELECT DISTINCT e.show_key, e.season, e.key FROM files lf CROSS JOIN catalog_titles e
 WHERE e.type='episode' AND e.adult=0 AND e.show_key=lf.show_key AND e.season=lf.season AND e.episode=lf.episode`
		}
	} else if core.IsArrCatalogueSource(source) {
		keyFilter, keyArgs := c.keyMembership("af.key", false, shows)
		args = append([]any{source}, keyArgs...)
		files := "arr_downloaded_files af" + c.indexedBy("arr_downloaded_files_show")
		head := `WITH files AS MATERIALIZED (
 SELECT DISTINCT af.key, af.season, af.episode, af.tvdb FROM ` + files + ` WHERE af.source_id=? AND ` + keyFilter + `
) `
		const epBase = "e.type='episode' AND e.adult=0 AND e.show_key=af.key AND "
		branch := func(match string) string {
			if d == store.Postgres {
				return "SELECT child.show_key, child.season, child.key FROM files af CROSS JOIN LATERAL (SELECT e.show_key, e.season, e.key FROM catalog_titles e WHERE " + match + " OFFSET 0) child"
			}
			return "SELECT e.show_key, e.season, e.key FROM files af CROSS JOIN catalog_titles e WHERE " + match
		}
		query = head + branch(epBase+"af.tvdb>0 AND e.tvdb>0 AND e.tvdb=af.tvdb") +
			" UNION " + branch(epBase+"e.season=af.season AND e.episode=af.episode AND (e.tvdb=0 OR af.tvdb=0) AND NOT EXISTS (SELECT 1"+arrEpisodeIdentity+" LIMIT 1 OFFSET 0)")
	} else {
		return "", nil
	}
	return query, args
}

// HomeOwnedEpisodeSource returns the same indexed source membership used by
// the Home tallies for a caller that also needs to apply an episode order.
func (c *Catalog) HomeOwnedEpisodeSource(source string, shows []core.RatingKey) (string, []any) {
	return c.ownedShowEpisodeSQL(source, uniqueRatingKeys(shows))
}

func (c *Catalog) HomeOwnedEpisodeTallies(ctx context.Context, source string, uid int64, shows []core.RatingKey) (map[core.RatingKey]core.AiredEpisodeTally, error) {
	out := make(map[core.RatingKey]core.AiredEpisodeTally, len(shows))
	query, args := c.ownedShowEpisodeSQL(source, uniqueRatingKeys(shows))
	if len(shows) == 0 || query == "" {
		return out, nil
	}
	rows, err := store.QueryRead(ctx, c.sqliteCatalogueReader(ctx), `WITH owned(show_key,season,key) AS (`+query+`)
 SELECT o.show_key,o.season,COUNT(*),COUNT(w.rating_key) FROM owned o
 LEFT JOIN state_watch w ON w.user_id=? AND w.rating_key=o.key AND w.view_count>0
 GROUP BY o.show_key,o.season`, append(args, uid)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var show core.RatingKey
		var season int
		var n core.EpisodeTally
		if err := rows.Scan(&show, &season, &n.Aired, &n.Played); err != nil {
			return nil, err
		}
		tally := out[show]
		if tally.Seasons == nil {
			tally.Seasons = make(map[int]core.EpisodeTally)
		}
		tally.Total += n.Aired
		tally.Seasons[season] = n
		out[show] = tally
	}
	return out, rows.Err()
}

// OwnedEpisodesPage loads full episode rows after resolving each owned source
// for the requested shows. A show may be supplied by more than one source.
func (c *Catalog) OwnedEpisodesPage(ctx context.Context, bySource map[string][]core.RatingKey) (map[core.RatingKey][]core.Title, error) {
	out := make(map[core.RatingKey][]core.Title)
	seen := make(map[core.RatingKey]bool)
	var keys []core.RatingKey
	for source, shows := range bySource {
		for _, show := range shows {
			out[show] = nil
		}
		got, err := c.OwnedShowEpisodeKeys(ctx, source, shows)
		if err != nil {
			return nil, err
		}
		for _, seasons := range got {
			for _, episodes := range seasons {
				for _, key := range episodes {
					if !seen[key] {
						seen[key] = true
						keys = append(keys, key)
					}
				}
			}
		}
	}
	if len(keys) == 0 {
		return out, nil
	}
	member, args := c.keyMembership("t.key", false, keys)
	rows, err := c.queryPagedTitles(ctx, "SELECT "+prefixedCols("t")+" FROM catalog_titles t WHERE "+member+
		" AND t.type='episode' AND t.adult=0 ORDER BY t.show_key,t.season,t.episode,t.key", args...)
	if err != nil {
		return nil, err
	}
	for _, ep := range rows {
		out[ep.ShowKey] = append(out[ep.ShowKey], ep)
	}
	return out, nil
}
