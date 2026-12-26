package resolver

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

// resolveReadyAuto checks sources already known for this title before waiting
// for discovery. Candidates still pass the normal profile and identity gates.
// A probe proves compatibility, but only cached or verified sources get an
// admission attempt here. A failed attempt falls through to live discovery.
func (s *Service) resolveReadyAuto(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, prepared *core.Resolution, library, feed []core.Release, trace *Trace) *core.Resolution {
	if !playbackSearch(ctx) || trace.Speculative || !core.IsAutoVersionSelector(req.Prefer) || req.PreferredOnly ||
		req.Client.Download || req.Client.BroadcastBitrateKbps > 0 || core.DiscNavigation(ctx) ||
		channelAvailabilityCheck(ctx) {
		return nil
	}
	hasPrepared := prepared != nil && len(prepared.NZB) > 0
	if hasPrepared && prepared.ProfileIdentity != "" && prepared.ProfileIdentity != profile.SelectionIdentity() {
		return nil
	}
	selection, hasSelection := core.PlaybackSourceDecision(ctx)
	streamScoped := hasSelection && (selection.Options.AudioStream >= 0 || selection.Options.SubtitleStream >= 0)
	if hasSelection && ((!selection.Options.DirectPlay && !selection.Options.DirectStream) ||
		(streamScoped && !hasPrepared)) {
		return nil
	}
	cached, hasSearch := s.searchEntryFor(search)
	if hasSearch && cached.incomplete {
		return nil
	}
	mobile := mobileAuto(req.Client)
	// A prepared release already has a payload. It can start while mobile
	// quality ranking refreshes, provided it still passes admission.
	if mobile && !hasSearch && !hasPrepared {
		return nil
	}
	if !hasSearch && hasPrepared {
		s.mu.RLock()
		last := s.searchCache[searchCacheKey(search)]
		s.mu.RUnlock()
		if !last.forgotten && last.serves(search) {
			cached.results = last.results
		}
	}
	pool := slices.Concat(library, feed, cached.results)
	if prepared != nil {
		pool = withRelease(pool, prepared.Release)
		pool = append(pool, prepared.Alternates...)
	}
	if len(pool) == 0 {
		return nil
	}
	if len(library)+len(feed) != 0 || prepared != nil {
		pool = s.normalizeSearchResults(search, pool)
	}
	seen := make(map[string]bool, len(pool))
	pool = slices.DeleteFunc(pool, func(r core.Release) bool {
		duplicate := seen[r.ID]
		seen[r.ID] = true
		return duplicate
	})
	attempt, cancel := context.WithTimeout(ctx, 600*time.Millisecond)
	defer cancel()
	core.NotePrivate(ctx, pool)
	// A vault name can still need the same independent title confirmation
	// as a live result. Spend only the local admission budget on that lookup.
	if s.releaseTitleIDs != nil && releaseTitleLastResortAllowed(ctx, req) {
		var aliases []core.Release
		rcfg, lang := s.resolverCfg(), s.catalogLanguage()
		for _, r := range pool {
			if vault.KeyOf(r) == "" && (prepared == nil || r.ID != prepared.Release.ID) {
				continue
			}
			if strings.HasPrefix(rejectIdentity(r, req.Title, search, lang), "title mismatch") &&
				s.titleMismatchIdentityOnly(core.KeepWork(ctx), r, req.Title, search, lang) &&
				s.titleMismatchPolicyOK(r, req.Title, profile, rcfg, req, false) {
				if info, ok := s.probedMediaIn(ctx, r); ok && info.Video() != nil {
					aliases = append(aliases, r)
				}
			}
		}
		if len(aliases) > 0 {
			lookup, cancelLookup := context.WithTimeout(attempt, 150*time.Millisecond)
			s.prepareReleaseTitlesLastResort(lookup, req.Title, search, aliases)
			cancelLookup()
		}
	}
	local := *trace
	ranked, _, err := s.rankCandidatesLocal(core.WithLocalResponse(attempt), req, search, profile, pool, &local, "", false)
	if err != nil {
		return nil
	}
	favorRequestedSource(ranked, req.Client)
	prioritizeOwnerTracksAt(ranked, declaredHeight(req.Client))
	preferReadyCopy := !mobile && s.preferReadyVelaVideoCopy(ctx, req, ranked, &local)
	s.preferCachedUsenetPeers(attempt, req, ranked, &local)
	rankAutoVideoCopy(ranked)
	keepAudioFallbacksLast(ranked)
	var baseline candidate
	if prepared != nil {
		baseline.rel = prepared.Release
		if i := slices.IndexFunc(ranked, func(c candidate) bool { return c.rel.ID == prepared.Release.ID }); i >= 0 {
			baseline = ranked[i]
		}
	}
	videoOff, _ := s.transcodeSettingsFor(req.Client)
	preferStereo := releaseparse.EffectiveThreeDMode(profile.ThreeDMode, req.Client) == core.ThreeDPrefer
	var ready []int
	for i, c := range ranked {
		isPrepared := hasPrepared && preparedMatchesRelease(prepared, c.rel)
		// With a cold search cache under Prefer 3D, a 2D source must wait for
		// live discovery to check whether a 3D release exists.
		if !hasSearch && preferStereo && !c.preferredStereo {
			continue
		}
		// Stream indices belong to the probed prepared source; other local
		// candidates do not share its stream numbering.
		if streamScoped && !isPrepared {
			continue
		}
		// On mobile a cold cache normally requires discovery before trying
		// another file. A known copy can replace an incompatible prepared source.
		replacesEncode := c.autoVideo == autoVideoCopy && baseline.autoVideo == autoVideoEncode
		if mobile && !hasSearch && !isPrepared && !replacesEncode {
			continue
		}
		if attempt.Err() != nil {
			return nil
		}
		// Without a complete search, give discovery a chance to find a
		// copy before fast-starting a prepared encode or an unknown source.
		if !hasSearch && c.autoVideo > autoVideoCopy {
			continue
		}
		if c.fallback || c.belowScore || c.identityWeak || c.identityConflict || c.audioUnverified ||
			!c.langOK || c.policy.Fallback > 0 || c.rel.OpensOnDemand() {
			continue
		}
		if s.recentlyFailedRelease(c.rel) || s.isBadRelease(c.rel) || s.rejectedFor(req.Title.Key, c.rel) ||
			s.recentlyFailedForTitle(req.Title.Key, c.rel) || (!isPrepared && s.recentlyUncachedTorrent(c.rel)) {
			continue
		}
		if c.audioEvidence < core.AudioUnknown || core.PlaybackAudioSearch(ctx).PrefersVerifiedAudio() && c.audioEvidence != core.AudioConfirmed {
			continue
		}
		if !isPrepared && prepared != nil && (c.rel.Info.Edition != baseline.rel.Info.Edition ||
			c.trackPreference < baseline.trackPreference && !cachedUsenetPrecedes(c, baseline)) {
			continue
		}
		if !isPrepared && !c.verified && c.cacheTier == 0 && !s.candidateKnownCached(c) && vault.KeyOf(c.rel) == "" {
			continue
		}
		probe, ok := c.media, c.videoProbed
		if !ok && preferReadyCopy && c.knownVideoCopy() {
			// A known-cached release can be tried before discovery using
			// its existing compatibility estimate. Open still probes the
			// actual media before choosing delivery.
			probe = estimateVariantInfo(req.Title, sizedForEpisode(c.rel), nil)
		}
		video := probe.Video()
		if video == nil || video.Codec == "" ||
			profile.MinHeight > 0 && max(video.Height, core.ResolutionTier(video.Width, video.Height)) < profile.MinHeight {
			continue
		}
		if selection.Decide != nil {
			d := selection.Decide(probe, &core.Resolution{Release: c.rel, Title: req.Title.Key})
			// An estimate can earn a ready attempt by confirming a copy.
			// Measured media can also start with an allowed encode.
			if d.Kind == "" || (videoOff || !ok) && d.EncodesVideo(probe) ||
				d.Kind == core.DecisionDirectPlay && !selection.Options.DirectPlay ||
				d.VideoCopy && d.Kind != core.DecisionDirectPlay && !selection.Options.DirectStream {
				continue
			}
		} else if videoOff && c.videoPenalty != 0 {
			continue
		}
		ready = append(ready, i)
		if len(ready) >= 4 {
			break
		}
	}
	for _, i := range ready {
		if attempt.Err() != nil {
			return nil
		}
		if !s.canReuseAutoWinner(req.Title.Key, ranked, i, &local) {
			continue
		}
		var payload []byte
		if c := ranked[i]; hasPrepared && preparedMatchesRelease(prepared, c.rel) {
			if !s.preparedReadyValid(attempt, req.Title.Key, c.rel, prepared.NZB) {
				continue
			}
			verified := s.preparedPlaybackVerified(ctx, prepared, s.allVerificationKeys(c.rel))
			ct := &local.Candidates[c.trace]
			ct.HealthChecked, ct.Healthy, ct.reusedVerified = verified, true, verified
			payload = bytes.Clone(prepared.NZB)
			if !verified && protocolOf(c.rel) == core.ProtocolUsenet && core.PlaybackAudioSearch(ctx) == nil {
				s.optimisticCheck(c.rel, payload)
			}
		} else {
			winner, data, err := s.validateCandidates(attempt, ranked[i:i+1], &local, 1)
			if err != nil || winner != 0 || attempt.Err() != nil {
				continue
			}
			ct := &local.Candidates[ranked[i].trace]
			ct.reusedVerified = ranked[i].verified && ct.HealthChecked && ct.Healthy
			payload = data
		}
		*trace = local
		trace.Discovery = append(trace.Discovery, DiscoveryTrace{Path: "ready-local", Count: len(ready)})
		res := s.acceptResolution(ctx, req.Title.Key, ranked, i, payload, trace)
		if res.SelectionDetail == "" {
			res.SelectionDetail = "Auto started the highest-ranked eligible source ready before live discovery finished"
		}
		return res
	}
	return nil
}

// A prepared pass can bridge requests independently of the verification
// cache. An explicit Forget of its identity requires fresh evidence.
func (s *Service) preparedPlaybackVerified(ctx context.Context, prepared *core.Resolution, keys []string) bool {
	return (prepared.HealthVerified && !s.playbackPassForgotten(keys, prepared.ResolvedAt)) || s.recentlyVerifiedKeys(ctx, keys)
}

func preparedMatchesRelease(prepared *core.Resolution, rel core.Release) bool {
	if prepared == nil || len(prepared.NZB) == 0 {
		return false
	}
	if prepared.Release.ID != "" && prepared.Release.ID == rel.ID {
		return true
	}
	return rel.InfoHash != "" && strings.EqualFold(prepared.Release.InfoHash, rel.InfoHash)
}

// preparedReadyValid verifies that a remembered prepared release and payload
// have not been invalidated, removed, or left with an expired unverified link.
func (s *Service) preparedReadyValid(ctx context.Context, titleKey core.RatingKey, rel core.Release, payload []byte) bool {
	if len(payload) == 0 || s.isBadRelease(rel) || s.recentlyFailedRelease(rel) || s.rejectedFor(titleKey, rel) ||
		s.recentlyFailedForTitle(titleKey, rel) {
		return false
	}
	if title, _ := ctx.Value(observationTitleKey{}).(*core.Title); title != nil && title.Key == titleKey {
		if core.CheckPlaybackIdentity(ctx, title, rel, nil) != nil || core.CheckPlaybackIdentity(ctx, title, rel, payload) != nil {
			return false
		}
	}
	if known, key, ok := s.LookupReleaseMeta(rel.ID); ok && titleKey.Valid() &&
		(key != titleKey || known.IndexerID != rel.IndexerID ||
			known.NZBURL != rel.NZBURL || known.NZBRef != rel.NZBRef ||
			known.SourceHash != "" && rel.SourceHash != "" && known.SourceHash != rel.SourceHash) {
		return false
	}
	if vkey := vault.KeyOf(rel); vkey != "" && s.vault != nil {
		entry, err := s.vault.Entry(ctx, vkey)
		if err != nil || entry.Health == vault.HealthDead {
			return false
		}
	}
	if debrid.IsPayload(payload) {
		p, err := debrid.DecodePayload(payload)
		if err != nil {
			return false
		}
		if !p.IsDirect() && !p.IsPluginProvider() && !config.DebridKindAllowed(p.Kind) {
			return false
		}
		var expired bool
		if p.IsDirect() {
			expired = (p.URL == "" && p.Link == "") || (!p.Expires.IsZero() && !s.now().Before(p.Expires))
		} else {
			expired = p.URL == "" || (!p.Expires.IsZero() && !s.now().Before(p.Expires))
		}
		if expired {
			if s.health == nil {
				return false
			}
			ok, err := core.CheckReleaseHealth(ctx, s.health, rel.ID, payload)
			if err != nil || !ok {
				return false
			}
		}
		return true
	}
	return !s.usenetVerdictRejected(rel, payload) && s.checkReleaseChoice(ctx, rel, payload) == nil
}

// canReuseAutoWinner checks every candidate the ready release would bypass.
// A health verdict can independently rule out a candidate, but lack of a
// cached payload or probe is no evidence that it would fail playback.
func (s *Service) canReuseAutoWinner(key core.RatingKey, ranked []candidate, index int, trace *Trace) bool {
	pick := ranked[index]
	margin := s.resolverCfg().SourceScoreMargin
	if margin <= 0 {
		margin = defaultSourceScoreMargin
	}
	for i, lead := range ranked {
		if i == index || i > index && (!sameTier(lead, pick) || lead.autoVideo != pick.autoVideo) {
			continue
		}
		// The same torrent file cannot improve on its measured copy just
		// because an unprobed listing advertises a higher resolution.
		if pick.videoProbed && !lead.videoProbed &&
			lead.rel.Protocol == core.ProtocolTorrent && pick.rel.Protocol == core.ProtocolTorrent &&
			lead.rel.InfoHash != "" && strings.EqualFold(lead.rel.InfoHash, pick.rel.InfoHash) &&
			lead.rel.SelectedFileScope() == pick.rel.SelectedFileScope() &&
			!releaseparse.TorrentNeedsFileCacheConfirmation(lead.rel) && !releaseparse.TorrentNeedsFileCacheConfirmation(pick.rel) {
			continue
		}
		ct := trace.Candidates[lead.trace]
		failed := ct.Rejected && (ct.err == nil || permanentFailure(ct.err) ||
			!ct.HealthChecked && permanentGrabFailure(ct.err))
		if failed || s.recentlyFailedRelease(lead.rel) || s.isBadRelease(lead.rel) || s.rejectedFor(key, lead.rel) ||
			s.recentlyFailedForTitle(key, lead.rel) || s.recentlyUncachedTorrent(lead.rel) {
			continue
		}
		if i > index && lead.playbackSlowness > pick.playbackSlowness {
			continue
		}
		if i < index && s.preferredIPTV(lead.rel) && !pick.rel.IsIPTVVOD() {
			return false
		}
		if i < index && (lead.playbackSlowness < pick.playbackSlowness || lead.autoVideo < pick.autoVideo) {
			return false
		}
		if cachedUsenetPrecedes(pick, lead) && i > index {
			continue
		}
		if i < index && (!sameQuality(lead, pick) || cachedUsenetPrecedes(lead, pick)) || pick.rel.Score < lead.rel.Score-margin {
			return false
		}
	}
	return true
}
