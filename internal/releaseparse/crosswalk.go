package releaseparse

import (
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// CrosswalkEpisodeNumber selects a single explicit coordinate. Seasonless
// names can reuse episode numbers in any season.
func CrosswalkEpisodeNumber(info core.ReleaseInfo, numbers []core.EpisodeNumber) (core.EpisodeNumber, bool) {
	var chosen core.EpisodeNumber
	if len(info.Seasons) != 1 || info.Cour != 0 {
		return chosen, false
	}
	for _, n := range numbers {
		if EpisodeMatches(info, n.Season, n.Episode) {
			if chosen.Episode > 0 && chosen != n {
				return core.EpisodeNumber{}, false
			}
			chosen = n
		}
	}
	return chosen, chosen.Episode > 0
}

// The canonical coordinate can be listed as possible even when the scene
// episode was never paired. Only a different coordinate establishes a remap.
func unmatchedCrosswalkEpisode(info core.ReleaseInfo, req core.SearchRequest, rules *core.EpisodeCrosswalkMatch) bool {
	if info.FullSeason || info.Cour != 0 || req.Episode <= 0 || len(info.Seasons) != 1 ||
		len(info.Episodes) != 1 || info.Seasons[0] != req.Season || info.Episodes[0] != req.Episode {
		return false
	}
	remapped := func(n core.EpisodeNumber) bool {
		return n.Episode > 0 && (n.Season != req.Season || n.Episode != req.Episode)
	}
	return !slices.ContainsFunc(rules.Possible, remapped) && !slices.ContainsFunc(rules.Safe, remapped)
}

// CrosswalkEpisodeEvidence admits a single episode whose name supplies the
// unique catalogue subtitle or exact air date. A conflicting date takes
// precedence over a subtitle or a bare number.
func CrosswalkEpisodeEvidence(info core.ReleaseInfo, name string, rules *core.EpisodeCrosswalkMatch) bool {
	if info.FullSeason || info.Cour != 0 || len(info.Seasons) > 1 || len(info.Episodes) > 1 || len(info.AbsoluteEpisodes) > 1 {
		return false
	}
	title := rules.Title != "" && EpisodeTitleEvidence(name, rules.Title)
	if info.AirDate == "" {
		return title
	}
	if !EpisodeMatchesAirDateString(info, rules.ExpectedDate) {
		return false
	}
	if rules.Title != "" && name != "" && !EpisodeTitleMatches(name, rules.Title) {
		return false
	}
	_, safe := CrosswalkEpisodeNumber(info, rules.Safe)
	return safe || title || EpisodeMatchesAirDateString(info, rules.AirDate)
}

// CrosswalkPackFileMatches is the final gate for a pack whose season label
// could refer to either order. The file must name the episode independently.
func CrosswalkPackFileMatches(info core.ReleaseInfo, name string, rules *core.EpisodeCrosswalkMatch) bool {
	if !CrosswalkEpisodeEvidence(info, name, rules) {
		return false
	}
	if len(info.Seasons) == 0 && len(info.Episodes) == 0 && len(info.AbsoluteEpisodes) == 0 {
		return true // a dated file can carry only its date
	}
	if len(info.Seasons) == 0 && len(info.AbsoluteEpisodes) == 0 {
		for _, n := range rules.Possible {
			if EpisodeMatches(info, n.Season, n.Episode) {
				return true
			}
		}
	}
	_, ok := CrosswalkEpisodeNumber(info, rules.Possible)
	return ok
}
