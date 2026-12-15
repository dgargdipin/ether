package releaseparse

import (
	"path"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// ParseEpisodeMember describes a physical file and returns the numbered
// episodes it contains. Absolute numbers and dates remain in the release info.
func ParseEpisodeMember(name string) (core.ReleaseInfo, []core.EpisodeNumber) {
	base := path.Base(strings.ReplaceAll(name, "\\", "/"))
	info := Parse(base)
	if base != name && len(info.Episodes) == 0 && len(info.AbsoluteEpisodes) == 0 && info.AirDate == "" {
		info = Parse(name)
	}
	if len(info.Episodes) == 0 || len(info.Seasons) > 1 {
		return info, nil
	}
	season := 0
	if len(info.Seasons) == 1 {
		season = info.Seasons[0]
	}
	numbers := make([]core.EpisodeNumber, 0, len(info.Episodes))
	for _, episode := range info.Episodes {
		if episode > 0 {
			numbers = append(numbers, core.EpisodeNumber{Season: season, Episode: episode})
		}
	}
	return info, numbers
}
