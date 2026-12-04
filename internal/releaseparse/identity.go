package releaseparse

import (
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// CompareTitleIDs compares only shared identifier namespaces. A matching
// identifier is positive evidence. A TMDB conflict always wins. An IMDb or
// TVDB conflict is tolerated when both other identifiers agree.
// Missing identifiers carry no evidence and never become a match merely
// because the indexer was queried with the expected identifiers.
func CompareTitleIDs(reported, expected core.IDs) (matched, conflicting bool) {
	tmdbShared := reported.TMDB > 0 && expected.TMDB > 0
	tvdbShared := reported.TVDB > 0 && expected.TVDB > 0
	tmdbMatch := tmdbShared && reported.TMDB == expected.TMDB
	tvdbMatch := tvdbShared && reported.TVDB == expected.TVDB
	normalize := func(id string) string {
		id = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(id)), "tt")
		n, err := strconv.ParseInt(id, 10, 64)
		if err != nil || n <= 0 || len(id) > 10 {
			return ""
		}
		return strconv.FormatInt(n, 10)
	}
	a, b := normalize(reported.IMDB), normalize(expected.IMDB)
	imdbShared := a != "" && b != ""
	imdbMatch := imdbShared && a == b
	conflicting = (tmdbShared && !tmdbMatch) ||
		(tvdbShared && !tvdbMatch && !(tmdbMatch && imdbMatch)) ||
		(imdbShared && !imdbMatch && !(tmdbMatch && tvdbMatch))
	return !conflicting && (tmdbMatch || tvdbMatch || imdbMatch), conflicting
}
