package episodeorder

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// Bounds on the alternate orders read for one series, and the shortest pause
// in broadcasting that can separate two parts. A division without such a pause
// need not be the one releases number by.
const (
	maxSplitSeasons  = 40
	maxSplitGroups   = 6
	maxSplitEpisodes = 500
	minSplitBreak    = 28 * 24 * time.Hour
)

var reSplitSeasonName = regexp.MustCompile(`(?i)^\s*(?:season|staffel|saison|stagione|temporada)\s*0*(\d{1,2})\b`)

// SeasonSplits reports later parts that TMDB episode groups consistently
// place in their own seasons. The caller applies the owner's release preference.
func (s *Service) SeasonSplits(ctx context.Context, show core.RatingKey, layout core.EpisodeLayout) ([]core.SeasonSplit, error) {
	count := soleSeasonEpisodes(layout)
	if count < 2 || show.Allocated() || !s.groupsConfigured() {
		return nil, nil
	}
	summaries, err := s.groups(ctx, show)
	if err != nil {
		return nil, err
	}
	var found []core.SeasonSplit
	read := make(map[string]bool)
	for _, summary := range summaries {
		if summary.ID == "" || read[summary.ID] || summary.GroupCount < 2 || summary.GroupCount > maxSplitSeasons || summary.EpisodeCount < count {
			continue
		}
		if len(read) == maxSplitGroups {
			return nil, nil
		}
		read[summary.ID] = true
		g, err := s.group(ctx, summary.ID)
		if err != nil {
			return nil, err
		}
		parts := splitParts(g, count)
		if len(parts) == 0 {
			continue
		}
		if found == nil {
			found = parts
		} else if !slices.EqualFunc(found, parts, func(a, b core.SeasonSplit) bool {
			return a.Season == b.Season && a.Offset == b.Offset && a.Length == b.Length
		}) {
			return nil, nil
		}
	}
	return found, nil
}

// soleSeasonEpisodes is the episode count of a series that has exactly one
// fully mirrored season numbered from 1 without gaps, else 0.
func soleSeasonEpisodes(layout core.EpisodeLayout) int {
	if len(layout.Seasons) != 1 || !layout.Seasons[1] || !layout.Complete[1] || len(layout.Numbers) > maxSplitEpisodes {
		return 0
	}
	count := 0
	for {
		if _, ok := layout.Numbers[core.EpisodeNumber{Season: 1, Episode: count + 1}]; !ok {
			break
		}
		count++
	}
	if count != len(layout.Numbers) {
		return 0
	}
	return count
}

// splitParts reads a group as a division of season 1 (episodes 1..count) into
// seasons 1..n, each named for its number and aired after a break, and returns
// the later parts. Specials subgroups are ignored.
func splitParts(g *tmdb.EpisodeGroup, count int) []core.SeasonSplit {
	var parts []core.SeasonSplit
	if g == nil || len(g.Groups) > maxSplitSeasons {
		return nil
	}
	offset := tmdb.GroupSeasonOffset(g)
	seasons := map[int][]tmdb.OrderedEpisode{}
	for _, sub := range g.Groups {
		if !slices.ContainsFunc(sub.Episodes, func(e tmdb.OrderedEpisode) bool { return e.SeasonNumber != 0 }) {
			continue
		}
		number := sub.Order + offset
		named := reSplitSeasonName.FindStringSubmatch(sub.Name)
		if named == nil || named[1] != strconv.Itoa(number) || seasons[number] != nil {
			return nil
		}
		seasons[number] = sub.Episodes
	}
	if len(seasons) < 2 {
		return nil
	}
	next := 1
	var aired time.Time
	titles := map[int]string{}
	for number := 1; number <= len(seasons); number++ {
		episodes := slices.Clone(seasons[number])
		if len(episodes) == 0 {
			return nil
		}
		slices.SortStableFunc(episodes, func(a, b tmdb.OrderedEpisode) int { return a.Order - b.Order })
		first := next
		if number > 1 {
			resumed, err := time.Parse(time.DateOnly, episodes[0].AirDate)
			if err != nil || aired.IsZero() || resumed.Sub(aired) < minSplitBreak {
				return nil
			}
		}
		for _, e := range episodes {
			if e.SeasonNumber != 1 || e.EpisodeNumber != next {
				return nil
			}
			titles[next] = e.Name
			next++
		}
		aired, _ = time.Parse(time.DateOnly, episodes[len(episodes)-1].AirDate)
		if number > 1 {
			parts = append(parts, core.SeasonSplit{Season: number, Offset: first - 1, Length: next - first, Titles: titles})
		}
	}
	if next-1 != count {
		return nil
	}
	return parts
}
