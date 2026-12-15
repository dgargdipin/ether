package playback

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// sessionFitsSelection also checks whether a tighter delivery request merits
// a fresh source selection.
func (m *Manager) sessionFitsSelection(ctx context.Context, s *session, caps core.ClientCaps, prefer string, exact bool) bool {
	if s == nil || s.closed || s.exact != exact {
		return false
	}
	// A later request that allows conversion needs its own source selection
	// and must not inherit the previous session's copy-only recovery rules.
	if (s.caps.NoVideoTranscode || s.noVideoTranscodeActive()) && !m.videoOff(caps) {
		return false
	}
	if caps.Protocol == "vela" && !exact && isAutoVersionSelector(prefer) {
		if caps.HDR10 != s.caps.HDR10 || caps.DolbyVision != s.caps.DolbyVision ||
			caps.DVProfilesExplicit != s.caps.DVProfilesExplicit || caps.DolbyVisionBaseOnly != s.caps.DolbyVisionBaseOnly ||
			!slices.Equal(caps.HDRFormats, s.caps.HDRFormats) ||
			!slices.Equal(caps.DVProfiles, s.caps.DVProfiles) ||
			!slices.Equal(caps.DVProfileVariants, s.caps.DVProfileVariants) {
			return false
		}
		if caps.HDR10 || caps.DolbyVision {
			s.mu.Lock()
			stopped := s.viewerState == "stopped" || s.stoppedBySurface
			s.mu.Unlock()
			if stopped {
				return false
			}
		}
	}
	g := s.current()
	if g == nil || m.releaseBlockedLocally(g.releaseID()) {
		return false
	}
	if !exact {
		if want := m.sourceOverrideID(s, caps, prefer); want != "" && g.releaseID() != want {
			return false
		}
	}
	if !exact && isAutoVersionSelector(prefer) {
		req := core.ResolveRequest{Title: s.title, Client: caps, User: &s.user, Prefer: prefer}
		if (!s.isKind() && g.res != nil && !m.sourceAllowedByAlwaysUsenet(g.res.Release)) ||
			!m.ownerPinAllowsRequest(req, g.releaseID()) || !m.preferenceAllows(s, g.releaseID(), nil) {
			return false
		}
	}
	if caps.QualityRuleMaxHeight > 0 && g.res != nil {
		g.mu.Lock()
		exceeds := exceedsRuleHeight(caps.QualityRuleMaxHeight, g.res.Release, g.info)
		g.mu.Unlock()
		if exceeds {
			return false
		}
	}
	if m.sessionNeedsVideoTranscode(ctx, s, g, caps) {
		return false
	}
	if (exact || !isAutoVersionSelector(prefer)) && g.releaseID() != prefer {
		// Reuse a session opened for the same configured slot, including a
		// lower tier when that slot's preferred height was unavailable.
		if !g.res.AcceptsVersion(prefer) && (exact || !core.IsExplicitVersionSlotSelector(prefer) || s.prefer != prefer) {
			return false
		}
	}
	if !exact && isAutoVersionSelector(prefer) && !caps.DefaultRemoteBitrate && caps.MaxBitrateKbps > 0 &&
		(s.caps.DefaultRemoteBitrate || caps.ExplicitMaxBitrate && !s.caps.ExplicitMaxBitrate ||
			s.caps.MaxBitrateKbps <= 0 || caps.MaxBitrateKbps < s.caps.MaxBitrateKbps) &&
		g.res != nil && !fitsRequestedBitrate(g.res.Release, g.infoSnapshot(), s.title, caps.MaxBitrateKbps) {
		return false
	}
	if caps.Download && g.res != nil {
		info := g.infoSnapshot()
		if exceedsRuleHeight(caps.MaxHeight, g.res.Release, info) || !rememberedInfoCodecCurrent(info, caps) {
			return false
		}
		dur := info.Duration
		if dur <= 0 && s.title != nil {
			dur = s.title.Runtime
		}
		if !sourceFitsBitrate(g.res.Release.Size, dur, info.BitrateKbps, caps.MaxBitrateKbps) {
			return false
		}
	}
	return true
}

func (m *Manager) sourceOverrideID(s *session, caps core.ClientCaps, prefer string) string {
	reader, ok := m.deps.Resolver.(interface {
		SourceOverrideID(core.ResolveRequest) string
	})
	if !ok || s.title == nil {
		return ""
	}
	return reader.SourceOverrideID(core.ResolveRequest{Title: s.title, Client: caps, User: &s.user, Prefer: prefer})
}

func prefersFreshQualitySource(s *session, res *core.Resolution, cached *probeCache) bool {
	if res == nil {
		return false
	}
	var info core.MediaInfo
	if cached != nil {
		info = cached.info
	}
	caps := s.caps
	return (!caps.DefaultRemoteBitrate && caps.MaxBitrateKbps > 0 &&
		!fitsRequestedBitrate(res.Release, info, s.title, caps.MaxBitrateKbps)) ||
		(caps.PreferredSourceHeight >= 720 && (res.Release.Info.Height == 0 || res.Release.Info.Height > caps.PreferredSourceHeight))
}

func fitsRequestedBitrate(release core.Release, info core.MediaInfo, title *core.Title, limit int) bool {
	if !info.Estimated && info.BitrateKbps > 0 {
		return info.BitrateKbps <= limit
	}
	duration := info.Duration
	if duration <= 0 && title != nil {
		duration = title.Runtime
	}
	return sourceFitsBitrate(release.Size, duration, info.BitrateKbps, limit)
}

// Use measured dimensions when available and the release tier otherwise.
func exceedsRuleHeight(limit int, release core.Release, info core.MediaInfo) bool {
	if limit <= 0 {
		return false
	}
	if video := info.Video(); !info.Estimated && video != nil && video.Height > 0 {
		return warmResolutionHeight(video.Width, video.Height) > limit
	}
	return release.Info.Height > limit
}

// promotePreparedLocked moves a deferred preparation onto id and returns any
// sessions it supersedes on this client surface. Caller holds m.mu.
func (m *Manager) promotePreparedLocked(id, variantID identity, prep *session, replaceOtherTitles bool) []string {
	if prep == nil || prep.closed || m.sessions[prep.id] != prep {
		return nil
	}
	if variantID != id && m.byIdent[variantID] == prep {
		delete(m.byIdent, variantID)
	}
	var replaced []string
	if old := m.byIdent[id]; old != nil && old != prep {
		replaced = append(replaced, old.id)
	}
	// A session's ident never changes once created: it is read without
	// locks across playback. The promoted session answers for id through
	// byIdent, and detach removes that alias with it.
	m.byIdent[id] = prep
	prep.alias, prep.hasAlias = id, true
	prep.mu.Lock()
	prep.preparedOnly = false
	prep.switchFrom = ""
	prep.mu.Unlock()
	if !replaceOtherTitles {
		return replaced
	}
	for _, o := range m.sessions {
		if o != prep && o.ident.userID == id.userID && o.ident.clientID == id.clientID && o.ident.surface == id.surface && o.ident.key != id.key {
			replaced = append(replaced, o.id)
		}
	}
	return replaced
}

func (m *Manager) stopReplaced(replaced []string) {
	seen := make(map[string]struct{}, len(replaced))
	for _, old := range replaced {
		if old == "" {
			continue
		}
		if _, dup := seen[old]; dup {
			continue
		}
		seen[old] = struct{}{}
		m.Stop(old)
	}
}
