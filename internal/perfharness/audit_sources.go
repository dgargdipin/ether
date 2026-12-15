package perfharness

import (
	"regexp"
	"strings"
)

// Keep quoted identifiers and literals intact and discard comments before
// looking for table references. The planner prints aliases without quotes.
var sqliteSQLToken = regexp.MustCompile("(?s)--[^\n]*|/\\*.*?\\*/|'(?:''|[^'])*'|\"(?:\"\"|[^\"])*\"|`(?:``|[^`])*`|\\[[^\\]]*\\]|[\\pL_][\\pL\\pN_$]*|[^\\s]")

func sqliteIdentifier(token string) string {
	switch token[0] {
	case '"', '`':
		return strings.ToLower(strings.ReplaceAll(token[1:len(token)-1], token[:1]+token[:1], token[:1]))
	case '[':
		return strings.ToLower(token[1 : len(token)-1])
	}
	return strings.ToLower(token)
}

// sqliteScanSources collects candidate tables for each name EQP can print.
// EQP doesn't identify the SQL scope for a scan, so a name reused for
// different sources stays unresolved even when each reference is valid SQL.
func sqliteScanSources(query string, sizes map[string]int64) map[string]string {
	var tokens []string
	for _, token := range sqliteSQLToken.FindAllString(query, -1) {
		if !strings.HasPrefix(token, "--") && !strings.HasPrefix(token, "/*") {
			tokens = append(tokens, token)
		}
	}
	tokens = append(tokens, "", "", "")
	// A CTE can shadow a table. Handle shadowed names conservatively.
	ctes := sqliteCTENames(tokens)
	names := make(map[string]string, len(sizes))
	for name := range sizes {
		names[strings.ToLower(name)] = name
	}
	sourcesAtName := map[string]string{}
	add := func(name, table string) {
		if previous, ok := sourcesAtName[name]; ok && previous != table {
			table = ""
		}
		sourcesAtName[name] = table
	}
	from := []bool{false}
	for i := 0; i < len(tokens)-3; i++ {
		switch strings.ToUpper(tokens[i]) {
		case "(":
			from = append(from, false)
		case ")":
			if len(from) > 1 {
				from = from[:len(from)-1]
			}
		case "WHERE", "GROUP", "HAVING", "ORDER", "LIMIT", "UNION", "EXCEPT", "INTERSECT", "RETURNING", "WINDOW", "SET":
			from[len(from)-1] = false
		case "FROM", "JOIN", "UPDATE", ",":
			if tokens[i] == "," && !from[len(from)-1] {
				continue
			}
			from[len(from)-1] = !strings.EqualFold(tokens[i], "UPDATE")
			j := i + 1
			if tokens[j] == "" {
				continue
			}
			var name, table string
			switch tokens[j] {
			case "(":
				// Mark the alias of a derived source as unresolved. The
				// main loop still visits its inner table references.
				depth := 1
				for j++; j < len(tokens)-3; j++ {
					switch tokens[j] {
					case "(":
						depth++
					case ")":
						depth--
					}
					if depth == 0 {
						j++
						break
					}
				}
			default:
				var schema string
				if tokens[j+1] == "." && tokens[j+2] != "" {
					schema = sqliteIdentifier(tokens[j])
					j += 2
				}
				name = sqliteIdentifier(tokens[j])
				j++
				if tokens[j] != "(" && (schema == "main" || schema == "" && !ctes[name]) {
					table = names[name]
				}
			}
			if strings.EqualFold(tokens[j], "AS") {
				j++
				if tokens[j] != "" {
					name = sqliteIdentifier(tokens[j])
				}
			} else if sqliteImplicitAlias(tokens[j]) {
				name = sqliteIdentifier(tokens[j])
			}
			if name != "" {
				add(name, table)
			}
		}
	}
	return sourcesAtName
}

// CTE declarations use "name AS (", with optional columns and a
// materialization hint. A false match only makes name resolution conservative.
func sqliteCTENames(tokens []string) map[string]bool {
	names := map[string]bool{}
	for i := 1; i < len(tokens)-3; i++ {
		if !strings.EqualFold(tokens[i], "AS") {
			continue
		}
		next := i + 1
		if strings.EqualFold(tokens[next], "NOT") {
			next++
		}
		if strings.EqualFold(tokens[next], "MATERIALIZED") {
			next++
		}
		if tokens[next] != "(" {
			continue
		}
		j := i - 1
		if tokens[j] == ")" {
			for j--; j >= 0 && tokens[j] != "("; j-- {
			}
			j--
		}
		if j >= 0 && regexpSQLiteName.MatchString(tokens[j]) {
			names[sqliteIdentifier(tokens[j])] = true
		}
	}
	return names
}

func sqliteImplicitAlias(token string) bool {
	if token == "" || !regexpSQLiteName.MatchString(token) {
		return false
	}
	switch strings.ToUpper(token) {
	case "ON", "USING", "INDEXED", "NOT", "JOIN", "LEFT", "RIGHT", "FULL", "INNER", "CROSS", "NATURAL", "OUTER",
		"WHERE", "GROUP", "HAVING", "ORDER", "LIMIT", "UNION", "EXCEPT", "INTERSECT", "RETURNING", "WINDOW", "SET":
		return false
	}
	return true
}

var regexpSQLiteName = regexp.MustCompile("^[\\pL_\"`\\[]")
