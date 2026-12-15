package namematch

import (
	"context"
	"database/sql"
	"strings"
	"unicode"
)

// SeedSQLiteFold stores the Unicode fold as intervals. A NULL value keeps
// the original code point. Missing intervals are token boundaries.
func SeedSQLiteFold(ctx context.Context, tx *sql.Tx) error {
	stmt, err := tx.PrepareContext(ctx, "INSERT INTO catalog_person_search_fold(lo,hi,value) VALUES (?,?,?)")
	if err != nil {
		return err
	}
	defer stmt.Close()
	for lo := rune(1); lo <= unicode.MaxRune; lo++ {
		folded, identity := sqliteRuneFold(lo)
		if folded == " " {
			continue
		}
		hi := lo
		for hi < unicode.MaxRune {
			next, same := sqliteRuneFold(hi + 1)
			if same != identity || next != folded {
				break
			}
			hi++
		}
		var value any
		if !identity {
			value = folded
		}
		if _, err := stmt.ExecContext(ctx, lo, hi, value); err != nil {
			return err
		}
		lo = hi
	}
	return nil
}

func sqliteRuneFold(r rune) (value string, identity bool) {
	if strings.ContainsRune(joiners, r) {
		return " ", false // compact spelling drops joiners in the trigger
	}
	if unicode.Is(unicode.Mn, r) {
		return "", false
	}
	// The private-use ranges are identity terms and do not decompose.
	if unicode.Is(unicode.Co, r) {
		return "", true
	}
	s := string(r)
	folded := strings.Map(func(r rune) rune {
		if isBoundary(r) {
			return ' '
		}
		return r
	}, Fold(s))
	if folded == s {
		return "", true
	}
	return folded, false
}

// SQLiteIndexExpression folds a name in a migration or trigger using only
// built-in SQLite functions, so offline tools can still write to the database.
func SQLiteIndexExpression(name string) string {
	return `(WITH RECURSIVE letters(pos,ch) AS (
 SELECT 1,substr(` + name + `,1,1)
 UNION ALL SELECT pos+1,substr(` + name + `,pos+1,1) FROM letters WHERE pos<length(` + name + `)
), words AS (
 SELECT coalesce((SELECT CASE WHEN hi>=unicode(ch) THEN coalesce(value,ch) END
                  FROM catalog_person_search_fold WHERE lo<=unicode(ch) ORDER BY lo DESC LIMIT 1),' ') AS folded, ch
 FROM letters ORDER BY pos
), terms AS (
 SELECT trim(group_concat(folded,'')) AS split,
  trim(group_concat(CASE WHEN instr('` + strings.ReplaceAll(joiners, "'", "''") + `',ch)>0 THEN '' ELSE folded END,'')) AS compact
 FROM words
)
SELECT replace(split,' ','') || ' ' || split || ' ' || compact FROM terms)`
}
