package store

import (
	"regexp"
	"slices"
	"strings"
)

// FingerprintStatement removes literal values and parameter numbering from
// SQL and collapses scalar IN lists. The write flag uses the same SQL
// classification as the query counters, including explicit write begins.
func FingerprintStatement(query string, dialect Dialect) (sql string, write bool) {
	postgres := dialect == Postgres
	_, writes, begins := statementCounts(query, postgres)
	lexer := sqlTokens{rest: query, postgres: postgres, fingerprint: true}
	var tokens []string
	for token := lexer.next(); token != ""; token = lexer.next() {
		tokens = append(tokens, token)
	}

	var normalized strings.Builder
	var previous string
	for i := 0; i < len(tokens); i++ {
		token := tokens[i]
		if previous != "" && previous != "(" && previous != "." && previous != "::" &&
			token != ")" && token != "," && token != "." && token != "::" && token != ";" {
			normalized.WriteByte(' ')
		}
		normalized.WriteString(token)
		if token == "in" && i+1 < len(tokens) && tokens[i+1] == "(" {
			if end := fingerprintListEnd(tokens, i+2); end != 0 {
				normalized.WriteString(" (?)")
				token = ")"
				i = end
			}
		}
		previous = token
	}
	return normalized.String(), writes != 0 || begins != 0
}

// Check only lists of scalar values. Expressions, tuples and subqueries keep
// their shape. Accept unary signs on numeric literals inside a list.
func fingerprintListEnd(tokens []string, start int) int {
	for i := start; i < len(tokens); i++ {
		if tokens[i] == "+" || tokens[i] == "-" {
			i++
		}
		if i+1 >= len(tokens) || tokens[i] != "?" {
			return 0
		}
		i++
		switch tokens[i] {
		case ")":
			return i
		case ",":
		default:
			return 0
		}
	}
	return 0
}

var fingerprintValue = regexp.MustCompile(`(?i)^(?:\?[0-9]*|\$[0-9]+|[:@$][a-z_][a-z_0-9]*|(?:0x[0-9a-f_]+|(?:[0-9][0-9_]*(?:\.[0-9_]*)?|\.[0-9][0-9_]*)(?:e[+-]?[0-9][0-9_]*)?))`)

func fingerprintSQLToken(q string) (string, int) {
	// Keep operators together, especially casts before named parameters.
	if len(q) >= 2 && slices.Contains([]string{"::", "<=", ">=", "<>", "!=", "||", "->", "=>", "==", "<<", ">>", "?|", "?&", "@>", "<@", "#>", "#-"}, q[:2]) {
		if strings.HasPrefix(q, "->>") || strings.HasPrefix(q, "#>>") {
			return q[:3], 3
		}
		return q[:2], 2
	}
	if tag, ok := dollarTag(q); ok {
		if end := strings.Index(q[len(tag):], tag); end >= 0 {
			return "?", end + 2*len(tag)
		}
		return "?", len(q)
	}
	switch {
	case q[0] == '\'':
		return "?", endQuoted(q, 0, '\'', false)
	case len(q) > 1 && q[1] == '\'' && strings.ContainsRune("eExXbBnN", rune(q[0])):
		return "?", endQuoted(q, 1, '\'', q[0] == 'e' || q[0] == 'E')
	case len(q) > 2 && (q[0] == 'u' || q[0] == 'U') && q[1] == '&' && q[2] == '\'':
		return "?", endQuoted(q, 2, '\'', false)
	case q[0] == '?' || q[0] == '$' || q[0] == ':' || q[0] == '@' || q[0] == '.' || q[0] >= '0' && q[0] <= '9':
		if match := fingerprintValue.FindString(q); match != "" {
			return "?", len(match)
		}
	case isIdentByte(q[0]):
		end := 1
		for end < len(q) && (isIdentByte(q[end]) || q[end] == '$') {
			end++
		}
		word := strings.ToLower(q[:end])
		switch word {
		case "true", "false", "null":
			return "?", end
		}
		return word, end
	}
	return "", 0
}
