package plex

import (
	"net/url"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// Plex combines repeated filters with AND and comma-separated alternatives
// with OR. Only title= uses the accent-insensitive word-prefix match.
func collectionTitlePredicate(q url.Values) func(string) bool {
	type clause struct {
		key    string
		values []string
	}
	var clauses []clause
	for _, key := range []string{"title", "title!", "title<", "title>"} {
		for _, raw := range q[key] {
			if raw == "" {
				continue
			}
			values := strings.Split(strings.ToLower(raw), ",")
			if key == "title" {
				for i, value := range values {
					values[i] = collectionSearchFold(value)
				}
			}
			clauses = append(clauses, clause{key, values})
		}
	}
	if len(clauses) == 0 {
		return nil
	}
	return func(title string) bool {
		title = strings.ToLower(title)
		var folded string
		for _, clause := range clauses {
			matched := false
			if clause.key == "title" && folded == "" {
				folded = collectionSearchFold(title)
			}
			for _, value := range clause.values {
				switch clause.key {
				case "title":
					matched = strings.HasPrefix(folded, value) || strings.Contains(folded, " "+value)
				case "title!":
					matched = strings.Contains(title, value)
				case "title<":
					matched = strings.HasPrefix(title, value)
				case "title>":
					matched = strings.HasSuffix(title, value)
				}
				if matched {
					break
				}
			}
			if matched == (clause.key == "title!") {
				return false
			}
		}
		return true
	}
}

func filterCollectionTitles(cs []frontend.Collection, q url.Values) []frontend.Collection {
	match := collectionTitlePredicate(q)
	if match == nil {
		return cs
	}
	out := make([]frontend.Collection, 0, len(cs))
	for _, c := range cs {
		if match(c.Title) {
			out = append(out, c)
		}
	}
	return out
}

func collectionSearchFold(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, norm.NFD.String(s))
}
