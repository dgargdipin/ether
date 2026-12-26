package core

import (
	"context"
	"maps"
	"time"
)

// StepAsideOfflineCutoff is the latest outage start that suspends hiding.
func StepAsideOfflineCutoff(now time.Time) int64 {
	return now.Add(-24 * time.Hour).Unix()
}

// StepAsideHeld is the immutable inventory published by external-server sync.
type StepAsideHeld struct {
	Rev          uint64
	Movies       map[RatingKey]struct{}
	Episodes     map[RatingKey]struct{}
	Shows        []RatingKey
	EpisodeShows map[RatingKey]RatingKey
	ShowCopies   map[RatingKey]map[int64]StepAsideShowCopy
}

type StepAsideShowCopy struct {
	Episodes map[RatingKey]struct{}
}

func AddStepAsideEpisode(copies map[RatingKey]map[int64]StepAsideShowCopy, server int64, show, episode RatingKey) {
	servers := copies[show]
	if servers == nil {
		servers = make(map[int64]StepAsideShowCopy)
		copies[show] = servers
	}
	copy := servers[server]
	if copy.Episodes == nil {
		copy.Episodes = make(map[RatingKey]struct{})
	}
	copy.Episodes[episode] = struct{}{}
	servers[server] = copy
}

// StepAsideAired is the catalogue's current episode order, indexed by watch key.
type StepAsideAired map[RatingKey]EpisodeCoordinate

type EpisodeCoordinate struct {
	Season  int
	Episode int
}

type StepAsideCounts struct {
	Aired       int
	Held        int
	provisional bool
}

func (c StepAsideCounts) Complete() bool { return !c.provisional && c.Aired > 0 && c.Aired == c.Held }

type StepAsideSchedule struct {
	Aired StepAsideAired
	Next  int64
	// Provisional means an aired season's full episode list is still missing.
	Provisional bool
	// Specials holds selected season-zero keys, including episodes without an air date.
	Specials map[RatingKey]struct{}
}

func (s StepAsideSchedule) UsesSpecials(copy StepAsideShowCopy) bool {
	for key := range copy.Episodes {
		if _, ok := s.Specials[key]; ok {
			return true
		}
		if coord, ok := s.Aired[key]; ok && coord.Season == 0 {
			return true
		}
	}
	return false
}

func (s StepAsideSchedule) Counts(copy StepAsideShowCopy) StepAsideCounts {
	counts := StepAsideCounts{provisional: s.Provisional}
	specials := s.UsesSpecials(copy)
	for key, coord := range s.Aired {
		if coord.Season == 0 && !specials {
			continue
		}
		counts.Aired++
		if _, ok := copy.Episodes[key]; ok {
			counts.Held++
		}
	}
	return counts
}

// BestCopy ranks complete copies first. It prefers the requested complete
// copy and otherwise uses the held fraction and server ID to break ties.
func (s StepAsideSchedule) BestCopy(copies map[int64]StepAsideShowCopy, preferred int64) (int64, StepAsideCounts) {
	var bestID int64
	var best StepAsideCounts
	for id, copy := range copies {
		counts := s.Counts(copy)
		if bestID == 0 || betterStepAsideCopy(id, counts, bestID, best, preferred) {
			bestID, best = id, counts
		}
	}
	return bestID, best
}

func betterStepAsideCopy(id int64, counts StepAsideCounts, bestID int64, best StepAsideCounts, preferred int64) bool {
	if counts.Complete() != best.Complete() {
		return counts.Complete()
	}
	if counts.Complete() && (id == preferred || bestID == preferred) {
		return id == preferred
	}
	if (counts.Aired == 0) != (best.Aired == 0) {
		return counts.Aired != 0
	}
	if a, b := int64(counts.Held)*int64(best.Aired), int64(best.Held)*int64(counts.Aired); a != b {
		return a > b
	}
	return id < bestID
}

type StepAsideCatalogue interface {
	StepAsideAiredEpisodes(context.Context, []RatingKey) (map[RatingKey]StepAsideSchedule, error)
	StepAsideEpisodeVersions(context.Context, []RatingKey) (map[RatingKey]uint64, error)
}

type stepAsideShowIndex struct {
	version  uint64
	schedule StepAsideSchedule
	copies   map[int64]StepAsideShowCopy
	counts   map[int64]StepAsideCounts
}

// StepAsideTVIndex is owned by one background worker. A sync revision compares
// copies per show, while catalogue writes and air dates refresh only the
// affected schedules. Published decisions never scan episode inventories.
type StepAsideTVIndex struct {
	shows map[RatingKey]stepAsideShowIndex
	rev   uint64
	now   int64
}

func (i *StepAsideTVIndex) Refresh(ctx context.Context, cat StepAsideCatalogue, held StepAsideHeld, now int64) (map[RatingKey]struct{}, error) {
	versions, err := cat.StepAsideEpisodeVersions(ctx, held.Shows)
	if err != nil {
		return nil, err
	}
	var due []RatingKey
	for _, show := range held.Shows {
		entry, ok := i.shows[show]
		if !ok || entry.version != versions[show] || (entry.schedule.Next != 0 && entry.schedule.Next <= now) || now < i.now {
			due = append(due, show)
		}
	}
	var schedules map[RatingKey]StepAsideSchedule
	if len(due) != 0 {
		schedules, err = cat.StepAsideAiredEpisodes(ctx, due)
		if err != nil {
			return nil, err
		}
	}
	if i.shows == nil {
		i.shows = make(map[RatingKey]stepAsideShowIndex)
	}
	for _, show := range due {
		i.shows[show] = stepAsideShowIndex{version: versions[show], schedule: schedules[show]}
	}
	for show := range i.shows {
		if len(held.ShowCopies[show]) == 0 {
			delete(i.shows, show)
		}
	}
	full := make(map[RatingKey]struct{})
	for show, copies := range held.ShowCopies {
		entry := i.shows[show]
		if entry.counts == nil || (i.rev != held.Rev && !maps.EqualFunc(entry.copies, copies, equalStepAsideCopy)) {
			entry.counts = make(map[int64]StepAsideCounts, len(copies))
			for id, copy := range copies {
				entry.counts[id] = entry.schedule.Counts(copy)
			}
		}
		entry.copies = copies
		i.shows[show] = entry
		for _, counts := range entry.counts {
			if counts.Complete() {
				full[show] = struct{}{}
				break
			}
		}
	}
	i.rev, i.now = held.Rev, now
	return full, nil
}

func equalStepAsideCopy(a, b StepAsideShowCopy) bool {
	return maps.Equal(a.Episodes, b.Episodes)
}
