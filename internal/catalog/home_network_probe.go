package catalog

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/networkindex"
	"github.com/braedonsaunders/ether/internal/store"
)

// Saved selectors use their sparse projection. An ad hoc selector reads
// the existing keyword association and the independent network indexes.
func (p networkReadPlan) keywordCandidates(alias, name string, seek libraryfilter.NetworkFacetSeek) (string, []any) {
	unicode := false
	if p.dialect == store.SQLite {
		var ascii, nonASCII []string
		for _, term := range seek.Keywords {
			if store.IsASCII(term) {
				ascii = append(ascii, term)
			} else {
				nonASCII = append(nonASCII, term)
			}
		}
		unicode = len(nonASCII) > 0
		if unicode && len(ascii) > 0 {
			left, right := seek, seek
			left.Keywords, right.Keywords = ascii, nonASCII
			a, aArgs := p.keywordCandidates(alias, name, left)
			b, bArgs := p.keywordCandidates(alias, name, right)
			return "SELECT key FROM (" + a + ") a UNION ALL SELECT key FROM (" + b + ") b", append(aArgs, bArgs...)
		}
	}
	dims, dimsArgs := p.dims("b", alias, name)
	if p.browsable {
		dims += " AND b.eligible=1"
	}
	var values []string
	var args []any
	seen := make(map[string]bool, len(seek.Keywords))
	for _, word := range seek.Keywords {
		if !seen[word] {
			seen[word] = true
			values = append(values, "(CAST(? AS TEXT))")
			args = append(args, word)
		}
	}
	const scope = "w.keyword,b.scope,b.studio,b.eligible,b.rating_rank"
	rawTable, rawMatch := p.rawKeywordLookup(unicode, "w.keyword")
	query := "WITH words(keyword) AS (VALUES " + strings.Join(values, ",") + ")," +
		" unwatched AS MATERIALIZED (SELECT w.keyword FROM words w WHERE NOT EXISTS" +
		" (SELECT 1 FROM network_index_keywords k WHERE k.keyword=w.keyword))," +
		" raw_words AS MATERIALIZED (SELECT w.keyword FROM unwatched w WHERE EXISTS" +
		" (SELECT 1 FROM " + rawTable + " WHERE " + rawMatch + " LIMIT 1 OFFSET 0))," +
		" raw_buckets AS MATERIALIZED (SELECT " + scope + " FROM raw_words w CROSS JOIN " + networkindex.CountTotals + " b" +
		" WHERE " + dims + " AND b.titles>0)," +
		" saved_buckets AS MATERIALIZED (SELECT " + scope + " FROM words w CROSS JOIN network_index_keyword_counts b" +
		" WHERE b.keyword=w.keyword AND " + dims + " AND b.titles>0"
	args = append(append(args, dimsArgs...), dimsArgs...)
	if seek.GenreWhere != "" {
		query += " AND EXISTS (SELECT 1 FROM " + networkindex.KeywordGenreTotals + " g" +
			" WHERE g.keyword=w.keyword AND g.scope=b.scope AND g.studio=b.studio AND g.eligible=b.eligible" +
			" AND g.rating_rank=b.rating_rank AND (" + strings.ReplaceAll(seek.GenreWhere, "f.genre", "g.genre") +
			") AND g.titles>0 LIMIT 1 OFFSET 0)"
		args = append(args, seek.GenreArgs...)
	}
	query += ")"
	raw, rawArgs := p.keywordFacetIntersection(seek, "raw_buckets", true, unicode)
	var saved string
	var savedArgs []any
	if seek.Genre || seek.Year || seek.FactField != "" {
		saved, savedArgs = p.keywordFacetIntersection(seek, "saved_buckets", false, false)
	} else {
		index := ""
		if seek.Score != "" {
			index = "network_index_keyword_score"
		}
		saved, savedArgs = p.keywordBucketLinks("saved_buckets", "network_index_keyword_members", index, seek)
	}
	return query + " " + saved + " UNION ALL " + raw, append(append(args, savedArgs...), rawArgs...)
}

const networkRuleFactNumericIndex = "sqlite_autoindex_network_index_rule_facts_1"

type networkIntersectionSide struct {
	name, from, match, point string
	sample                   string
	args, pointArgs          []any
}

// Sample each indexed side separately. Sampling a filtered intersection
// could itself walk a dense set to find out that it has no matches.
func (p networkReadPlan) keywordFacetIntersection(seek libraryfilter.NetworkFacetSeek, buckets string, raw, unicode bool) (string, []any) {
	const sample = "32"
	const members = "network_index_members m"
	const keywordTable = "network_index_keyword_members"
	const keywordPoint = "EXISTS (SELECT 1 FROM " + keywordTable + " k" +
		" WHERE k.keyword=b.keyword AND k.scope=b.scope AND k.studio=b.studio AND k.eligible=b.eligible" +
		" AND k.rating_rank=b.rating_rank AND k.released_ts=m.released_ts AND k.key=m.key LIMIT 1 OFFSET 0)"
	memberMatch := networkBucketMatch
	var releaseArgs []any
	if p.browsable && !p.ignoreRelease {
		memberMatch += " AND m.released_ts<=?"
		releaseArgs = []any{p.now}
	}

	var sides []networkIntersectionSide
	var ctes []string
	var args []any
	if seek.FactField != "" {
		const facts = "network_index_rule_facts v"
		index := networkRuleFactNumericIndex
		if seek.FactText {
			index = "network_index_rule_facts_text"
		}
		factMatch := "v.field=? AND " + strings.ReplaceAll(networkBucketMatch, "m.", "v.") +
			" AND (" + strings.ReplaceAll(seek.FactWhere, "m.", "v.") + ")"
		factArgs := append([]any{seek.FactField}, seek.FactArgs...)
		sides = append(sides, networkIntersectionSide{
			name: "fact", from: facts + p.indexedBy(index) + " CROSS JOIN " + members,
			match: "b.fact_saved AND " + factMatch + " AND m.key=v.key AND " + memberMatch,
			args:  append(slices.Clone(factArgs), releaseArgs...),
			point: "(NOT b.fact_saved OR EXISTS (SELECT 1 FROM " + facts +
				" WHERE v.key=m.key AND " + factMatch + " LIMIT 1 OFFSET 0))",
			pointArgs: factArgs,
		})
		ctes = append(ctes, "fact_buckets AS MATERIALIZED (SELECT b.*, EXISTS"+
			" (SELECT 1 FROM network_index_rule_fields WHERE field=?) AS fact_saved FROM "+buckets+" b)")
		args = append(args, seek.FactField)
		buckets = "fact_buckets"
	}
	if seek.Score != "" {
		score := strings.ReplaceAll(seek.Score, "r.rating", "m.score")
		pointScore := strings.ReplaceAll(score, "m.", "s.")
		sides = append(sides, networkIntersectionSide{
			name: "score", from: members + p.indexedBy("network_index_score"),
			match: memberMatch + " AND (" + score + ")",
			args:  append(slices.Clone(releaseArgs), seek.ScoreArgs...),
			point: "EXISTS (SELECT 1 FROM network_index_members s WHERE s.key=m.key AND " +
				strings.ReplaceAll(networkBucketMatch, "m.", "s.") + " AND (" + pointScore + ") LIMIT 1 OFFSET 0)",
			pointArgs: seek.ScoreArgs,
		})
	}
	if seek.Genre || seek.Year {
		const facets = "network_index_facets f"
		facetMatch := "f.scope=b.scope AND f.studio=b.studio AND f.rating_rank=b.rating_rank AND (" + seek.Where + ")"
		if !seek.Genre {
			facetMatch += " AND f.genre=''"
		}
		index := "network_index_facets_rating"
		if seek.Year {
			index = "network_index_facets_year"
		}
		sides = append(sides, networkIntersectionSide{
			name: "facet", from: facets + p.indexedBy(index) + " CROSS JOIN " + members,
			match:     facetMatch + " AND m.key=f.key AND " + memberMatch,
			args:      append(slices.Clone(seek.Args), releaseArgs...),
			point:     "EXISTS (SELECT 1 FROM " + facets + " WHERE f.key=m.key AND " + facetMatch + " LIMIT 1 OFFSET 0)",
			pointArgs: seek.Args,
		})
	}
	if raw {
		if !seek.Genre && !seek.Year && seek.Score == "" {
			// The network side is also needed when the only other selector
			// is a fact that has not been saved.
			sides = append(sides, networkIntersectionSide{
				name: "network", from: members + p.indexedBy("network_index_release"),
				match: memberMatch, args: releaseArgs, point: "TRUE",
			})
		}
		rawTable, rawMatch := p.rawKeywordLookup(unicode, "b.keyword")
		sides = append(sides, networkIntersectionSide{
			name: "keyword", from: rawTable + " CROSS JOIN " + members,
			match: rawMatch + " AND m.key=k.key AND " + memberMatch, args: releaseArgs,
			sample: "SELECT 1 FROM " + rawTable + " WHERE " + rawMatch,
			point:  "EXISTS (SELECT 1 FROM " + rawTable + " WHERE k.key=m.key AND " + rawMatch + " LIMIT 1 OFFSET 0)",
		})
	} else {
		sides = append(sides, networkIntersectionSide{
			name: "keyword", from: keywordTable + " m", match: memberMatch + " AND m.keyword=b.keyword",
			args: releaseArgs, point: keywordPoint,
		})
	}

	var sizes []string
	for _, side := range sides {
		probe := side.sample
		if probe == "" {
			probe = "SELECT 1 FROM " + side.from + " WHERE " + side.match
			args = append(args, side.args...)
		}
		size := "(SELECT COUNT(*) FROM (" + probe + " LIMIT " + sample + ") sample)"
		if side.name == "fact" {
			// An unsaved fact has no projection. Let the remaining indexes
			// drive and leave this condition for the full browse predicate.
			size = "CASE WHEN b.fact_saved THEN " + size + " ELSE " + sample + "+1 END"
		}
		sizes = append(sizes, size+" AS "+side.name+"_size")
	}
	ctes = append(ctes, "sizes AS MATERIALIZED (SELECT b.*,"+strings.Join(sizes, ",")+" FROM "+buckets+" b)")

	var paths []string
	for i, side := range sides {
		size := side.name + "_size"
		guards := []string{size + ">0"}
		match := side.match
		args = append(args, side.args...)
		for j, other := range sides {
			if i == j {
				continue
			}
			op := "<="
			if j < i {
				op = "<"
			}
			guards = append(guards, size+op+other.name+"_size")
			match += " AND " + other.point
			args = append(args, other.pointArgs...)
		}
		driver := "by_" + side.name
		ctes = append(ctes, driver+" AS MATERIALIZED (SELECT * FROM sizes WHERE "+strings.Join(guards, " AND ")+")")
		if p.dialect == store.Postgres {
			paths = append(paths, "SELECT hit.key FROM "+driver+" b CROSS JOIN LATERAL (SELECT m.key FROM "+
				side.from+" WHERE "+match+" OFFSET 0) hit")
		} else {
			paths = append(paths, "SELECT m.key FROM "+driver+" b CROSS JOIN "+side.from+" WHERE "+match)
		}
	}
	return "SELECT q.key FROM (WITH " + strings.Join(ctes, ",") + " " + strings.Join(paths, " UNION ALL ") + ") q", args
}

func (p networkReadPlan) rawKeywordLookup(unicode bool, term string) (string, string) {
	const table = "catalog_keywords k"
	if unicode {
		return table, "((k.keyword_fold IS NOT NULL AND k.keyword_fold=" + term + ") OR " +
			"(k.keyword_fold IS NULL AND k.keyword GLOB '" + store.SQLiteNonASCIIGlob + "' AND unicode_lower(k.keyword)=" + term + "))"
	}
	if p.dialect == store.SQLite {
		// Strip TEXT affinity from the term so SQLite can seek the LOWER index.
		term = "+" + term
	}
	return table + p.indexedBy("catalog_keywords_console_lower"), "LOWER(k.keyword)=" + term
}

func (p networkReadPlan) keywordBucketLinks(buckets, table, index string, seek libraryfilter.NetworkFacetSeek) (string, []any) {
	match := networkBucketMatch + " AND m.keyword=b.keyword"
	var args []any
	if p.browsable && !p.ignoreRelease {
		match += " AND m.released_ts<=?"
		args = append(args, p.now)
	}
	if seek.Score != "" {
		match += " AND (" + strings.ReplaceAll(seek.Score, "r.rating", "m.score") + ")"
		args = append(args, seek.ScoreArgs...)
	}
	if p.dialect == store.Postgres {
		order := ""
		if seek.Score != "" {
			order = " ORDER BY m.score,m.released_ts,m.key"
		}
		return "SELECT m.key FROM " + buckets + " b CROSS JOIN LATERAL (SELECT m.key FROM " + table +
			" m WHERE " + match + order + " OFFSET 0) m", args
	}
	return "SELECT m.key FROM " + buckets + " b CROSS JOIN " + table + " m" + p.indexedBy(index) + " WHERE " + match, args
}

func (p networkReadPlan) scoreCandidates(alias, name string, seek libraryfilter.NetworkFacetSeek) (string, []any) {
	return p.valueCandidates(alias, name, "network_index_members", "network_index_score",
		strings.ReplaceAll(seek.Score, "r.rating", "m.score"), seek.ScoreArgs)
}

func (p networkReadPlan) factCandidates(alias, name string, seek libraryfilter.NetworkFacetSeek) (string, []any) {
	index := ""
	if seek.FactText {
		index = "network_index_rule_facts_text"
	}
	return p.valueCandidates(alias, name, "network_index_rule_facts", index, "m.field=? AND ("+seek.FactWhere+")",
		append([]any{seek.FactField}, seek.FactArgs...))
}

func (p networkReadPlan) valueCandidates(alias, name, table, index, where string, values []any) (string, []any) {
	dims, args := p.dims("b", alias, name)
	if p.browsable {
		dims += " AND b.eligible=1"
	}
	dims += " AND b.titles>0"
	match := networkBucketMatch + " AND (" + where + ")"
	if p.dialect == store.Postgres {
		return "SELECT m.key FROM " + networkindex.CountTotals + " b CROSS JOIN LATERAL (SELECT m.key FROM " + table + " m WHERE " +
			match + " OFFSET 0) m WHERE " + dims, append(append([]any{}, values...), args...)
	}
	return "SELECT m.key FROM " + networkindex.CountTotals + " b CROSS JOIN " + table + " m" + p.indexedBy(index) +
		" WHERE " + dims + " AND " + match, append(args, values...)
}
