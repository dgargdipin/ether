package admin

import (
	"net/url"
	"strings"
)

type logFilter struct {
	minLevel   *int
	query      string
	categories map[string]bool
	components map[string]bool
}

func newLogFilter(level, query string) logFilter {
	return logFilter{minLevel: parseLevel(level), query: strings.ToLower(strings.TrimSpace(query))}
}

func logFilterFromQuery(params url.Values) logFilter {
	filter := newLogFilter(params.Get("level"), params.Get("q"))
	filter.categories = logFilterValues(params["category"], strings.ToLower)
	filter.components = logFilterValues(params["component"], nil)
	return filter
}

func logFilterValues(values []string, normalize func(string) string) map[string]bool {
	keys := make(map[string]bool)
	for _, value := range values {
		for part := range strings.SplitSeq(value, ",") {
			if part = strings.TrimSpace(part); part != "" {
				if normalize != nil {
					part = normalize(part)
				}
				keys[part] = true
			}
		}
	}
	return keys
}

func (f logFilter) matches(entry LogEntry) bool {
	return (len(f.categories) == 0 || f.categories[entry.Category]) &&
		(len(f.components) == 0 || f.components[entry.Attrs["component"]]) &&
		(f.minLevel == nil || entry.Severity >= *f.minLevel) &&
		(f.query == "" || entryMatches(entry, f.query))
}
