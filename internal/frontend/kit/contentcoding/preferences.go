// Package contentcoding parses Accept-Encoding preferences.
package contentcoding

import (
	"strconv"
	"strings"
)

// Quality returns the quality of a coding and its aliases. An explicit
// coding takes precedence over the wildcard across all header fields.
// When a coding is repeated, its most restrictive quality takes precedence.
func Quality(fields []string, coding string, aliases ...string) float64 {
	explicit, wildcard := -1.0, -1.0
	for _, field := range fields {
		for _, part := range strings.Split(field, ",") {
			name, params, _ := strings.Cut(part, ";")
			name = strings.TrimSpace(name)
			switch {
			case strings.EqualFold(name, coding):
				explicit = restrict(explicit, quality(params))
			case name == "*":
				wildcard = restrict(wildcard, quality(params))
			default:
				for _, alias := range aliases {
					if strings.EqualFold(name, alias) {
						explicit = restrict(explicit, quality(params))
						break
					}
				}
			}
		}
	}
	if explicit >= 0 {
		return explicit
	}
	if strings.EqualFold(coding, "identity") && wildcard != 0 {
		return 1
	}
	return max(0, wildcard)
}

func restrict(previous, next float64) float64 {
	if previous < 0 {
		return next
	}
	return min(previous, next)
}

func quality(params string) float64 {
	for _, param := range strings.Split(params, ";") {
		key, value, ok := strings.Cut(param, "=")
		if ok && strings.EqualFold(strings.TrimSpace(key), "q") {
			q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if err != nil || !(q >= 0 && q <= 1) {
				return 0
			}
			return q
		}
	}
	return 1
}
