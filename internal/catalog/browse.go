package catalog

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

// Browse queries the browsable mirror entirely in SQL, with generation-stamped
// in-memory count and page caching so repeated library/recommendation reads
// return without hitting disk.
func (c *Catalog) Browse(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
	q.Filter.MovieFilter, q.Filter.EpisodeFilter = nil, nil
	if q.PlaylistSource == nil && (q.Filter.Type == core.TypeEpisode || q.Filter.Type == core.TypeSeason) &&
		q.Filter.IncludeKeys != nil && len(q.Filter.IncludeKeys) == 0 {
		return emptyStoredChildPage(q), nil
	}
	if err := c.ensureCatalogueSources(ctx, q.Filter); err != nil {
		return core.Page{}, err
	}
	if q.PlaylistSource != nil {
		return c.browsePlaylist(ctx, q)
	}
	if q.Filter.LocalOnly {
		q.Filter = normalizeConsoleFilter(q.Filter)
	}
	q.Filter = c.viewerPaging(ctx, q.Filter)
	switch q.Filter.Type {
	case core.TypeEpisode:
		return c.BrowseStoredEpisodes(ctx, q)
	case core.TypeSeason:
		return c.BrowseStoredSeasons(ctx, q)
	}
	if !q.Filter.LocalOnly && q.Filter.Person > 0 {
		c.ensurePersonCredits(ctx, q.Filter.Person)
	}
	for _, cf := range q.Filter.Credits {
		for _, p := range cf.People {
			if !q.Filter.LocalOnly && p > 0 {
				c.ensurePersonCredits(ctx, p)
			}
		}
	}
	if q.Filter.LocalOnly && q.CursorPage {
		return c.consoleCursorPage(ctx, q)
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}
	gen := c.writeGen.Load()
	minBucket := c.minuteBucket()
	ckey := c.consoleAvailabilityCacheKey(q.Filter) + "|" + browseFilterKey(c.policyKeyFilter(q.Filter)) + fmt.Sprintf("|rules:%s:%v:%#v:%s|extra:%#v:%s|tab:%#v:%s", q.Filter.RuleVisibility, q.Filter.ApplyCanonicalInPreview, q.Filter.PreviewRules, q.Filter.PreviewFallback, q.Filter.ExtraRules, q.Filter.ExtraFallback, q.Filter.TabRules, q.Filter.TabFallback)
	bkey := fmt.Sprintf("after:%d|", q.AfterKey) + fmt.Sprintf("%s|%s|%v|%v|%d|%d|%v|%v", ckey, q.Sort, q.Desc, q.SecondarySorts, offset, limit, q.NoTotal, q.CheapTotal)
	if q.ListDisplayFacts {
		ctx = context.WithValue(ctx, listDisplayFactsKey{}, true)
		bkey += "|list-display"
	}
	cacheable := !filterHasViewerState(q.Filter) && q.Filter.CollectionMembers == 0
	// An export page holds partial titles (ListRows) and is read once per
	// export: it neither serves from nor fills the page cache.
	listRows := q.ListRows != nil && q.Sort == core.SortKey
	pageCacheable := cacheable && !listRows
	// A ranking window (core.WithRankingCandidates) reads its titles
	// partial and caches that page apart, under rkey; a full page serves it.
	var rank *rankProjection
	rkey := ""
	cand := core.RankingCandidatesFrom(ctx)
	if cand != nil && !listRows {
		rank = &rankProjection{facts: cand.Facts | c.policyFacts(c.visibilityFor(ctx)) | c.viewerPolicyFacts(ctx), detail: cand.Detail}
		rkey = bkey + fmt.Sprintf("|rank:%d", rank.facts)
	}
	c.cacheMu.RLock()
	if ent, ok := c.browseCache[bkey]; pageCacheable && !q.SortLastViewed && ok && ent.gen == gen && ent.minute == minBucket {
		items := make([]core.Title, len(ent.page.Items))
		for i := range ent.page.Items {
			items[i] = cloneTitle(ent.page.Items[i])
		}
		c.cacheMu.RUnlock()
		c.kickMovieYears(items)
		return core.Page{Items: items, Total: ent.page.Total, TotalExact: ent.page.TotalExact}, nil
	}
	if ent, ok := c.browseCache[rkey]; rank != nil && pageCacheable && !q.SortLastViewed && ok && ent.gen == gen && ent.minute == minBucket {
		items := make([]core.Title, len(ent.page.Items))
		for i := range ent.page.Items {
			items[i] = cloneTitle(ent.page.Items[i])
		}
		partial := slices.Clone(ent.partial)
		c.cacheMu.RUnlock()
		if err := c.finishRankPage(ctx, cand, items, partial); err != nil {
			return core.Page{}, err
		}
		c.kickMovieYears(items)
		return core.Page{Items: items, Total: ent.page.Total, TotalExact: ent.page.TotalExact}, nil
	}
	cntEnt, hasCnt := c.countCache[ckey]
	if !cacheable {
		hasCnt = false
	}
	c.cacheMu.RUnlock()

	if q.Filter.LocalOnly && q.NoTotal {
		empty, err := c.consoleDomainEmpty(ctx, q.Filter)
		if err != nil {
			return core.Page{}, err
		}
		if empty {
			if q.CheapTotal {
				return core.Page{Items: []core.Title{}, Total: 0, TotalExact: true}, nil
			}
			return core.Page{Items: []core.Title{}, Total: offset}, nil
		}
	}
	cfg, nowTS := c.config(), c.now().Unix()
	where, args, err := c.browseWhereTier(q.Filter, false, browseAllTiers, cfg, nowTS)
	if err != nil {
		return core.Page{}, err
	}
	var total int
	totalExact := true
	switch {
	case q.NoTotal && !q.CheapTotal:
		// The page query alone; the total is set from the page below.
		total = offset + limit
		totalExact = false
	case hasCnt && cntEnt.gen == gen && cntEnt.minute == minBucket:
		total = cntEnt.total
	case q.NoTotal && q.CheapTotal:
		total, totalExact, err = c.countBrowseCheap(ctx, q.Filter, ckey, where, args, cacheable)
		if err != nil {
			return core.Page{}, err
		}
		if !totalExact {
			total = offset + limit
		}
	default:
		if !cacheable {
			// A viewer's state filter is never cached, but an unwatched
			// listing's total still comes from the tally (tallyTotal).
			var ok bool
			if total, ok, err = c.tallyTotal(ctx, q.Filter, where, args); err == nil && !ok {
				err = c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles t`+c.topicIndexHint(q.Filter)+` WHERE `+where, args...).Scan(&total)
			}
		} else {
			total, err = c.countBrowse(ctx, q.Filter, ckey, where, args)
		}
		if err != nil {
			return core.Page{}, err
		}
	}
	if totalExact && (total == 0 || offset >= total) {
		page := core.Page{Items: []core.Title{}, Total: total, TotalExact: true}
		if pageCacheable && !q.SortLastViewed && c.writeGen.Load() == gen {
			c.cacheMu.Lock()
			if len(c.browseCache) >= 512 {
				c.browseCache = map[string]cachedBrowse{}
			}
			c.browseCache[bkey] = cachedBrowse{page: page, gen: gen, minute: minBucket}
			c.cacheMu.Unlock()
		}
		return page, nil
	}
	if q.SortLastViewed {
		items, err := c.browseHistoryPage(ctx, q, where, args, "t", offset, limit)
		if err != nil {
			return core.Page{}, err
		}
		if q.NoTotal && !totalExact {
			total = offset + len(items)
		}
		return core.Page{Items: items, Total: total, TotalExact: totalExact}, nil
	}
	if q.AfterKey > 0 && seekableBrowse(q) {
		items, err := c.seekPage(ctx, q, where, args, offset, limit)
		if err != nil {
			return core.Page{}, err
		}
		if q.NoTotal && !totalExact {
			total = offset + len(items)
		}
		c.kickMovieYears(items)
		return core.Page{Items: items, Total: total, TotalExact: totalExact}, nil
	}
	if q.Filter.CollectionMembers != 0 {
		// A collection library reads its page straight from the semi-join:
		// the cached page keys cannot promise to follow a rebuild, and the
		// count always comes from the predicates above.
		order := browseOrder(q)
		if q.Sort == core.SortAdded {
			dir := "ASC"
			if q.Desc {
				dir = "DESC"
			}
			switch q.Filter.Type {
			case core.TypeShow:
				order = "t.show_added_ts " + dir + browseSecondaryOrder("t", q.SecondarySorts)
			case "":
				order = "CASE WHEN t.type='show' THEN t.show_added_ts ELSE t.released_ts END " + dir + browseSecondaryOrder("t", q.SecondarySorts)
			}
		}
		items, err := c.queryPagedTitles(ctx, `SELECT `+prefixedCols("t")+` FROM catalog_titles t WHERE `+where+` ORDER BY `+order+`, t.key ASC LIMIT ? OFFSET ?`, append(append([]any{}, args...), limit, offset)...)
		if err != nil {
			return core.Page{}, err
		}
		if q.Sort == core.SortAdded {
			if err := applyAirAddedTimes(ctx, c.db, items, c.now()); err != nil {
				return core.Page{}, err
			}
		}
		if items == nil {
			items = []core.Title{}
		}
		if q.NoTotal && !totalExact {
			total = offset + len(items)
		}
		c.kickMovieYears(items)
		return core.Page{Items: items, Total: total, TotalExact: totalExact}, nil
	}
	pageWhere, pageArgs := where, args
	// A title-sorted page probes a positive studio filter per row instead of
	// enumerating every matching title; the total (above) keeps the
	// studio-index-driven IN-list form.
	pageWhere = c.studioProbe(ctx, pageWhere, q.Filter)
	keysetHint := c.topicIndexHint(q.Filter)
	if q.Sort == core.SortKey && q.AfterKey > 0 {
		pageWhere += " AND t.key>?"
		pageArgs = append(append([]any{}, args...), q.AfterKey)
		// Pin the seek: planner statistics must never turn a keyset page back
		// into a sort of the type's whole browse set.
		if q.Filter.Topic == "" && q.Filter.Type != "" && store.DialectOf(c.db) != store.Postgres {
			keysetHint = c.indexedBy(keysetIndex)
		}
	}
	if q.Sort == core.SortUpdated && q.Filter.UpdatedAfter == 0 {
		pageWhere += " AND t.fetched_at>=?"
		pageArgs = append(append([]any{}, args...), int64(0))
	}
	order := browseOrder(q)
	orderArgs := []any{}
	asOf := c.now()
	computedAdded := q.Sort == core.SortAdded && q.Filter.Type != core.TypeMovie && q.Filter.Type != core.TypeShow
	if q.Sort == core.SortAdded && q.Filter.Type == core.TypeShow {
		dir := "ASC"
		if q.Desc {
			dir = "DESC"
		}
		order = "t.show_added_ts " + dir + browseSecondaryOrder("t", q.SecondarySorts)
	}
	if computedAdded {
		dir := "ASC"
		if q.Desc {
			dir = "DESC"
		}
		order = airAddedSQL + " " + dir
		orderArgs = airAddedArgs(asOf)
	}
	// A movie's date added is its release date, and browseWhere keeps only
	// movies released by now, so browseOrder's t.released_ts gives the same
	// order from the (type, browsable, released_ts) index instead of a
	// computed expression sorted over the whole library.
	query := `SELECT ` + prefixedCols("t") + ` FROM catalog_titles t` + keysetHint + ` WHERE ` + pageWhere + ` ORDER BY ` + order + `, t.key ASC LIMIT ? OFFSET ?`
	if q.Filter.LocalOnly && q.NoTotal && !computedAdded && q.Filter.Type != "" {
		hint := keysetHint
		if store.DialectOf(c.db) != store.Postgres && !consolePositiveEvidence(q.Filter) && !consoleHasSparseCandidates(q.Filter) {
			if len(q.Filter.Languages) == 1 && q.Filter.MinVotes > 0 {
				hint = c.indexedBy("catalog_titles_console_language_votes_page")
			} else if q.Sort == core.SortPopularity && len(q.SecondarySorts) == 0 {
				hint = c.indexHint("catalog_titles_console_pop_page")
			}
			if q.Sort == core.SortYear && q.Desc && len(q.SecondarySorts) == 1 && q.SecondarySorts[0].Sort == core.SortTitle && !q.SecondarySorts[0].Desc {
				hint = c.indexHint("catalog_titles_console_year_title_page")
			}
		}
		// Sort/filter only narrow covering-index keys, then hydrate the page.
		// This avoids reading large title payloads while rejecting candidates.
		query = `SELECT ` + prefixedCols("t") + ` FROM catalog_titles t JOIN (SELECT t.key AS page_key FROM catalog_titles t` + hint + ` WHERE ` + pageWhere + ` ORDER BY ` + order + `, t.key ASC LIMIT ? OFFSET ?) p ON t.key=p.page_key ORDER BY ` + order + `,t.key ASC`
	}
	if rq, ok := c.rankPageQuery(ctx, q, pageWhere); ok && !computedAdded {
		query = rq
	}
	if computedAdded {
		// The computed date added has no index, so the whole filtered set is
		// sorted. Sort narrow (key, date) rows from the covering index and
		// read the full rows of the page only.
		dir := "ASC"
		if q.Desc {
			dir = "DESC"
		}
		secOrder := browseSecondaryOrder("t", q.SecondarySorts)
		outerSecOrder := browseSecondaryOrder("t", q.SecondarySorts)
		query = `SELECT ` + prefixedCols("t") + ` FROM catalog_titles t JOIN (SELECT t.key AS page_key, ` + airAddedSQL + ` AS page_added FROM catalog_titles t WHERE ` + pageWhere +
			` ORDER BY page_added ` + dir + secOrder + `, t.key ASC LIMIT ? OFFSET ?) p ON t.key=p.page_key ORDER BY p.page_added ` + dir + outerSecOrder + `, p.page_key ASC`
	}
	queryArgs := append(append([]any{}, pageArgs...), orderArgs...)
	if computedAdded {
		// The date expression comes before the filter in the narrow subquery.
		queryArgs = append(append([]any{}, orderArgs...), pageArgs...)
	}
	if rank != nil {
		ctx = withRankProjection(ctx, rank)
	}
	var items []core.Title
	years, byYear := yearMergeable(q, offset, limit)
	switch {
	case byYear:
		keys, err := c.yearMergedKeys(ctx, pageWhere, pageArgs, q, years, offset, limit)
		if err != nil {
			return core.Page{}, err
		}
		if items, err = c.titlesInKeyOrder(ctx, keys); err != nil {
			return core.Page{}, err
		}
	case titleWalkPage(q):
		keys, err := c.titlePageKeys(ctx, pageWhere, pageArgs, q, offset, limit, cfg, nowTS)
		if err != nil {
			return core.Page{}, err
		}
		if items, err = c.titlesInKeyOrder(ctx, keys); err != nil {
			return core.Page{}, err
		}
	case q.Filter.LocalOnly && q.NoTotal && q.Filter.Type == "" && !q.SortLastViewed && !computedAdded && offset+limit <= mergedPageMax:
		keys, err := c.consoleMergedKeys(ctx, pageWhere, pageArgs, q, offset, limit)
		if err != nil {
			return core.Page{}, err
		}
		items, err = c.titlesInKeyOrder(ctx, keys)
		if err != nil {
			return core.Page{}, err
		}
	case q.Filter.Type == "" && !q.SortLastViewed && !computedAdded && len(q.SecondarySorts) == 0 && q.Sort != core.SortTitle && offset+limit <= mergedPageMax:
		// Movies and series together: no index orders both types, so the
		// sorted query reads every browsable title. Each type's page comes
		// from its own index and the two merge.
		keys, err := c.mergedTypeKeys(ctx, pageWhere, pageArgs, q, offset, limit)
		if err != nil {
			return core.Page{}, err
		}
		if items, err = c.titlesInKeyOrder(ctx, keys); err != nil {
			return core.Page{}, err
		}
	case listRows:
		if items, err = c.queryListRows(ctx, q.ListRows, query, append(queryArgs, limit, offset)...); err != nil {
			return core.Page{}, err
		}
	default:
		if items, err = c.queryPagedTitles(ctx, query, append(queryArgs, limit, offset)...); err != nil {
			return core.Page{}, err
		}
	}
	if q.Sort == core.SortAdded {
		if err := applyAirAddedTimes(ctx, c.db, items, asOf); err != nil {
			return core.Page{}, err
		}
	}
	if items == nil {
		items = []core.Title{}
	}
	if q.NoTotal && !totalExact {
		total = offset + len(items)
	}
	key := bkey
	var partial []core.RatingKey
	if rank != nil && len(rank.partial) > 0 {
		key, partial = rkey, slices.Clone(rank.partial)
		cand.MarkPartial(partial)
	}
	if pageCacheable && !q.SortLastViewed && c.writeGen.Load() == gen {
		cachedItems := make([]core.Title, len(items))
		for i := range items {
			cachedItems[i] = cloneTitle(items[i])
		}
		c.cacheMu.Lock()
		if len(c.browseCache) >= 512 {
			c.browseCache = map[string]cachedBrowse{}
		}
		c.browseCache[key] = cachedBrowse{page: core.Page{Items: cachedItems, Total: total, TotalExact: totalExact}, gen: gen, minute: minBucket, partial: partial}
		c.cacheMu.Unlock()
	}
	c.kickMovieYears(items)
	return core.Page{Items: items, Total: total, TotalExact: totalExact}, nil
}

func prefixedCols(prefix string) string {
	parts := strings.Split(titleCols, ",")
	for i, p := range parts {
		parts[i] = prefix + "." + strings.TrimSpace(p)
	}
	return strings.Join(parts, ",")
}

func sortColumn(alias string, so core.SortOrder) string {
	if so == core.SortKey {
		return alias + ".key"
	}
	switch so {
	case core.SortTitle:
		return alias + ".sort_title"
	case core.SortReleased, core.SortAdded:
		return alias + ".released_ts"
	case core.SortYear:
		return alias + ".year"
	case core.SortRating:
		return alias + ".rating"
	case core.SortDuration:
		return alias + ".runtime_sec"
	case core.SortUpdated:
		return alias + ".fetched_at"
	default:
		return alias + ".popularity"
	}
}

func browseSecondaryOrder(alias string, specs []core.SortSpec) string {
	if len(specs) == 0 {
		return ""
	}
	var b strings.Builder
	for _, s := range specs {
		dir := "ASC"
		if s.Desc {
			dir = "DESC"
		}
		b.WriteString(", ")
		b.WriteString(sortColumn(alias, s.Sort))
		b.WriteString(" ")
		b.WriteString(dir)
	}
	return b.String()
}

func browseOrder(q core.BrowseQuery) string {
	col := sortColumn("t", q.Sort)
	dir := "ASC"
	if q.Desc {
		dir = "DESC"
	}
	// Zero-value query: most popular first is the only sensible default.
	if q.Sort == "" && !q.Desc {
		dir = "DESC"
	}
	return col + " " + dir + browseSecondaryOrder("t", q.SecondarySorts)
}

// CountBrowsable is the library size behind a view list. The (type, browsable,
// adult) prefix of catalog_titles_type_browse_sort answers it without reading
// title rows.
func (c *Catalog) CountBrowsable(ctx context.Context, typ core.MediaType) (int, error) {
	if c == nil || c.db == nil {
		return 0, fmt.Errorf("catalog: count unavailable")
	}
	if typ != core.TypeMovie && typ != core.TypeShow {
		return 0, fmt.Errorf("catalog: count: unsupported type %q", typ)
	}
	gen := c.writeGen.Load()
	minute := c.minuteBucket()
	key := "count-browsable:" + string(typ)
	c.cacheMu.RLock()
	if ent, ok := c.countCache[key]; ok && ent.gen == gen && ent.minute == minute {
		c.cacheMu.RUnlock()
		return ent.total, nil
	}
	c.cacheMu.RUnlock()
	var total int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles WHERE type=? AND browsable=1 AND adult=0`, string(typ)).Scan(&total); err != nil {
		return 0, err
	}
	if c.writeGen.Load() == gen {
		c.cacheMu.Lock()
		if c.countCache == nil {
			c.countCache = map[string]cachedCount{}
		}
		c.countCache[key] = cachedCount{total: total, gen: gen, minute: minute}
		c.cacheMu.Unlock()
	}
	return total, nil
}

// LibraryPosters returns the first poster paths for a library collage. It
// reads the popularity index and does not hydrate title rows.
func (c *Catalog) LibraryPosters(ctx context.Context, typ core.MediaType, limit int) ([]core.Title, error) {
	if c == nil || c.db == nil {
		return nil, fmt.Errorf("catalog: posters unavailable")
	}
	if typ != core.TypeMovie && typ != core.TypeShow {
		return nil, fmt.Errorf("catalog: posters: unsupported type %q", typ)
	}
	if limit <= 0 || limit > 16 {
		limit = 16
	}
	rows, err := c.db.QueryContext(ctx, `SELECT key, poster FROM catalog_titles WHERE type=? AND browsable=1 AND adult=0 AND poster<>'' ORDER BY popularity DESC LIMIT ?`, string(typ), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]core.Title, 0, limit)
	for rows.Next() {
		var key int64
		var poster string
		if err = rows.Scan(&key, &poster); err != nil {
			return nil, err
		}
		out = append(out, core.Title{Key: core.RatingKey(key), Type: typ, PosterPath: poster})
	}
	return out, rows.Err()
}

// policyKeyFilter drops the viewer from a cache key when the viewer browses
// under the owner's rules: browseWhere reads the viewer only to pick those
// rules, so every such viewer's identical filter shares one cached page and
// total. A viewer with rules of their own keeps their id and revision.
func (c *Catalog) policyKeyFilter(f core.Filter) core.Filter {
	if f.CatalogViewerID == 0 || filterHasViewerState(f) {
		return f
	}
	c.viewerRules.RLock()
	v, ok := c.viewerRules.entries[f.CatalogViewerID]
	c.viewerRules.RUnlock()
	if ok && v.document.Mode != "inherit" && v.document.Mode != "" {
		return f
	}
	f.CatalogViewerID, f.CatalogRuleRevision = 0, 0
	return f
}

// browseFilterKey distinguishes a nil IncludeKeys (no restriction) from an
// empty list (match nothing). fmt %+v prints both as [].
func browseFilterKey(f core.Filter) string {
	f.MovieFilter, f.EpisodeFilter = nil, nil
	f = normalizeGateCacheFilter(f)
	group := f.Group
	f.Group = nil
	childVisibility := f.ChildVisibility
	f.ChildVisibility = nil
	// A large exclusion set (step aside holds tens of thousands of titles)
	// keys by digest: formatting every key on each request would cost more
	// than the page it caches.
	excluded := ""
	if len(f.ExcludeKeys) > inlineKeyLimit {
		excluded = "|excluded:" + keySetDigest(f.ExcludeKeys)
		f.ExcludeKeys = nil
	}
	key := fmt.Sprintf("%+v", f) + excluded
	if childVisibility != nil {
		key += "|child:" + browseFilterKey(*childVisibility)
	}
	var groupKey func(*core.FilterGroup) string
	groupKey = func(g *core.FilterGroup) string {
		if g == nil {
			return ""
		}
		if groupHasOwnState(g) {
			return fmt.Sprintf("state:%d:%v:%v:%v:%v:%v:%v:%d:%d:%v:%s:%s:%d", g.UserID, boolValue(g.Watched), boolValue(g.Unwatched), boolValue(g.InProgress), boolValue(g.History), boolValue(g.Favorite), boolValue(g.Watchlist), g.LastViewedAfter, g.LastViewedBefore, g.ParentOnly, g.StateField, g.StateOperator, g.StateValue) + fmt.Sprintf("|watchlist:%s", boolValue(g.OnWatchlist))
		}
		if g.Filter != nil {
			return fmt.Sprintf("leaf:%v(", g.ParentOnly) + browseFilterKey(*g.Filter) + ")"
		}
		out := fmt.Sprintf("%s:%v(", g.Operator, g.ParentOnly)
		for i := range g.Children {
			out += groupKey(&g.Children[i]) + ";"
		}
		return out + ")"
	}
	key += "|group:" + groupKey(group)
	if f.IncludeKeys != nil {
		key += "|include"
		for _, k := range f.IncludeKeys {
			key += fmt.Sprintf(",%d", k)
		}
	}
	return key
}

func boolValue(v *bool) string {
	if v == nil {
		return "nil"
	}
	return fmt.Sprint(*v)
}

func groupHasOwnState(g *core.FilterGroup) bool {
	return g.OnWatchlist != nil || g.Watchlist != nil || g.Favorite != nil || g.StateField != "" ||
		g.Watched != nil || g.Unwatched != nil || g.InProgress != nil || g.History != nil ||
		g.LastViewedAfter != 0 || g.LastViewedBefore != 0
}

func hasRestrictedCatalogueSources(sources []string) bool {
	if len(sources) == 0 {
		return false
	}
	for _, id := range sources {
		if id == "tmdb-movies" || id == "tmdb-tv" {
			return false
		}
	}
	return true
}

func filterHasViewerState(f core.Filter) bool {
	return groupHasState(f.Group) ||
		libraryfilter.RulesHaveViewerState(f.TabRules) ||
		libraryfilter.RulesHaveViewerState(f.ExtraRules) ||
		libraryfilter.RulesHaveViewerState(f.PreviewRules)
}

func groupHasState(g *core.FilterGroup) bool {
	if g == nil {
		return false
	}
	if groupHasOwnState(g) {
		return true
	}
	if g.Filter != nil && groupHasState(g.Filter.Group) {
		return true
	}
	for i := range g.Children {
		if groupHasState(&g.Children[i]) {
			return true
		}
	}
	return false
}

// Browse filters share one SQL statement; their combined parameters remain subject
// to the database's statement-wide variable limit.
// flagInt converts a bool to the 0/1 form the Postgres driver uses for the
// BIGINT flag columns, so a query never leaves Postgres inferring boolean
// for a parameter the driver will send as an integer.
func flagInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// TitleInFilter reports whether the title key is a member of the saved
// filter f (a filter library's predicate), using the same indexed SQL the
// library browse runs: one indexed read of catalog_titles by key, never a
// walk. The saved filter is used verbatim (type, genres, keywords, year,
// tags and any advanced group), with the runtime fields browse injects
// (viewer, date windows, rule preview, availability keys) left zero so
// membership is a property of the saved filter alone, not of who is asking.
func (c *Catalog) TitleInFilter(ctx context.Context, f core.Filter, key core.RatingKey) (bool, error) {
	members, err := c.TitlesInFilter(ctx, f, []core.RatingKey{key})
	return members[key], err
}

// TitlesInFilter is TitleInFilter for a batch of keys: one indexed query per
// chunk over the same membership SQL, never a per-title round trip or a walk
// of the library. The result holds exactly the keys that are members.
func (c *Catalog) TitlesInFilter(ctx context.Context, f core.Filter, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	out := make(map[core.RatingKey]bool, len(keys))
	for start := 0; start < len(keys); start += 400 {
		if err := c.titlesInFilterChunk(ctx, f, keys[start:min(start+400, len(keys))], out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (c *Catalog) titlesInFilterChunk(ctx context.Context, f core.Filter, keys []core.RatingKey, out map[core.RatingKey]bool) error {
	f.LocalOnly = true
	// Membership protects direct lookup and playback. Discovery-only hides
	// affect browse pages, never whether a title belongs to an allowed source.
	if len(f.ExtraRules) > 0 {
		rules := make([]core.LibraryExclusion, 0, len(f.ExtraRules))
		for _, rule := range f.ExtraRules {
			if rule.Scope != core.VisibilityDiscovery {
				rules = append(rules, rule)
			}
		}
		f.ExtraRules = rules
	}
	if len(f.TabRules) > 0 {
		rules := make([]core.LibraryExclusion, 0, len(f.TabRules))
		for _, rule := range f.TabRules {
			if rule.Scope != core.VisibilityDiscovery {
				rules = append(rules, rule)
			}
		}
		f.TabRules = rules
	}
	f.IncludeKeys = keys
	f.ExcludeKeys = nil
	if !libraryfilter.RulesHaveViewerState(f.TabRules) && !libraryfilter.RulesHaveViewerState(f.ExtraRules) {
		f.CatalogViewerID = 0
	}
	f.RuleVisibility = ""
	f.PreviewRules = nil
	f.PreviewFallback = ""
	f.ApplyCanonicalInPreview = false
	f.CatalogCandidates = false
	f.HiddenMovieSeq, f.HiddenShowSeq, f.HiddenEpisodeSeq = 0, 0, 0
	f.AvailabilityKeepKeys = nil
	f.UpdatedAfter, f.UpdatedBefore, f.AddedAfter, f.AddedBefore = 0, 0, 0, 0
	f.DigitalDiscovery = false
	f.DigitalDateEvidence = false
	where, args, err := c.browseWhereMode(f, true)
	if err != nil {
		return err
	}
	rows, err := c.db.QueryContext(ctx, `SELECT t.key FROM catalog_titles AS t WHERE `+where, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k core.RatingKey
		if err := rows.Scan(&k); err != nil {
			return err
		}
		out[k] = true
	}
	return rows.Err()
}

func (c *Catalog) browseWhere(f core.Filter) (string, []any, error) {
	return c.browseWhereMode(f, false)
}

// Membership evaluates saved predicates independently of presentation/release gates.
func (c *Catalog) browseWhereMode(f core.Filter, membershipOnly bool) (string, []any, error) {
	return c.browseWhereTier(f, membershipOnly, browseAllTiers, c.config(), c.now().Unix())
}

type browseTier uint8

const (
	browseAllTiers browseTier = iota
	browseMirrored
	browseUpcomingOutsideMirror
)

func (c *Catalog) browseWhereTier(f core.Filter, membershipOnly bool, tier browseTier, cfg config.Catalog, nowTS int64) (string, []any, error) {
	f.MovieFilter, f.EpisodeFilter = nil, nil
	// Positive metadata flags retain their source meaning; absence is unknown.
	if f.Anime {
		f.Keywords = append(append([]string{}, f.Keywords...), "anime")
	}
	var conds []string
	var args []any
	if f.Topic != "" {
		match, topicArgs := c.topicMatch(f.Topic)
		conds = append(conds, match)
		args = append(args, topicArgs...)
	}
	for _, tag := range f.Tags {
		conds = append(conds, "t.key IN (SELECT key FROM catalog_owner_tags WHERE tag=?)")
		args = append(args, strings.ToLower(strings.TrimSpace(tag)))
	}
	gateConds, gateArgs := c.consoleGateConditions(f)
	conds = append(conds, gateConds...)
	args = append(args, gateArgs...)
	dateConds, dateArgs := consoleAddedDateConditions(f, nowTS)
	conds = append(conds, dateConds...)
	args = append(args, dateArgs...)
	evidenceConds, evidenceArgs := c.consoleAvailabilityConditions(f)
	conds = append(conds, evidenceConds...)
	args = append(args, evidenceArgs...)
	if f.Kids {
		conds = append(conds, "EXISTS (SELECT 1 FROM catalog_genres kg WHERE kg.key=t.key AND kg.genre='Kids')")
	}
	if !membershipOnly {
		if tier != browseMirrored && cfg.ShowUpcomingMovies && f.RuleVisibility == "" && (f.Type == "" || f.Type == core.TypeMovie) {
			upcoming := "t.type='movie' AND t.release_known=1 AND t.released_ts>? AND ((?<=0 AND ?<=0) OR (?>0 AND t.popularity>=?) OR (?>0 AND t.vote_count>=?))"
			if tier == browseUpcomingOutsideMirror {
				conds = append(conds, "t.browsable=0", upcoming)
			} else {
				conds = append(conds, "(t.browsable=1 OR ("+upcoming+"))")
			}
			args = append(args, nowTS, cfg.MinPopularity, cfg.MinVotes, cfg.MinPopularity, cfg.MinPopularity, cfg.MinVotes, cfg.MinVotes)
		} else {
			conds = append(conds, "t.browsable=1")
		}
		conds = append(conds, "t.adult=0")
		// queryTitles keeps released titles, plus explicitly enabled upcoming
		// movies. Apply that same guard before counting and paging.
		// The Postgres driver binds Go bools as 0/1 for the BIGINT flag
		// columns; a bare `AND ?` would make Postgres infer boolean and reject
		// the int. Compare the flag numerically with an int argument instead.
		conds = append(conds, "t.release_known=1 AND (t.released_ts<=? OR (t.type='movie' AND ?<>0))")
		args = append(args, nowTS, flagInt(cfg.ShowUpcomingMovies))
		if gc, ga := browseGateConds(f, nowTS); len(gc) > 0 {
			conds = append(conds, gc...)
			args = append(args, ga...)
		}
	}
	for _, hidden := range []struct {
		kind string
		seq  int64
	}{
		{"movie", f.HiddenMovieSeq}, {"show", f.HiddenShowSeq},
	} {
		if hidden.seq != 0 {
			conds = append(conds, "NOT EXISTS (SELECT 1 FROM availability_hidden ah WHERE ah.kind=? AND ah.from_seq<=? AND ah.to_seq>? AND ah.rating_key=t.key)")
			args = append(args, hidden.kind, hidden.seq, hidden.seq)
		}
	}
	// Facets query children directly rather than through storedEpisodesWhere.
	// They inherit their show's decision and episodes apply their own too.
	if (f.Type == core.TypeEpisode || f.Type == core.TypeSeason) && f.HiddenShowSeq != 0 {
		conds = append(conds, "NOT EXISTS (SELECT 1 FROM availability_hidden ah WHERE ah.kind='show' AND ah.from_seq<=? AND ah.to_seq>? AND ah.rating_key=t.show_key)")
		args = append(args, f.HiddenShowSeq, f.HiddenShowSeq)
	}
	if f.Type == core.TypeEpisode && f.HiddenEpisodeSeq != 0 {
		clause := "NOT EXISTS (SELECT 1 FROM availability_hidden ah WHERE ah.kind='episode' AND ah.from_seq<=? AND ah.to_seq>? AND ah.rating_key=t.key)"
		args = append(args, f.HiddenEpisodeSeq, f.HiddenEpisodeSeq)
		if len(f.AvailabilityKeepKeys) > 0 {
			clause = "(" + clause + " OR t.key IN (" + placeholders(len(f.AvailabilityKeepKeys)) + "))"
			for _, key := range f.AvailabilityKeepKeys {
				args = append(args, key)
			}
		}
		conds = append(conds, clause)
	}
	if f.KnownAddedDate {
		// Same membership as airAddedSQL<>0. Browse already requires the
		// title's own premiere to be known and not in the future, and that
		// premiere is the date-added fallback, so the filter does not walk
		// episodes. The sort still uses airAddedSQL. released_ts>0 would drop
		// a pre-1970 premiere.
		conds = append(conds, "t.release_known=1 AND t.released_ts<=?")
		args = append(args, nowTS)
	}
	if f.RuleVisibility != "" {
		if f.ApplyCanonicalInPreview {
			if policy := c.viewerFilter(f.CatalogViewerID, false); policy != nil {
				clause, a := c.policySQLShown(f, policy)
				conds = append(conds, clause)
				args = append(args, a...)
			}
		}
		if f.RuleVisibility != "all" {
			policy, err := c.compileLibraryRulesModeForViewer(f.PreviewRules, f.PreviewFallback, false, f.CatalogViewerID)
			if err != nil {
				return "", nil, err
			}
			clause, values := policy.SQLHidden()
			if f.RuleVisibility == "shown" {
				clause = "NOT (" + clause + ")"
			}
			conds = append(conds, "("+clause+")")
			args = append(args, values...)
		}
	} else if !membershipOnly && !f.CatalogCandidates {
		rules, ruleArgs := c.browseViewerRules(f)
		conds = append(conds, rules...)
		args = append(args, ruleArgs...)
	}
	if len(f.ExtraRules) > 0 || f.ExtraFallback != "" {
		extra, err := c.compileLibraryRulesModeForViewer(f.ExtraRules, f.ExtraFallback, membershipOnly, f.CatalogViewerID)
		if err != nil {
			return "", nil, err
		}
		if !extra.Passive() {
			clause, values := extra.SQLShown()
			conds = append(conds, "("+clause+")")
			args = append(args, values...)
		}
	}
	if len(f.TabRules) > 0 || f.TabFallback != "" {
		tabPolicy, err := c.compileLibraryRulesModeForViewer(f.TabRules, f.TabFallback, membershipOnly, f.CatalogViewerID)
		if err != nil {
			return "", nil, err
		}
		if !tabPolicy.Passive() {
			clause, values := tabPolicy.SQLShown()
			conds = append(conds, "("+clause+")")
			args = append(args, values...)
		}
	}
	// Rule browsing gates like everything else: its totals must match the
	// titles queryTitles hands back, which never include ungated movies.
	if !membershipOnly && cfg.ReleaseMode == config.ModeDigital && !(f.DigitalDiscovery && f.HiddenMovieSeq != 0) {
		gateSQL := homeReleaseSQL("t")
		if cfg.ShowUpcomingMovies {
			gateSQL = "(t.type='movie' AND t.release_known=1 AND t.released_ts>? OR (" + gateSQL + "))"
			args = append(args, nowTS)
		}
		conds = append(conds, gateSQL)
		args = append(args, homeReleaseCutoff(c.now()), homeReleaseDeadline(c.now(), cfg.HomeReleaseOffsetDays))
	}
	if f.DigitalDiscovery && f.HiddenMovieSeq == 0 {
		// FilterDiscovery admits digital-mode movies only when a passed
		// home date is known. Local and explicitly upcoming movies bypass
		// that evidence window, as they do in the availability service.
		digital := "1=0"
		if f.DigitalDateEvidence {
			digital = "EXISTS (SELECT 1 FROM catalog_home_release dh WHERE dh.key=t.key AND dh.checked=1 AND dh.earliest_ts<>0 AND dh.earliest_ts<=?)"
		}
		if len(f.AvailabilityKeepKeys) > 0 {
			digital += " OR t.key IN (" + placeholders(len(f.AvailabilityKeepKeys)) + ")"
		}
		conds = append(conds, "(t.type<>'movie' OR t.manual_type<>'' OR (t.key>=? AND t.key<?) OR (t.release_known=1 AND t.released_ts>? AND ?<>0) OR ("+digital+"))")
		args = append(args, int64(core.LocalKey(0)), int64(core.LocalKey(0))+1000000000000000, nowTS, flagInt(c.config().ShowUpcomingMovies))
		if f.DigitalDateEvidence {
			args = append(args, homeReleaseDeadline(c.now(), f.HomeReleaseOffsetDays))
		}
		for _, key := range f.AvailabilityKeepKeys {
			args = append(args, key)
		}
	}
	if f.ManualLibraryID != 0 && !hasRestrictedCatalogueSources(f.CatalogueSources) {
		conds = append(conds, "(t.manual_type='' OR t.manual_library=?)")
		args = append(args, f.ManualLibraryID)
	}
	if hasRestrictedCatalogueSources(f.CatalogueSources) {
		marks := make([]string, len(f.CatalogueSources))
		for i, id := range f.CatalogueSources {
			marks[i] = "?"
			args = append(args, core.CatalogueSourceStorageKey(id))
		}
		sourceMembers := " FROM libraries_catalogue_members lcm WHERE lcm.source_id IN (" + strings.Join(marks, ",") + ")"
		clause := "t.key IN (SELECT lcm.key" + sourceMembers + ")"
		if f.IncludeKeys != nil {
			// Probe the candidate's membership through (source_id, key).
			clause = "EXISTS (SELECT 1" + sourceMembers + " AND lcm.key=t.key)"
		}
		if slices.Contains(f.CatalogueSources, string(core.MetadataManual)) {
			clause = "(" + clause + " OR t.manual_type<>'')"
		} else if f.ManualLibraryID != 0 {
			clause = "(" + clause + " OR t.manual_library=?)"
			args = append(args, f.ManualLibraryID)
		}
		conds = append(conds, clause)
	}
	if f.CollectionMembers != 0 {
		// A collection library is a semi-join on the collection's
		// materialised members, never a list of keys in memory. Using IN lets
		// SQLite and PostgreSQL drive from collections_members instead of
		// scanning catalog_titles. Only a shared member is shown to everyone;
		// per-viewer rules are the collection engine's business, not this page's.
		clause := "t.key IN (SELECT cm.key FROM collections_members cm WHERE cm.spec_id=? AND cm.shared=1)"
		if f.IncludeKeys != nil {
			clause = "EXISTS (SELECT 1 FROM collections_members cm WHERE cm.spec_id=? AND cm.key=t.key AND cm.shared=1)"
		}
		conds = append(conds, clause)
		args = append(args, f.CollectionMembers)
	}
	if f.IncludeKeys != nil {
		if len(f.IncludeKeys) == 0 {
			conds = append(conds, "1=0")
		} else {
			conds = append(conds, "t.key IN ("+placeholders(len(f.IncludeKeys))+")")
			for _, k := range f.IncludeKeys {
				args = append(args, k)
			}
		}
	}
	if len(f.ExcludeKeys) > 0 {
		cond, a := c.keyMembership("t.key", true, f.ExcludeKeys)
		conds = append(conds, cond)
		args = append(args, a...)
	}
	switch f.Type {
	case core.TypeMovie, core.TypeShow:
		conds = append(conds, "t.type=?")
		args = append(args, string(f.Type))
	case "":
		conds = append(conds, "t.type IN ('movie','show')")
	default:
		return "", nil, fmt.Errorf("catalog: browse: unsupported type %q", f.Type)
	}
	if f.UpdatedAfter != 0 {
		conds = append(conds, "t.fetched_at>=?")
		args = append(args, f.UpdatedAfter)
	}
	if f.UpdatedBefore != 0 {
		conds = append(conds, "t.fetched_at<=? AND t.fetched_at>0")
		args = append(args, f.UpdatedBefore)
	}
	// The series date predicates below sit inside an OR. LIMIT 1 OFFSET 0
	// keeps each EXISTS a per-row probe on PostgreSQL, which otherwise
	// hashes it: reads every aired episode of the catalogue per request.
	// SQLite probes by key either way and needs the LIMIT for the OFFSET.
	if f.AddedAfter != 0 {
		if f.Type == core.TypeMovie {
			conds = append(conds, "t.released_ts>=?")
			args = append(args, f.AddedAfter)
		} else {
			conds = append(conds, `(t.released_ts>=? OR (t.type='show' AND EXISTS (SELECT 1 FROM catalog_titles ae WHERE ae.show_key=t.key AND ae.type='episode' AND ae.release_known=1 AND ae.adult=0 AND ae.released_ts>=? AND ae.released_ts<=? LIMIT 1 OFFSET 0)))`)
			args = append(args, f.AddedAfter, f.AddedAfter, nowTS)
		}
	}
	if f.AddedBefore != 0 {
		if f.Type == core.TypeMovie {
			conds = append(conds, "t.released_ts<=?")
			args = append(args, f.AddedBefore)
		} else {
			conds = append(conds, `(t.released_ts<=? AND (t.type<>'show' OR NOT EXISTS (SELECT 1 FROM catalog_titles ae WHERE ae.show_key=t.key AND ae.type='episode' AND ae.release_known=1 AND ae.adult=0 AND ae.released_ts>? AND ae.released_ts<=? LIMIT 1 OFFSET 0)))`)
			args = append(args, f.AddedBefore, f.AddedBefore, nowTS)
		}
	}
	if len(f.Genres) > 0 {
		conds = append(conds, genreExistsSQL(len(f.Genres)))
		for _, g := range f.Genres {
			args = append(args, g)
		}
	}
	for _, k := range f.Keywords {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" {
			continue
		}
		if f.LocalOnly {
			conds = append(conds, `t.key IN (SELECT key FROM catalog_keywords WHERE LOWER(keyword)=?)`)
		} else {
			conds = append(conds, `EXISTS (SELECT 1 FROM catalog_keywords kw WHERE kw.key=t.key AND LOWER(kw.keyword)=?)`)
		}
		args = append(args, k)
	}
	if len(f.ExcludeGenres) > 0 {
		conds = append(conds, `NOT EXISTS (SELECT 1 FROM catalog_genres g WHERE g.key=t.key AND LOWER(g.genre) IN (`+placeholders(len(f.ExcludeGenres))+`))`)
		for _, g := range f.ExcludeGenres {
			args = append(args, strings.ToLower(strings.TrimSpace(g)))
		}
	}
	if len(f.ExcludeKeywords) > 0 {
		conds = append(conds, `NOT EXISTS (SELECT 1 FROM catalog_keywords k WHERE k.key=t.key AND LOWER(k.keyword) IN (`+placeholders(len(f.ExcludeKeywords))+`))`)
		for _, k := range f.ExcludeKeywords {
			args = append(args, strings.ToLower(strings.TrimSpace(k)))
		}
	}
	if f.YearFrom > 0 && f.YearFrom == f.YearTo {
		// One year is an equality, so a title-sorted page walks the
		// (year, sort_title) index in order: as a range, the planner reads
		// every title of the year and sorts them.
		conds = append(conds, "t.year=?")
		args = append(args, f.YearFrom)
	} else if f.YearFrom > 0 {
		conds = append(conds, "t.year>=?")
		args = append(args, f.YearFrom)
	}
	if f.YearTo > 0 && f.YearTo != f.YearFrom {
		conds = append(conds, "t.year<=? AND t.year>0")
		args = append(args, f.YearTo)
	}
	if len(f.Years) > 0 {
		conds = append(conds, "t.year IN ("+placeholders(len(f.Years))+")")
		for _, y := range f.Years {
			args = append(args, y)
		}
	}
	if len(f.ExcludeYears) > 0 {
		conds = append(conds, "t.year>0 AND t.year NOT IN ("+placeholders(len(f.ExcludeYears))+")")
		for _, y := range f.ExcludeYears {
			args = append(args, y)
		}
	}
	for _, bound := range []struct {
		column, op string
		value      any
		active     bool
	}{
		{"vote_count", ">=", f.MinVotes, f.MinVotes > 0}, {"vote_count", "<=", f.MaxVotes, f.MaxVotes > 0},
		{"popularity", ">=", f.MinPopularity, f.MinPopularity > 0}, {"popularity", "<=", f.MaxPopularity, f.MaxPopularity > 0},
		{"child_count", ">=", f.MinSeasons, f.MinSeasons > 0}, {"child_count", "<=", f.MaxSeasons, f.MaxSeasons > 0},
		{"leaf_count", ">=", f.MinEpisodes, f.MinEpisodes > 0}, {"leaf_count", "<=", f.MaxEpisodes, f.MaxEpisodes > 0},
	} {
		if bound.active {
			conds = append(conds, "t."+bound.column+bound.op+"?")
			args = append(args, bound.value)
		}
	}
	if f.EtherAddedFrom > 0 {
		conds = append(conds, "t.added_at>=?")
		args = append(args, f.EtherAddedFrom)
	}
	if f.EtherAddedTo > 0 {
		conds = append(conds, "t.added_at<=?")
		args = append(args, f.EtherAddedTo)
	}
	if len(f.Statuses) > 0 {
		conds = append(conds, "t.status IN ("+placeholders(len(f.Statuses))+")")
		for _, status := range f.Statuses {
			args = append(args, status)
		}
	}
	if f.MinRating > 0 {
		conds = append(conds, "t.rating>=?")
		args = append(args, f.MinRating)
	}
	if f.MaxRating > 0 {
		if f.MaxRatingExclusive {
			conds = append(conds, "t.rating>0 AND t.rating<?")
		} else {
			conds = append(conds, "t.rating>0 AND t.rating<=?")
		}
		args = append(args, f.MaxRating)
	}
	if len(f.ExcludeRatings) > 0 {
		conds = append(conds, "t.rating>0 AND t.rating NOT IN ("+placeholders(len(f.ExcludeRatings))+")")
		for _, r := range f.ExcludeRatings {
			args = append(args, r)
		}
	}
	if f.MaxRuntime > 0 {
		conds = append(conds, "t.runtime_sec>0 AND t.runtime_sec<=?")
		args = append(args, int64(f.MaxRuntime.Seconds()))
	}
	if f.MinRuntime > 0 {
		conds = append(conds, "t.runtime_sec>=?")
		args = append(args, int64(f.MinRuntime.Seconds()))
	}
	if len(f.ExcludeRuntimes) > 0 {
		conds = append(conds, "t.runtime_sec>0 AND t.runtime_sec NOT IN ("+placeholders(len(f.ExcludeRuntimes))+")")
		for _, d := range f.ExcludeRuntimes {
			args = append(args, int64(d.Seconds()))
		}
	}
	if len(f.Languages) > 0 {
		conds = append(conds, "t.language IN ("+placeholders(len(f.Languages))+")")
		for _, l := range f.Languages {
			args = append(args, l)
		}
	}
	if len(f.Countries) > 0 {
		conds = append(conds, `EXISTS (SELECT 1 FROM catalog_countries co WHERE co.key=t.key AND co.country IN (`+placeholders(len(f.Countries))+`))`)
		for _, v := range f.Countries {
			args = append(args, v)
		}
	}
	if len(f.ExcludeCountries) > 0 {
		conds = append(conds, `NOT EXISTS (SELECT 1 FROM catalog_countries co WHERE co.key=t.key AND co.country IN (`+placeholders(len(f.ExcludeCountries))+`))`)
		for _, v := range f.ExcludeCountries {
			args = append(args, v)
		}
	}
	if len(f.ContentRatings) > 0 || len(f.ExcludeContentRatings) > 0 {
		conds = append(conds, sqlBlockUncertifiedAdult("t"))
	}
	if len(f.ContentRatings) > 0 {
		sql, vals := sqlMatchRatings("LOWER(TRIM(t.content_rating))", "t.content_rating_rank", f.ContentRatings)
		conds = append(conds, sql)
		args = append(args, vals...)
	}
	if len(f.ExcludeContentRatings) > 0 {
		conds = append(conds, "t.content_rating NOT IN ("+placeholders(len(f.ExcludeContentRatings))+")")
		for _, v := range f.ExcludeContentRatings {
			args = append(args, v)
		}
		sql, vals := sqlMatchRatings("LOWER(TRIM(t.content_rating))", "t.content_rating_rank", f.ExcludeContentRatings)
		conds = append(conds, "NOT "+sql)
		args = append(args, vals...)
	}
	if f.MaxContentRating != "" {
		if level := contentrating.EnforceLevelOf(f.MaxContentRating); level != contentrating.Unrated {
			conds = append(conds, "t.content_rating_rank>0 AND t.content_rating_rank<=?")
			args = append(args, int(level))
			if f.SaferPlexRating && c.saferRating != nil {
				conds = append(conds, c.saferRating.HideExceeding("t.key"))
				args = append(args, int(level))
			}
		} else {
			conds = append(conds, "0=1")
		}
	}
	if f.MinContentRating != "" {
		if level := contentrating.EnforceLevelOf(f.MinContentRating); level != contentrating.Unrated {
			conds = append(conds, "t.content_rating_rank>0 AND t.content_rating_rank>=?")
			args = append(args, int(level))
		} else {
			conds = append(conds, "0=1")
		}
	}
	if len(f.IncludeCollectionNames) > 0 {
		conds = append(conds, "(t.collection_name='' OR LOWER(t.collection_name) IN ("+placeholders(len(f.IncludeCollectionNames))+"))")
		for _, v := range f.IncludeCollectionNames {
			args = append(args, strings.ToLower(strings.TrimSpace(v)))
		}
	}
	if len(f.ExcludeCollectionNames) > 0 {
		conds = append(conds, "(t.collection_name='' OR LOWER(t.collection_name) NOT IN ("+placeholders(len(f.ExcludeCollectionNames))+"))")
		for _, v := range f.ExcludeCollectionNames {
			args = append(args, strings.ToLower(strings.TrimSpace(v)))
		}
	}
	if f.Collection > 0 && len(f.Collections) == 0 {
		conds = append(conds, "t.collection_id=?")
		args = append(args, f.Collection)
	}
	if len(f.Collections) > 0 {
		conds = append(conds, "t.collection_id IN ("+placeholders(len(f.Collections))+")")
		for _, id := range f.Collections {
			args = append(args, id)
		}
	}
	if len(f.ExcludeCollections) > 0 {
		conds = append(conds, "t.collection_id NOT IN ("+placeholders(len(f.ExcludeCollections))+")")
		for _, id := range f.ExcludeCollections {
			args = append(args, id)
		}
	}
	if f.Person > 0 && len(f.Credits) == 0 {
		// IN, not a correlated EXISTS: a person's few titles drive the
		// query by key instead of a walk over every browsable title.
		conds = append(conds, `t.key IN (SELECT key FROM catalog_credits WHERE person_tmdb=?)`)
		args = append(args, f.Person)
	}
	for _, cf := range f.Credits {
		var matches []string
		var creditArgs []any
		if len(cf.People) > 0 {
			matches = append(matches, "person_tmdb IN ("+placeholders(len(cf.People))+")")
			for _, id := range cf.People {
				creditArgs = append(creditArgs, id)
			}
		}
		if len(cf.Names) > 0 {
			// Resolve names through the person-name index, then drive the
			// title lookup from the credit index, never through title scans.
			matches = append(matches, "person_tmdb IN (SELECT person_tmdb FROM catalog_person_names WHERE "+personNameExpression(store.DialectOf(c.db))+" IN ("+placeholders(len(cf.Names))+"))")
			for _, name := range cf.Names {
				creditArgs = append(creditArgs, asciiPersonName(name))
			}
		}
		if len(matches) == 0 {
			continue
		}
		predicate := "(" + strings.Join(matches, " OR ") + ")"
		if cf.Kind != "" {
			if cf.Kind == "composer" {
				predicate += " AND kind='crew' AND role='Composer'"
			} else {
				predicate += " AND kind=?"
				creditArgs = append(creditArgs, cf.Kind)
			}
		}
		op := " IN "
		if cf.Exclude {
			op = " NOT IN "
		}
		conds = append(conds, "t.key"+op+"(SELECT key FROM catalog_credits WHERE "+predicate+")")
		args = append(args, creditArgs...)
	}
	// Positive studio filters name their studios from the vocabulary
	// (studio_names.go) and find the titles from catalog_studios' (studio,
	// key) index, never asking every title for its studios. The count and
	// the seek drive from the studio index; a title-sorted page probes each
	// title it walks instead (studioProbe), so a dense studio does not
	// enumerate its whole matching set per request.
	byStudio := func(names string, nameArgs []any) {
		conds = append(conds, studioINListSQL(names))
		args = append(args, nameArgs...)
	}
	if f.Studio != "" && len(f.StudioFilters) == 0 {
		byStudio(`SELECT ?`, []any{f.Studio})
	}
	for _, sf := range f.StudioFilters {
		val := strings.ToLower(sf.Value)
		switch sf.Op {
		case "==":
			byStudio(`SELECT n.studio FROM catalog_studio_names n WHERE n.titles>0 AND LOWER(n.studio)=?`, []any{val})
		case "!==":
			conds = append(conds, `NOT EXISTS (SELECT 1 FROM catalog_studios s WHERE s.key=t.key AND LOWER(s.studio)=?)`)
			args = append(args, val)
		case "!=":
			conds = append(conds, `NOT EXISTS (SELECT 1 FROM catalog_studios s WHERE s.key=t.key AND LOWER(s.studio) LIKE ? ESCAPE '\')`)
			args = append(args, "%"+escapeLike(val)+"%")
		case "<=":
			byStudio(c.studioNamesLike(escapeLike(val)+"%", val))
		case ">=":
			byStudio(c.studioNamesLike("%"+escapeLike(val), val))
		default: // "="
			byStudio(c.studioNamesLike("%"+escapeLike(val)+"%", val))
		}
	}
	if cond, condArgs := sortNameRangeOf(f).sql("t.sort_title"); cond != "" {
		conds = append(conds, cond)
		args = append(args, condArgs...)
	}
	if f.Query != "" {
		match, matchArgs := c.titleMatch("t.", f.Query)
		conds = append(conds, match)
		args = append(args, matchArgs...)
	}
	for _, tf := range f.TitleFilters {
		val := strings.ToLower(tf.Value)
		switch tf.Op {
		case "==":
			conds = append(conds, `LOWER(t.title)=?`)
			args = append(args, val)
		case "!==":
			conds = append(conds, `LOWER(t.title)<>?`)
			args = append(args, val)
		case "!=":
			conds = append(conds, `LOWER(t.title) NOT LIKE ? ESCAPE '\'`)
			args = append(args, "%"+escapeLike(val)+"%")
		case "<=":
			conds = append(conds, `LOWER(t.title) LIKE ? ESCAPE '\'`)
			args = append(args, escapeLike(val)+"%")
		case ">=":
			conds = append(conds, `LOWER(t.title) LIKE ? ESCAPE '\'`)
			args = append(args, "%"+escapeLike(val))
		default: // "="
			match, matchArgs := c.titleMatch("t.", tf.Value)
			conds = append(conds, match)
			args = append(args, matchArgs...)
		}
	}
	for _, rf := range f.ReleasedFilters {
		const day = 86400
		switch rf.Op {
		case "<<":
			conds = append(conds, "t.released_ts<?")
			args = append(args, rf.Unix)
		case "<=":
			end := rf.Unix
			if rf.SpanDay {
				end += day - 1
			}
			conds = append(conds, "t.released_ts<=?")
			args = append(args, end)
		case ">>":
			conds = append(conds, "t.released_ts>?")
			args = append(args, rf.Unix)
		case ">=":
			conds = append(conds, "t.released_ts>=?")
			args = append(args, rf.Unix)
		case "!=", "!==":
			if rf.SpanDay {
				conds = append(conds, "(t.released_ts<? OR t.released_ts>=?)")
				args = append(args, rf.Unix, rf.Unix+day)
			} else {
				conds = append(conds, "t.released_ts<>?")
				args = append(args, rf.Unix)
			}
		default: // "=", "=="
			if rf.SpanDay {
				conds = append(conds, "t.released_ts>=? AND t.released_ts<?")
				args = append(args, rf.Unix, rf.Unix+day)
			} else {
				conds = append(conds, "t.released_ts=?")
				args = append(args, rf.Unix)
			}
		}
	}
	if !membershipOnly && f.RuleVisibility == "" {
		// The unary plus keeps "released by now" (nearly every title) from
		// steering the plan: without planner statistics SQLite took it as a
		// selective range on catalog_titles_type_browse_count and sorted the
		// whole type for every sorted page instead of walking its sort index.
		if cfg.ShowUpcomingMovies {
			conds = append(conds, "t.release_known=1 AND (t.type='movie' OR +t.released_ts<=?)")
		} else {
			conds = append(conds, "t.release_known=1 AND +t.released_ts<=?")
		}
		args = append(args, nowTS)
	}
	if f.Group != nil {
		clause, values, err := c.compileBrowseGroup(f.Group, "t", 0, f.Type)
		if err != nil {
			return "", nil, err
		}
		conds = append(conds, "("+clause+")")
		args = append(args, values...)
	}
	return strings.Join(conds, " AND "), args, nil
}

func (c *Catalog) browseViewerRules(f core.Filter) ([]string, []any) {
	policy := c.viewerFilter(f.CatalogViewerID, false)
	if policy == nil {
		return nil, nil
	}
	clause, args := c.policySQLShown(f, policy)
	conds := []string{clause}
	// Strict viewers cannot see rows whose missing facts make a rule undecidable.
	if !policy.Passive() && c.strictViewer(f.CatalogViewerID, f.MaxContentRating != "") {
		if unknown := policy.SQLUndecidable(); unknown != "0=1" {
			conds = append(conds, "NOT (t.detail=0 AND "+unknown+")")
		}
	}
	return conds, args
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// staleCountMin is the total from which Browse serves a stale count while it
// recounts; a smaller count is cheap enough to take on the request.
const staleCountMin = 10000

// recountEvery spaces the background recounts of one stale total or facet.
var recountEvery = 30 * time.Second

// countBrowse counts a browse filter's matches and caches the total. Library
// listings are answered from the maintained tally (browse_tally.go); other
// filters count their matches.
// cheapCountableFilter reports whether counting f directly via SELECT COUNT(*)
// is bounded by an indexed small membership set rather than scaling with the
// full catalogue.
func cheapCountableFilter(f core.Filter) bool {
	return f.IncludeKeys != nil || f.CollectionMembers != 0 || f.Collection > 0 || f.Person > 0 || (f.Group != nil && watchedOnly(*f.Group))
}

func (c *Catalog) countBrowseCheap(ctx context.Context, f core.Filter, ckey, where string, args []any, cacheable bool) (int, bool, error) {
	if f.IncludeKeys != nil && len(f.IncludeKeys) == 0 {
		return 0, true, nil
	}
	gen := c.writeGen.Load()
	minBucket := c.minuteBucket()
	total, ok, err := c.tallyTotal(ctx, f, where, args)
	if err != nil {
		return 0, false, err
	}
	if !ok {
		if f.FirstCharacter != "" && (f.Type == core.TypeMovie || f.Type == core.TypeShow) {
			// A rule-group letter count may not have a maintained tally.
			// Prove the indexed title range is small before counting its
			// matches. Large ranges remain inexact.
			rangeSQL, rangeArgs := sortNameRangeOf(f).sql("t.sort_title")
			if rangeSQL != "" {
				const maxLetterCandidates = 2048
				var candidates int
				query := `WITH candidates AS MATERIALIZED (
					SELECT t.key FROM catalog_titles t WHERE ` + rangeSQL + `
					ORDER BY t.sort_title LIMIT ?
				)
				SELECT COUNT(*), COUNT(CASE WHEN ` + where + ` THEN 1 END)
				FROM candidates k JOIN catalog_titles t ON t.key=k.key`
				bind := append(append(rangeArgs, maxLetterCandidates+1), args...)
				err := c.db.QueryRowContext(ctx, query, bind...).Scan(&candidates, &total)
				if err != nil || candidates > maxLetterCandidates {
					return 0, false, err
				}
				ok = true
			}
		}

		if !ok && !cheapCountableFilter(f) {
			return 0, false, nil
		}
		if !ok {
			if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles t`+c.topicIndexHint(f)+` WHERE `+where, args...).Scan(&total); err != nil {
				return 0, false, err
			}
		}
	}
	if cacheable {
		c.cacheMu.Lock()
		if len(c.countCache) >= 1024 {
			c.countCache = map[string]cachedCount{}
		}
		c.countCache[ckey] = cachedCount{total: total, gen: gen, minute: minBucket, counted: time.Now()}
		c.cacheMu.Unlock()
	}
	return total, true, nil
}

type browseCountRead struct {
	key    string
	gen    uint64
	minute int64
}

func (c *Catalog) countBrowse(ctx context.Context, f core.Filter, ckey, where string, args []any) (int, error) {
	read := browseCountRead{ckey, c.writeGen.Load(), c.minuteBucket()}
	return c.countReads.Do(ctx, read, func(ctx context.Context) (int, error) {
		c.cacheMu.RLock()
		entry, ok := c.countCache[ckey]
		c.cacheMu.RUnlock()
		if ok && entry.gen == read.gen && entry.minute == read.minute {
			return entry.total, nil
		}
		return c.readBrowseCount(ctx, f, read, where, args)
	})
}

func (c *Catalog) readBrowseCount(ctx context.Context, f core.Filter, read browseCountRead, where string, args []any) (int, error) {
	total, ok, err := c.tallyTotal(ctx, f, where, args)
	if err != nil {
		return 0, err
	}
	if !ok {
		if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles t`+c.topicIndexHint(f)+` WHERE `+where, args...).Scan(&total); err != nil {
			return 0, err
		}
	}
	// Stamped with the generation it started at, so a write during the
	// count makes the next read recount; storing it even then keeps a busy
	// catalogue's stale total moving.
	c.cacheMu.Lock()
	if len(c.countCache) >= 1024 {
		c.countCache = map[string]cachedCount{}
	}
	c.countCache[read.key] = cachedCount{total: total, gen: read.gen, minute: read.minute, counted: time.Now()}
	c.cacheMu.Unlock()
	return total, nil
}

// MatchTitleKeys intersects an explicit title set with indexed browse filters.
func (c *Catalog) MatchTitleKeys(ctx context.Context, f core.Filter) (map[core.RatingKey]bool, error) {
	matched := make(map[core.RatingKey]bool)
	if len(f.IncludeKeys) == 0 {
		return matched, nil
	}
	where, args, err := c.browseWhere(c.viewerPaging(ctx, f))
	if err != nil {
		return nil, err
	}
	rows, err := c.db.QueryContext(ctx, `SELECT t.key FROM catalog_titles t WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		matched[key] = true
	}
	return matched, rows.Err()
}

// Facet returns value counts over the browsable set.
func (c *Catalog) Facet(ctx context.Context, t core.MediaType, facet string) ([]core.FacetValue, error) {
	return c.FacetFilter(ctx, core.Filter{Type: t}, facet)
}

// FacetFilter returns value counts over the browsable set matching f.
func (c *Catalog) FacetFilter(ctx context.Context, f core.Filter, facet string) ([]core.FacetValue, error) {
	f = c.viewerPaging(ctx, f)
	if facet == "firstCharacter" {
		f.FirstCharacter = ""
	}
	gen := c.writeGen.Load()
	minBucket := c.minuteBucket()
	fkey := c.facetCacheKey(f, facet)
	// Viewer state can change independently of the catalogue generation.
	cacheable := !filterHasViewerState(f)
	var ent cachedFacet
	var cached bool
	if cacheable {
		c.cacheMu.RLock()
		ent, cached = c.facetCache[fkey]
		c.cacheMu.RUnlock()
	}
	if cached && ent.gen == gen && ent.minute == minBucket {
		return append([]core.FacetValue(nil), ent.vals...), nil
	}
	if core.IndexedFacetReads(ctx) {
		base, args, err := c.browseWhere(f)
		if err != nil {
			return nil, err
		}
		if values, ok, err := c.facetFromTally(ctx, f, facet, base, args); err != nil || ok {
			return values, err
		}
		if cacheable {
			_ = c.hydrate(ctx, "facet:"+fkey, 0, func(ctx context.Context) error {
				ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				_, err := c.countFacet(ctx, f, facet)
				return err
			})
		}
		return []core.FacetValue{}, nil
	}
	if cached && facet == "firstCharacter" && time.Since(ent.counted) < jumpBarRecountEvery {
		// The jump bar's counts must match the listing, so they are not
		// served stale while a recount runs; but a catalogue writing
		// continuously would recount them on every read.
		return append([]core.FacetValue(nil), ent.vals...), nil
	}
	if cacheable && !cached && facet != "firstCharacter" {
		// Availability generations and session keep-keys move with the
		// catalogue's evidence, and each new value was a new key that
		// counted the whole browse set on the request. The same filter's
		// counts under the previous generation stand in while it recounts.
		c.cacheMu.RLock()
		ent, cached = c.facetCache[facetFamilyKey(f, facet)+c.consoleGateKey(f)]
		c.cacheMu.RUnlock()
		if cached {
			_ = c.hydrate(ctx, "facet:"+fkey, 0, func(ctx context.Context) error {
				_, err := c.countFacet(ctx, f, facet)
				return err
			})
			return append([]core.FacetValue(nil), ent.vals...), nil
		}
	}
	if cached && facet != "firstCharacter" {
		// Library-wide counts walk every title. Serve the last counts and
		// recount behind the read, at most once per recountEvery.
		if time.Since(ent.counted) >= recountEvery {
			_ = c.hydrate(ctx, "facet:"+fkey, 0, func(ctx context.Context) error {
				_, err := c.countFacet(ctx, f, facet)
				return err
			})
		}
		return append([]core.FacetValue(nil), ent.vals...), nil
	}
	vals, err := c.facetReads.Do(ctx, browseCountRead{fkey, gen, minBucket}, func(ctx context.Context) ([]core.FacetValue, error) {
		return c.countFacet(ctx, f, facet)
	})
	return slices.Clone(vals), err
}

func (c *Catalog) facetCacheKey(f core.Filter, facet string) string {
	return browseFilterKey(f) + "|" + facet + c.consoleGateKey(f)
}

// facetFamilyKey is a facet's cache key without the fields that move with
// availability evidence rather than with the filter: hidden-set
// generations and the viewer's playing titles.
func facetFamilyKey(f core.Filter, facet string) string {
	clearGateFields(&f)
	f.HiddenMovieSeq, f.HiddenShowSeq, f.HiddenEpisodeSeq = 0, 0, 0
	f.AvailabilityKeepKeys = nil
	return "family|" + browseFilterKey(f) + "|" + facet
}

// jumpBarRecountEvery is the most a jump bar's counts lag the catalogue.
const jumpBarRecountEvery = 2 * time.Second

// facetCountSQL counts a facet's values directly over the titles base
// admits.
func (c *Catalog) facetCountSQL(facet, base string) (string, error) {
	var q string
	switch facet {
	case "tag":
		q = `SELECT g.tag, COUNT(*) FROM catalog_owner_tags g JOIN catalog_titles t ON t.key=g.key WHERE ` + base + ` GROUP BY g.tag ORDER BY COUNT(*) DESC,g.tag ASC LIMIT 200`
	case "language":
		q = `SELECT t.language,COUNT(*) FROM catalog_titles t WHERE ` + base + ` AND t.language<>'' GROUP BY t.language ORDER BY COUNT(*) DESC,t.language ASC LIMIT 200`
	case "genre":
		q = `SELECT g.genre, COUNT(*) FROM catalog_genres g JOIN catalog_titles t ON t.key=g.key WHERE ` + base + ` AND g.genre<>'' GROUP BY g.genre ORDER BY COUNT(*) DESC, g.genre ASC`
	case "studio":
		q = `SELECT s.studio, COUNT(*) FROM catalog_studios s JOIN catalog_titles t ON t.key=s.key WHERE ` + base + ` AND s.studio<>'' GROUP BY s.studio ORDER BY COUNT(*) DESC, s.studio ASC LIMIT 200`
	case "country":
		q = `SELECT co.country, COUNT(*) FROM catalog_countries co JOIN catalog_titles t ON t.key=co.key WHERE ` + base + ` AND co.country<>'' GROUP BY co.country ORDER BY COUNT(*) DESC, co.country ASC LIMIT 200`
	case "studioAll":
		// Every studio, for clients that list and resolve them all.
		q = `SELECT s.studio, COUNT(*) FROM catalog_studios s JOIN catalog_titles t ON t.key=s.key WHERE ` + base + ` AND s.studio<>'' GROUP BY s.studio ORDER BY s.studio ASC`
	case "countryAll":
		q = `SELECT co.country, COUNT(*) FROM catalog_countries co JOIN catalog_titles t ON t.key=co.key WHERE ` + base + ` AND co.country<>'' GROUP BY co.country ORDER BY co.country ASC`
	case "year":
		q = `SELECT CAST(t.year AS TEXT), COUNT(*) FROM catalog_titles t WHERE ` + base + ` AND t.year>0 GROUP BY t.year ORDER BY t.year DESC`
	case "decade":
		q = `SELECT CAST((t.year/10)*10 AS TEXT), COUNT(*) FROM catalog_titles t WHERE ` + base + ` AND t.year>0 GROUP BY (t.year/10)*10 ORDER BY (t.year/10)*10 DESC`
	case "keyword":
		q = `SELECT k.keyword, COUNT(*) FROM catalog_keywords k JOIN catalog_titles t ON t.key=k.key WHERE ` + base + ` GROUP BY k.keyword ORDER BY COUNT(*) DESC, k.keyword ASC LIMIT 200`
	case "contentRating":
		q = `SELECT t.content_rating, COUNT(*) FROM catalog_titles t WHERE ` + base + ` AND t.content_rating<>'' GROUP BY t.content_rating ORDER BY MIN(t.content_rating_rank) ASC, t.content_rating ASC`
	case "contentRatingLevel":
		// Titles per contentrating.Level ("0" is unrated), mildest first.
		q = `SELECT CAST(t.content_rating_rank AS TEXT), COUNT(*) FROM catalog_titles t WHERE ` + base + ` GROUP BY t.content_rating_rank ORDER BY t.content_rating_rank ASC`
	case "firstCharacter":
		bucket := `CASE WHEN t.sort_title < 'a' THEN '#' WHEN t.sort_title >= 'a' AND t.sort_title < '{' THEN UPPER(SUBSTR(t.sort_title, 1, 1)) ELSE '~' END`
		if store.DialectOf(c.db) == store.Postgres {
			bucket = "(" + bucket + `) COLLATE "C"`
		}
		q = `SELECT ` + bucket + `, COUNT(*) FROM catalog_titles t WHERE ` + base + ` GROUP BY 1 ORDER BY 1 ASC`
	default:
		return "", fmt.Errorf("catalog: unknown facet %q", facet)
	}
	return q, nil
}

// countFacet computes a facet's value counts over the browsable set and
// caches counts for catalogue-only filters.
func (c *Catalog) countFacet(ctx context.Context, f core.Filter, facet string) ([]core.FacetValue, error) {
	if facet == "firstCharacter" {
		f.FirstCharacter = ""
	}
	gen := c.writeGen.Load()
	minBucket := c.minuteBucket()
	fkey := c.facetCacheKey(f, facet)
	base, args, err := c.browseWhere(f)
	if err != nil {
		return nil, err
	}
	// The jump bar and the filter lists from their tallies: a few rows per
	// value, not every title.
	tallied, ok, err := c.facetFromTally(ctx, f, facet, base, args)
	if err != nil {
		return nil, err
	}
	if !ok {
		tallied = nil
	}
	q, err := c.facetCountSQL(facet, base)
	if err != nil {
		return nil, err
	}
	var out []core.FacetValue
	next := func() (core.FacetValue, bool, error) {
		if len(tallied) == 0 {
			return core.FacetValue{}, false, nil
		}
		v := tallied[0]
		tallied = tallied[1:]
		return v, true, nil
	}
	if tallied == nil {
		rows, err := c.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		next = func() (core.FacetValue, bool, error) {
			var v core.FacetValue
			if !rows.Next() {
				return v, false, rows.Err()
			}
			err := rows.Scan(&v.Key, &v.Count)
			return v, err == nil, err
		}
	}
	for {
		v, ok, err := next()
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		v.Title = v.Key
		switch {
		case facet == "decade":
			v.Title = v.Key + "s"
		case facet == "firstCharacter" && v.Key == "~":
			v.Title = "#"
		}
		out = append(out, v)
	}
	if out == nil {
		out = []core.FacetValue{}
	}
	if filterHasViewerState(f) {
		return out, nil
	}
	// Stamped with the generation it started at, as countBrowse does: a
	// write during the count makes the next read recount, and storing it
	// even then keeps a busy catalogue from counting on every read.
	c.cacheMu.Lock()
	if len(c.facetCache) >= 512 {
		c.facetCache = map[string]cachedFacet{}
	}
	entry := cachedFacet{vals: append([]core.FacetValue(nil), out...), gen: gen, minute: minBucket, counted: time.Now()}
	c.facetCache[fkey] = entry
	if family := facetFamilyKey(f, facet) + c.consoleGateKey(f); family != fkey {
		c.facetCache[family] = entry
	}
	c.cacheMu.Unlock()
	return out, nil
}

// mergedPageMax is the deepest page end mergedTypeKeys reads: each type
// reads offset+limit rows.
const mergedPageMax = 1000

type sortedKey struct {
	key core.RatingKey
	val any
}

// mergedTypeKeys returns the keys of a movies-and-series page in the sorted
// query's order (browseOrder, then key), from one indexed page per type.
// The sort column is numeric: text would merge by the database's collation.
func (c *Catalog) mergedTypeKeys(ctx context.Context, where string, args []any, q core.BrowseQuery, offset, limit int) ([]core.RatingKey, error) {
	if keys, ok, err := c.rankMergedKeys(ctx, where, args, q, offset, limit); ok || err != nil {
		return keys, err
	}
	order := browseOrder(q)
	col, dir, _ := strings.Cut(order, " ")
	desc := dir == "DESC"
	var all []sortedKey
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		hint := c.topicIndexHint(q.Filter)
		if q.Filter.LocalOnly && q.Sort == core.SortPopularity && len(q.SecondarySorts) == 0 && store.DialectOf(c.db) != store.Postgres && !consoleHasSparseCandidates(q.Filter) {
			hint = c.indexHint("catalog_titles_console_pop_page")
		}
		rows, err := c.db.QueryContext(ctx, `SELECT t.key, `+col+` FROM catalog_titles t`+hint+` WHERE `+where+` AND t.type=? ORDER BY `+order+`, t.key ASC LIMIT ?`, append(append([]any{}, args...), string(typ), offset+limit)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key int64
			var val any
			if err := rows.Scan(&key, &val); err != nil {
				rows.Close()
				return nil, err
			}
			all = append(all, sortedKey{key: core.RatingKey(key), val: val})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	slices.SortStableFunc(all, func(a, b sortedKey) int {
		if c := compareSQL(a.val, b.val); c != 0 {
			if desc {
				return -c
			}
			return c
		}
		return cmp.Compare(a.key, b.key)
	})
	if offset >= len(all) {
		return nil, nil
	}
	out := make([]core.RatingKey, 0, limit)
	for _, a := range all[offset:min(offset+limit, len(all))] {
		out = append(out, a.key)
	}
	return out, nil
}

// compareSQL orders two values of one numeric column as the database does:
// by value, NULL first; text, which does not occur, bytewise.
func compareSQL(a, b any) int {
	num := func(v any) (float64, bool) {
		switch x := v.(type) {
		case int64:
			return float64(x), true
		case float64:
			return x, true
		}
		return 0, false
	}
	if x, ok := num(a); ok {
		if y, ok := num(b); ok {
			return cmp.Compare(x, y)
		}
	}
	text := func(v any) string {
		switch x := v.(type) {
		case string:
			return x
		case []byte:
			return string(x)
		}
		return ""
	}
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	}
	return strings.Compare(text(a), text(b))
}

// titlesInKeyOrder reads the titles of keys, in that order.
func (c *Catalog) titlesInKeyOrder(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	args := make([]any, len(keys))
	at := make(map[core.RatingKey]int, len(keys))
	for i, k := range keys {
		args[i] = k
		at[k] = i
	}
	titles, err := c.queryPagedTitles(ctx, `SELECT `+prefixedCols("t")+` FROM catalog_titles t WHERE t.key IN (`+placeholders(len(keys))+`)`, args...)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(titles, func(a, b core.Title) int { return at[a.Key] - at[b.Key] })
	return titles, nil
}

// rankPageQuery is a popularity-ordered page of one type read off the rank
// (rank.go): a walk of a catalog_rank index, the title rows joined by key,
// then only the page's rows read in full. The order is rk then key, most
// popular first, deterministic for paging. Filters that make a rank walk
// long (people, keywords, collections and the other sparse console
// candidates) keep the filter-driven plan.
func (c *Catalog) rankPageQuery(ctx context.Context, q core.BrowseQuery, pageWhere string) (string, bool) {
	if q.Filter.Type != core.TypeMovie && q.Filter.Type != core.TypeShow {
		return "", false
	}
	keys, dir, ok := c.rankKeysQuery(ctx, q, pageWhere, q.Filter.Type)
	if !ok {
		return "", false
	}
	return `SELECT ` + prefixedCols("t") + ` FROM catalog_titles t JOIN (` + keys + `) p ON t.key=p.page_key ORDER BY p.page_rk ` + dir + `, p.page_key ASC`, true
}

// rankKeysQuery selects (page_key, page_rk) of typ's titles matching where,
// in popularity order, with LIMIT ? OFFSET ? placeholders after where's
// arguments. dir is the rk direction.
func (c *Catalog) rankKeysQuery(ctx context.Context, q core.BrowseQuery, where string, typ core.MediaType) (string, string, bool) {
	if !c.rankReady.Load() || q.SortLastViewed || len(q.SecondarySorts) > 0 {
		return "", "", false
	}
	if q.Sort != core.SortPopularity && q.Sort != "" {
		return "", "", false
	}
	if typ != core.TypeMovie && typ != core.TypeShow {
		return "", "", false
	}
	if consoleHasSparseCandidates(q.Filter) {
		return "", "", false
	}
	// Upcoming movies are listed without being browsable: walk every movie
	// of the type in rank order (the non-browsable ones of a library are
	// the few titles viewers touched below the bar).
	upcoming := c.config().ShowUpcomingMovies && q.Filter.RuleVisibility == ""
	// The walk is in rank order: a genre is a probe of each title passed.
	where = c.genreProbe(where, q.Filter)
	dir := "ASC" // rk is the negated popularity: ascending is most popular first
	if q.Sort == core.SortPopularity && !q.Desc {
		dir = "DESC"
	}
	// A page after a known title seeks on (rk, key) instead of skipping:
	// deep pages cost what the first one does.
	if q.AfterKey > 0 {
		var rk float64
		if err := c.db.QueryRowContext(ctx, `SELECT rk FROM catalog_rank WHERE key=?`, int64(q.AfterKey)).Scan(&rk); err != nil {
			return "", "", false
		}
		op := ">"
		if dir == "DESC" {
			op = "<"
		}
		v := strconv.FormatFloat(rk, 'g', -1, 64)
		where = "(t.rk" + op + v + " OR (t.rk=" + v + " AND t.key>" + strconv.FormatInt(int64(q.AfterKey), 10) + ")) AND " + where
		if !rankOnly(where) {
			return "", "", false
		}
	}
	// Ties keep the catalogue's key order either way, as browseOrder's.
	// When every column the filter reads is a rank column, the filter runs
	// on the rank alone (no title row is read until the page's own).
	if rankOnly(where) && !upcoming {
		return `SELECT t.key AS page_key, t.rk AS page_rk FROM catalog_rank t WHERE t.type='` + string(typ) + `' AND ` + where +
			` ORDER BY t.rk ` + dir + `, t.key ASC LIMIT ? OFFSET ?`, dir, true
	}
	// CROSS JOIN keeps the rank as SQLite's outer loop; PostgreSQL's
	// planner chooses from statistics.
	join := "CROSS JOIN"
	if store.DialectOf(c.db) == store.Postgres {
		join = "JOIN"
	}
	driver := " AND r.browsable=1"
	if upcoming {
		driver = ""
	}
	return `SELECT r.key AS page_key, r.rk AS page_rk FROM catalog_rank r ` + join + ` catalog_titles t ON t.key=r.key WHERE r.type='` + string(typ) + `'` + driver + ` AND r.adult=0 AND ` + where +
		` ORDER BY r.rk ` + dir + `, r.key ASC LIMIT ? OFFSET ?`, dir, true
}

// rankMergedKeys is a movies-and-series popularity page from each type's
// rank walk, merged on rk then key.
func (c *Catalog) rankMergedKeys(ctx context.Context, where string, args []any, q core.BrowseQuery, offset, limit int) ([]core.RatingKey, bool, error) {
	var all []sortedKey
	desc := false
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		sqlQ, dir, ok := c.rankKeysQuery(ctx, q, where, typ)
		if !ok {
			return nil, false, nil
		}
		desc = dir == "DESC"
		rows, err := c.db.QueryContext(ctx, sqlQ, append(append([]any{}, args...), offset+limit, 0)...)
		if err != nil {
			return nil, true, err
		}
		for rows.Next() {
			var key int64
			var rk float64
			if err := rows.Scan(&key, &rk); err != nil {
				rows.Close()
				return nil, true, err
			}
			all = append(all, sortedKey{key: core.RatingKey(key), val: rk})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, true, err
		}
	}
	slices.SortStableFunc(all, func(a, b sortedKey) int {
		if c := compareSQL(a.val, b.val); c != 0 {
			if desc {
				return -c
			}
			return c
		}
		return cmp.Compare(a.key, b.key)
	})
	if offset >= len(all) {
		return nil, true, nil
	}
	out := make([]core.RatingKey, 0, limit)
	for _, a := range all[offset:min(offset+limit, len(all))] {
		out = append(out, a.key)
	}
	return out, true, nil
}

var rankRefs = regexp.MustCompile(`\bt\.([a-z_]+)`)

// rankOnly reports whether where reads only columns the rank carries.
func rankOnly(where string) bool {
	for _, m := range rankRefs.FindAllStringSubmatch(where, -1) {
		switch m[1] {
		case "key", "type", "browsable", "adult", "release_known", "released_ts", "year", "language", "runtime_sec", "status", "rk":
		default:
			return false
		}
	}
	return true
}
