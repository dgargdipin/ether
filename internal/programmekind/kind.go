// Package programmekind classifies a guide listing as a movie, an episode or
// something else. It is stdlib-only so DVR rules, libraries and every
// frontend share one rule.
package programmekind

import "strings"

// Kind is a guide listing's classification.
type Kind uint8

const (
	Unknown Kind = iota
	Movie
	Episode
	Other
)

// Classify prefers the guide's explicit type, then episode numbers and film
// genres. Unknown listings can still match a title-only movie rule.
func Classify(mediaType string, episode int, genres []string) Kind {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie":
		return Movie
	case "episode", "show", "series":
		return Episode
	case "clip", "segment", "sports", "news", "music":
		return Other
	}
	if episode > 0 {
		return Episode
	}
	for _, genre := range genres {
		switch strings.ToLower(strings.TrimSpace(genre)) {
		case "movie", "movies", "film":
			return Movie
		}
	}
	return Unknown
}
