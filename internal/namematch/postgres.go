package namematch

import (
	"regexp"
	"strings"
	"unicode"
)

// PostgresIndexFunction defines the same write-time fold for the PostgreSQL
// person-name column. Emit the Unicode classes and case mapping from Go so
// the database locale cannot change which terms match.
func PostgresIndexFunction() string {
	fold := postgresFoldExpression()
	boundary := postgresPersonBoundary()
	return `CREATE FUNCTION catalog_person_index_text(text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
 WITH folded AS (SELECT ` + fold + ` AS name), terms AS (
  SELECT trim(regexp_replace(name COLLATE "C", '` + boundary + `', ' ', 'g')) AS split,
   trim(regexp_replace(translate(name, '` + strings.ReplaceAll(joiners, "'", "''") + `', '') COLLATE "C", '` + boundary + `', ' ', 'g')) AS compact
  FROM folded
 )
 SELECT replace(split, ' ', '') || ' ' || split || ' ' || compact FROM terms
$$;`
}

// PostgresFastIndexFunction replaces the generated-column function in place.
// Printable ASCII needs only the ASCII case map and boundary pattern.
// For other text, run the original Unicode fold once. The original output
// includes the compact tokens even when they are identical to the split ones.
func PostgresFastIndexFunction() string {
	return `CREATE OR REPLACE FUNCTION catalog_person_index_text(text) RETURNS text
LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE AS $$
DECLARE
 folded text;
 boundary text;
 split_name text;
 without_joiners text;
 compact_name text;
BEGIN
 IF $1 COLLATE "C" !~ '[^ -~]' THEN
  folded := translate($1, 'ABCDEFGHIJKLMNOPQRSTUVWXYZ', 'abcdefghijklmnopqrstuvwxyz');
  boundary := '[^a-z0-9]+';
 ELSE
  folded := ` + postgresFoldExpression() + `;
  boundary := '` + postgresPersonBoundary() + `';
 END IF;
 split_name := trim(regexp_replace(folded COLLATE "C", boundary, ' ', 'g'));
 without_joiners := translate(folded, '` + strings.ReplaceAll(joiners, "'", "''") + `', '');
 IF without_joiners COLLATE "C" = folded COLLATE "C" THEN
  compact_name := split_name;
 ELSE
  compact_name := trim(regexp_replace(without_joiners COLLATE "C", boundary, ' ', 'g'));
 END IF;
 RETURN replace(split_name, ' ', '') || ' ' || split_name || ' ' || compact_name;
END
$$;`
}

func postgresPersonBoundary() string {
	return "[^" + runeClass(func(r rune) bool { return !isBoundary(r) })[1:] + "+"
}

// PostgresFoldFunction exposes Fold as SQL for substring filters over labels.
// Catalog and stats migrations install the same definition in either order.
// Keep the existing function stable for other nodes using the schema.
func PostgresFoldFunction() string {
	return `DO $install$ BEGIN
 IF to_regprocedure(format('%I.namematch_fold(text)', current_schema())) IS NULL THEN
  CREATE FUNCTION namematch_fold(text) RETURNS text
  LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $fold$ SELECT ` + postgresFoldExpression() + ` $fold$;
 END IF;
END $install$;`
}

func postgresFoldExpression() string {
	var upper, lower strings.Builder
	for r := rune(1); r <= unicode.MaxRune; r++ {
		if folded := unicode.ToLower(r); folded != r {
			upper.WriteRune(r)
			lower.WriteRune(folded)
		}
	}
	fold := "translate(regexp_replace(normalize($1, NFD) COLLATE \"C\", '" +
		runeClass(func(r rune) bool { return unicode.Is(unicode.Mn, r) }) + "', '', 'g'), '" +
		upper.String() + "', '" + lower.String() + "')"
	for _, pair := range substitutions {
		fold = "replace(" + fold + ", '" + pair.from + "', '" + pair.to + "')"
	}
	return fold
}

// runeClass emits contiguous ranges in code-point order for PostgreSQL's C
// collation. The name classes contain no regex metacharacters.
func runeClass(includes func(rune) bool) string {
	var b strings.Builder
	b.WriteByte('[')
	for first := rune(1); first <= unicode.MaxRune; first++ {
		if !includes(first) {
			continue
		}
		last := first
		for last < unicode.MaxRune && includes(last+1) {
			last++
		}
		b.WriteString(regexp.QuoteMeta(string(first)))
		if last > first {
			b.WriteByte('-')
			b.WriteString(regexp.QuoteMeta(string(last)))
		}
		first = last
	}
	b.WriteByte(']')
	return b.String()
}
