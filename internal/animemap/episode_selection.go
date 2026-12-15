package animemap

import (
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

const nonEpisodic = 2

func entryKindRank(kind string) int {
	switch kind {
	case "TV":
		return 0
	case "ONA", "OVA":
		return 1
	default:
		return nonEpisodic
	}
}

// EpisodicKind reports whether an entry can own episodes of a numbered season.
func EpisodicKind(kind string) bool { return entryKindRank(kind) < nonEpisodic }

type episodeSelection struct {
	entries []Entry
	ids     map[string]int64
	offsets map[int]struct{}
	offset  int
	episode int
	whole   bool
}

// SeasonEpisodeEntries returns compatible records for naming a numbered
// season's entry. Whole-series records only supply database IDs.
func SeasonEpisodeEntries(entries []Entry, req core.SearchRequest) []Entry {
	result := selectEpisode(entries, req)
	if result.whole {
		return nil
	}
	return result.entries
}

func selectEpisode(entries []Entry, req core.SearchRequest) episodeSelection {
	if req.Type != core.TypeEpisode || req.Season <= 0 || req.Episode <= 0 || req.EffectiveEpisodeOrder().Kind != core.OrderAired {
		return episodeSelection{}
	}
	absolute := req.AbsoluteEpisode
	if absolute <= 0 && req.Season == 1 {
		absolute = req.Episode
	}
	// Choose the authoritative tier before examining offsets or database IDs.
	// A gap or ambiguity in that tier must not select a different identity.
	tiers := [...]struct {
		season  int
		episode int
		fribb   bool
	}{
		{req.Season, req.Episode, true},
		{-1, absolute, true},
		{req.Season, req.Episode, false},
		{-1, absolute, false},
	}
	for _, tier := range tiers {
		if tier.episode <= 0 {
			continue
		}
		rank := nonEpisodic
		for _, e := range entries {
			if e.Fribb == tier.fribb && e.Season == tier.season {
				rank = min(rank, entryKindRank(e.Kind))
			}
		}
		if rank < nonEpisodic {
			return selectEpisodeTier(entries, tier.season, tier.episode, rank, tier.fribb)
		}
	}
	return episodeSelection{}
}

func selectEpisodeTier(entries []Entry, season, episode, rank int, fribb bool) episodeSelection {
	whole := season < 0
	offsets := make(map[int]struct{})
	best := -1
	var tied []Entry
	for _, e := range entries {
		if e.Fribb != fribb || e.Season != season || entryKindRank(e.Kind) != rank {
			continue
		}
		offset := e.Offset
		if whole {
			offset = 0 // Anime database IDs for whole-series records use absolute numbers.
		}
		if offset < 0 || offset >= episode {
			continue
		}
		offsets[offset] = struct{}{}
		if offset > best {
			best, tied = offset, tied[:0]
		}
		if offset == best {
			tied = append(tied, e)
		}
	}
	if len(tied) == 0 {
		return episodeSelection{}
	}
	if !whole {
		for _, e := range entries {
			if e.Fribb != fribb || e.Season != season || !EpisodicKind(e.Kind) {
				continue
			}
			if e.Offset == best && e.Kind != tied[0].Kind {
				return episodeSelection{} // Conflicting release kinds at the same boundary.
			}
			if entryKindRank(e.Kind) == rank && e.Offset >= 0 && e.Offset < best && e.EpisodeCount >= episode-e.Offset {
				return episodeSelection{} // An earlier part still covers this episode.
			}
		}
	}
	relative := episode - best
	ids := compatibleEpisodeIDs(tied, relative)
	if ids == nil {
		return episodeSelection{} // Conflicting identity or episode length.
	}
	if fribb && !whole {
		primary := tied
		for _, e := range entries {
			if !e.Fribb && e.Season == season && e.Offset == best && e.Kind == tied[0].Kind && sharesEpisodeID(ids, e.IDs) {
				tied = append(tied, e)
			}
		}
		if len(tied) > len(primary) {
			if merged := compatibleEpisodeIDs(tied, relative); merged != nil {
				ids = merged
			} else {
				tied = primary
			}
		}
	}
	return episodeSelection{entries: tied, ids: ids, offsets: offsets, offset: best, episode: relative, whole: whole}
}

func sharesEpisodeID(a, b map[string]int64) bool {
	for db, id := range a {
		if id > 0 && b[db] == id {
			return true
		}
	}
	return false
}

func compatibleEpisodeIDs(tied []Entry, episode int) map[string]int64 {
	ids := make(map[string]int64)
	count := 0
	for i := range tied {
		if i > 0 {
			j := slices.IndexFunc(tied[i:], func(e Entry) bool { return sharesEpisodeID(ids, e.IDs) })
			if j < 0 {
				return nil
			}
			tied[i], tied[i+j] = tied[i+j], tied[i]
		}
		e := tied[i]
		if e.Kind != tied[0].Kind || e.EpisodeCount > 0 && (episode > e.EpisodeCount || count > 0 && count != e.EpisodeCount) {
			return nil
		}
		count = max(count, e.EpisodeCount)
		for db, id := range e.IDs {
			if id <= 0 {
				continue
			}
			if ids[db] > 0 && ids[db] != id {
				return nil
			}
			ids[db] = id
		}
	}
	return ids
}
