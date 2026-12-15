package store

import (
	"database/sql/driver"
	"fmt"
	"strings"

	"modernc.org/sqlite"
)

// SQLiteNonASCIIGlob matches any string containing at least one non-ASCII
// Unicode code point (U+0080..U+10FFFF). SQLite evaluates GLOB in C, so
// pairing it with unicode_lower(col) rejects ASCII rows before crossing into
// Go, and pairing it with col_fold IS NULL powers zero-row partial indexes for
// any non-ASCII rows not yet folded into shadow columns.
const SQLiteNonASCIIGlob = "*[\u0080-\U0010ffff]*"

func init() {
	// Keep SQLite's built-in C lower() untouched so ASCII queries and existing
	// LOWER() expression indexes incur zero Go callback overhead and zero
	// startup REINDEX cost. Register a separate deterministic Unicode folder
	// used only inside queries (never in schema DDL, indexes, or triggers) so
	// databases remain 100% readable and writable by older binaries and the
	// standard sqlite3 CLI.
	sqlite.MustRegisterDeterministicScalarFunction("unicode_lower", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		switch v := args[0].(type) {
		case nil:
			return nil, nil
		case string:
			return strings.ToLower(v), nil
		case []byte:
			return strings.ToLower(string(v)), nil
		default:
			return strings.ToLower(fmt.Sprint(v)), nil
		}
	})
}

// IsASCII reports whether every byte in s is in the 7-bit ASCII range.
func IsASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// FoldColumnValue returns the value for a SQLite-only folded shadow column:
// nil (SQL NULL) when s is pure 7-bit ASCII so ASCII rows stay out of partial
// fold indexes with zero storage or write overhead, or strings.ToLower(s) when
// s contains any non-ASCII rune.
func FoldColumnValue(s string) any {
	if IsASCII(s) {
		return nil
	}
	return strings.ToLower(s)
}

// FoldEqSQL returns a case-insensitive equality predicate for col against a
// pre-lowercased needle bound to one '?' placeholder. PostgreSQL and ASCII
// needles on SQLite emit LOWER(col)=?; non-ASCII needles on SQLite emit a
// GLOB-guarded unicode_lower(col)=? predicate.
func FoldEqSQL(d Dialect, col, foldedNeedle string) string {
	return FoldEqExpr(d, col, foldedNeedle, "?")
}

// FoldEqExpr is FoldEqSQL with an explicit placeholder (for example "?3").
func FoldEqExpr(d Dialect, col, foldedNeedle, placeholder string) string {
	if d == Postgres || IsASCII(foldedNeedle) {
		return "LOWER(" + col + ")=" + placeholder
	}
	return "(" + col + " GLOB '" + SQLiteNonASCIIGlob + "' AND unicode_lower(" + col + ")=" + placeholder + ")"
}

// FoldLikeSQL returns a case-insensitive LIKE ... ESCAPE '\' predicate for col
// against a pre-lowercased LIKE pattern bound to one '?' placeholder.
func FoldLikeSQL(d Dialect, col, foldedPattern string) string {
	if d == Postgres || IsASCII(foldedPattern) {
		return `LOWER(` + col + `) LIKE ? ESCAPE '\'`
	}
	return `(` + col + ` GLOB '` + SQLiteNonASCIIGlob + `' AND unicode_lower(` + col + `) LIKE ? ESCAPE '\')`
}

// FoldContainsExpr returns a case-insensitive substring predicate for col
// against a pre-lowercased needle bound to placeholder.
func FoldContainsExpr(d Dialect, col, foldedNeedle, placeholder string) string {
	if d == Postgres || IsASCII(foldedNeedle) {
		return Contains(d, "LOWER("+col+")", placeholder)
	}
	return "(" + col + " GLOB '" + SQLiteNonASCIIGlob + "' AND " + Contains(d, "unicode_lower("+col+")", placeholder) + ")"
}

// FoldPrefixRangeSQL returns a case-insensitive prefix range predicate
// (>= loPlaceholder AND < hiPlaceholder) for col against a pre-lowercased prefix.
func FoldPrefixRangeSQL(d Dialect, col, foldedPrefix, loPlaceholder, hiPlaceholder string) string {
	if d == Postgres || IsASCII(foldedPrefix) {
		return "lower(" + col + ")>=" + loPlaceholder + " AND lower(" + col + ")<" + hiPlaceholder
	}
	return "(" + col + " GLOB '" + SQLiteNonASCIIGlob + "' AND unicode_lower(" + col + ")>=" + loPlaceholder + " AND unicode_lower(" + col + ")<" + hiPlaceholder + ")"
}

// FoldInSQL returns a case-insensitive membership predicate for col against
// pre-lowercased values, along with the ordered bind arguments matching its
// placeholders.
func FoldInSQL(d Dialect, col string, foldedVals []string) (string, []any) {
	if len(foldedVals) == 0 {
		return "0=1", nil
	}
	if d == Postgres {
		args := make([]any, len(foldedVals))
		for i, v := range foldedVals {
			args[i] = v
		}
		return "LOWER(" + col + ") IN (" + Placeholders(len(foldedVals)) + ")", args
	}
	var asciiArgs, nonASCIIArgs []any
	for _, v := range foldedVals {
		if IsASCII(v) {
			asciiArgs = append(asciiArgs, v)
		} else {
			nonASCIIArgs = append(nonASCIIArgs, v)
		}
	}
	if len(nonASCIIArgs) == 0 {
		return "LOWER(" + col + ") IN (" + Placeholders(len(asciiArgs)) + ")", asciiArgs
	}
	uPred := "unicode_lower(" + col + ") IN (" + Placeholders(len(nonASCIIArgs)) + ")"
	if len(nonASCIIArgs) == 1 {
		uPred = "unicode_lower(" + col + ")=?"
	}
	nonASCIIPred := "(" + col + " GLOB '" + SQLiteNonASCIIGlob + "' AND " + uPred + ")"
	if len(asciiArgs) == 0 {
		return nonASCIIPred, nonASCIIArgs
	}
	args := make([]any, 0, len(asciiArgs)+len(nonASCIIArgs))
	args = append(args, asciiArgs...)
	args = append(args, nonASCIIArgs...)
	return "(LOWER(" + col + ") IN (" + Placeholders(len(asciiArgs)) + ") OR " + nonASCIIPred + ")", args
}

// FoldShadowEqSQL returns a case-insensitive equality predicate and bind args
// for a column backed on SQLite by a Go-maintained nullable shadow column
// foldCol (populated with strings.ToLower for non-ASCII values, NULL for
// ASCII). PostgreSQL and ASCII needles emit plain LOWER(col)=? with 1 arg;
// non-ASCII needles on SQLite match foldCol (via its plain partial index) OR
// unfolded non-ASCII rows (via the zero-row unfolded partial index +
// unicode_lower). Explicit IS NOT NULL keeps three-valued NOT(...) exact on
// ASCII rows where foldCol is NULL.
func FoldShadowEqSQL(d Dialect, col, foldCol, foldedNeedle string) (string, []any) {
	if d == Postgres || IsASCII(foldedNeedle) {
		return "LOWER(" + col + ")=?", []any{foldedNeedle}
	}
	return "((" + foldCol + " IS NOT NULL AND " + foldCol + "=?) OR (" + foldCol + " IS NULL AND " + col + " GLOB '" + SQLiteNonASCIIGlob + "' AND unicode_lower(" + col + ")=?))",
		[]any{foldedNeedle, foldedNeedle}
}

// FoldShadowLikeSQL is FoldShadowEqSQL for a pre-lowercased LIKE ... ESCAPE '\'
// pattern.
func FoldShadowLikeSQL(d Dialect, col, foldCol, foldedPattern string) (string, []any) {
	if d == Postgres || IsASCII(foldedPattern) {
		return `LOWER(` + col + `) LIKE ? ESCAPE '\'`, []any{foldedPattern}
	}
	return `((` + foldCol + ` IS NOT NULL AND ` + foldCol + ` LIKE ? ESCAPE '\') OR (` + foldCol + ` IS NULL AND ` + col + ` GLOB '` + SQLiteNonASCIIGlob + `' AND unicode_lower(` + col + `) LIKE ? ESCAPE '\'))`,
		[]any{foldedPattern, foldedPattern}
}

// FoldShadowInSQL is FoldInSQL for a column backed on SQLite by foldCol.
func FoldShadowInSQL(d Dialect, col, foldCol string, foldedVals []string) (string, []any) {
	if len(foldedVals) == 0 {
		return "0=1", nil
	}
	if d == Postgres {
		args := make([]any, len(foldedVals))
		for i, v := range foldedVals {
			args[i] = v
		}
		return "LOWER(" + col + ") IN (" + Placeholders(len(foldedVals)) + ")", args
	}
	var asciiArgs, nonASCIIArgs []any
	for _, v := range foldedVals {
		if IsASCII(v) {
			asciiArgs = append(asciiArgs, v)
		} else {
			nonASCIIArgs = append(nonASCIIArgs, v)
		}
	}
	if len(nonASCIIArgs) == 0 {
		return "LOWER(" + col + ") IN (" + Placeholders(len(asciiArgs)) + ")", asciiArgs
	}
	var foldPred, unfoldPred string
	if len(nonASCIIArgs) == 1 {
		foldPred = foldCol + " IS NOT NULL AND " + foldCol + "=?"
		unfoldPred = foldCol + " IS NULL AND " + col + " GLOB '" + SQLiteNonASCIIGlob + "' AND unicode_lower(" + col + ")=?"
	} else {
		ph := Placeholders(len(nonASCIIArgs))
		foldPred = foldCol + " IS NOT NULL AND " + foldCol + " IN (" + ph + ")"
		unfoldPred = foldCol + " IS NULL AND " + col + " GLOB '" + SQLiteNonASCIIGlob + "' AND unicode_lower(" + col + ") IN (" + ph + ")"
	}
	if len(asciiArgs) == 0 {
		args := make([]any, 0, len(nonASCIIArgs)*2)
		args = append(args, nonASCIIArgs...)
		args = append(args, nonASCIIArgs...)
		return "((" + foldPred + ") OR (" + unfoldPred + "))", args
	}
	args := make([]any, 0, len(asciiArgs)+len(nonASCIIArgs)*2)
	args = append(args, asciiArgs...)
	args = append(args, nonASCIIArgs...)
	args = append(args, nonASCIIArgs...)
	return "(LOWER(" + col + ") IN (" + Placeholders(len(asciiArgs)) + ") OR (" + foldPred + ") OR (" + unfoldPred + "))", args
}
