package app

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/plugins"
)

type scheduledLibrary struct {
	plugin, kind string
}

type libraryScheduleEntry struct {
	spec *core.Schedule
	open bool
	next time.Time
}

// Each node owns its client cache generation. A boundary only invalidates
// that local cache, with no shared writes or cluster broadcasts.
type librarySchedules struct {
	now      func() time.Time
	hostZone func() (*time.Location, bool)
	list     func(context.Context) ([]plugins.Record, error)
	libs     *libraries.Service
	log      *slog.Logger
	zone     atomic.Pointer[time.Location]

	mu         sync.Mutex
	schedules  map[scheduledLibrary]libraryScheduleEntry
	generation uint64
	lastClock  time.Time
	zoneSource string
	zoneLoaded bool
	zoneFile   os.FileInfo
	stop       func()
	afterFunc  func(time.Duration, func()) func()
	sequence   uint64
	retry      bool
	closed     bool
}

func (s *librarySchedules) localNow() time.Time {
	now := s.now()
	if zone := s.zone.Load(); zone != nil {
		return now.In(zone)
	}
	return now
}

func (s *librarySchedules) refresh() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refreshLocked()
}

func (s *librarySchedules) refreshLocked() {
	if s.closed || s.list == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	records, err := s.list(ctx)
	s.retry = err != nil
	if err != nil {
		s.log.Warn("read plugin library schedules", "err", err)
		return
	}
	schedules := make(map[scheduledLibrary]libraryScheduleEntry)
	for _, r := range records {
		if e := r.Manifest.EffectiveEther(); e != nil {
			for _, k := range e.Contributes.MediaKinds {
				if k.HasLibrary() && !k.Library.When.IsZero() {
					key := scheduledLibrary{r.ID, k.Key}
					entry := s.schedules[key]
					entry.spec = k.Library.When
					schedules[key] = entry
				}
			}
		}
	}
	visibilityChanged := len(schedules) != len(s.schedules)
	for key := range schedules {
		if _, ok := s.schedules[key]; !ok {
			visibilityChanged = true
			break
		}
	}
	s.schedules = schedules
	if len(schedules) != 0 && s.checkTimezone() {
		visibilityChanged = true
	}
	s.rearm(s.now(), true, visibilityChanged)
}

// check piggybacks on existing per-node housekeeping. In steady state it
// only checks the clock, timezone metadata and the library generation.
func (s *librarySchedules) check() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retry {
		s.refreshLocked()
	}
	if s.closed || len(s.schedules) == 0 {
		return
	}
	s.checkLocked()
}

func (s *librarySchedules) checkLocked() {
	now := s.now()
	changed := s.checkTimezone() || clockStepped(s.lastClock, now)
	if changed || s.generation != s.libs.Generation() {
		s.rearm(now, true, changed)
	}
	s.lastClock = now
}

func clockStepped(previous, now time.Time) bool {
	if previous.IsZero() {
		return false
	}
	drift := now.Round(0).Sub(previous.Round(0)) - now.Sub(previous)
	return drift > 2*time.Second || drift < -2*time.Second
}

// The standard library caches the process's Local location on first use.
// Refresh the timezone when the operating system or the TZ override changes.
func (s *librarySchedules) checkTimezone() bool {
	if s.hostZone == nil {
		return false
	}
	source, set := os.LookupEnv("TZ")
	if !set {
		if zone, changed := s.hostZone(); zone != nil {
			overridden := !s.zoneLoaded || s.zoneSource != "/etc/localtime"
			s.zoneSource, s.zoneFile, s.zoneLoaded = "/etc/localtime", nil, true
			if changed || overridden {
				s.zone.Store(zone)
				return true
			}
			return false
		}
	}
	source = strings.TrimPrefix(source, ":")
	path := source
	if !set {
		path = "/etc/localtime"
		source = path
	}
	if !filepath.IsAbs(path) && path != "" {
		path = filepath.Join("/usr/share/zoneinfo", path)
	}
	var info os.FileInfo
	if path != "" {
		info, _ = os.Stat(path)
	}
	if s.zoneLoaded && source == s.zoneSource && (info == nil && s.zoneFile == nil ||
		info != nil && s.zoneFile != nil && os.SameFile(info, s.zoneFile) && info.ModTime().Equal(s.zoneFile.ModTime())) {
		return false
	}
	var zone *time.Location
	if info != nil {
		if data, err := os.ReadFile(path); err == nil {
			zone, _ = time.LoadLocationFromTZData(source, data)
		}
	} else if set {
		if source == "" {
			zone = time.UTC
		} else {
			zone, _ = time.LoadLocation(source)
		}
	}
	s.zoneSource, s.zoneFile, s.zoneLoaded = source, info, true
	s.zone.Store(zone)
	return true
}

func (s *librarySchedules) rearm(raw time.Time, recalculate, invalidate bool) {
	s.stopTimer()
	now := raw
	if zone := s.zone.Load(); zone != nil {
		now = raw.In(zone)
	}
	var next time.Time
	for key, entry := range s.schedules {
		if recalculate || !entry.next.IsZero() && !entry.next.After(now) {
			open := entry.spec.Allows(now)
			invalidate = invalidate || entry.open != open
			entry.open = open
			entry.next = entry.spec.NextTransition(now)
			s.schedules[key] = entry
		}
		if !entry.next.IsZero() && (next.IsZero() || entry.next.Before(next)) {
			next = entry.next
		}
	}
	if invalidate {
		s.libs.Touch()
	}
	s.generation, s.lastClock = s.libs.Generation(), raw
	if next.IsZero() {
		return
	}
	sequence := s.sequence
	s.stop = s.afterFunc(next.Sub(s.now()), func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed || sequence != s.sequence {
			return
		}
		now := s.now()
		changed := s.checkTimezone() || clockStepped(s.lastClock, now)
		s.rearm(now, changed, changed)
	})
}

func (s *librarySchedules) stopTimer() {
	s.sequence++
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
}

func (s *librarySchedules) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.stopTimer()
}
