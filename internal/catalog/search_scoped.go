package catalog

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func searchLibraryScope(ctx context.Context) (core.Filter, bool) {
	f, ok := core.SearchLibraryFilter(ctx)
	if !ok {
		f, ok = core.LibraryVisibilityScope(ctx)
	}
	return f, ok
}

// BrowseLibrarySearch keeps browse sorting, filters and totals for the
// console's in-library title search, including a submitted title and year.
func (c *Catalog) BrowseLibrarySearch(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
	page, err := c.Browse(ctx, q)
	if err != nil || page.Total != 0 || len(page.Items) != 0 {
		return page, err
	}
	title, year := searchTitleYear(strings.TrimSpace(q.Filter.Query))
	if year == 0 || (len(q.Filter.Years) != 0 && !slices.Contains(q.Filter.Years, year)) {
		return page, nil
	}
	q.Filter.Query, q.Filter.Years = title, []int{year}
	return c.Browse(ctx, q)
}

// Children inherit library membership from their show. Owned libraries
// additionally require the corresponding local or downloaded file.
func (c *Catalog) scopedSearchMembership(ctx context.Context, scope core.Filter, kind core.MediaType) (string, []any, error) {
	child := kind == core.TypeSeason || kind == core.TypeEpisode
	scope.Type = kind
	if child {
		scope.Type = core.TypeShow
	}
	scope = c.viewerPaging(ctx, scope)
	where, args, err := c.browseWhereForCandidates(ctx, scope, localLibrarySource(scope) == "", browseAllTiers, c.config(), c.now().Unix(), false, true)
	if err != nil || !child {
		return where, args, err
	}
	where = "EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=child.show_key AND " + where + " LIMIT 1 OFFSET 0)"
	switch {
	case localLibrarySource(scope) != "":
		id, ok := parseLocalLibrarySource(localLibrarySource(scope))
		if !ok {
			return "1=0", nil, nil
		}
		where += " AND " + localChildMatched("child", kind)
		args = append(args, id)
	case arrLibrarySource(scope) != "":
		where += " AND " + arrChildDownloaded("child", "?", kind)
		args = append(args, arrLibrarySource(scope))
	}
	return where, args, nil
}

const (
	scopedSearchMemberLimit      = 5000
	scopedTrigramlessMemberLimit = 10000
)

func scopedLeadingOnly(query string) bool {
	length := utf8.RuneCountInString(query)
	return length > 0 && (length <= 2 || isSearchFiller(strings.ToLower(query)))
}

func (c *Catalog) scopedSearchTitleKeys(ctx context.Context, scope core.Filter, kind core.MediaType, query string, year, limit int, skipRelease bool, supplemental []core.RatingKey) ([]core.RatingKey, error) {
	defer core.MeasureSearch(ctx, "scoped_title_sql")()
	if scopedLeadingOnly(query) {
		keys, _, err := c.queryScopedTitleKeys(ctx, scope, kind, query, year, limit, skipRelease, nil, scopedMemberSource{}, 0)
		return keys, err
	}
	members, err := c.scopedSearchMembers(ctx, scope, kind)
	if err != nil {
		return nil, err
	}
	search := func(memberLimit int) ([]core.RatingKey, bool, error) {
		return c.queryScopedTitleKeys(ctx, scope, kind, query, year, limit, skipRelease, supplemental, members, memberLimit)
	}
	if ok, err := members.fits(ctx, c.db, scopedSearchMemberLimit); err != nil {
		return nil, err
	} else if ok {
		keys, overflow, err := search(scopedSearchMemberLimit)
		if err != nil || !overflow {
			return keys, err
		}
	}
	keys, _, err := search(0)
	if err != nil || len(keys) >= limit || c.scopedSearchHasTrigrams(query) {
		return keys, err
	}
	if yearless, y := searchTitleYear(query); y != 0 && c.scopedSearchHasTrigrams(yearless) {
		return keys, nil
	}
	// Longer terms without usable trigrams can still use a bounded member lookup.
	if ok, err := members.fits(ctx, c.db, scopedTrigramlessMemberLimit); err != nil {
		return nil, err
	} else if ok {
		full, overflow, err := search(scopedTrigramlessMemberLimit)
		if err != nil || !overflow {
			return full, err
		}
	}
	return keys, nil
}

func (c *Catalog) queryScopedTitleKeys(ctx context.Context, scope core.Filter, kind core.MediaType, query string, year, limit int, skipRelease bool, supplemental []core.RatingKey, members scopedMemberSource, memberLimit int) ([]core.RatingKey, bool, error) {
	where, membershipArgs, err := c.scopedSearchMembership(ctx, scope, kind)
	if err != nil {
		return nil, false, err
	}
	alias := "t"
	if kind == core.TypeSeason || kind == core.TypeEpisode {
		alias = "child"
	}
	var gateArgs []any
	if !skipRelease {
		if gate, args := c.searchGateConds(ctx, alias); gate != "" {
			where += " AND " + gate
			gateArgs = args
		}
	}
	yearless, titleYear := searchTitleYear(query)
	if year == 0 {
		year = titleYear
	}
	d := store.DialectOf(c.db)
	predicate := alias + ".type=? AND " + alias + ".adult=0"
	eligible := searchWithoutAlias(alias + ".key")
	args := []any{string(kind)}
	if scopedLeadingOnly(query) {
		eligible += " AND " + where
		if d == store.Postgres {
			// Keep membership as a per-row filter on the ordered prefix seek.
			eligible = "(SELECT " + eligible + " OFFSET 0)"
		}
		args = append(args, membershipArgs...)
		args = append(args, gateArgs...)
		keys, err := c.queryScopedLeading(ctx, alias, query, year, limit, predicate+" AND "+eligible, args)
		return keys, false, err
	}
	predicate += " AND " + eligible
	if memberLimit == 0 {
		predicate += " AND " + where
		args = append(args, membershipArgs...)
		args = append(args, gateArgs...)
		keys, err := c.queryScopedCatalogue(ctx, kind, alias, query, yearless, titleYear, year, limit, predicate, args, supplemental)
		return keys, false, err
	}
	ctes, candidateArgs, capped := c.scopedMemberCTEs(members, kind, memberLimit)
	literal, values := scopedNameMatch(d, alias+".", query)
	if titleYear != 0 {
		yearMatch, yearArgs := scopedNameMatch(d, alias+".", yearless)
		literal = "(" + literal + " OR (" + alias + ".year=? AND " + yearMatch + "))"
		values = append(append(values, titleYear), yearArgs...)
	}
	if alias == "t" && len(supplemental) != 0 {
		literal = "(" + literal + " OR " + alias + ".key IN (" + scopedSearchJSONKeys(d) + "))"
		values = append(values, ratingKeyJSON(supplemental))
	}
	predicate = alias + ".key=m.key AND " + predicate + " AND " + literal + " AND " + where
	args = append(args, values...)
	args = append(args, membershipArgs...)
	args = append(args, gateArgs...)
	from := "matches m CROSS JOIN catalog_titles AS " + alias + " NOT INDEXED WHERE " + predicate
	if d == store.Postgres {
		from = "matches m CROSS JOIN LATERAL (SELECT * FROM catalog_titles AS " + alias + " WHERE " + predicate + " OFFSET 0) AS " + alias
	}
	rank, rankArgs := scopedRank(d, alias, query, year)
	q := "WITH " + ctes + ", ranked AS (SELECT " + rank + " FROM " + from + " ORDER BY 3,4,5,2 DESC,1 LIMIT ?) " +
		"SELECT ranked.key, status.capped FROM (SELECT " + capped + " AS capped) status LEFT JOIN ranked ON TRUE ORDER BY ranked.exact_order,ranked.year_order,ranked.prefix_order,ranked.popularity DESC,ranked.key"
	values = append(candidateArgs, rankArgs...)
	values = append(values, args...)
	values = append(values, limit)
	rows, err := c.db.QueryContext(ctx, q, values...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var keys []core.RatingKey
	var overflow bool
	for rows.Next() {
		var key sql.NullInt64
		if err := rows.Scan(&key, &overflow); err != nil {
			return nil, false, err
		}
		if key.Valid {
			keys = append(keys, core.RatingKey(key.Int64))
		}
	}
	return keys, overflow, rows.Err()
}

const scopedRankColumns = "exact_order,year_order,prefix_order,popularity DESC,key"

func scopedRank(d store.Dialect, alias, query string, year int) (string, []any) {
	title := "lower(" + alias + ".title)"
	original := "lower(" + alias + ".original_title)"
	if !store.IsASCII(query) {
		fold := "unicode_lower"
		if d == store.Postgres {
			fold = "ether_search_lower"
		}
		title = fold + "(" + alias + ".title)"
		original = fold + "(" + alias + ".original_title)"
	}
	needle := strings.ToLower(query)
	prefix := escapeLike(needle) + "%"
	return alias + `.key AS key, ` + alias + `.popularity AS popularity,
		 CASE WHEN (` + title + `=? OR ` + original + `=?) THEN 0 ELSE 1 END AS exact_order,
		 CASE WHEN ?>0 AND ` + alias + `.year=? THEN 0 ELSE 1 END AS year_order,
		 CASE WHEN (` + title + ` LIKE ? ESCAPE '\' OR ` + original + ` LIKE ? ESCAPE '\') THEN 1 ELSE 2 END AS prefix_order`,
		[]any{needle, needle, year, year, prefix, prefix}
}

func scopedSearchJSONKeys(d store.Dialect) string {
	if d == store.Postgres {
		return "SELECT CAST(value AS BIGINT) AS key FROM json_array_elements_text(CAST(? AS JSON))"
	}
	return "SELECT value AS key FROM json_each(?)"
}

// The caller already has a candidate row, so each alternative name lookup
// seeks the leading key of catalog_alt_titles(key,title).
func scopedNameMatch(d store.Dialect, alias, query string) (string, []any) {
	if d == store.Postgres {
		if store.IsASCII(query) {
			return postgresTitleMatchRow(alias, query, false)
		}
		needle := strings.ToLower(query)
		return "(strpos(ether_search_lower(" + alias + "title),?)>0 OR strpos(ether_search_lower(" + alias + "original_title),?)>0 OR EXISTS (" +
			"SELECT 1 FROM catalog_alt_titles a WHERE a.key=" + alias + "key AND strpos(ether_search_lower(a.title),?)>0))", []any{needle, needle, needle}
	}
	if !store.IsASCII(query) {
		needle := strings.ToLower(query)
		return "(instr(unicode_lower(" + alias + "title),?)>0 OR instr(unicode_lower(" + alias + "original_title),?)>0 OR EXISTS (" +
			"SELECT 1 FROM catalog_alt_titles a WHERE a.key=" + alias + "key AND instr(unicode_lower(a.title),?)>0))", []any{needle, needle, needle}
	}
	like := "%" + escapeLike(query) + "%"
	return "(" + alias + "title LIKE ? ESCAPE '\\' OR " + alias + "original_title LIKE ? ESCAPE '\\' OR EXISTS (" +
		"SELECT 1 FROM catalog_alt_titles a WHERE a.key=" + alias + "key AND a.title LIKE ? ESCAPE '\\'))", []any{like, like, like}
}

func searchPrefixUpperBound(needle string) string {
	runes := []rune(needle)
	for i := len(runes) - 1; i >= 0; i-- {
		next := runes[i] + 1
		if next == 0xD800 {
			next = 0xE000
		}
		if next <= unicode.MaxRune {
			runes[i] = next
			return string(runes[:i+1])
		}
	}
	return ""
}

func hasSearchTrigram(query string) bool {
	run := 0
	for _, r := range query {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			run++
			if run == 3 {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}
