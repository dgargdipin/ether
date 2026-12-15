package sessions

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s surface) RetireProfilePlayback(ctx context.Context, a frontend.SessionAccess, id string) error {
	b, ok := s.broker.(*Broker)
	if !ok {
		return core.ErrNotAvailable
	}
	if s.protocol != "vela" || a.Protocol != s.protocol || a.Viewer == nil || a.Device.ID == "" {
		return core.ErrUnauthorized
	}
	b.mu.Lock()
	session := b.sessions[id]
	if session == nil {
		b.mu.Unlock()
		return nil
	}
	gate := ownerGateKey(session.public.ViewerID, session.clientID)
	b.mu.Unlock()
	unlock, err := b.gates.Acquire(ctx, gate)
	if err != nil {
		return err
	}
	defer unlock()
	b.mu.Lock()
	session = b.sessions[id]
	if session == nil {
		b.mu.Unlock()
		return nil
	}
	matches := session.public.ViewerID == a.Viewer.ID && session.public.Protocol == s.protocol && session.public.Device.ID == a.Device.ID
	b.mu.Unlock()
	if !matches {
		return core.ErrUnauthorized
	}
	return b.stopLocked(ctx, session)
}
