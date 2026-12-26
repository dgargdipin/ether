package playback

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const velaReplayWindow = 30 * time.Second
const maxVelaReplayGroups = 64

type velaReplay struct {
	at         time.Time
	stoppedAt  time.Time
	key        core.RatingKey
	sessionID  string
	caps       core.ClientCaps
	options    core.DecideOptions
	profile    string
	candidates []*core.Resolution
}

func (s *session) velaReplayGroup() identity {
	return identity{userID: s.ident.userID, clientID: s.ident.clientID, surface: s.ident.surface}
}

func (s *session) canRememberVelaReplay(ctx context.Context) bool {
	return s.caps.Protocol == "vela" && s.ident.clientID != "" && core.ExplicitPlay(ctx) &&
		!s.exact && isAutoVersionSelector(s.prefer) && s.offer.Release.ID == "" &&
		!s.caps.Download && !s.caps.OriginalDownload && !s.ident.staticRead && !s.isKind() &&
		s.caps.BroadcastBitrateKbps == 0 && !core.DiscNavigation(ctx) && !core.PrerollPreparation(ctx) &&
		!core.IsBackgroundAnalysis(ctx) && !core.IsPlaybackProbe(ctx) && s.switchFrom == ""
}

func replayCaps(c core.ClientCaps) core.ClientCaps {
	c.MaxBitrateKbps, c.MaxHeight, c.PreferredSourceHeight = 0, 0, 0
	c.ExplicitMaxBitrate, c.DefaultRemoteBitrate, c.ExplicitMaxHeight = false, false, false
	c.MaxHeightSource, c.ClientAttemptID = "", ""
	c.DeviceMaxHeight, c.DeviceMaxHeightCaptured = 0, false
	c.Screen = core.ScreenSize{}
	return c
}

func replayOptions(o core.DecideOptions) core.DecideOptions {
	o.MaxBitrateKbps, o.MaxHeight, o.MaxWidth = 0, 0, 0
	o.QualityPinned, o.UserSelectedQuality = false, false
	return o
}

// Keep the resolved pool, including the source displaced by the video-copy
// check. Copy the facts and retain checked descriptors without retaining an
// old generation, staged health check or provider trial.
func (s *session) rememberVelaCandidates(ctx context.Context, primary, chosen *core.Resolution) {
	if !s.canRememberVelaReplay(ctx) || primary == nil || chosen == nil {
		return
	}
	selection, _ := core.PlaybackSourceDecision(ctx)
	entry := &velaReplay{key: s.ident.key, sessionID: s.id, caps: s.caps, options: selection.Options, profile: s.profileKey}
	byID := make(map[string]*core.Resolution)
	add := func(rel core.Release, payload []byte, checked, deferred bool) {
		if rel.ID == "" || rel.OpensOnDemand() {
			return
		}
		r := byID[rel.ID]
		if r == nil {
			r = &core.Resolution{Title: s.ident.key, Release: rel}
			byID[rel.ID] = r
			entry.candidates = append(entry.candidates, r)
		}
		if len(payload) != 0 && (len(r.NZB) == 0 || checked && !r.HealthVerified) {
			r.NZB, r.HealthVerified, r.DeferredPlaybackHealth = payload, checked, deferred
		}
	}
	for _, r := range []*core.Resolution{primary, chosen} {
		checked, deferred := r.HealthVerified, r.DeferredPlaybackHealth
		if r.StagedHealth != nil {
			err, done := r.StagedHealth.Verdict()
			checked, deferred = done && err == nil, false
		}
		var payload []byte
		if checked || deferred || r.Release.GrantedLocalFile() {
			payload = r.NZB
		}
		add(r.Release, payload, checked, deferred)
		for _, alt := range r.Alternates {
			payload := r.VerifiedAlternates[alt.ID]
			add(alt, payload, len(payload) != 0, false)
		}
	}
	s.velaReplay = entry
}

// Called under m.mu at surface admission and retirement. An older source
// retiring after a replacement cannot extend the replacement's lifetime.
func (m *Manager) noteVelaReplaySurfaceLocked(s *session, stopped bool) {
	if s.caps.Protocol != "vela" {
		return
	}
	group := s.velaReplayGroup()
	previous := m.velaReplays[group]
	now := m.now()
	if stopped {
		if previous != nil && previous.sessionID == s.id && previous.stoppedAt.IsZero() {
			previous.stoppedAt = now
		}
		return
	}
	if s.velaReplay == nil || len(s.velaReplay.candidates) == 0 {
		delete(m.velaReplays, group)
		return
	}
	if m.velaReplays == nil {
		m.velaReplays = make(map[identity]*velaReplay)
	}
	if len(m.velaReplays) >= maxVelaReplayGroups && previous == nil {
		var oldestGroup identity
		var oldest time.Time
		for id, entry := range m.velaReplays {
			if oldest.IsZero() || entry.at.Before(oldest) {
				oldestGroup, oldest = id, entry.at
			}
		}
		delete(m.velaReplays, oldestGroup)
	}
	entry := *s.velaReplay
	entry.at = now
	m.velaReplays[group] = &entry
}

type velaReplayAlternatesKey struct{}

type velaReplayRanker interface {
	RankVelaReplay(context.Context, core.ResolveRequest, core.QualityProfile, []core.Release) ([]core.Release, error)
}

func (m *Manager) resolveVelaReplay(ctx context.Context, s *session, profile core.QualityProfile) (*core.Resolution, string) {
	if !s.canRememberVelaReplay(ctx) {
		return nil, ""
	}
	selection, _ := core.PlaybackSourceDecision(ctx)
	m.mu.Lock()
	entry := m.velaReplays[s.velaReplayGroup()]
	var previous velaReplay
	if entry != nil {
		previous = *entry
	}
	m.mu.Unlock()
	if previous.key != s.ident.key || !previous.stoppedAt.IsZero() && m.now().Sub(previous.stoppedAt) > velaReplayWindow {
		if selection.Options.MaxBitrateKbps > 0 || selection.Options.MaxHeight > 0 || selection.Options.MaxWidth > 0 {
			return nil, "no recent source selection"
		}
		return nil, ""
	}
	a, b := previous.options, selection.Options
	oldCaps, caps := previous.caps, s.caps
	if a.MaxBitrateKbps == b.MaxBitrateKbps && a.MaxHeight == b.MaxHeight && a.MaxWidth == b.MaxWidth &&
		oldCaps.MaxBitrateKbps == caps.MaxBitrateKbps && oldCaps.MaxHeight == caps.MaxHeight &&
		oldCaps.PreferredSourceHeight == caps.PreferredSourceHeight {
		return nil, ""
	}
	if previous.profile != s.profileKey || !reflect.DeepEqual(replayCaps(oldCaps), replayCaps(caps)) ||
		!reflect.DeepEqual(replayOptions(a), replayOptions(b)) ||
		b.AudioStream >= 0 || b.SubtitleStream >= 0 {
		return nil, "playback settings also changed"
	}
	if id, _ := m.preferredRelease(s); id != "" || m.hasAuthoritativeAutoChoice(ctx, s, "") {
		return nil, "a saved source choice applies"
	}
	ranker, ok := m.deps.Resolver.(velaReplayRanker)
	if !ok {
		return nil, "source ranking is unavailable"
	}
	pool := make([]core.Release, 0, len(previous.candidates))
	payloads := make(map[string]*core.Resolution, len(previous.candidates))
	m.mu.Lock()
	failures := maps.Clone(m.openFailures[s.ident.key])
	m.mu.Unlock()
	for _, r := range previous.candidates {
		id := r.Release.ID
		if failures[id] || m.isReleaseStale(ctx, s.ident.key, id) || m.releaseNeedsStallVerification(s.ident.key, id) ||
			m.releaseBlockedLocally(id) || m.alternateUnreachable(r.Release) || !m.sourceAllowedByAlwaysUsenet(r.Release) {
			continue
		}
		pool = append(pool, r.Release)
		payloads[id] = r
	}
	if len(pool) == 0 {
		return nil, "no previous sources are still usable"
	}
	u := m.effectiveResolveUser(ctx, s.user)
	req := core.ResolveRequest{Title: s.title, Client: caps, User: &u, Prefer: s.prefer}
	ranked, err := ranker.RankVelaReplay(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback), req, profile, pool)
	ranked = slices.DeleteFunc(ranked, func(r core.Release) bool { return payloads[r.ID] == nil })
	if err != nil || len(ranked) == 0 {
		return nil, "no previous source matches the current settings"
	}
	chosen := *payloads[ranked[0].ID]
	chosen.Release = ranked[0]
	if len(chosen.NZB) == 0 {
		if m.deps.FetchNZB == nil {
			return nil, "the selected source needs to be prepared again"
		}
		// Only the selected release may contact its provider. The ordinary
		// open path checks the resulting payload before admitting it.
		finish := m.velaSelectionStage(ctx, s, "replay_source_fetch")
		fetchCtx := core.WithPlaybackDelivery(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback))
		payload, err := m.fetchAlternate(fetchCtx, chosen.Release, m.deps.FetchNZB)
		finish()
		if err != nil || len(payload) == 0 {
			return nil, "the selected source could not be prepared"
		}
		chosen.NZB = payload
	}
	chosen.ResolvedAt = m.now()
	chosen.ProfileIdentity = s.profileKey
	chosen.AutoSelectionReason = core.AutoSourceSelection
	chosen.Alternates = ranked[1:]
	chosen.VerifiedAlternates = make(map[string][]byte, len(chosen.Alternates))
	for _, alt := range chosen.Alternates {
		if prior := payloads[alt.ID]; len(prior.NZB) != 0 && (prior.HealthVerified || prior.Release.GrantedLocalFile()) {
			chosen.VerifiedAlternates[alt.ID] = prior.NZB
		}
	}
	return &chosen, ""
}
