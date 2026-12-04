package livetv

import (
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	appAvailabilityLimit = 256
	appAvailabilityAge   = 30 * time.Second
)

type appAudience struct {
	app, rating string
	user        int64
	owner       bool
}

type appAvailabilityRevision struct {
	lineup, policy int64
}

type appAvailabilityEntry struct {
	revision     appAvailabilityRevision
	pending      bool
	checked      time.Time
	availability appAvailability
}

type appAvailability struct {
	visible     bool
	archiveDays int
}

type appAvailabilityCache struct {
	mu      sync.Mutex
	entries map[appAudience]*appAvailabilityEntry
	work    chan func()
}

// AppAvailability uses the same channel selection as the guide. A bounded
// background worker updates the per-app, per-viewer flag. Requests only read
// the revision row and cached flag. A server with channels is advertised
// while the first check for this revision is pending.
func (s *Service) AppAvailability(ctx context.Context, u *core.User) (bool, int) {
	// The cheap existence probe detects the first channel committed by a peer.
	if u == nil || (!s.hasChannels.Load() && !s.Enabled()) {
		return false, 0
	}
	var revision appAvailabilityRevision
	if err := s.o.DB.QueryRowContext(ctx, `SELECT c.generation, v.generation
		FROM livetv_channel_epoch c CROSS JOIN viewer_policy_epoch v WHERE c.id=1 AND v.id=1`).Scan(&revision.lineup, &revision.policy); err != nil {
		return true, 0
	}
	key := appAudience{app: core.LiveApp(ctx), user: u.ID, owner: u.IsOwner, rating: u.MaxContentRating}
	cache := &s.appAvailability
	cache.mu.Lock()
	defer cache.mu.Unlock()

	entry := cache.entries[key]
	if entry == nil || entry.revision != revision {
		if len(cache.entries) >= appAvailabilityLimit && entry == nil {
			for oldKey, old := range cache.entries {
				if !old.pending {
					delete(cache.entries, oldKey)
					break
				}
			}
			if len(cache.entries) >= appAvailabilityLimit {
				return true, 0
			}
		}
		entry = &appAvailabilityEntry{revision: revision, availability: appAvailability{visible: true}}
	}
	if !entry.pending && time.Since(entry.checked) >= appAvailabilityAge {
		viewer := *u
		select {
		case cache.work <- func() { s.updateAppAvailability(key, entry, &viewer) }:
			entry.pending = true
			cache.entries[key] = entry
		default:
		}
	}
	return entry.availability.visible, entry.availability.archiveDays
}

func (s *Service) updateAppAvailability(key appAudience, entry *appAvailabilityEntry, u *core.User) {
	ctx, cancel := context.WithTimeout(core.WithLiveApp(s.appAvailabilityContext, key.app), 10*time.Second)
	defer cancel()
	ctx, policy, err := s.withPolicy(ctx, u)
	var channels []Channel
	if err == nil && !policy.Disabled {
		channels, err = s.AllowedChannels(ctx, u)
	}
	var availability appAvailability
	if err == nil {
		availability.visible = len(channels) > 0
		for _, channel := range channels {
			availability.archiveDays = max(availability.archiveDays, channel.ArchiveDays())
		}
	}
	cache := &s.appAvailability
	cache.mu.Lock()
	entry.pending = false
	if err == nil {
		entry.checked = time.Now()
		entry.availability = availability
	}
	cache.mu.Unlock()
}

func (s *Service) runAppAvailability() {
	defer close(s.appAvailabilityDone)
	for s.appAvailabilityContext.Err() == nil {
		select {
		case <-s.appAvailabilityContext.Done():
			return
		case work := <-s.appAvailability.work:
			work()
		}
	}
}
