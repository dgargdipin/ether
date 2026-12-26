package catalog

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/networkindex"
	"github.com/braedonsaunders/ether/internal/store"
)

// HomeNetworkPresence batches visible membership checks across all aliases.
func (c *Catalog) HomeNetworkPresence(ctx context.Context, filters []core.Filter, names []string) (map[string]core.RatingKey, error) {
	// Until the index is filled after an upgrade, Home shows no network rows,
	// as the release before it did, rather than rows missing titles.
	if len(filters) == 0 || len(names) == 0 || !networkindex.Ready(ctx, c.db) {
		return nil, nil
	}
	now := c.now().Unix()
	plans := make([]networkReadPlan, 0, len(filters))
	for _, filter := range filters {
		p, err := c.networkPlan(ctx, filter, now)
		if err != nil {
			return nil, err
		}
		plans = append(plans, p)
	}
	return c.networkPresence(ctx, plans, names)
}

func (c *Catalog) readNetworkPresence(ctx context.Context, plans []networkReadPlan, names []string, structural bool) (map[string]core.RatingKey, error) {
	found := make(map[string]core.RatingKey, len(names))
	if len(plans) == 0 || len(names) == 0 {
		return found, nil
	}
	query, args := networkPresenceQuery(plans, names, store.DialectOf(c.db), structural)
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var key core.RatingKey
		if err := rows.Scan(&name, &key); err != nil {
			return nil, err
		}
		if key != 0 {
			found[name] = key
		}
	}
	return found, rows.Err()
}

func networkPresenceQuery(plans []networkReadPlan, names []string, dialect store.Dialect, structural bool) (string, []any) {
	var aliases, probes []string
	var args []any
	for _, name := range names {
		aliases = append(aliases, "(CAST(? AS TEXT))")
		args = append(args, name)
	}
	for _, p := range plans {
		query, params := p.bucketWitness("a.alias", "")
		if p.where != "" {
			if structural {
				from, where, selectorArgs := p.policyMembers("a.alias", "")
				query, params = "SELECT m.key FROM "+from+" WHERE "+where+" LIMIT 1", selectorArgs
			} else {
				query, params = p.visibleNetworkMembers("a.alias", "")
				query = "SELECT m.key FROM (" + query + ") m LIMIT 1"
			}
		}
		probes = append(probes, "SELECT ("+query+") AS hit")
		args = append(args, params...)
	}
	head := "WITH aliases(alias) AS (VALUES " + strings.Join(aliases, ",") + ")"
	best := "(SELECT MAX(hit) FROM (" + strings.Join(probes, " UNION ALL ") + ") probes)"
	if dialect == store.SQLite && slices.ContainsFunc(names, func(name string) bool { return !store.IsASCII(name) }) {
		// SQLite stores built-in LOWER keys so the write triggers can run on
		// stock connections. Use the existing vocabulary to resolve Unicode
		// aliases to those same stored keys.
		head += ", spellings(name,alias) AS (SELECT alias,alias FROM aliases UNION " +
			"SELECT a.alias,LOWER(n.studio) FROM aliases a CROSS JOIN catalog_studio_names n " +
			"WHERE a.alias GLOB '" + store.SQLiteNonASCIIGlob + "' AND n.studio_fold=a.alias UNION " +
			"SELECT a.alias,LOWER(n.studio) FROM aliases a CROSS JOIN catalog_studio_names n " +
			"WHERE a.alias GLOB '" + store.SQLiteNonASCIIGlob + "' AND n.studio_fold IS NULL AND n.studio GLOB '" +
			store.SQLiteNonASCIIGlob + "' AND unicode_lower(n.studio)=a.alias)"
		return head + " SELECT a.name,COALESCE(MAX(" + best + "),0) FROM spellings a GROUP BY a.name", args
	}
	return head + " SELECT a.alias,COALESCE(" + best + ",0) FROM aliases a", args
}

type networkReadPlan struct {
	scopes          []string
	lo, hi          int
	owned           bool
	now             int64
	where           string // nonempty when the indexed bucket alone cannot prove visibility
	params          []any
	seeks           []libraryfilter.NetworkFacetSeek
	dialect         store.Dialect
	browsable       bool
	indexedBy       func(string) string
	recordingViewer int64
	ignoreRelease   bool
	cachePolicy     networkPresencePolicy
}

func networkScopes(f core.Filter) []string {
	if f.CollectionMembers != 0 {
		return []string{"collection:" + strconv.FormatInt(f.CollectionMembers, 10)}
	}
	if source := arrLibrarySource(f); source != "" {
		return []string{"arr:" + source}
	}
	manual := "manual:" + strconv.FormatInt(int64(f.ManualLibraryID), 10)
	switch {
	case hasRestrictedCatalogueSources(f.CatalogueSources):
		scopes := []string{}
		for _, source := range f.CatalogueSources {
			scopes = append(scopes, "source:"+core.CatalogueSourceStorageKey(source))
		}
		if slices.Contains(f.CatalogueSources, string(core.MetadataManual)) {
			scopes = append(scopes, "manual-all")
		} else if f.ManualLibraryID != 0 {
			scopes = append(scopes, manual)
		}
		return scopes
	case f.ManualLibraryID != 0:
		return []string{"nonmanual", manual}
	default:
		return []string{"nonmanual", "manual-all"}
	}
}

func (c *Catalog) networkPlan(ctx context.Context, filter core.Filter, now int64) (networkReadPlan, error) {
	f := c.viewerPaging(ctx, normalizeConsoleFilter(filter))
	f.CatalogCandidates = false
	p := networkReadPlan{scopes: networkScopes(f), hi: math.MaxInt32, owned: ownedLibrarySource(f), now: now, dialect: store.DialectOf(c.db), recordingViewer: f.CatalogViewerID}
	if f.MaxContentRating != "" {
		p.lo, p.hi = 1, int(contentrating.EnforceLevelOf(f.MaxContentRating))
	}
	if f.MinContentRating != "" {
		level := contentrating.EnforceLevelOf(f.MinContentRating)
		if level == contentrating.Unrated {
			p.hi = -1
		}
		p.lo = max(p.lo, 1, int(level))
	}

	// These fields are either part of the bound index dimensions or have
	// no effect on shows. Leave unfamiliar predicates on the exact path.
	rest := f
	rest.Type, rest.LocalOnly = "", false
	rest.CollectionMembers, rest.CatalogueSources, rest.ManualLibraryID = 0, nil, 0
	rest.MaxContentRating, rest.MinContentRating, rest.CatalogViewerID, rest.CatalogRuleRevision = "", "", 0, 0
	rest.HiddenMovieSeq, rest.HiddenEpisodeSeq = 0, 0
	rest.DigitalDiscovery, rest.DigitalDateEvidence, rest.HomeReleaseOffsetDays = false, false, 0
	clearGateFields(&rest)
	policy := c.libraryViewerPolicy(ctx, f, f.CatalogViewerID, false)
	passive := policy == nil || policy.Passive()
	gate, _ := c.showGateSQL("t", f, now)
	pinned := false
	if c.playbackPins.Load() != nil {
		pins := c.pinSnapshot(ctx)
		pinned = len(pins.shows)+len(pins.keys) > 0
	}
	arr := arrLibrarySource(f)
	p.browsable = !p.owned && !pinned
	if filterUnset(rest) && passive && (p.owned || (gate == "" && !pinned)) && arr == "" &&
		!(f.CollectionMembers != 0 && (hasRestrictedCatalogueSources(f.CatalogueSources) || f.ManualLibraryID != 0)) {
		return p, nil
	}
	var err error
	p.where, p.params, err = c.browseWhereForCandidates(ctx, f, false, browseAllTiers, c.config(), now, false, true)
	if err != nil {
		return p, err
	}
	if clause, args := p.recordingPredicate("t.key"); clause != "" {
		p.where += " AND " + clause
		p.params = append(p.params, args...)
	}
	p.indexedBy = c.indexedBy
	p.seeks, err = c.networkSeeks(ctx, f, p.dialect)
	if p.cacheableKeyword() {
		p.cachePolicy = networkPresencePolicy{
			Viewer: f.CatalogViewerID, Revision: f.CatalogRuleRevision,
			Extra: f.ExtraRules, Tab: f.TabRules, ExtraFallback: f.ExtraFallback, TabFallback: f.TabFallback,
		}
	}
	return p, err
}

func (p networkReadPlan) dims(table, alias, name string) (string, []any) {
	var args []any
	for _, scope := range p.scopes {
		args = append(args, scope)
	}
	studio := table + ".studio=" + alias
	if alias == "?" {
		if p.dialect == store.SQLite && !store.IsASCII(name) {
			fold, values := store.FoldShadowEqSQL(p.dialect, "n.studio", "n.studio_fold", name)
			studio = table + ".studio IN (SELECT LOWER(n.studio) FROM catalog_studio_names n WHERE " + fold + ")"
			args = append(args, values...)
		} else {
			args = append(args, name)
		}
	}
	q := table + ".scope IN (" + placeholders(len(p.scopes)) + ") AND " + studio +
		" AND " + table + ".rating_rank BETWEEN ? AND ?"
	return q, append(args, p.lo, p.hi)
}

const networkBucketMatch = "m.scope=b.scope AND m.studio=b.studio AND m.eligible=b.eligible AND m.rating_rank=b.rating_rank"

func (p networkReadPlan) visibleNetworkMembers(alias, name string) (string, []any) {
	from, dims, args := p.policyMembers(alias, name)
	const columns = "t.key,t.popularity,t.released_ts"
	match := "t.key=m.key AND (" + p.where + ")"
	if p.dialect == store.Postgres {
		return "SELECT " + columns + " FROM (SELECT m.key FROM " + from + " WHERE " + dims + ") m" +
				" CROSS JOIN LATERAL (SELECT " + columns + " FROM catalog_titles t WHERE " + match + " OFFSET 0) t",
			append(args, p.params...)
	}
	return "SELECT " + columns + " FROM " + from + " CROSS JOIN catalog_titles t WHERE " + dims + " AND " + match,
		append(args, p.params...)
}

// policyMembers intersects the network and its safe indexed rule selectors
// first. The calling query still evaluates the full SQL visibility predicate.
func (p networkReadPlan) policyMembers(alias, name string) (string, string, []any) {
	if p.seeks == nil {
		dims, args := p.dims("m", alias, name)
		return "network_index_members m", dims, args
	}
	if len(p.seeks) == 0 {
		return "network_index_members m", "1=0", nil
	}
	var queries []string
	var args []any
	for _, seek := range p.seeks {
		if len(seek.TitleKeys) > 0 {
			dims, params := p.dims("f", alias, name)
			queries = append(queries, "SELECT f.key FROM catalog_titles k CROSS JOIN network_index_members f WHERE k.key IN ("+
				placeholders(len(seek.TitleKeys))+") AND f.key=k.key AND "+dims)
			for _, key := range seek.TitleKeys {
				args = append(args, key)
			}
			args = append(args, params...)
			continue
		}
		if seek.Score != "" && len(seek.Keywords) == 0 {
			query, params := p.scoreCandidates(alias, name, seek)
			queries = append(queries, query)
			args = append(args, params...)
			continue
		}
		if len(seek.Keywords) > 0 {
			query, params := p.keywordCandidates(alias, name, seek)
			queries = append(queries, "SELECT m.key FROM ("+query+") m")
			args = append(args, params...)
			continue
		}
		if seek.FactField != "" {
			query, params := p.factCandidates(alias, name, seek)
			queries = append(queries, query)
			args = append(args, params...)
		}
		dims, params := p.dims("f", alias, name)
		const facets = "network_index_facets f"
		if !seek.Genre {
			dims += " AND f.genre=''"
		}
		index := "network_index_facets_rating"
		if seek.Year {
			index = "network_index_facets_year"
		}
		args = append(append(args, params...), seek.Args...)
		guard := ""
		if seek.FactField != "" {
			guard = " AND NOT EXISTS (SELECT 1 FROM network_index_rule_fields WHERE field=?)"
			args = append(args, seek.FactField)
		}
		queries = append(queries, "SELECT f.key FROM "+facets+p.indexedBy(index)+" WHERE "+dims+" AND ("+seek.Where+")"+guard)
	}
	return "(" + strings.Join(queries, " UNION ALL ") + ") m", "1=1", args
}

func (c *Catalog) networkSeeks(ctx context.Context, f core.Filter, dialect store.Dialect) ([]libraryfilter.NetworkFacetSeek, error) {
	var seeks []libraryfilter.NetworkFacetSeek
	for _, group := range []struct {
		rules    []core.LibraryExclusion
		fallback string
	}{{f.ExtraRules, f.ExtraFallback}, {f.TabRules, f.TabFallback}} {
		if group.fallback != "hide" {
			continue
		}
		policy, err := c.compileLibraryRulesModeForViewer(ctx, group.rules, group.fallback, false, f.CatalogViewerID)
		if err != nil {
			return nil, err
		}
		covered := c.libraryBrowsePolicy(ctx, f, policy).ForDialect(dialect).NetworkFacetSeeks()
		switch {
		case covered == nil || len(covered) > 64:
			continue
		case len(covered) == 0:
			return covered, nil
		case seeks == nil:
			seeks = covered
		default:
			// Conditions from the two policies are conjunctive. Keep the
			// leading restrictive policy when both have positive genres,
			// since the two genre terms can match different facet rows.
			if len(seeks)*len(covered) <= 64 {
				var combined []libraryfilter.NetworkFacetSeek
				for _, a := range seeks {
					for _, b := range covered {
						combined = append(combined, a.And(b))
					}
				}
				seeks = combined
			}
		}
	}
	genres := f.Genres
	if f.Kids {
		genres = []string{"Kids"}
	}
	var keywords []string
	for _, keyword := range f.Keywords {
		if keyword = strings.ToLower(strings.TrimSpace(keyword)); keyword != "" {
			keywords = []string{keyword}
			break
		}
	}
	if len(keywords) == 0 && f.Anime {
		keywords = []string{"anime"}
	}
	var score []string
	var scoreArgs []any
	if f.MinRating > 0 {
		score = append(score, "r.rating>=?")
		scoreArgs = append(scoreArgs, f.MinRating)
	}
	if f.MaxRating > 0 {
		op := "<=?"
		if f.MaxRatingExclusive {
			op = "<?"
		}
		score = append(score, "r.rating>0 AND r.rating"+op)
		scoreArgs = append(scoreArgs, f.MaxRating)
	}
	if seeks == nil {
		if len(genres) == 0 && f.YearFrom <= 0 && f.YearTo <= 0 && len(f.Years) == 0 && len(keywords) == 0 && len(score) == 0 {
			return nil, nil
		}
		seeks = []libraryfilter.NetworkFacetSeek{{Where: "1=1"}}
	}
	for i := range seeks {
		seek := &seeks[i]
		if len(seek.Keywords) == 0 {
			seek.Keywords = keywords
		}
		if seek.Score == "" && len(score) > 0 {
			seek.Score, seek.ScoreArgs = strings.Join(score, " AND "), scoreArgs
		}
		if !seek.Genre && len(genres) > 0 {
			fold := "LOWER(?)"
			if dialect == store.SQLite {
				fold = "unicode_lower(?)"
			}
			marks := make([]string, 0, len(genres))
			for _, genre := range genres {
				marks = append(marks, fold)
				seek.GenreArgs = append(seek.GenreArgs, genre)
			}
			genreColumn := "f.genre"
			if dialect == store.SQLite && slices.ContainsFunc(genres, func(genre string) bool { return !store.IsASCII(genre) }) {
				genreColumn = "unicode_lower(f.genre)"
			}
			seek.GenreWhere = genreColumn + " IN (" + strings.Join(marks, ",") + ")"
			seek.Where += " AND " + seek.GenreWhere
			seek.Args = append(seek.Args, seek.GenreArgs...)
			seek.Genre = true
		}
		if f.YearFrom > 0 {
			seek.Where += " AND f.year>=?"
			seek.Args = append(seek.Args, f.YearFrom)
			seek.Year = true
		}
		if f.YearTo > 0 {
			seek.Where += " AND f.year BETWEEN 1 AND ?"
			seek.Args = append(seek.Args, f.YearTo)
			seek.Year = true
		}
		if len(f.Years) > 0 {
			seek.Where += " AND f.year IN (" + placeholders(len(f.Years)) + ")"
			for _, year := range f.Years {
				seek.Args = append(seek.Args, year)
			}
			seek.Year = true
		}
	}
	return seeks, nil
}

func (p networkReadPlan) recordingPredicate(key string) (string, []any) {
	if p.recordingViewer == 0 {
		return "", nil
	}
	return "NOT EXISTS (SELECT 1 FROM state_recording_hidden h WHERE h.user_id=? AND h.item_key=" + key + ")", []any{p.recordingViewer}
}

func (p networkReadPlan) bucketWitness(alias, name string) (string, []any) {
	dims, args := p.dims("b", alias, name)
	dims += " AND b.titles>0"
	witness := "(SELECT m.key FROM network_index_members m WHERE " + networkBucketMatch
	var witnessArgs []any
	if p.browsable {
		witness += " AND m.released_ts<=?"
		dims += " AND b.eligible=1"
		witnessArgs = append(witnessArgs, p.now)
	}
	if clause, values := p.recordingPredicate("m.key"); clause != "" {
		witness += " AND " + clause
		witnessArgs = append(witnessArgs, values...)
	}
	args = append(append(slices.Clone(witnessArgs), args...), witnessArgs...)
	witness += " ORDER BY m.released_ts,m.key LIMIT 1)"
	return "SELECT " + witness + " FROM " + networkindex.CountTotals + " b WHERE " + dims +
		" AND " + witness + " IS NOT NULL LIMIT 1", args
}

func (c *Catalog) HomeNetworkFacet(ctx context.Context, filter core.Filter, name string, limit int) ([]core.Title, error) {
	return c.HomeNetworkWindow(ctx, []core.Filter{filter}, []string{name}, limit)
}

type networkWindowBucket struct {
	scope, studio        string
	eligible, rank, plan int
}

// HomeNetworkWindow merges bounded popularity seeks across library filters
// and aliases. A bucket contains each title at most once, so its first limit
// distinct titles suffice for the final deduplicated top limit.
func (c *Catalog) HomeNetworkWindow(ctx context.Context, filters []core.Filter, names []string, limit int) ([]core.Title, error) {
	if len(filters) == 0 || len(names) == 0 || limit <= 0 || !networkindex.Ready(ctx, c.db) {
		return nil, nil
	}
	now := c.now().Unix()
	var plans []networkReadPlan
	var bucketQueries []string
	var bucketArgs [][]any
	for i, filter := range filters {
		p, err := c.networkPlan(ctx, filter, now)
		if err != nil {
			return nil, err
		}
		plans = append(plans, p)
		for _, name := range names {
			dims, args := p.dims("b", "?", strings.ToLower(name))
			if p.where == "" && !p.owned {
				dims += " AND b.eligible=1"
			}
			bucketQueries = append(bucketQueries, "SELECT b.scope,b.studio,b.eligible,b.rating_rank,"+
				strconv.Itoa(i)+" FROM "+networkindex.CountTotals+" b WHERE b.titles>0 AND "+dims)
			bucketArgs = append(bucketArgs, args)
		}
	}
	var items []core.Title
	seen := map[core.RatingKey]bool{}
	var queries []string
	var args []any
	flush := func() error {
		if len(queries) == 0 {
			return nil
		}
		window, err := c.networkTitles(ctx, strings.Join(queries, " UNION ALL "), args)
		if err != nil {
			return err
		}
		for _, title := range window {
			if !seen[title.Key] {
				seen[title.Key] = true
				items = append(items, title)
			}
		}
		queries = queries[:0]
		args = args[:0]
		return nil
	}
	for start := 0; start < len(bucketQueries); start += 64 {
		end := min(start+64, len(bucketQueries))
		buckets, err := c.networkWindowBuckets(ctx, bucketQueries[start:end], bucketArgs[start:end])
		if err != nil {
			return nil, err
		}
		for _, b := range buckets {
			p := plans[b.plan]
			query := "SELECT m.key,m.popularity,m.released_ts FROM network_index_members m" +
				c.indexedBy("network_index_rank") +
				" WHERE m.scope=? AND m.studio=? AND m.eligible=? AND m.rating_rank=?"
			params := []any{b.scope, b.studio, b.eligible, b.rank}
			if p.where != "" {
				// Evaluate the whole viewer policy by title key while walking
				// the popularity index. Rejected titles do not consume the limit.
				query += " AND EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=m.key AND (" + p.where + ")"
				if p.dialect == store.Postgres {
					// Keep policy checks as key lookups inside the ordered seek.
					query += " OFFSET 0"
				}
				query += ")"
				params = append(params, p.params...)
			} else {
				if !p.owned {
					query += " AND m.released_ts<=?"
					params = append(params, p.now)
				}
				if clause, values := p.recordingPredicate("m.key"); clause != "" {
					query += " AND " + clause
					params = append(params, values...)
				}
			}
			if len(queries) == 64 || len(args)+len(params)+1 > 32000 {
				if err := flush(); err != nil {
					return nil, err
				}
			}
			queries = append(queries, "SELECT * FROM ("+query+" ORDER BY m.popularity DESC,m.released_ts DESC,m.key LIMIT ?) ranked")
			args = append(append(args, params...), limit)
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	slices.SortFunc(items, func(a, b core.Title) int {
		return cmp.Or(cmp.Compare(b.Popularity, a.Popularity), b.Released.Compare(a.Released), cmp.Compare(a.Key, b.Key))
	})
	return items[:min(len(items), limit)], nil
}

func (c *Catalog) networkWindowBuckets(ctx context.Context, queries []string, params [][]any) ([]networkWindowBucket, error) {
	var args []any
	for _, values := range params {
		args = append(args, values...)
	}
	rows, err := c.db.QueryContext(ctx, strings.Join(queries, " UNION ALL "), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var buckets []networkWindowBucket
	for rows.Next() {
		var b networkWindowBucket
		if err := rows.Scan(&b.scope, &b.studio, &b.eligible, &b.rank, &b.plan); err != nil {
			return nil, err
		}
		buckets = append(buckets, b)
	}
	return buckets, rows.Err()
}

func (c *Catalog) networkTitles(ctx context.Context, query string, args []any) ([]core.Title, error) {
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []core.Title
	for rows.Next() {
		var title core.Title
		var released int64
		if err := rows.Scan(&title.Key, &title.Popularity, &released); err != nil {
			return nil, err
		}
		if released != 0 {
			title.Released = time.Unix(released, 0)
		}
		items = append(items, title)
	}
	return items, rows.Err()
}
