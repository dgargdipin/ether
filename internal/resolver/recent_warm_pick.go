package resolver

import (
	"bytes"
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

const (
	recentWarmPickTTL  = time.Minute
	maxRecentWarmPicks = 32
	maxRecentWarmNZB   = 2 << 20
)

type warmPickKey struct {
	viewer  int64
	client  string
	surface string
	title   core.RatingKey
}

func recentWarmKey(req core.ResolveRequest) (warmPickKey, bool) {
	if req.Prefer != "" || len(req.Exclude) != 0 || len(req.ExcludeReleases) != 0 || len(req.SetAsideSlow) != 0 {
		return warmPickKey{}, false
	}
	return playPickKey(req)
}

func playPickKey(req core.ResolveRequest) (warmPickKey, bool) {
	if req.User == nil || req.User.ID <= 0 || req.Client.ClientID == "" ||
		req.Client.Download || !core.IsAutoVersionSelector(req.Prefer) || req.PreferredOnly || req.PreferVideoCodec != "" ||
		req.Client.BroadcastBitrateKbps > 0 || req.Client.BroadcastReadyRelease != "" {
		return warmPickKey{}, false
	}
	return warmPickKey{req.User.ID, req.Client.ClientID, string(req.Client.Protocol), req.Title.Key}, true
}

type recentWarmPick struct {
	release    core.Release
	profile    string
	nzb        []byte
	verified   bool
	optimistic bool
	resolvedAt time.Time
	expires    time.Time
}

func (s *Service) rememberWarmPick(key warmPickKey, res *core.Resolution, unverified, optimistic bool) {
	if res == nil || res.Release.Protocol != core.ProtocolUsenet || res.Release.ID == "" ||
		(!res.HealthVerified && !unverified && !optimistic) || len(res.NZB) == 0 || len(res.NZB) > maxRecentWarmNZB {
		return
	}
	now := s.now()
	pick := recentWarmPick{release: res.Release, profile: res.ProfileIdentity, nzb: bytes.Clone(res.NZB), verified: res.HealthVerified, optimistic: optimistic, resolvedAt: res.ResolvedAt, expires: now.Add(recentWarmPickTTL)}
	pick.release.Fallbacks = nil
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recentWarmPicks == nil {
		s.recentWarmPicks = make(map[warmPickKey]recentWarmPick)
	}
	boundMap(s.recentWarmPicks, maxRecentWarmPicks, func(p recentWarmPick) bool { return !now.Before(p.expires) })
	s.recentWarmPicks[key] = pick
}

// ForgetTransientPick drops in-memory warm and automatic-slot caches for a
// release whose playback open failed or timed out, so the next press does not
// reuse the stalled pick before exclusions run.
func (s *Service) ForgetTransientPick(title core.RatingKey, rel core.Release) {
	if s == nil || (rel.ID == "" && rel.EffectiveContentID() == "" && rel.SourceHash == "" && rel.InfoHash == "" && rel.StreamURL == "") {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, pick := range s.recentWarmPicks {
		if k.title == title && (pick.release.ID == rel.ID || core.SameReleaseContent(rel, pick.release)) {
			delete(s.recentWarmPicks, k)
		}
	}
	for k, pick := range s.recentAutoSelections {
		if k.title == title && !pick.pinned && (pick.release.ID == rel.ID || core.SameReleaseContent(rel, pick.release)) {
			delete(s.recentAutoSelections, k)
		}
	}
}

func (s *Service) peekWarmPick(key warmPickKey) recentWarmPick {
	s.mu.RLock()
	pick := s.recentWarmPicks[key]
	s.mu.RUnlock()
	if !s.now().Before(pick.expires) || s.playbackPassForgotten(s.allVerificationKeys(pick.release), pick.resolvedAt) {
		return recentWarmPick{}
	}
	return pick
}

func (s *Service) takeWarmPick(key warmPickKey) recentWarmPick {
	s.mu.Lock()
	pick := s.recentWarmPicks[key]
	delete(s.recentWarmPicks, key)
	s.mu.Unlock()
	if !s.now().Before(pick.expires) || s.playbackPassForgotten(s.allVerificationKeys(pick.release), pick.resolvedAt) {
		return recentWarmPick{}
	}
	return pick
}

func (p recentWarmPick) matches(rel core.Release) bool {
	return len(p.nzb) != 0 && rel.Protocol == core.ProtocolUsenet && rel.ID == p.release.ID &&
		rel.IndexerID == p.release.IndexerID && rel.NZBURL == p.release.NZBURL && rel.NZBRef == p.release.NZBRef &&
		(rel.SourceHash == "" || p.release.SourceHash == "" || rel.SourceHash == p.release.SourceHash) &&
		rel.Target.SameFile(p.release.Target)
}

// reuseWarmPick runs on currently ranked primary candidates, after viewer
// choice, owner pins and release policy have been applied. Immediate reuse
// requires verification and current rank equivalence. Other eligible picks
// enter the last resort while normal validation runs.
func (s *Service) reuseWarmPick(ctx context.Context, key warmPickKey, ranked []candidate, pool *unverifiedPool, tr *Trace, profileIdentity string) *core.Resolution {
	if ctx.Err() != nil || len(ranked) == 0 || ranked[0].keys.addonOrder > 0 || ranked[0].rel.OpensOnDemand() {
		return nil
	}
	pick := s.takeWarmPick(key)
	if !rememberedVersionEligible(core.Protocol(key.surface), pick.release) || len(pick.nzb) == 0 || pick.optimistic || s.recentlyFailedRelease(pick.release) || s.isBadRelease(pick.release) ||
		(pick.verified && s.readyPeer(ranked) >= 0) {
		return nil
	}
	reference := s.referenceHeight(ranked, nil)
	lead := ranked[0]
	margin := s.resolverCfg().SourceScoreMargin
	if margin <= 0 {
		margin = defaultSourceScoreMargin
	}
	for i, c := range ranked {
		if !pick.matches(c.rel) || tr.Candidates[c.trace].Rejected ||
			drasticDowngrade(c, reference) ||
			lead.keys.sourceBand != c.keys.sourceBand ||
			s.recentlyFailedRelease(c.rel) || s.isBadRelease(c.rel) {
			continue
		}
		if s.checkReleaseChoice(ctx, c.rel, pick.nzb) != nil {
			continue
		}
		if !pick.verified && (!samePreferenceTier(lead, c) || !releasepolicy.Equivalent(lead.policy, c.policy)) {
			return nil
		}
		if !pick.verified || pick.profile != profileIdentity ||
			(i != 0 && !equivalentHedge(lead, c, margin)) || !s.canReuseAutoWinner(key.title, ranked, i, tr) {
			pool.warm = pick
			return nil
		}
		ct := &tr.Candidates[c.trace]
		ct.HealthChecked, ct.Healthy, ct.reusedVerified = true, true, true
		return s.acceptResolution(ctx, key.title, ranked, i, pick.nzb, tr)
	}
	return nil
}

// reuseVerifiedPlay admits the preceding Play's exact NZB after its optimistic
// check has populated the verification cache. Re-rank with the current request
// so changed policy, client limits, and playback exclusions still apply.
func (s *Service) reuseVerifiedPlay(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, prepared *core.Resolution, pick recentWarmPick, library, feed []core.Release, trace *Trace) *core.Resolution {
	// A single verified release cannot establish the best mobile quality.
	if !core.IsAutoVersionSelector(req.Prefer) || mobileAuto(req.Client) {
		return nil
	}
	if prepared != nil && prepared.Title == req.Title.Key && len(prepared.NZB) > 0 &&
		s.now().Before(prepared.ResolvedAt.Add(recentWarmPickTTL)) {
		pick = recentWarmPick{release: prepared.Release, profile: prepared.ProfileIdentity, nzb: prepared.NZB}
	} else if !pick.optimistic {
		return nil
	}
	if pick.profile != profile.SelectionIdentity() || !rememberedVersionEligible(req.Client.Protocol, pick.release) {
		return nil
	}
	if pick.release.Protocol != core.ProtocolUsenet || len(pick.nzb) == 0 ||
		pick.release.OpensOnDemand() || usesPluginRanking(profile) ||
		s.recentlyFailedRelease(pick.release) || s.isBadRelease(pick.release) ||
		!s.recentlyVerifiedKeys(ctx, s.allVerificationKeys(pick.release)) {
		return nil
	}
	if rel, key, ok := s.LookupReleaseMeta(pick.release.ID); ok &&
		(key != req.Title.Key || rel.IndexerID != pick.release.IndexerID ||
			rel.NZBURL != pick.release.NZBURL || rel.NZBRef != pick.release.NZBRef ||
			rel.SourceHash != "" && pick.release.SourceHash != "" && rel.SourceHash != pick.release.SourceHash) {
		return nil
	}
	cached, ok := s.searchEntryFor(search)
	if !ok || cached.incomplete {
		return nil
	}
	pool := slices.Concat(cached.results, library, feed)
	if prepared != nil {
		pool = withRelease(pool, prepared.Release)
		pool = append(pool, prepared.Alternates...)
	}
	pool = withRelease(pool, pick.release)
	local := *trace
	local.Candidates = nil
	core.NotePrivate(ctx, pool)
	ranked, _, err := s.rankCandidatesLocal(core.WithLocalResponse(ctx), req, search, profile, pool, &local, "", false)
	if err != nil || len(ranked) == 0 {
		return nil
	}
	favorRequestedSource(ranked, req.Client)
	prioritizeOwnerTracksAt(ranked, declaredHeight(req.Client))
	s.preferCachedUsenetPeers(ctx, req, ranked, &local)
	rankAutoVideoCopy(ranked)
	keepAudioFallbacksLast(ranked)
	i := slices.IndexFunc(ranked, func(c candidate) bool { return pick.matches(c.rel) })
	if i < 0 || !s.canReuseAutoWinner(req.Title.Key, ranked, i, &local) {
		return nil
	}
	c := ranked[i]
	if c.audioEvidence < core.AudioUnknown || core.PlaybackAudioSearch(ctx).PrefersVerifiedAudio() && c.audioEvidence != core.AudioConfirmed {
		return nil
	}
	if c.identityWeak || c.identityConflict || c.audioUnverified || !pick.matches(c.rel) ||
		s.checkReleaseChoice(ctx, c.rel, pick.nzb) != nil || ctx.Err() != nil {
		return nil
	}
	ct := &local.Candidates[c.trace]
	ct.HealthChecked, ct.Healthy, ct.reusedVerified = true, true, true
	*trace = local
	trace.Discovery = append(trace.Discovery, DiscoveryTrace{Path: "verified-play", Count: 1})
	return s.acceptResolution(ctx, req.Title.Key, ranked, i, bytes.Clone(pick.nzb), trace)
}
