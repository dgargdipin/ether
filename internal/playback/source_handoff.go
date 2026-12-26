package playback

import (
	"context"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
)

// replaceGeneration consumes an opened replacement and its live pin. The
// caller holds failSem and has finished negotiating with the encoder or
// broker. Session ownership and delivery bindings stay with their callers.
func (m *Manager) replaceGeneration(ctx context.Context, s *session, old, next *generation, originalRevision string, updateLocked, afterPublish func()) error {
	s.mu.Lock()
	var err error
	switch {
	case s.closed:
		err = fmt.Errorf("playback: session %s ended: %w", s.id, core.ErrNotFound)
	case s.cur != old:
		err = core.ErrSourceChanged
	default:
		err = ctx.Err()
	}
	if err != nil {
		s.mu.Unlock()
		m.dropGeneration(next)
		m.unpinLive(next.releaseID())
		return err
	}
	if originalRevision != "" {
		s.originalRevision = originalRevision
		s.requiresRemux = false
		s.directRestartAt = 0
		s.directRestartBitrate = 0
		s.replacementRestartHeight = 0
		s.directRestartReason = ""
		s.directBitrateRestart.Store(false)
	}
	updateLocked()
	if s.redirect.pending() {
		s.redirect.relay = true
	}
	if s.startupDeliveryActiveLocked() {
		s.startupDeliveryInterrupted = true
	}
	s.cur = next
	s.outputViewing = outputViewingClock{}
	s.failovers++
	s.mu.Unlock()
	m.reg.poke()

	if afterPublish != nil {
		afterPublish()
	}
	m.mu.Lock()
	delete(m.tokens, s.id+"/"+old.token)
	m.mu.Unlock()
	if originalRevision != "" {
		old.markIndexReady()
	}
	old.mu.Lock()
	old.replacement = next.res
	old.mu.Unlock()
	old.retire()
	m.unpinLive(old.releaseID())
	return nil
}
