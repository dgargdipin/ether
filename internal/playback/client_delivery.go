package playback

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// ObserveClientThroughput receives accepted timeline evidence for an actual
// playback session. Its client identity comes from playback admission.
func (m *Manager) ObserveClientThroughput(id string, bps float64) {
	s := m.lookup(id)
	if s == nil {
		return
	}
	s.mu.Lock()
	redirect, caps := s.redirect, s.caps
	s.mu.Unlock()
	if redirect.host != "" && !redirect.relay {
		m.log.Debug("debrid playback throughput", "session", id, "delivery", "redirect",
			"edge", redirect.host, "goodputMbps", bps/1e6)
	}
	if observer, ok := m.deps.Resolver.(core.ClientDeliveryEstimator); ok {
		observer.ObserveClientThroughput(s.ident.userID, caps, bps)
	}
}

// hasAuthoritativeAutoChoice reports whether an owner or viewer choice, not
// ranking, put releaseID in Auto: a strict pin, the preferred release itself,
// or a viewer's remembered choice. Such a source is not replaced to fit an
// estimate.
func (m *Manager) hasAuthoritativeAutoChoice(s *session, releaseID string) bool {
	if pin, ok := m.deps.Resolver.(interface {
		PinnedReleaseID(core.ResolveRequest) string
	}); ok &&
		pin.PinnedReleaseID(core.ResolveRequest{Title: s.title, Client: s.caps, User: &s.user}) != "" {
		return true
	}
	if id, _ := m.preferredRelease(s); id != "" && id == releaseID {
		return true
	}
	reader, ok := m.deps.Resolver.(viewerChoiceReader)
	return ok && reader.ActiveViewerChoiceRelease(core.ResolveRequest{Title: s.title, Client: s.caps, User: &s.user}) != ""
}

func (m *Manager) clientDeliveryBudget(s *session) int {
	if observer, ok := m.deps.Resolver.(core.ClientDeliveryEstimator); ok {
		return observer.ClientDeliveryBudgetKbps(s.ident.userID, s.caps)
	}
	return 0
}

// ClientOpeningBudgetKbps uses the same viewer, device and address that
// produced the accepted playback observations.
func (m *Manager) ClientOpeningBudgetKbps(ps *core.PlaySession) int {
	observer, ok := m.deps.Resolver.(interface {
		ClientOpeningBudgetKbps(int64, core.ClientCaps) int
	})
	if !ok || ps == nil {
		return 0
	}
	s := m.lookup(ps.ID)
	if s == nil {
		return 0
	}
	s.mu.Lock()
	caps := s.caps
	s.mu.Unlock()
	return observer.ClientOpeningBudgetKbps(s.ident.userID, caps)
}

// AutomaticSourceMatchesPin checks a client-echoed Auto release before the
// broker turns it into an exact source binding.
func (m *Manager) AutomaticSourceMatchesPin(ctx context.Context, title *core.Title, user *core.User, caps core.ClientCaps, releaseID string) bool {
	req := core.ResolveRequest{Title: title, Client: caps, User: user}
	id, eligible := m.preferredReleaseRequest(req)
	if !m.ownerPinAllowsRequest(req, releaseID) {
		return false
	}
	if !m.ownerPinAllowsRequest(req, "") {
		return true
	}
	if m.alwaysUsenet() {
		reader, ok := m.deps.Resolver.(interface {
			LookupRelease(string) (core.Release, bool)
		})
		if !ok {
			return false
		}
		release, found := reader.LookupRelease(releaseID)
		if !found || !m.sourceAllowedByAlwaysUsenet(release) {
			return false
		}
	}
	if id != "" {
		if eligible {
			return id == releaseID
		}
		if id == releaseID {
			return false
		}
	}
	if !core.DiscNavigation(ctx) && m.mayHaveLocalFile(ctx, req) {
		return false
	}
	if reader, ok := m.deps.Resolver.(viewerChoiceReader); ok && releaseID != "" && reader.ActiveViewerChoiceRelease(req) == releaseID {
		return true
	}
	return title == nil || !m.rememberedSourceSlow(title.Key, releaseID)
}

func (m *Manager) mayHaveLocalFile(ctx context.Context, req core.ResolveRequest) bool {
	if req.Title == nil {
		return false
	}
	if local, ok := m.deps.Resolver.(interface {
		MayHaveLocalFile(context.Context, core.ResolveRequest) bool
	}); ok {
		return local.MayHaveLocalFile(ctx, req)
	}
	return false
}
