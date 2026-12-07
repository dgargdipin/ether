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
	for binding, entry := range b.lazySessions {
		if entry.idleSince.IsZero() {
			continue
		}
		if b.sessions[entry.id] == nil {
			delete(b.lazySessions, binding)
		} else if len(b.lazyTransfers[entry.id]) == 0 && now.Sub(entry.idleSince) >= rangeIdleTimeout {
			idle = append(idle, binding)
		}
	}
	b.mu.Unlock()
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
	if b.closed || s == nil || entry.idleSince.IsZero() || len(b.lazyTransfers[entry.id]) != 0 || b.deps.Now().Sub(entry.idleSince) < rangeIdleTimeout {
		b.mu.Unlock()
		return
	}
	owner := ownerGateKey(s.public.ViewerID, s.clientID)
	b.mu.Unlock()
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
