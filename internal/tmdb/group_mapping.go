package tmdb

import (
	"cmp"
	"errors"
	"iter"
	"math"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

var errInvalidGroup = errors.New("invalid episode order")

// GroupEpisode relates provider identity and aired coordinates to an alternate
// order. A special is identified by its aired season, even in a mixed group.
type GroupEpisode struct {
	ID             int64
	Aired          core.EpisodeNumber
	Number         core.EpisodeNumber
	Absolute       int
	Special        bool
	Name           string
	Overview       string
	AirDate        string
	StillPath      string
	RuntimeMinutes int
}

type GroupSeason struct {
	ID       string
	Name     string
	Number   int
	Specials bool
	episodes []GroupEpisode
}

func (s GroupSeason) EpisodeCount() int { return len(s.episodes) }

func (s GroupSeason) Episodes() iter.Seq[GroupEpisode] { return slices.Values(s.episodes) }

// GroupMapping is an immutable, validated projection of a TMDB episode group.
type GroupMapping struct {
	seasons  []GroupSeason
	bySeason map[int]int
	byID     map[int64]*GroupEpisode
	byAired  map[core.EpisodeNumber]*GroupEpisode
	byNumber map[core.EpisodeNumber]*GroupEpisode
}

func (m *GroupMapping) Seasons() iter.Seq[GroupSeason] { return slices.Values(m.seasons) }

func (m *GroupMapping) Season(number int) (GroupSeason, bool) {
	i, ok := m.bySeason[number]
	if !ok {
		return GroupSeason{}, false
	}
	return m.seasons[i], true
}

func (m *GroupMapping) ByID(id int64) (GroupEpisode, bool) {
	return groupEpisode(m.byID[id])
}

func (m *GroupMapping) ByAired(number core.EpisodeNumber) (GroupEpisode, bool) {
	return groupEpisode(m.byAired[number])
}

func (m *GroupMapping) ByNumber(number core.EpisodeNumber) (GroupEpisode, bool) {
	return groupEpisode(m.byNumber[number])
}

func groupEpisode(ep *GroupEpisode) (GroupEpisode, bool) {
	if ep == nil {
		return GroupEpisode{}, false
	}
	return *ep, true
}

func NormalizeEpisodeGroup(g *EpisodeGroup) (*GroupMapping, error) {
	if g == nil || len(g.Groups) > 999 {
		return nil, errInvalidGroup
	}
	m := &GroupMapping{
		bySeason: make(map[int]int, len(g.Groups)),
		byID:     make(map[int64]*GroupEpisode),
		byAired:  make(map[core.EpisodeNumber]*GroupEpisode),
		byNumber: make(map[core.EpisodeNumber]*GroupEpisode),
	}
	offset := GroupSeasonOffset(g)
	groups := slices.Clone(g.Groups)
	slices.SortStableFunc(groups, func(a, b EpisodeSubgroup) int { return cmp.Compare(a.Order, b.Order) })
	absoluteOffset := 0
	for _, sub := range groups {
		if sub.Order < 0 || sub.Order > math.MaxInt-offset {
			return nil, errInvalidGroup
		}
		season := GroupSeason{ID: sub.ID, Name: sub.Name, Number: sub.Order + offset, Specials: specialsSubgroup(sub)}
		if _, exists := m.bySeason[season.Number]; exists {
			return nil, errInvalidGroup
		}
		// Preallocate so all indexes can reference the same immutable rows.
		season.episodes = make([]GroupEpisode, 0, len(sub.Episodes))
		episodes := slices.Clone(sub.Episodes)
		slices.SortStableFunc(episodes, func(a, b OrderedEpisode) int { return cmp.Compare(a.Order, b.Order) })
		lastAbsolute := absoluteOffset
		for _, e := range episodes {
			if e.ID < 0 || e.SeasonNumber < 0 || e.EpisodeNumber < 0 || e.Order < 0 || e.Order == math.MaxInt {
				return nil, errInvalidGroup
			}
			row := GroupEpisode{
				ID: e.ID, Aired: core.EpisodeNumber{Season: e.SeasonNumber, Episode: e.EpisodeNumber},
				Number:  core.EpisodeNumber{Season: season.Number, Episode: e.Order + 1},
				Special: e.SeasonNumber == 0, Name: e.Name, Overview: e.Overview, AirDate: e.AirDate, StillPath: e.StillPath,
			}
			if e.Runtime != nil {
				row.RuntimeMinutes = *e.Runtime
			}
			if _, exists := m.byAired[row.Aired]; exists {
				return nil, errInvalidGroup
			}
			if _, exists := m.byNumber[row.Number]; exists {
				return nil, errInvalidGroup
			}
			// Preserve sparse provider positions. An absolute order that spans
			// several subgroups continues after the previous regular number.
			if g.Type == 2 && !row.Special {
				if row.Number.Episode > math.MaxInt-absoluteOffset {
					return nil, errInvalidGroup
				}
				row.Absolute = absoluteOffset + row.Number.Episode
				lastAbsolute = row.Absolute
			}
			// Old cached groups may omit IDs. Their aired coordinates still
			// identify each episode, and duplicate supplied IDs are invalid.
			if row.ID > 0 {
				if _, exists := m.byID[row.ID]; exists {
					return nil, errInvalidGroup
				}
			}
			season.episodes = append(season.episodes, row)
			stored := &season.episodes[len(season.episodes)-1]
			if row.ID > 0 {
				m.byID[row.ID] = stored
			}
			m.byAired[row.Aired] = stored
			m.byNumber[row.Number] = stored
		}
		absoluteOffset = lastAbsolute
		m.bySeason[season.Number] = len(m.seasons)
		m.seasons = append(m.seasons, season)
	}
	return m, nil
}
