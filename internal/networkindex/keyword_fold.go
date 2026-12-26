package networkindex

import (
	"strconv"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/store"
)

// SQLite's built-in LOWER is ASCII-only. Keep the same Unicode lowercase
// mapping as the Go filter compiler available to stock SQLite writers.
func sqliteKeywordFoldSchema() string {
	var out strings.Builder
	out.WriteString("CREATE TABLE network_index_keyword_case(code INTEGER PRIMARY KEY, folded INTEGER NOT NULL);")
	var values []string
	for _, span := range unicode.CaseRanges {
		for r := rune(span.Lo); r <= rune(span.Hi); r++ {
			if lower := unicode.ToLower(r); lower != r {
				values = append(values, "("+strconv.Itoa(int(r))+","+strconv.Itoa(int(lower))+")")
			}
		}
	}
	out.WriteString("INSERT INTO network_index_keyword_case VALUES " + strings.Join(values, ",") + ";")
	return out.String()
}

func keywordFold(d store.Dialect, expr string) string {
	lower := "LOWER(" + expr + ")"
	if d == store.Postgres {
		return lower
	}
	code := "unicode(substr(" + expr + ",f.pos,1))"
	return "CASE WHEN " + expr + " GLOB '" + store.SQLiteNonASCIIGlob + "' THEN (" +
		"WITH RECURSIVE runes(pos, n, folded) AS (SELECT 1,length(" + expr + "),''" +
		" UNION ALL SELECT f.pos+1,f.n,f.folded||char(COALESCE(m.folded," + code + "))" +
		" FROM runes f LEFT JOIN network_index_keyword_case m ON m.code=" + code + " WHERE f.pos<=f.n)" +
		" SELECT folded FROM runes WHERE pos=n+1) ELSE " + lower + " END"
}

func sqliteKeywordTrim(expr string) string {
	var chars []string
	for _, item := range unicode.White_Space.R16 {
		for r := item.Lo; r <= item.Hi; r += item.Stride {
			chars = append(chars, strconv.Itoa(int(r)))
		}
	}
	return "TRIM(" + expr + ",CHAR(" + strings.Join(chars, ",") + "))"
}
