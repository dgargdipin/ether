package pluginitems

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

// SearchQuery scopes a full-text search to a single library (spec §2.3, §3.4).
type SearchQuery struct {
	// NoTotal skips exact full-text COUNT(*) scans when total is not needed.
	NoTotal bool
	// CheapTotal, paired with NoTotal, still populates TotalExact when the
	// result fits on one page or the current window proves its end.
	CheapTotal   bool
	Policy       *libraryfilter.Filter
	TabPolicy    *libraryfilter.Filter
	ViewerID     int64
	Hidden       bool
	LibraryID    core.LibraryID
	CollectionID int64
	MemberRefs   []core.ItemRef // nil reads the library; a non-nil slice supplies the complete scope
	ScopePolicy  *libraryfilter.Filter
	Query        string
	Level        string
	Levels       []string
	PersonID     int64
	Facets       map[string][]string
	// AllFacets requires every listed value per field; ExcludeFacets
	// drops items having any listed value; AnyGroups adds one OR-group
	// per entry (single field or cross-field {any: [...]}); Empty tests
	// field presence/absence; ExcludeQuery drops items matching the text
	// query (see BrowseQuery, #767, #807).
	AllFacets               map[string][]string
	ExcludeFacets           map[string][]string
	AnyGroups               []core.KindBrowseFacetGroup
	Empty                   map[string]bool
	ExcludeQuery            string
	Limit                   int
	Cursor                  string
	Offset                  int
	Sort                    string
	Desc                    bool
	MaxContentRating        string
	Watched                 *bool
	ExcludeKeys             []core.RatingKey
	ProjectedVisibility     string
	ProjectedVisibilityArgs []any
	TitleFilter             *core.Filter
}

func (s *Service) appendSearchProjection(ctx context.Context, q SearchQuery, where *strings.Builder, args *[]any) error {
	if q.MaxContentRating != "" {
		where.WriteString(" AND i.rating_level>0 AND i.rating_level<=?")
		*args = append(*args, int(contentrating.EnforceLevelOf(q.MaxContentRating)))
	}
	if q.TitleFilter != nil {
		rec, err := s.GetKindByLibrary(ctx, q.LibraryID)
		if err != nil {
			return err
		}
		predicate, bind := pluginTitleRequestPredicate(store.DialectOf(s.db), BrowseQuery{TitleFilter: q.TitleFilter}, rec.Decl, s.titleGenresIndexed(ctx))
		if predicate != "" {
			where.WriteString(" AND (" + predicate + ")")
			*args = append(*args, bind...)
		}
	}
	if q.ProjectedVisibility != "" {
		where.WriteString(" AND (" + q.ProjectedVisibility + ")")
		*args = append(*args, q.ProjectedVisibilityArgs...)
	}
	return nil
}

// Search executes a library-scoped full-text search over plugin items
// (SQLite FTS5 or PostgreSQL tsvector, spec §2.3, §3.4, §10).
func (s *Service) Search(ctx context.Context, q SearchQuery) (BrowsePage, error) {
	if q.LibraryID <= 0 || (q.MemberRefs != nil && len(q.MemberRefs) == 0) {
		return BrowsePage{}, nil
	}
	ctx, done, err := s.beginCatalogueRead(ctx)
	if err != nil {
		return BrowsePage{}, err
	}
	defer done()
	if len(q.Empty) > 0 {
		rec, err := s.GetKindByLibrary(ctx, q.LibraryID)
		if err != nil {
			return BrowsePage{}, err
		}
		if _, err := validateBrowseEmptyFields(rec.Decl, q.Empty); err != nil {
			return BrowsePage{}, err
		}
	}
	tokens := tokenizeSearchQuery(q.Query)
	if len(tokens) == 0 {
		return BrowsePage{}, nil
	}
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultBrowseLimit
	}
	if limit > MaxBrowseLimit {
		limit = MaxBrowseLimit
	}
	if q.CollectionID > 0 {
		return s.searchCollection(ctx, q, tokens, limit)
	}
	if store.DialectOf(s.db) == store.Postgres {
		return s.searchPostgres(ctx, q, tokens, limit)
	}
	return s.searchSQLite(ctx, q, tokens, limit)
}

// searchOrder keeps both FTS backends on the same explicit sort and paging
// rules. Empty and server sorts retain each backend's relevance ordering.
type searchOrder struct {
	column     string
	desc       bool
	sql        string
	args       []any
	prefix     string
	prefixArgs []any
}

func (s *Service) resolveSearchOrder(ctx context.Context, q SearchQuery, viewerID int64) (searchOrder, error) {
	name := strings.ToLower(strings.TrimSpace(q.Sort))
	if (name == "" || name == "server" || name == "relevance") && !q.Desc {
		return searchOrder{column: "relevance"}, nil
	}
	col, kind, desc, _ := parseBrowseSort(BrowseQuery{Sort: q.Sort, Desc: q.Desc})
	order := searchOrder{column: col, desc: desc}
	dir := "ASC"
	if desc {
		dir = "DESC"
	}
	switch kind {
	case "field":
		field, err := s.resolveIndexedBrowseSort(ctx, q.LibraryID, col)
		if err != nil {
			return searchOrder{}, err
		}
		order.sql = "(SELECT sf." + field.column + " FROM plugin_item_fields sf" +
			" WHERE sf.item_ref=i.item_ref AND sf.field=? AND sf.v_text='' LIMIT 1) " + dir +
			" NULLS LAST, i.item_ref " + dir
		order.args = []any{field.key}
	case "last_viewed":
		order.sql = browseOrderBy("sort_title", false)
		if viewerID > 0 {
			order.prefix = rolledBrowseHistoryCTE("")
			order.prefixArgs = []any{viewerID, int64(q.LibraryID)}
			order.sql = "(SELECT last_viewed_at FROM rolled WHERE item_ref=i.item_ref) " + dir + " NULLS LAST, " + order.sql
		}
	default:
		order.sql = browseOrderBy(col, desc)
	}
	return order, nil
}

func (s *Service) pageSearch(ctx context.Context, q SearchQuery, limit int, order searchOrder,
	from, where string, args []any, matchArg int, titleMatch, otherMatch string,
	relevanceSQL string, relevanceArgs []any) (BrowsePage, error) {
	offset := max(0, q.Offset)
	if strings.TrimSpace(q.Cursor) != "" {
		cursor, err := decodeBrowseCursor(q.Cursor)
		if err != nil || cursor.Sort != "search:"+order.column || cursor.Desc != order.desc ||
			cursor.ItemRef != q.Query || cursor.StrVal != strconv.FormatInt(int64(q.LibraryID), 10) ||
			cursor.IntVal <= 0 || cursor.IntVal > int64(math.MaxInt-offset-limit) {
			return BrowsePage{}, errInvalidPageCursor
		}
		offset += int(cursor.IntVal)
	}
	orderSQL, orderArgs := order.sql, order.args
	if orderSQL == "" {
		orderSQL, orderArgs = relevanceSQL, relevanceArgs
	}
	countSQL := "SELECT COUNT(*) FROM " + from + " WHERE " + where
	pageSQL := order.prefix + "SELECT " + prefixedItemCols("i.") + " FROM " + from +
		" WHERE " + where + " ORDER BY " + orderSQL + " LIMIT ? OFFSET ?"
	read := func(match string, n, skip int) ([]core.KindItem, error) {
		pageArgs := append(slices.Clone(order.prefixArgs), args...)
		if match != "" {
			pageArgs[len(order.prefixArgs)+matchArg] = match
		}
		pageArgs = append(pageArgs, orderArgs...)
		return s.queryItems(ctx, pageSQL, append(pageArgs, n, skip), false)
	}

	var items []core.KindItem
	var err error
	if order.sql == "" && titleMatch != "" {
		// Keep the original title-only relevance pass ahead of other hits.
		// The fallback match excludes it at the index, so offsets count
		// each matching item once even when a page crosses that boundary.
		items, err = read(titleMatch, limit+1, offset)
		if err != nil {
			return BrowsePage{}, err
		}
		if len(items) <= limit {
			otherOffset := 0
			if offset > 0 && len(items) == 0 {
				titleArgs := slices.Clone(args)
				titleArgs[matchArg] = titleMatch
				var titleCount int
				if err := s.catalogueReader(ctx).QueryRowContext(ctx, "SELECT COUNT(*) FROM (SELECT 1 FROM "+from+" WHERE "+where+" LIMIT ?) hits",
					append(titleArgs, offset)...).Scan(&titleCount); err != nil {
					return BrowsePage{}, err
				}
				otherOffset = offset - titleCount
			}
			tail, err := read(otherMatch, limit+1-len(items), otherOffset)
			if err != nil {
				return BrowsePage{}, err
			}
			items = append(items, tail...)
		}
	} else {
		items, err = read("", limit+1, offset)
		if err != nil {
			return BrowsePage{}, err
		}
	}

	hasMore := len(items) > limit
	page := BrowsePage{Items: items}
	if hasMore {
		page.Items = items[:limit]
		if offset <= math.MaxInt-limit {
			page.NextCursor = encodeBrowseCursor(browseCursor{Sort: "search:" + order.column, Desc: order.desc,
				ItemRef: q.Query, StrVal: strconv.FormatInt(int64(q.LibraryID), 10), IntVal: int64(offset + limit)})
		}
	}
	if err := s.hydrateArtSlice(ctx, page.Items); err != nil {
		return BrowsePage{}, err
	}
	page.Total, page.TotalExact, err = s.resolveSearchTotal(ctx, q, countSQL, args, hasMore, len(page.Items), offset)
	return page, err
}

// searchTokenPrefix reports whether token i of n is matched as a prefix.
// The last word is the one being typed; a short prefix ("s", "th") or a
// short earlier word ("the") expanded to every word it begins makes the
// full-text match read most of a library, so those match whole words only.
func searchTokenPrefix(tok string, i, n int) bool {
	runes := len([]rune(tok))
	if i == n-1 {
		return runes >= 3
	}
	return runes >= 4
}

func tokenizeSearchQuery(raw string) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for _, r := range strings.ToLower(norm.NFC.String(raw)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	if len(tokens) > 16 {
		tokens = tokens[:16]
	}
	return tokens
}

func escapeLike(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		switch r {
		case '\\', '%', '_':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func searchTitleTierArgs(rawQuery string) (exactTitle, exactSort, prefixTitle, prefixSort string) {
	rawQuery = norm.NFC.String(rawQuery)
	exactTitle = strings.ToLower(strings.TrimSpace(rawQuery))
	exactSort = SortTitle(rawQuery)
	if exactSort == "" {
		exactSort = exactTitle
	}
	prefixTitle = escapeLike(exactTitle) + "%"
	prefixSort = escapeLike(exactSort) + "%"
	return exactTitle, exactSort, prefixTitle, prefixSort
}

func (s *Service) resolveSearchTotal(
	ctx context.Context,
	q SearchQuery,
	countSQL string,
	args []any,
	hasMore bool,
	itemCount int,
	offset int,
) (int, bool, error) {
	if (!q.NoTotal || q.CheapTotal) && !hasMore && (offset == 0 || itemCount > 0) {
		return offset + itemCount, true, nil
	}
	if q.NoTotal {
		return itemCount, false, nil
	}

	var total int
	if err := s.catalogueReader(ctx).QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return 0, false, err
	}
	return total, true, nil
}

// memberRefSource transfers the indexed collection member list from its owner
// without making the plugin item store depend on the collection schema.
func memberRefSource(isPG bool, refs []core.ItemRef) (string, string) {
	data, _ := json.Marshal(refs)
	if isPG {
		return "SELECT DISTINCT value AS item_ref FROM jsonb_array_elements_text(CAST(? AS jsonb))", string(data)
	}
	return "SELECT DISTINCT value AS item_ref FROM json_each(?)", string(data)
}
