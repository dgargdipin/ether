package pluginitems

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
)

const titleNameJoiners = "-'’‘.‐‑"

var (
	pluginSearchMarks      = unicodeClass(unicode.Mn, false)
	pluginSearchSpaces     = "[" + unicodeClass(unicode.White_Space, true) + "]+"
	pluginSearchWordBreaks = "[^" + unicodeClass(unicode.L, true) + unicodeClass(unicode.N, true) + "]+"
	pluginNameWordBreaks   = "[^" + unicodeClass(unicode.L, true) + unicodeClass(unicode.Nd, true) + "]+"
)

func unicodeClass(table *unicode.RangeTable, ranges bool) string {
	var out strings.Builder
	add := func(lo, hi, stride uint32) {
		if ranges && stride == 1 && lo < hi {
			out.WriteRune(rune(lo))
			out.WriteByte('-')
			out.WriteRune(rune(hi))
			return
		}
		for cp := lo; cp <= hi; cp += stride {
			out.WriteRune(rune(cp))
		}
	}
	for _, span := range table.R16 {
		add(uint32(span.Lo), uint32(span.Hi), uint32(span.Stride))
	}
	for _, span := range table.R32 {
		add(span.Lo, span.Hi, span.Stride)
	}
	return out.String()
}

// postgresStoredSearchRanks uses PostgreSQL's normalization and explicit
// Unicode categories to match the shared Go folds under any database locale.
func postgresStoredSearchRanks(q SearchQuery, candidates string, candidateArgs []any, global bool) core.StoredPluginSearchRank {
	query := core.FoldSearchText(q.Query)
	terms := core.FoldSearchWords(q.Query)
	nameTerms := strings.FieldsFunc(strings.Map(func(r rune) rune {
		if strings.ContainsRune(titleNameJoiners, r) {
			return -1
		}
		return r
	}, query), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	if len(nameTerms) > 12 {
		nameTerms = nameTerms[:12]
	}
	join := strings.Join(nameTerms, "")
	var year int
	var yearless []string
	if n := len(nameTerms); n > 1 && len(nameTerms[n-1]) == 4 {
		y, err := strconv.Atoi(nameTerms[n-1])
		if err == nil && y >= 1900 && y <= 2099 {
			year, yearless = y, nameTerms[:n-1]
		}
	}
	wholeYearless := len(yearless) == 1 || len(yearless) > 0 && len(yearless[len(yearless)-1]) >= 3
	var withoutArticle string
	if len(nameTerms) > 1 {
		switch nameTerms[0] {
		case "the", "a", "an":
			withoutArticle = strings.Join(nameTerms[1:], "")
		}
	}
	whole := len(nameTerms) == 1 || len(nameTerms) > 0 && len(nameTerms[len(nameTerms)-1]) >= 3
	near := utf8.RuneCountInString(join) >= 4 && strings.ContainsFunc(join, func(r rune) bool { return !unicode.IsDigit(r) })
	score := `CASE WHEN q.query<>'' AND (t.folded=q.query OR (q.sort_title<>'' AND t.sort_title=q.sort_title)) THEN 1.0
					WHEN q.query<>'' AND (starts_with(t.folded,q.query) OR (q.sort_title<>'' AND starts_with(t.sort_title,q.sort_title))) THEN 0.90
					WHEN strpos(q.words,' ')>0 AND strpos(' '||t.words||' ',' '||q.words||' ')>0 THEN 0.89
					WHEN q.words<>'' AND NOT EXISTS (
						SELECT 1 FROM unnest(string_to_array(q.words,' ')) AS wanted(word)
						WHERE NOT EXISTS (SELECT 1 FROM unnest(string_to_array(t.words,' ')) AS word(word)
							WHERE starts_with(word.word,wanted.word))) THEN 0.85
					WHEN strpos(q.words,' ')>0 THEN 0.35
					ELSE 0.60 END + 0.08*LEAST(1,LOG(1+t.popularity)/6)`
	if q.CollectionID == 0 {
		score = "(" + score + `+CASE WHEN q.query<>'' AND (t.folded=q.query OR (q.sort_title<>'' AND t.sort_title=q.sort_title))
			THEN t.music_bonus ELSE 0 END)`
	}
	if global {
		score = "LEAST(1," + score + ")*0.82"
	}
	var member string
	if q.CollectionID != 0 {
		member = "t.member_ref,"
	}
	sql := `WITH candidates AS MATERIALIZED (` + candidates + `),
		input AS (
			SELECT CAST(? AS TEXT) AS query,CAST(? AS TEXT) AS sort_title,CAST(? AS TEXT) AS words,
				CAST(? AS TEXT) AS name_words,CAST(? AS TEXT) AS joined,CAST(? AS TEXT) AS no_article,
				CAST(? AS INTEGER) AS whole,CAST(? AS INTEGER) AS near,
				CAST(? AS INTEGER) AS year,CAST(? AS TEXT) AS yearless_joined,
				CAST(? AS TEXT) AS yearless_words,CAST(? AS INTEGER) AS whole_yearless,
				CAST(? AS TEXT) AS marks,CAST(? AS TEXT) AS whitespace,
				CAST(? AS TEXT) AS word_break,CAST(? AS TEXT) AS name_joiners,CAST(? AS TEXT) AS name_break
		), folded AS (
			SELECT c.*,btrim(regexp_replace(ether_search_lower(translate(normalize(c.title,NFD),q.marks,'')) COLLATE "C",q.whitespace,' ','g')) AS folded
			FROM candidates c CROSS JOIN input q
		), terms AS (
			SELECT f.*,btrim(regexp_replace(f.folded COLLATE "C",q.word_break,' ','g')) AS words,
				btrim(regexp_replace(translate(f.folded,q.name_joiners,'') COLLATE "C",q.name_break,' ','g')) AS name_words
			FROM folded f CROSS JOIN input q
		), joined AS (
			SELECT t.*,replace(t.name_words,' ','') AS joined,
				CASE WHEN t.name_words ~ '^(the|a|an) ' THEN
					replace(regexp_replace(t.name_words,'^(the|a|an) ',''),' ','') ELSE '' END AS no_article
			FROM terms t
		)
		SELECT t.key,t.popularity,t.sort_title,` + member + `
			CASE WHEN q.joined='' THEN 0
				WHEN t.joined=q.joined AND (q.whole<>0 OR t.name_words=q.name_words) THEN 2
				WHEN q.whole<>0 AND (t.no_article=q.joined OR (q.no_article<>'' AND q.no_article IN (t.joined,t.no_article))) THEN 1
				WHEN q.year>0 AND t.year=q.year AND t.joined=q.yearless_joined
					AND (q.whole_yearless<>0 OR t.name_words=q.yearless_words) THEN 1
				WHEN q.near<>0 AND ` + postgresSearchOneEdit("t.joined", "q.joined") + ` THEN 1
				ELSE 0 END AS name_rank,
			` + score + ` AS score
		FROM joined t CROSS JOIN input q`
	flag := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	args := append(candidateArgs, query, core.TitleSortKey(q.Query), strings.Join(terms, " "),
		strings.Join(nameTerms, " "), join, withoutArticle, flag(whole), flag(near),
		year, strings.Join(yearless, ""), strings.Join(yearless, " "), flag(wholeYearless),
		pluginSearchMarks, pluginSearchSpaces, pluginSearchWordBreaks, titleNameJoiners, pluginNameWordBreaks)
	return core.StoredPluginSearchRank{SQL: sql, Args: args}
}

// postgresSearchOneEdit includes adjacent transpositions, matching the title
// lexicon's distance-one promotion. It is run only for close lengths.
func postgresSearchOneEdit(a, b string) string {
	al, bl := "length("+a+")", "length("+b+")"
	without := func(s string) string {
		return "(left(" + s + ",pos.i-1)||substr(" + s + ",pos.i+1))"
	}
	return "(" + a + "<>" + b + " AND abs(" + al + "-" + bl + ")<=1 AND EXISTS (" +
		"SELECT 1 FROM generate_series(1,GREATEST(" + al + "," + bl + ")) AS pos(i) WHERE CASE " +
		"WHEN " + al + ">" + bl + " THEN " + without(a) + "=" + b +
		" WHEN " + al + "<" + bl + " THEN " + without(b) + "=" + a +
		" ELSE " + without(a) + "=" + without(b) +
		" OR (pos.i<" + al + " AND (left(" + a + ",pos.i-1)||substr(" + a + ",pos.i+1,1)||" +
		"substr(" + a + ",pos.i,1)||substr(" + a + ",pos.i+2))=" + b + ") END))"
}
