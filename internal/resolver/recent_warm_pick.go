package resolver

import (
	"bytes"
	"context"
	"reflect"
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
	if req.Prefer != "" || len(req.Exclude) != 0 || len(req.ExcludeReleases) != 0 {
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
	nzb        []byte
	verified   bool
	optimistic bool
	expires    time.Time
}

func (s *Service) rememberWarmPick(key warmPickKey, res *core.Resolution, unverified, optimistic bool) {
	if res == nil || res.Release.Protocol != core.ProtocolUsenet || res.Release.ID == "" ||
		(!res.HealthVerified && !unverified && !optimistic) || len(res.NZB) == 0 || len(res.NZB) > maxRecentWarmNZB {
		return
	}
	now := s.now()
	pick := recentWarmPick{release: res.Release, nzb: bytes.Clone(res.NZB), verified: res.HealthVerified, optimistic: optimistic, expires: now.Add(recentWarmPickTTL)}
	pick.release.Fallbacks = nil
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recentWarmPicks == nil {
		s.recentWarmPicks = make(map[warmPickKey]recentWarmPick)
	}
	boundMap(s.recentWarmPicks, maxRecentWarmPicks, func(p recentWarmPick) bool { return !now.Before(p.expires) })
	s.recentWarmPicks[key] = pick
}

func (s *Service) peekWarmPick(key warmPickKey) recentWarmPick {
	s.mu.RLock()
	pick := s.recentWarmPicks[key]
	s.mu.RUnlock()
	if !s.now().Before(pick.expires) {
		return recentWarmPick{}
	}
	return pick
}

func (s *Service) takeWarmPick(key warmPickKey) recentWarmPick {
	s.mu.Lock()
	pick := s.recentWarmPicks[key]
	delete(s.recentWarmPicks, key)
	s.mu.Unlock()
	if !s.now().Before(pick.expires) {
		return recentWarmPick{}
	}
	return pick
}

func (p recentWarmPick) matches(rel core.Release) bool {
	return len(p.nzb) != 0 && rel.Protocol == core.ProtocolUsenet && rel.ID == p.release.ID &&
		rel.IndexerID == p.release.IndexerID && rel.NZBURL == p.release.NZBURL && rel.NZBRef == p.release.NZBRef &&
		(rel.SourceHash == "" || p.release.SourceHash == "" || rel.SourceHash == p.release.SourceHash) &&
		reflect.DeepEqual(rel.Target, p.release.Target)
}

// reuseWarmPick runs on currently ranked primary candidates, after viewer
// choice, owner pins and release policy have been applied. Immediate reuse
// requires verification and current rank equivalence. Other eligible picks
// enter the last resort while normal validation runs.
func (s *Service) reuseWarmPick(ctx context.Context, key warmPickKey, ranked []candidate, pool *unverifiedPool, tr *Trace) *core.Resolution {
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
			drasticDowngrade(c, reference) || !samePreferenceTier(lead, c) ||
			lead.keys.sourceBand != c.keys.sourceBand || !releasepolicy.Equivalent(lead.policy, c.policy) ||
			s.recentlyFailedRelease(c.rel) || s.isBadRelease(c.rel) {
			continue
		}
		if s.checkReleaseChoice(ctx, c.rel, pick.nzb) != nil {
			continue
		}
		if !pick.verified || (i != 0 && !equivalentHedge(lead, c, margin)) {
			pool.warm = pick
			return nil
		}
		ct := &tr.Candidates[c.trace]
		ct.HealthChecked, ct.Healthy = true, true
		return s.acceptResolution(ctx, key.title, ranked, i, pick.nzb, tr)
	}
	return nil
}

// reuseVerifiedPlay admits the preceding Play's exact NZB after its optimistic
// check has populated the verification cache. Re-rank with the current request
// so changed policy, client limits, and playback exclusions still apply.
func (s *Service) reuseVerifiedPlay(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, prepared *core.Resolution, pick recentWarmPick, trace *Trace) *core.Resolution {
	// A single verified release cannot establish the best mobile quality.
	if mobileAuto(req.Client) {
		return nil
	}
	if prepared != nil && prepared.Title == req.Title.Key && len(prepared.NZB) > 0 &&
		s.now().Before(prepared.ResolvedAt.Add(recentWarmPickTTL)) {
		pick = recentWarmPick{release: prepared.Release, nzb: prepared.NZB}
	} else if !pick.optimistic {
		return nil
	}
	if !rememberedVersionEligible(req.Client.Protocol, pick.release) {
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
	local := *trace
	local.Candidates = nil
	core.NotePrivate(ctx, []core.Release{pick.release})
	ranked, _, err := s.rankCandidatesLocal(core.WithLocalResponse(ctx), req, search, profile, []core.Release{pick.release}, &local, "", false)
	if err != nil || len(ranked) == 0 {
		return nil
	}
	c := ranked[0]
	if c.identityWeak || c.identityConflict || c.audioUnverified || !pick.matches(c.rel) ||
		s.checkReleaseChoice(ctx, c.rel, pick.nzb) != nil || ctx.Err() != nil {
		return nil
	}
	ct := &local.Candidates[c.trace]
	ct.HealthChecked, ct.Healthy = true, true
	ct.Reason = "reused verified play selection"
	*trace = local
	trace.Discovery = append(trace.Discovery, DiscoveryTrace{Path: "verified-play", Count: 1})
	return s.acceptResolution(ctx, req.Title.Key, ranked, 0, bytes.Clone(pick.nzb), trace)
}
