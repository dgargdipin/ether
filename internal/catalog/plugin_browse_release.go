package catalog

import (
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
)

// FlatPluginBrowseRules describes direct visibility for flat plugin titles.
// Owner overrides may bypass a catalogue rule and require the full evaluator.
func (c *Catalog) FlatPluginBrowseRules(u *core.User) (*libraryfilter.Filter, time.Time, time.Time, bool) {
	if c == nil || u == nil || c.hasOwnerIncludes() {
		return nil, time.Time{}, time.Time{}, false
	}
	oldest, upcoming := c.PluginBrowseReleaseTimes()
	return c.viewerFilter(u.ID, true), oldest, upcoming, true
}

// PluginBrowseReleaseTimes returns the two clock-dependent inputs to direct
// digital visibility: cinema age admission and optional upcoming visibility.
func (c *Catalog) PluginBrowseReleaseTimes() (oldest, upcoming time.Time) {
	cfg := c.config()
	if cfg.ReleaseMode != config.ModeDigital {
		return time.Time{}, time.Time{}
	}
	now := c.now()
	if cfg.ShowUpcomingMovies {
		upcoming = now
	}
	return now.Add(-homeReleaseAge), upcoming
}

// PluginBrowseDeadline converts the next stored dates to the wall clock
// instants at which direct visibility changes.
func PluginBrowseDeadline(home, cinema int64) time.Time {
	var until time.Time
	if home > 0 {
		// Cinema-age admission is strict: a release exactly 120 days old
		// enters immediately after that instant.
		until = time.Unix(home, 0).Add(homeReleaseAge + time.Nanosecond)
	}
	if cinema > 0 {
		next := time.Unix(cinema, 0)
		if until.IsZero() || next.Before(until) {
			until = next
		}
	}
	return until
}
