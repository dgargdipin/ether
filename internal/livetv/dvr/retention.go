package dvr

import (
	"sort"
	"time"
)

// WatchedFunc reports whether a recording was watched, and when. Nil means
// watch state is unknown, so "until watched" recordings are kept.
type WatchedFunc func(Recording) (bool, time.Time)

// watchedGrace keeps a watched recording a day so a viewer can go back.
const watchedGrace = 24 * time.Hour

// RetentionBatchSize bounds each database page of retention candidates.
const RetentionBatchSize = 64

// RetentionPolicy evaluates one keep rule at a fixed instant.
type RetentionPolicy struct {
	Keep Keep
	Now  time.Time
}

func (p RetentionPolicy) DayCutoff() time.Time {
	return p.Now.AddDate(0, 0, -p.Keep.N)
}

func (p RetentionPolicy) Expired(r Recording, newer int, watched bool, viewedAt time.Time) bool {
	switch p.Keep.Mode {
	case KeepLatest:
		return newer >= p.Keep.N
	case KeepDays:
		return r.Created.UnixMilli() < p.DayCutoff().UnixMilli()
	case KeepUntilWatched:
		return watched && viewedAt.Before(p.Now.Add(-watchedGrace))
	default:
		return false
	}
}

func WatchedState(watched WatchedFunc, r Recording) (bool, time.Time) {
	if watched == nil {
		return false, time.Time{}
	}
	return watched(r)
}

// The in-memory order uses the same precision and tie-breaker as SQL.
// Latest retention uses the reverse order.
const retentionOldestSQL = "created_ms ASC,id ASC"
const retentionNewestSQL = "created_ms DESC,id DESC"

func olderRecording(a, b Recording) bool {
	if ams, bms := a.Created.UnixMilli(), b.Created.UnixMilli(); ams != bms {
		return ams < bms
	}
	return a.ID < b.ID
}

// Retention splits recordings into those their rule's keep policy has
// expired and, in eviction order, those that may go when space is needed.
// Recordings in progress, protected ones and those whose rule keeps all
// are never returned. A one-off (no rule) is kept until space is needed.
func Retention(recs []Recording, rules map[string]Rule, watched WatchedFunc, now time.Time) (expired, evictable []Recording) {
	byRule := map[string][]Recording{}
	for _, r := range recs {
		if (r.Status != JobCompleted && r.Status != JobPartial) || r.Protect {
			continue
		}
		byRule[r.RuleID] = append(byRule[r.RuleID], r)
	}
	type candidate struct {
		rec     Recording
		watched bool
	}
	var spare []candidate
	for ruleID, list := range byRule {
		keep := Keep{Mode: KeepUntilSpace}
		if rule, ok := rules[ruleID]; ok && ruleID != "" {
			keep = rule.Keep
		}
		if keep.Mode == KeepAll {
			continue
		}
		policy := RetentionPolicy{Keep: keep, Now: now}
		sort.Slice(list, func(i, j int) bool { return olderRecording(list[j], list[i]) })
		for i, r := range list {
			seen, at := WatchedState(watched, r)
			if policy.Expired(r, i, seen, at) {
				expired = append(expired, r)
				continue
			}
			spare = append(spare, candidate{rec: r, watched: seen})
		}
	}
	// Watched recordings go before unwatched ones, oldest first.
	sort.Slice(spare, func(i, j int) bool {
		if spare[i].watched != spare[j].watched {
			return spare[i].watched
		}
		return olderRecording(spare[i].rec, spare[j].rec)
	})
	sort.Slice(expired, func(i, j int) bool { return olderRecording(expired[i], expired[j]) })
	for _, c := range spare {
		evictable = append(evictable, c.rec)
	}
	return expired, evictable
}

// UsedBytes is the size of every stored recording.
func UsedBytes(recs []Recording) int64 {
	var n int64
	for _, r := range recs {
		n += r.SizeBytes
	}
	return n
}
