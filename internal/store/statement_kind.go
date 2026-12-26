package store

import "strings"

type statementKind uint8

const (
	mutates statementKind = 1 << iota
	sqliteWriter
	readsRows
)

// classifySQL classifies the effective statements in an SQL string. The
// driver may execute several statements with a single call.
func classifySQL(query string, postgres bool) statementKind {
	tokens := sqlTokens{rest: query, postgres: postgres}
	var kind statementKind
	for token := tokens.next(); token != ""; token = tokens.next() {
		if token == ";" {
			continue
		}
		kind |= tokens.statement(token)
		if kind&(mutates|sqliteWriter) == mutates|sqliteWriter {
			return kind
		}
		for token := tokens.next(); token != "" && token != ";"; token = tokens.next() {
		}
	}
	return kind
}

// MutatesSQL reports whether query changes data, including several
// statements submitted in one call and PostgreSQL data-modifying CTEs.
func MutatesSQL(query string, postgres bool) bool {
	_, writes, _ := statementCounts(query, postgres)
	return writes > 0
}

// statementCounts counts attempted SQL work, including multiple mutations
// submitted in one driver call and PostgreSQL data-modifying CTEs.
func statementCounts(query string, postgres bool) (reads, writes, transactions int64) {
	tokens := sqlTokens{rest: query, postgres: postgres, writes: &writes}
	multiple := strings.ContainsRune(query, ';')
	for token := tokens.next(); token != ""; token = tokens.next() {
		if token == ";" {
			continue
		}
		before := writes
		transaction := strings.EqualFold(token, "BEGIN") || strings.EqualFold(token, "START")
		if transaction {
			body := tokens
			readOnly := false
			for part := body.next(); part != "" && part != ";"; part = body.next() {
				if strings.EqualFold(part, "READ") && strings.EqualFold(body.next(), "ONLY") {
					readOnly = true
					break
				}
			}
			if !readOnly {
				transactions++
			}
		}
		kind := tokens.statement(token)
		if !transaction && (writes == before || kind&readsRows != 0) {
			reads++
		}
		if !multiple {
			break
		}
		for token := tokens.next(); token != "" && token != ";"; token = tokens.next() {
		}
	}
	return reads, writes, transactions
}

func (s *sqlTokens) statement(verb string) statementKind {
	var kind statementKind
	if strings.EqualFold(verb, "WITH") {
		verb, kind = s.withClause()
	}
	var effect statementKind
	switch strings.ToUpper(verb) {
	case "SELECT", "VALUES", "TABLE":
		effect |= readsRows
	case "UPSERT", "INSERT", "UPDATE", "DELETE", "REPLACE", "CREATE", "ANALYZE", "ALTER", "DROP", "REINDEX", "TRUNCATE", "MERGE":
		effect |= mutates | sqliteWriter
	case "VACUUM":
		// Compact already holds the SQLite gate when it runs VACUUM.
		effect |= mutates
	case "PRAGMA":
		// PASSIVE checkpoints run beside writers. The explicit TRUNCATE
		// checkpoint takes SQLite's writer lock and needs the Go gate too.
		pragma := *s
		if strings.EqualFold(pragma.next(), "wal_checkpoint") && pragma.next() == "(" &&
			strings.EqualFold(pragma.next(), "TRUNCATE") && pragma.next() == ")" {
			effect |= sqliteWriter
		}
	}
	if s.writes != nil && effect&mutates != 0 {
		(*s.writes)++
	}
	return kind | effect
}

// withClause skips CTE names, optional column lists and parenthesized
// bodies. PostgreSQL can also modify data inside a CTE body.
func (s *sqlTokens) withClause() (string, statementKind) {
	var kind statementKind
	name := s.next()
	if strings.EqualFold(name, "RECURSIVE") {
		name = s.next()
	}
	for name != "" {
		token := s.next()
		if token == "(" {
			s.skipGroup()
			token = s.next()
		}
		if !strings.EqualFold(token, "AS") {
			break
		}
		token = s.next()
		if strings.EqualFold(token, "NOT") {
			token = s.next()
		}
		if strings.EqualFold(token, "MATERIALIZED") {
			token = s.next()
		}
		if token != "(" {
			break
		}
		if s.postgres {
			// Use a copy so skipping the full body always starts at its opening.
			body := *s
			kind |= body.statement(body.next())
		}
		s.skipGroup()
		token = s.next()
		if token != "," {
			return token, kind
		}
		name = s.next()
	}
	return "", kind
}

func (s *sqlTokens) skipGroup() {
	for depth := 1; depth > 0; {
		switch s.next() {
		case "":
			return
		case "(":
			depth++
		case ")":
			depth--
		}
	}
}

type sqlTokens struct {
	rest        string
	postgres    bool
	writes      *int64
	fingerprint bool
}

func (s *sqlTokens) next() string {
	for {
		q := strings.TrimLeft(s.rest, " \t\r\n\f\v")
		s.rest = q
		if q == "" {
			return ""
		}
		switch {
		case strings.HasPrefix(q, "--"):
			if end := strings.IndexByte(q, '\n'); end >= 0 {
				s.rest = q[end+1:]
			} else {
				s.rest = ""
			}
			continue
		case strings.HasPrefix(q, "/*"):
			end := len(q)
			if s.postgres {
				end = endBlockComment(q, 0)
			} else if close := strings.Index(q[2:], "*/"); close >= 0 {
				end = close + 4
			}
			s.rest = q[end:]
			continue
		}
		if s.fingerprint {
			if token, size := fingerprintSQLToken(q); size != 0 {
				s.rest = q[size:]
				return token
			}
		}
		end := 1
		switch c := q[0]; {
		case c == '\'' || c == '"' || !s.postgres && c == '`':
			end = endQuoted(q, 0, c, false)
		case !s.postgres && c == '[':
			end = len(q)
			if close := strings.IndexByte(q, ']'); close >= 0 {
				end = close + 1
			}
		case s.postgres && (c == 'e' || c == 'E') && len(q) > 1 && q[1] == '\'':
			end = endQuoted(q, 1, '\'', true)
		case s.postgres && c == '$':
			if tag, ok := dollarTag(q); ok {
				end = len(q)
				if close := strings.Index(q[len(tag):], tag); close >= 0 {
					end = close + 2*len(tag)
				}
			}
		case isIdentByte(c):
			for end < len(q) && (isIdentByte(q[end]) || q[end] == '$') {
				end++
			}
		}
		s.rest = q[end:]
		return q[:end]
	}
}
