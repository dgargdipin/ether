package sessions

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

const rangeIdleTimeout = 10 * time.Second

func (b *Broker) expireRangeSessions() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	now := b.deps.Now()
	var idle []string
	type redirectedCheck struct {
		binding string
		playID  string
	}
	var redirected []redirectedCheck
	for binding, entry := range b.lazySessions {
		s := b.sessions[entry.id]
		if s == nil {
			if !entry.idleSince.IsZero() || entry.redirected {
				delete(b.lazySessions, binding)
			}
			continue
		}
		if len(b.lazyTransfers[entry.id]) != 0 {
			continue
		}
		if entry.redirected {
			redirected = append(redirected, redirectedCheck{binding: binding, playID: s.playID})
			continue
		}
		if !entry.idleSince.IsZero() && now.Sub(entry.idleSince) >= rangeIdleTimeout {
			idle = append(idle, binding)
		}
	}
	b.mu.Unlock()
	if b.deps.Playback != nil {
		for _, item := range redirected {
			if ps, ok := b.deps.Playback.Session(item.playID); !ok || ps == nil {
				idle = append(idle, item.binding)
			}
		}
	}
	for _, binding := range idle {
		b.expireRangeSession(binding)
	}
}

func (b *Broker) expireRangeSession(binding string) {
	// A new range holds this gate from session lookup through transfer
	// registration. Retirement must either win before lookup or see the read.
	unlock, ok := b.gates.TryAcquire("lazy/" + binding)
	if !ok {
		return
	}
	defer unlock()
	b.mu.Lock()
	entry := b.lazySessions[binding]
	s := b.sessions[entry.id]
	if b.closed || s == nil || len(b.lazyTransfers[entry.id]) != 0 {
		b.mu.Unlock()
		return
	}
	redirected := entry.redirected
	playID := s.playID
	if !redirected && (entry.idleSince.IsZero() || b.deps.Now().Sub(entry.idleSince) < rangeIdleTimeout) {
		b.mu.Unlock()
		return
	}
	owner := ownerGateKey(s.public.ViewerID, s.clientID)
	b.mu.Unlock()
	if redirected {
		if b.deps.Playback == nil {
			return
		}
		if ps, ok := b.deps.Playback.Session(playID); ok && ps != nil {
			return
		}
	}
	unlockOwner, ok := b.gates.TryAcquire(owner)
	if !ok {
		return
	}
	defer unlockOwner()
	ctx, cancel := context.WithTimeout(context.Background(), b.lazyCleanupWait)
	defer cancel()
	if err := b.stopLocked(ctx, s); err != nil {
		if b.deps.OnEventError != nil {
			b.deps.OnEventError(err)
		}
		return
	}
	b.mu.Lock()
	delete(b.lazySessions, binding)
	b.mu.Unlock()
}

// retireOtherItemsForStart handles MediaBrowser starts that did not go through
// a player Open. The caller holds the device's owner gate.
func (b *Broker) retireOtherItemsForStart(ctx context.Context, a frontend.SessionAccess, viewerID int64, item core.RatingKey) error {
	if b.cluster != nil {
		if err := b.cluster.store.retireOtherItems(ctx, viewerID, a.Protocol, a.Device.ID, item); err != nil {
			return err
		}
	}
	b.mu.Lock()
	var outgoing []*brokerSession
	for _, s := range b.sessions {
		if s.public.ViewerID == viewerID && s.public.Protocol == a.Protocol && s.public.Device.ID == a.Device.ID && s.public.Item != item {
			outgoing = append(outgoing, s)
		}
	}
	b.mu.Unlock()
	for _, s := range outgoing {
		if err := b.stopLocked(ctx, s); err != nil {
			return err
		}
	}
	return nil
}
