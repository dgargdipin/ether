package livetv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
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
	check        *appAvailabilityCheck
	checked      time.Time
	availability appAvailability
}

type appAvailabilityCheck struct {
	done chan struct{}
	err  error
}

type appAvailability struct {
	visible      bool
	archiveDays  int
	homeIDs      []string
	homeRevision string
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
	a := s.appAvailabilityFor(ctx, u)
	return a.visible, a.archiveDays
}

const homeChannelLimit = 51 // Home snapshot cap of 50 plus continuation probe.

// HomeOnNow rechecks current admission and airings for the bounded selection
// prepared by the availability worker. The request never builds a lineup.
func (s *Service) HomeOnNow(ctx context.Context, u *core.User, now, until time.Time, limit int) ([]Channel, []Programme, error) {
	ids := s.appAvailabilityFor(ctx, u).homeIDs
	return s.OnNowForIDs(ctx, u, now, until, ids[:min(max(limit, 0), len(ids))])
}

// HomeOnNowRevision invalidates persisted Home rows when the worker publishes
// a new selection. A cold or invalidated selection has an empty revision.
func (s *Service) HomeOnNowRevision(ctx context.Context, u *core.User) string {
	return s.appAvailabilityFor(ctx, u).homeRevision
}

func (s *Service) appAvailabilityFor(ctx context.Context, u *core.User) appAvailability {
	if u == nil {
		return appAvailability{}
	}
	key := availabilityAudience(ctx, u)
	value, _ := reqmemo.Do(ctx, fmt.Sprintf("livetv-app:%+v", key), func() (appAvailability, error) {
		value, _, _ := s.readAppAvailability(ctx, u, key)
		return value, nil
	})
	return value
}

func availabilityAudience(ctx context.Context, u *core.User) appAudience {
	return appAudience{app: core.LiveApp(ctx), user: u.ID, owner: u.IsOwner, rating: u.MaxContentRating}
}

// WaitForAppAvailability joins the background check for the current app and
// viewer. Request handlers use AppAvailability to read without waiting.
func (s *Service) WaitForAppAvailability(ctx context.Context, u *core.User) error {
	if u == nil {
		return nil
	}
	key := availabilityAudience(ctx, u)
	for {
		_, check, err := s.readAppAvailability(ctx, u, key)
		if check == nil || err != nil {
			return err
		}
		select {
		case <-check.done:
			if check.err != nil && !errors.Is(check.err, core.ErrPreparing) {
				return check.err
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-s.appAvailabilityDone:
			return context.Canceled
		}
	}
}

func (s *Service) readAppAvailability(ctx context.Context, u *core.User, key appAudience) (appAvailability, *appAvailabilityCheck, error) {
	// The cheap existence probe detects the first channel committed by a peer.
	if !s.hasChannels.Load() && !s.enabled(ctx) {
		return appAvailability{}, nil, ctx.Err()
	}
	var revision appAvailabilityRevision
	if err := s.o.DB.QueryRowContext(ctx, `SELECT c.generation, v.generation
		FROM livetv_channel_epoch c CROSS JOIN viewer_policy_epoch v WHERE c.id=1 AND v.id=1`).Scan(&revision.lineup, &revision.policy); err != nil {
		return appAvailability{visible: true}, nil, err
	}
	cache := &s.appAvailability
	cache.mu.Lock()
	defer cache.mu.Unlock()

	entry := cache.entries[key]
	if entry == nil || entry.revision != revision {
		if entry != nil && entry.check != nil {
			return appAvailability{visible: true}, entry.check, nil
		}
		if len(cache.entries) >= appAvailabilityLimit && entry == nil {
			for oldKey, old := range cache.entries {
				if old.check == nil {
					delete(cache.entries, oldKey)
					break
				}
			}
			if len(cache.entries) >= appAvailabilityLimit {
				return appAvailability{visible: true}, nil, core.ErrPreparing
			}
		}
		entry = &appAvailabilityEntry{revision: revision, availability: appAvailability{visible: true}}
	}
	if entry.check == nil && time.Since(entry.checked) >= appAvailabilityAge {
		viewer := *u
		check := &appAvailabilityCheck{done: make(chan struct{})}
		select {
		case cache.work <- func() { s.updateAppAvailability(key, entry, check, &viewer) }:
			entry.check = check
			cache.entries[key] = entry
		default:
			return entry.availability, nil, core.ErrPreparing
		}
	}
	return entry.availability, entry.check, nil
}

func (s *Service) updateAppAvailability(key appAudience, entry *appAvailabilityEntry, check *appAvailabilityCheck, u *core.User) {
	ctx, cancel := context.WithTimeout(core.WithLiveApp(s.appAvailabilityContext, key.app), 10*time.Second)
	defer cancel()
	ctx, policy, err := s.withPolicy(ctx, u)
	var homeIDs []string
	var homeReady bool
	if err == nil && key.app == "vela" && !policy.Disabled {
		now := s.o.Now()
		home, _, homeErr := s.OnNowN(ctx, u, now, now.Add(24*time.Hour), homeChannelLimit)
		homeReady = homeErr == nil
		for _, c := range home {
			homeIDs = append(homeIDs, c.ID)
		}
	}

	var channels []Channel
	if err == nil && !policy.Disabled {
		channels, err = s.AllowedChannels(ctx, u)
	}
	var archiveDays int
	for _, channel := range channels {
		archiveDays = max(archiveDays, channel.ArchiveDays())
	}
	cache := &s.appAvailability
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry.check = nil
	check.err = err
	defer close(check.done)
	if err == nil {
		entry.availability.visible = len(channels) > 0
		entry.availability.archiveDays = archiveDays
	}
	if homeReady {
		entry.availability.homeIDs = homeIDs
		entry.availability.homeRevision = ""
		if len(homeIDs) > 0 {
			sum := sha256.Sum256([]byte(strings.Join(homeIDs, "\x00")))
			entry.availability.homeRevision = hex.EncodeToString(sum[:])
			entry.availability.visible = true
		}
	}
	if err == nil || homeReady {
		entry.checked = time.Now()
	}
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
