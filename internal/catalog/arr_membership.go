package catalog

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func arrLibrarySource(f core.Filter) string {
	if len(f.CatalogueSources) == 1 && core.IsArrCatalogueSource(f.CatalogueSources[0]) {
		return f.CatalogueSources[0]
	}
	return ""
}

// SQLite can satisfy an ORDER BY by walking a catalogue-wide sort index.
// Keep Arr and local-folder listings on their bounded candidate keys and sort that set.
func (c *Catalog) arrIndexHint(f core.Filter) string {
	if ownedLibrarySource(f) && store.DialectOf(c.db) == store.SQLite {
		return " NOT INDEXED"
	}
	return ""
}

// keySubqueryCondition supplies an independent set of keys to the title lookup.
func (c *Catalog) keySubqueryCondition(column, keys string) string {
	if store.DialectOf(c.db) == store.Postgres {
		// An uncorrelated array is an index condition on the title key.
		// A semi-join can instead hash the keys and scan the catalogue.
		return column + " = ANY(ARRAY(" + keys + "))"
	}
	return column + " IN (" + keys + ")"
}

func (c *Catalog) arrBrowseKeys(f core.Filter) string {
	keys := "SELECT d.key FROM arr_downloaded_titles d WHERE d.source_id=?"
	if f.Type == core.TypeMovie || f.Type == core.TypeShow {
		return keys + " AND d.kind='" + string(f.Type) + "'"
	}
	return keys + " AND EXISTS (SELECT 1 FROM catalog_titles a WHERE a.key=d.key AND a.type=d.kind LIMIT 1 OFFSET 0)"
}

// Resolve episode identities against the current catalogue. For seasons the
// lowest matching episode key wins, as it did in the raw snapshot lookup.
const arrEpisodeIdentity = " FROM catalog_titles ae WHERE ae.type='episode' AND ae.tvdb>0 AND ae.show_key=af.key AND af.tvdb>0 AND ae.tvdb=af.tvdb"

func arrChildMatch(alias string, kind core.MediaType) string {
	switch kind {
	case core.TypeSeason:
		return alias + ".season=COALESCE((SELECT ae.season" + arrEpisodeIdentity + " ORDER BY ae.key LIMIT 1),af.season)"
	default:
		return "((af.tvdb>0 AND af.tvdb=" + alias + ".tvdb) OR (af.season=" + alias + ".season AND af.episode=" + alias +
			".episode AND (" + alias + ".tvdb=0 OR af.tvdb=0) AND NOT EXISTS (SELECT 1" + arrEpisodeIdentity + " LIMIT 1 OFFSET 0)))"
	}
}

// Derive the child key set from downloaded files. The identity and numbering
// lookups are separate so each uses its own index.
func (c *Catalog) arrChildKeys(kind core.MediaType, oneShow bool) string {
	d := store.DialectOf(c.db)
	scope := " WHERE af.source_id=?"
	if oneShow {
		scope += " AND af.key=?"
	}
	fromFiles := func(from, scope, alias, match string) string {
		if d == store.Postgres {
			// Keep the indexed catalogue lookup inside the loop over files,
			// even if the planner estimates more files than matching titles.
			return "SELECT child.key FROM " + from + " CROSS JOIN LATERAL (SELECT " + alias +
				".key FROM catalog_titles " + alias + " WHERE " + match + " OFFSET 0) child" + scope
		}
		where := " WHERE "
		if scope != "" {
			where = scope + " AND "
		}
		return "SELECT " + alias + ".key FROM " + from + " CROSS JOIN catalog_titles " + alias + where + match
	}
	files := "arr_downloaded_files af" + c.indexedBy("arr_downloaded_files_show")
	if kind == core.TypeSeason {
		return fromFiles(files, scope, "s",
			"s.type='season' AND s.show_key=af.key AND "+arrChildMatch("s", kind))
	}
	const episode = "e.type='episode' AND e.show_key=af.key AND "
	return `WITH files AS MATERIALIZED (
 SELECT DISTINCT af.key,af.season,af.episode,af.tvdb FROM ` + files + scope + `
)
` + fromFiles("files af", "", "e", episode+"af.tvdb>0 AND e.tvdb>0 AND e.tvdb=af.tvdb") +
		" UNION " + fromFiles("files af", "", "e", episode+"e.season=af.season AND e.episode=af.episode"+
		" AND (e.tvdb=0 OR af.tvdb=0) AND NOT EXISTS (SELECT 1"+arrEpisodeIdentity+" LIMIT 1 OFFSET 0)")
}

func arrChildDownloaded(alias, source string, kind core.MediaType) string {
	return "EXISTS (SELECT 1 FROM arr_downloaded_files af WHERE af.source_id=" + source +
		" AND af.key=" + alias + ".show_key AND " + arrChildMatch(alias, kind) + " LIMIT 1 OFFSET 0)"
}

func (c *Catalog) arrStoredChildCondition(alias string, f core.Filter, kind core.MediaType) string {
	if f.IncludeKeys != nil || f.SearchVisibility {
		return arrChildDownloaded(alias, "?", kind)
	}
	return c.keySubqueryCondition(alias+".key", c.arrChildKeys(kind, false))
}

// ArrLibraryDownloaded permits direct detail and playback for media in an
// Arr or Local folders library, even when the caller only has a title key.
// Browse and search still evaluate their own library scope before returning results.
func (c *Catalog) ArrLibraryDownloaded(ctx context.Context, key core.RatingKey) bool {
	return c.arrLibraryDownloaded(ctx, key, "", nil)
}

func (c *Catalog) arrLibraryDownloadedForViewer(ctx context.Context, key core.RatingKey, viewer *core.User) bool {
	if batch, _ := ctx.Value(visibilityEvidenceKey{}).(visibilityEvidenceBatch); batch.catalog == c && batch.viewer == viewer {
		if fact, ok := batch.byKey[key]; ok && fact.ownedChecked {
			return fact.owned
		}
	}
	library, args := ownedViewerLibraryScope(viewer)
	return c.arrLibraryDownloaded(ctx, key, library, args)
}

func ownedViewerLibraryScope(viewer *core.User) (string, []any) {
	if viewer == nil || viewer.IsOwner {
		return ownedAllowedLibraryScope(nil)
	}
	return ownedAllowedLibraryScope(viewer.AllowedLibraries)
}

func ownedAllowedLibraryScope(allowed []core.LibraryID) (string, []any) {
	library := " AND l.hidden=0 AND (l.media_type='' OR l.media_type=CASE WHEN t.type IN ('season','episode') THEN 'show' ELSE t.type END)"
	var args []any
	if len(allowed) > 0 {
		library += " AND l.id IN (" + placeholders(len(allowed)) + ")"
		for _, id := range allowed {
			args = append(args, id)
		}
	}
	return library, args
}

func (c *Catalog) arrLibraryDownloaded(ctx context.Context, key core.RatingKey, libraryScope string, args []any) bool {
	var one int
	if c.db.QueryRowContext(ctx, "SELECT 1 FROM catalog_titles t WHERE t.key=? AND t.adult=0 AND EXISTS "+
		c.arrDownloadMatchSQL(libraryScope), append([]any{key}, args...)...).Scan(&one) == nil {
		return true
	}
	return c.localLibraryMatched(ctx, key, libraryScope, args)
}

func (c *Catalog) arrDownloadMatchSQL(libraryScope string) string {
	source, library := c.arrLibrarySQL()
	downloaded := "(EXISTS (SELECT 1 FROM arr_downloaded_titles d WHERE d.source_id=" + source +
		" AND d.key=t.key AND d.kind=t.type LIMIT 1 OFFSET 0) OR (t.type='season' AND " + arrChildDownloaded("t", source, core.TypeSeason) +
		") OR (t.type='episode' AND " + arrChildDownloaded("t", source, core.TypeEpisode) + "))"
	return "(SELECT 1 FROM libraries l WHERE " + library + libraryScope + " AND " + downloaded + " LIMIT 1 OFFSET 0)"
}

// ArrLibraryDownloadedMany reports the same downloaded and matched local
// titles as ArrLibraryDownloaded for a page of release notices.
func (c *Catalog) ArrLibraryDownloadedMany(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	out := make(map[core.RatingKey]bool)
	if len(keys) == 0 {
		return out, nil
	}
	predicate := "t.adult=0 AND (EXISTS " + c.arrDownloadMatchSQL("") + " OR " + localLibraryMatchSQL("") + ")"
	rows, err := c.db.QueryContext(ctx, keyedTitleRows(c.db, "t.key", "", predicate), ratingKeyJSON(keys))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		out[key] = true
	}
	return out, rows.Err()
}

// ArrChildren lists the mirrored children reported downloaded by the supplied
// sources. Parent metadata may use the normal read path, but file state is
// always taken from the synced snapshot or local-files index.
func (c *Catalog) ArrChildren(ctx context.Context, parent core.Title, recursive bool, sources []string) ([]core.Title, error) {
	kind := core.TypeSeason
	show := parent.Key
	if parent.Type == core.TypeSeason || recursive {
		kind = core.TypeEpisode
	}
	if parent.Type == core.TypeSeason {
		show = parent.ShowKey
	}
	where := "t.show_key=? AND t.type=? AND t.adult=0"
	args := []any{show, kind}
	if parent.Type == core.TypeSeason {
		where += " AND t.season=?"
		args = append(args, parent.Season)
	}
	downloaded := make([]string, 0, len(sources))
	for _, source := range sources {
		if libID, ok := parseLocalLibrarySource(source); ok {
			downloaded = append(downloaded, c.keySubqueryCondition("t.key", c.localChildKeys(kind, true)))
			args = append(args, libID, show)
			continue
		}
		downloaded = append(downloaded, c.keySubqueryCondition("t.key", c.arrChildKeys(kind, true)))
		args = append(args, source, show)
	}
	if len(downloaded) == 0 {
		return []core.Title{}, nil
	}
	return c.queryPagedTitles(ctx, "SELECT "+prefixedCols("t")+" FROM catalog_titles t WHERE "+where+
		" AND ("+strings.Join(downloaded, " OR ")+") ORDER BY t.season,t.episode,t.key", args...)
}

// HasArrTitle reports whether either title is in a synchronized Arr snapshot.
func (c *Catalog) HasArrTitle(ctx context.Context, key, parent core.RatingKey) bool {
	var found bool
	err := c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM arr_titles WHERE key IN (?,?))`, key, parent).Scan(&found)
	return err == nil && found
}
