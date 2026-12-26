package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

var scopedTitleNames = [...]string{"title", "original_title"}

func init() {
	// Released indexes, retired since (title_indexes.go): the plain name
	// indexes answer a prefix of any length in milliseconds.
	var ddl strings.Builder
	for _, name := range scopedTitleNames {
		for length := 0; length <= 3; length++ {
			fmt.Fprintf(&ddl, "CREATE INDEX IF NOT EXISTS %s ON catalog_titles(type, %s, popularity DESC, key) WHERE adult=0 AND type<>'';\n",
				scopedNameRankIndex(name, length), scopedNameRankExpr("", name, length))
		}
	}
	store.Register("catalog_scoped_search", 1, ddl.String())
	store.RegisterAfter("catalog_scoped_search", "catalog")
}

func scopedNameRankIndex(name string, length int) string {
	return fmt.Sprintf("catalog_scoped_%s_rank_%d", name, length)
}

func scopedNameRankExpr(alias, name string, length int) string {
	fold := "lower(" + alias + name + ")"
	if length == 0 {
		return fold
	}
	return fmt.Sprintf("substr(%s,1,%d)", fold, length)
}

type scopedCatalogueArm struct {
	from, where string
	args        []any
	distinct    bool
}

// queryScopedCatalogue takes the scoped top N of each stream before merging.
// Keeping N distinct keys per stream suffices for the top N of their union.
func (c *Catalog) queryScopedCatalogue(ctx context.Context, kind core.MediaType, alias, query, yearless string, titleYear, year, limit int, eligible string, eligibleArgs []any, supplemental []core.RatingKey) ([]core.RatingKey, error) {
	d := store.DialectOf(c.db)
	rank, rankArgs := scopedRank(d, alias, query, year)
	table := "catalog_titles AS " + alias

	var leading []core.RatingKey
	if store.IsASCII(query) && !strings.ContainsRune(query, 0) {
		var err error
		leading, err = c.queryScopedLeading(ctx, alias, query, year, limit, eligible, eligibleArgs)
		if err != nil || (year == 0 && len(leading) == limit) {
			return leading, err
		}
	}

	arms := c.scopedSubstringArms(kind, alias, query)
	if titleYear != 0 {
		for _, arm := range c.scopedSubstringArms(kind, alias, yearless) {
			arm.where = "(" + arm.where + ") AND " + alias + ".year=?"
			arm.args = append(arm.args, titleYear)
			arms = append(arms, arm)
		}
	}
	if len(supplemental) != 0 {
		from := "(" + scopedSearchJSONKeys(d) + ") k CROSS JOIN " + table
		if d == store.Postgres {
			from = "(" + scopedSearchJSONKeys(d) + ") k CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=k.key OFFSET 0) " + alias
		}
		arm := scopedCatalogueArm{from: from, where: alias + ".key=k.key", args: []any{ratingKeyJSON(supplemental)}, distinct: true}
		if alias == "child" {
			literal, args := scopedNameMatch(d, alias+".", query)
			arm.where += " AND " + literal
			arm.args = append(arm.args, args...)
		}
		arms = append(arms, arm)
	}
	if len(leading) != 0 {
		prefix := escapeLike(strings.ToLower(query)) + "%"
		prefixMatch := "(lower(" + alias + ".title) LIKE ? ESCAPE '\\' OR lower(" + alias + ".original_title) LIKE ? ESCAPE '\\')"
		arms = append(arms, scopedCatalogueArm{
			from: "(" + scopedSearchJSONKeys(d) + ") k CROSS JOIN " + table, where: alias + ".key=k.key AND " + prefixMatch,
			args: []any{ratingKeyJSON(leading), prefix, prefix},
		})
	}

	var streams []string
	var args []any
	for _, arm := range arms {
		selectSQL := "SELECT "
		if arm.distinct {
			selectSQL += "DISTINCT "
		}
		streams = append(streams, "SELECT * FROM ("+selectSQL+rank+" FROM "+arm.from+
			" WHERE ("+arm.where+") AND "+eligible+" ORDER BY 3,4,5,2 DESC,1 LIMIT ?) AS candidates")
		args = append(args, rankArgs...)
		args = append(args, arm.args...)
		args = append(args, eligibleArgs...)
		args = append(args, limit)
	}
	return c.readScopedCatalogueKeys(ctx, streams, args, limit)
}

// scopedNameIndexes serve a lowered title and original title within one type.
var scopedNameIndexes = [len(scopedTitleNames)]string{"catalog_titles_type_lower_title", "catalog_titles_type_lower_original"}

// Exact and prefix streams seek one range of the lowered name and keep its
// most popular titles. Membership and year predicates run before the limit.
func (c *Catalog) queryScopedLeading(ctx context.Context, alias, query string, year, limit int, eligible string, eligibleArgs []any) ([]core.RatingKey, error) {
	needle := strings.ToLower(query)
	needles := scopedCaseVariants(needle)
	wholeWord := utf8.RuneCountInString(needle) >= 3 && isSearchFiller(needle)
	var streams []string
	var args []any
	for i, name := range scopedTitleNames {
		fold := scopedNameRankExpr(alias+".", name, 0)
		from := "catalog_titles AS " + alias + c.indexedBy(scopedNameIndexes[i])
		for exactOrder := 0; exactOrder <= 1; exactOrder++ {
			match := ""
			var matchArgs []any
			if exactOrder == 1 {
				if wholeWord {
					next := fmt.Sprintf("substr(%s,%d,1)", fold, utf8.RuneCountInString(needle)+1)
					match += " AND (" + next + "='' OR " + store.Contains(store.DialectOf(c.db), "?", next) + ")"
					matchArgs = append(matchArgs, " \t\r\n\u00a0\u202f-–—:;,.!?/\\()[]{}'\"‘’“”")
				}
				for _, col := range scopedTitleNames {
					match += " AND " + scopedNameRankExpr(alias+".", col, 0) + " NOT IN (" + placeholders(len(needles)) + ")"
					for _, value := range needles {
						matchArgs = append(matchArgs, value)
					}
				}
			}
			firstYearOrder := 1
			if year > 0 {
				firstYearOrder = 0
			}
			for yearOrder := firstYearOrder; yearOrder <= 1; yearOrder++ {
				yearMatch := ""
				if year > 0 {
					yearMatch = " AND " + alias + ".year<>?"
					if yearOrder == 0 {
						yearMatch = " AND " + alias + ".year=?"
					}
				}
				for _, value := range needles {
					seek, seekArgs := fold+"=?", []any{value}
					if exactOrder == 1 {
						seek, seekArgs = scopedNamePrefix(store.DialectOf(c.db), fold, value)
					}
					streams = append(streams, fmt.Sprintf(
						"SELECT * FROM (SELECT %[1]s.key AS key,%[1]s.popularity AS popularity,%[2]d AS exact_order,%[3]d AS year_order,1 AS prefix_order FROM %[4]s WHERE %[5]s%[6]s%[7]s AND %[8]s ORDER BY %[1]s.popularity DESC,%[1]s.key LIMIT ?) AS candidates",
						alias, exactOrder, yearOrder, from, seek, match, yearMatch, eligible))
					args = append(append(args, seekArgs...), matchArgs...)
					if year > 0 {
						args = append(args, year)
					}
					args = append(args, eligibleArgs...)
					args = append(args, limit)
				}
			}
		}
	}
	return c.readScopedCatalogueKeys(ctx, streams, args, limit)
}

// scopedNamePrefix matches the lowered names that start with needle. The range
// is over bytes: SQLite compares names so, and PostgreSQL has an index in that
// order (titlePrefixIndexes). In the database's own order a prefix is no range:
// Czech sorts "ch" after "h", outside everything that starts with "c".
func scopedNamePrefix(d store.Dialect, fold, needle string) (string, []any) {
	ordered := fold
	if d == store.Postgres {
		ordered += ` COLLATE "C"`
	}
	where, args := ordered+">=?", []any{needle}
	if upper := searchPrefixUpperBound(needle); upper != "" {
		where += " AND " + ordered + "<?"
		args = append(args, upper)
	}
	return where + " AND " + fold + ` LIKE ? ESCAPE '\'`, append(args, escapeLike(needle)+"%")
}

func (c *Catalog) readScopedCatalogueKeys(ctx context.Context, streams []string, args []any, limit int) ([]core.RatingKey, error) {
	query := "SELECT ranked.key FROM (" + strings.Join(streams, " UNION ") + ") AS ranked ORDER BY " + scopedRankColumns + " LIMIT ?"
	rows, err := c.db.QueryContext(ctx, query, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

func (c *Catalog) scopedSearchHasTrigrams(query string) bool {
	if store.DialectOf(c.db) == store.SQLite {
		return !strings.ContainsRune(query, 0) &&
			(sqliteTrigramMatch(query) || !store.IsASCII(query) && utf8.RuneCountInString(query) >= 3)
	}
	return hasSearchTrigram(query) ||
		(c.pgSearchReady.Load() && !store.IsASCII(query) && postgresTitleHasTrigrams(query, true))
}

func (c *Catalog) scopedSubstringArms(kind core.MediaType, alias, query string) []scopedCatalogueArm {
	d := store.DialectOf(c.db)
	table := "catalog_titles AS " + alias
	if d == store.SQLite && c.scopedSearchHasTrigrams(query) {
		needle := strings.ToLower(query)
		runes := []rune(needle)
		// detail=column supports single trigram terms. Verify the whole
		// substring before ranking so false positives cannot use the window.
		last := len(runes) - 3
		var grams []string
		for _, offset := range []int{0, last / 2, last} {
			gram := "\"" + strings.ReplaceAll(string(runes[offset:offset+3]), "\"", "\"\"") + "\""
			if !slices.Contains(grams, gram) {
				grams = append(grams, gram)
			}
		}
		trigrams := strings.Join(grams, " AND ")
		fold := "lower"
		if !store.IsASCII(query) {
			fold = "unicode_lower"
		}
		return []scopedCatalogueArm{
			{
				from:  "catalog_titles_fts f CROSS JOIN " + table + " NOT INDEXED",
				where: "catalog_titles_fts MATCH ? AND " + alias + ".key=f.rowid AND (instr(" + fold + "(" + alias + ".title),?)>0 OR instr(" + fold + "(" + alias + ".original_title),?)>0)",
				args:  []any{trigrams, needle, needle},
			},
			{
				from:     "catalog_alt_titles_fts f CROSS JOIN catalog_alt_titles a CROSS JOIN " + table + " NOT INDEXED",
				where:    "catalog_alt_titles_fts MATCH ? AND a.rowid=f.rowid AND " + alias + ".key=a.key AND instr(" + fold + "(a.title),?)>0",
				args:     []any{trigrams, needle},
				distinct: true,
			},
		}
	}
	folded := c.pgSearchReady.Load() && !store.IsASCII(query)
	if d == store.Postgres && c.scopedSearchHasTrigrams(query) {
		primary, alternate, primaryArgs, alternateArgs := postgresTitlePredicates(alias+".", query, folded)
		return []scopedCatalogueArm{
			{from: table, where: primary, args: primaryArgs},
			{from: "catalog_alt_titles a CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=a.key OFFSET 0) " + alias,
				where: alternate, args: alternateArgs, distinct: true},
		}
	}
	return c.scopedShortNameArms(kind, alias, query)
}

// Keep the existing short-query and punctuation fallback for terms without
// usable trigrams. These name ranges are ranked before taking their window.
func (c *Catalog) scopedShortNameArms(kind core.MediaType, alias, query string) []scopedCatalogueArm {
	needle := strings.ToLower(query)
	needles := []string{needle}
	if store.DialectOf(c.db) == store.SQLite && !store.IsASCII(query) && utf8.RuneCountInString(query) < 3 {
		needles = scopedCaseVariants(needle)
	}
	var arms []scopedCatalogueArm
	for _, needle := range needles {
		for i, col := range scopedTitleNames {
			seek, seekArgs := scopedNamePrefix(store.DialectOf(c.db), scopedNameRankExpr(alias+".", col, 0), needle)
			arms = append(arms, scopedCatalogueArm{from: "catalog_titles AS " + alias + c.indexedBy(scopedNameIndexes[i]),
				where: alias + ".type=? AND " + seek, args: append([]any{string(kind)}, seekArgs...)})
		}
	}
	return arms
}

// SQLite lower() only folds ASCII and PostgreSQL lower() depends on the
// database locale. Seek each case form of short Unicode names in its own bucket.
func scopedCaseVariants(needle string) []string {
	if store.IsASCII(needle) {
		return []string{needle}
	}
	needles := []string{""}
	for _, r := range needle {
		var next []string
		for _, prefix := range needles {
			next = append(next, prefix+string(r))
			for folded := unicode.SimpleFold(r); folded != r; folded = unicode.SimpleFold(folded) {
				if folded > unicode.MaxASCII {
					next = append(next, prefix+string(folded))
				}
			}
		}
		needles = next
	}
	return needles
}
