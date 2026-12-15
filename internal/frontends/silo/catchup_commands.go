package silo

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type catchUpCommandKey struct {
	id, device string
	viewer     int64
}

type catchUpCommandTable struct {
	mu      sync.Mutex
	entries map[catchUpCommandKey]*catchUpCommands
}

type catchUpCommands struct {
	mu sync.Mutex
	// users pins the entry while a handler holds or waits for its lock.
	users  int
	access frontend.SessionAccess

	sequence    uint64
	fingerprint string
	stopID      string // final position saved, release may still need to be retried
	stopSample  bool
	stopped     bool

	seeks map[[32]byte]catchUpSeekReceipt
}

// lockCatchUpCommands serializes progress, stop and seek for an owned tune.
// Completed stops remain replayable after the transport removes the tune.
func (i *instance) lockCatchUpCommands(access frontend.SessionAccess, id string) (*catchUpCommands, frontend.CatchUpInfo, func(), bool) {
	reader, ok := i.host.LiveTV.(frontend.CatchUpSessionReader)
	if !ok {
		return nil, frontend.CatchUpInfo{}, nil, false
	}
	key := catchUpCommandKey{id: id, device: access.Device.ID, viewer: access.Viewer.ID}
	table := &i.catchUpCommands
	table.mu.Lock()
	entry := table.entries[key]
	if entry == nil {
		if _, ok := reader.LibraryCatchUpSession(access, id); !ok {
			table.mu.Unlock()
			return nil, frontend.CatchUpInfo{}, nil, false
		}
		// Reclaim inactive entries on demand. Never discard ordering from a
		// live tune or evict an entry in use by a concurrent command.
		const maxEntries = 4096
		if len(table.entries) >= maxEntries {
			for old, candidate := range table.entries {
				if candidate.users == 0 {
					if _, live := reader.LibraryCatchUpSession(candidate.access, old.id); !live || candidate.stopped {
						delete(table.entries, old)
					}
				}
			}
			if len(table.entries) >= maxEntries {
				table.mu.Unlock()
				return nil, frontend.CatchUpInfo{}, func() {}, true
			}
		}
		entry = &catchUpCommands{access: access}
		if table.entries == nil {
			table.entries = make(map[catchUpCommandKey]*catchUpCommands)
		}
		table.entries[key] = entry
	}
	entry.users++
	table.mu.Unlock()
	entry.mu.Lock()
	info, live := reader.LibraryCatchUpSession(access, id)
	if !live {
		info = frontend.CatchUpInfo{}
	}
	release := func() {
		entry.mu.Unlock()
		table.mu.Lock()
		entry.users--
		table.mu.Unlock()
	}
	return entry, info, release, true
}

func (i *instance) reportCatchUp(ctx context.Context, access frontend.SessionAccess, id string, entry *catchUpCommands, info frontend.CatchUpInfo, sample frontend.ProgressSample, stop bool, stopID string) (frontend.ReportOutcome, error) {
	if entry == nil {
		return "", frontend.ErrNotAvailable
	}
	hasSample := sample.Sequence != 0
	fingerprint := frontend.ProgressFingerprint(sample)
	if entry.stopID != "" {
		if !stop || stopID != entry.stopID || hasSample != entry.stopSample ||
			(hasSample && (sample.Sequence != entry.sequence || fingerprint != entry.fingerprint)) {
			return frontend.ReportConflict, nil
		}
		if entry.stopped {
			return frontend.ReportReplayed, nil
		}
	} else {
		if info.ID == "" {
			return "", frontend.ErrNotFound
		}
		if hasSample {
			outcome := frontend.CompareProgressReceipt(entry.sequence, sample.Sequence, entry.fingerprint, fingerprint)
			if outcome != frontend.ReportApplied && !(stop && outcome == frontend.ReportReplayed) {
				return outcome, nil
			}
			position := time.Duration(sample.PositionSeconds * float64(time.Second))
			if !frontend.CatchUpProgressInRange(position, info.End.Sub(info.Start)) {
				return "", frontend.ErrInvalidCatchUpRange
			}
			archive, ok := i.host.LiveTV.(frontend.LiveCatchUp)
			if !ok {
				return "", frontend.ErrNotAvailable
			}
			if err := archive.TouchLiveSession(ctx, access.Viewer, id); err != nil {
				return "", err
			}
			if err := i.writeCatchUpSample(ctx, access.Viewer, info, sample); err != nil {
				return "", err
			}
			entry.sequence, entry.fingerprint = sample.Sequence, fingerprint
		}
		if !stop {
			return frontend.ReportApplied, nil
		}
		entry.stopID, entry.stopSample = stopID, hasSample
	}
	if err := i.host.LiveTV.Stop(ctx, id, access.Viewer); err != nil && !errors.Is(err, frontend.ErrNotFound) {
		return "", err
	}
	entry.stopped = true
	return frontend.ReportApplied, nil
}

type catchUpSeekReceipt struct {
	fingerprint [32]byte
	info        frontend.CatchUpInfo
	position    float64
}
