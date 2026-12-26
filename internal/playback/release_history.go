package playback

import (
	"cmp"
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// recordDeliveredRelease records source changes only after media reaches the
// client. Resolver picks and encoder input probes do not establish playback.
func (m *Manager) recordDeliveredRelease(ctx context.Context, s *session, g *generation) {
	m.activateDecisionSource(context.Background(), s)
	if !s.ident.decisionHead && !core.IsPlaybackProbe(ctx) {
		s.decisionLogs.Publish(ctx, s.id)
	}
	history, ok := m.deps.Resolver.(interface {
		RecordDeliveredRelease(core.RatingKey, string, string, string, core.Release, bool, string)
	})
	if !ok || g == nil || g.historyRecorded.Load() || g.res == nil || g.releaseID() == "" || s.isKind() {
		return
	}
	s.mu.Lock()
	if s.closed || s.preparedOnly || s.cur != g || g.historyRecorded.Swap(true) {
		s.mu.Unlock()
		return
	}
	auto := !s.exact && !s.ident.discNavigation && !s.ident.staticRead && isAutoVersionSelector(s.prefer) && s.pickedVersionSlot() == "" &&
		!core.IsExplicitVersionSlotSelector(g.res.VersionSelector)

	m.recordVaultPlaybackHealth(g, nil)
	device := cmp.Or(s.caps.DeviceName, s.caps.Device, s.caps.Product, string(s.caps.Protocol))
	release := g.res.Release
	g.mu.Lock()
	release.Size = core.VersionPayloadSize(release.Size, g.info)
	g.mu.Unlock()
	history.RecordDeliveredRelease(s.ident.key, s.titleName, profileName(s.profileKey), device, release, g.historyFailover, g.historyReason)
	req := core.ResolveRequest{Title: s.title, Client: s.caps}
	user := s.user
	s.mu.Unlock()
	if auto {
		if observer, ok := m.deps.Resolver.(interface {
			RecordDeliveredAuto(context.Context, core.ResolveRequest, *core.Resolution)
		}); ok {
			user = m.effectiveResolveUser(s.stopCtx, user)
			req.User = &user
			observer.RecordDeliveredAuto(s.stopCtx, req, g.res)
		}
	}
}

func (m *Manager) recordVaultPlaybackHealth(g *generation, err error) {
	if observer, ok := m.deps.Resolver.(interface {
		RecordVaultPlaybackHealth(context.Context, *core.Title, core.Release, []byte, error)
	}); ok && g.res != nil {
		ctx := m.ctx
		if g.sess.trials != nil {
			ctx = g.sess.trials.Context(ctx)
		}
		observer.RecordVaultPlaybackHealth(ctx, g.sess.title, g.res.Release, g.res.NZB, err)
	}
}
