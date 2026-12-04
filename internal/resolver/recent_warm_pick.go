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
	if req.User == nil || req.User.ID <= 0 || req.Client.ClientID == "" ||
		req.Client.Download || req.Prefer != "" || req.PreferredOnly || req.PreferVideoCodec != "" ||
		len(req.Exclude) != 0 || len(req.ExcludeReleases) != 0 ||
		req.Client.BroadcastBitrateKbps > 0 || req.Client.BroadcastReadyRelease != "" {
		return warmPickKey{}, false
	}
	return warmPickKey{req.User.ID, req.Client.ClientID, string(req.Client.Protocol), req.Title.Key}, true
}

type recentWarmPick struct {
	release  core.Release
	nzb      []byte
	verified bool
	expires  time.Time
}

func (s *Service) rememberWarmPick(key warmPickKey, res *core.Resolution, unverified bool) {
	if res == nil || res.Release.Protocol != core.ProtocolUsenet || res.Release.ID == "" ||
		(!res.HealthVerified && !unverified) || len(res.NZB) == 0 || len(res.NZB) > maxRecentWarmNZB {
		return
	}
	now := s.now()
	pick := recentWarmPick{release: res.Release, nzb: bytes.Clone(res.NZB), verified: res.HealthVerified, expires: now.Add(recentWarmPickTTL)}
	pick.release.Fallbacks = nil
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recentWarmPicks == nil {
		s.recentWarmPicks = make(map[warmPickKey]recentWarmPick)
	}
	boundMap(s.recentWarmPicks, maxRecentWarmPicks, func(p recentWarmPick) bool { return !now.Before(p.expires) })
	s.recentWarmPicks[key] = pick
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
	if len(pick.nzb) == 0 || s.recentlyFailedRelease(pick.release) || s.isBadRelease(pick.release) ||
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
