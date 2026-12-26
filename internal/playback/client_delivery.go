package playback

import (
	"context"
	"fmt"
	"strings"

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
func (m *Manager) hasAuthoritativeAutoChoice(ctx context.Context, s *session, releaseID string) bool {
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
	return ok && reader.ActiveViewerChoiceRelease(ctx, core.ResolveRequest{Title: s.title, Client: s.caps, User: &s.user}) != ""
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
	release := core.Release{ID: releaseID, Protocol: "unknown"}
	reader, canLookup := m.deps.Resolver.(interface {
		LookupRelease(string) (core.Release, bool)
	})
	if canLookup {
		if found, ok := reader.LookupRelease(releaseID); ok {
			release = found
		}
	}
	if m.alwaysUsenet() && (!canLookup || !m.sourceAllowedByAlwaysUsenet(release)) {
		return false
	}
	if id != "" {
		if eligible {
			return id == releaseID
		}
		if id == releaseID {
			return false
		}
	}
	choice := ""
	if reader, ok := m.deps.Resolver.(viewerChoiceReader); ok {
		choice = reader.ActiveViewerChoiceRelease(ctx, req)
	}
	if caps.Protocol == "vela" && choice != "" {
		return choice == releaseID
	}
	if !core.DiscNavigation(ctx) && m.mayHaveLocalFile(ctx, req) {
		return false
	}
	if choice != "" && choice == releaseID {
		return true
	}
	if title != nil && user != nil && user.ID > 0 && !caps.Download && caps.BroadcastBitrateKbps == 0 &&
		!core.DiscNavigation(ctx) && m.resume != nil && m.ResumeInProgress(ctx, user.ID, title.Key) &&
		m.savedResumeMatchesRelease(ctx, user, title, caps, releaseID) {
		return true
	}
	return title == nil || !m.rememberedSourceSlow(ctx, title.Key, release)
}

func (m *Manager) savedResumeMatchesRelease(ctx context.Context, user *core.User, title *core.Title, caps core.ClientCaps, releaseID string) bool {
	if releaseID == "" || user == nil || title == nil || m.resume == nil {
		return false
	}
	lang := strings.TrimSpace(title.Language)
	profile := m.selectReadProfile(ctx, caps, user, title.Key)
	if res := m.resumeResolution(ctx, user.ID, title.Key, profile, caps, lang); res != nil && res.Release.ID == releaseID {
		return true
	}
	if !caps.Remote && m.deps.SelectProfile != nil {
		rcaps := caps
		rcaps.Remote = true
		limit := m.config().Transcode.RemoteMaxBitrateKbps
		if limit > 0 && (rcaps.MaxBitrateKbps == 0 || limit < rcaps.MaxBitrateKbps) {
			rcaps.MaxBitrateKbps = limit
		}
		if remote := m.selectReadProfile(ctx, rcaps, user, title.Key); profileKey(remote) != profileKey(profile) {
			if res := m.resumeResolution(ctx, user.ID, title.Key, remote, rcaps, lang); res != nil && res.Release.ID == releaseID {
				return true
			}
		}
	}
	return false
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

// ObserveHLSCopyDelivery persists delivery pressure independently of source
// ranking and records the point at which the player stepped down.
func (m *Manager) ObserveHLSCopyDelivery(id string, event core.HLSCopyDelivery) {
	s := m.lookup(id)
	if s == nil {
		return
	}
	s.mu.Lock()
	caps, closed := s.caps, s.closed
	s.mu.Unlock()
	if closed || caps.NoPlaybackTelemetry || caps.Download {
		return
	}
	if !event.Switched {
		rate := event.GoodputKbps
		if rate <= 0 || rate >= event.MediaKbps {
			rate = event.PullKbps
		}
		if observer, ok := m.deps.Resolver.(interface {
			ObserveHLSCopyLimit(int64, core.ClientCaps, float64)
		}); ok && rate > 0 {
			observer.ObserveHLSCopyLimit(s.ident.userID, caps, float64(rate)*1000)
		}
		return
	}
	m.recordTimeline(s, TimelineEvent{
		Kind: "hls_copy_step_down", Level: "info", Message: "Playback switched to a lower video quality",
		Detail: fmt.Sprintf("%d|%d|%d|%d", event.Segment, event.GoodputKbps, event.PullKbps, event.MediaKbps),
	})
}
