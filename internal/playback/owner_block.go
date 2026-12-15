package playback

import (
	"context"
	"github.com/braedonsaunders/ether/internal/core"
	"sync"
)

type ownerReleaseSwitchKey struct{}

func ownerReleaseSwitch(ctx context.Context) bool {
	switching, _ := ctx.Value(ownerReleaseSwitchKey{}).(bool)
	return switching
}

func (m *Manager) failoverPreferenceGate(ctx context.Context, s *session, tried []string) preferenceGate {
	if ownerReleaseSwitch(ctx) {
		return preferenceGate{}
	}
	return m.preferenceGate(s, tried)
}

// SwitchOffRelease attempts recovery on live sessions using the blocked release.
// A session keeps playing if its client cannot switch or no replacement opens.
func (m *Manager) SwitchOffRelease(ctx context.Context, releaseID string) {
	m.mu.Lock()
	targets := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		targets = append(targets, s)
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, s := range targets {
		cur := s.current()
		if cur == nil || cur.releaseID() != releaseID {
			continue
		}
		wg.Go(func() {
			s.mu.Lock()
			at := s.viewerPosition
			s.mu.Unlock()
			if hls, ok := m.deps.HLSLookup(s.id); ok && hls != nil && at <= 0 {
				if pos, ok := hls.(core.PlaybackPosition); ok {
					at = pos.RequestedPosition()
				}
			}
			g, err := m.failoverWith(ctx, s, cur, at, failoverOpts{
				reason: "The owner blocked this release", ownerBlocked: true,
				followPlayer: true, quietFailure: true,
			})
			if g == nil || g.releaseID() == releaseID {
				m.log.Debug("blocked release kept playing", "session", s.id, "err", err)
			}
		})
	}
	wg.Wait()
}
