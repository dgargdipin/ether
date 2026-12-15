package resolver

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type cacheAutoKey struct{}

// Discovery can grow the slate several times. Keep release hits and misses
// so a decision does not reread the same directories for each larger slate.
type autoCacheStates struct {
	mu     sync.Mutex
	states map[string]core.ReleaseCacheState
	failed bool
}

func (m *autoCacheStates) read(ctx context.Context, ids []string, load func(context.Context, []string) map[string]core.ReleaseCacheState) map[string]core.ReleaseCacheState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failed {
		return nil
	}
	if m.states == nil {
		m.states = make(map[string]core.ReleaseCacheState, len(ids))
	}
	var missing []string
	for _, id := range ids {
		if _, ok := m.states[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		states := load(ctx, missing)
		if states == nil {
			m.failed = true
			return nil
		}
		for _, id := range missing {
			m.states[id] = states[id]
		}
	}
	out := make(map[string]core.ReleaseCacheState, len(ids))
	for _, id := range ids {
		out[id] = m.states[id]
	}
	return out
}

func (s *Service) SetLocalCacheStates(fn func(context.Context, []string) map[string]core.ReleaseCacheState) {
	s.cfgMu.Lock()
	s.localCacheStates = fn
	s.cfgMu.Unlock()
}

// preferCachedUsenetPeers ranks cached copies after the profile and device
// gates. Only eligible Usenet slots are reordered, preserving the positions
// reserved for local files, other sources and explicitly preferred editions.
func (s *Service) preferCachedUsenetPeers(ctx context.Context, req core.ResolveRequest, cands []candidate) {
	if ctx.Value(cacheAutoKey{}) == nil || !core.IsAutoVersionSelector(req.Prefer) || req.PreferVideoCodec != "" || len(cands) == 0 {
		return
	}
	s.cfgMu.RLock()
	load := s.localCacheStates
	s.cfgMu.RUnlock()
	if load == nil {
		return
	}
	tallest := 0
	for i := range cands {
		c := &cands[i]
		c.cacheTier = 0
		if cacheProfileEligible(*c) && !c.localFirst {
			tallest = max(tallest, c.keys.height)
		}
	}
	if req.Client.PreferredSourceHeight > 0 {
		// Preserve the height chosen by the explicit source request.
		tallest = cands[0].keys.height
	}
	var ids []string
	seen := make(map[string]bool)
	groups := make(map[cacheUsenetBand][]int)
	for i, c := range cands {
		if !cacheUsenetEligible(c) {
			continue
		}
		if req.Client.PreferredSourceHeight > 0 && c.keys.height != tallest {
			continue
		}
		band := cacheBand(c)
		groups[band] = append(groups[band], i)
		if c.keys.height == tallest && !seen[c.rel.ID] {
			ids = append(ids, c.rel.ID)
			seen[c.rel.ID] = true
		}
	}
	if len(ids) == 0 {
		return
	}
	read, ok := ctx.Value(cacheAutoKey{}).(*autoCacheStates)
	if !ok {
		read = &autoCacheStates{}
	}
	states := read.read(ctx, ids, load)
	if len(states) == 0 {
		return
	}
	var newest string
	var tied bool
	var lastPlayed time.Time
	for i := range cands {
		c := &cands[i]
		if c.keys.height != tallest || !cacheUsenetEligible(*c) {
			continue
		}
		state := states[c.rel.ID]
		switch {
		case core.CacheComplete(state.Bytes, state.Size):
			c.cacheTier = 2
		case state.Bytes <= 0 || state.LastPlayed.IsZero():
		case newest == "" || state.LastPlayed.After(lastPlayed):
			newest, lastPlayed, tied = c.rel.ID, state.LastPlayed, false
		case state.LastPlayed.Equal(lastPlayed) && c.rel.ID != newest:
			tied = true
		}
	}
	for _, slots := range groups {
		copies := make([]candidate, 0, len(slots))
		for _, i := range slots {
			c := &cands[i]
			if !tied && c.keys.height == tallest && c.rel.ID == newest {
				c.cacheTier = 1
			}
			copies = append(copies, *c)
		}
		slices.SortStableFunc(copies, func(a, b candidate) int { return b.cacheTier - a.cacheTier })
		for i, slot := range slots {
			// The source route prefers this Usenet slot, and its copy can change.
			copies[i].sourcePreferred = cands[slot].sourcePreferred
			cands[slot] = copies[i]
		}
	}
}

func cacheUsenetEligible(c candidate) bool {
	return cacheProfileEligible(c) && c.rel.ID != "" && c.rel.Protocol == core.ProtocolUsenet &&
		!c.keys.pack && !c.rel.UsenetEpisodePack() && !c.rel.OpensOnDemand() && !c.localFirst &&
		c.keys.addonOrder == 0
}

func cacheProfileEligible(c candidate) bool {
	return !c.identityWeak && !c.identityConflict && !c.audioUnverified && c.langOK &&
		!c.belowScore && !c.fallback && c.policy.Fallback == 0
}

type cacheUsenetBand struct {
	audioEvidence   core.AudioEvidence
	wantedAudio     bool
	langRank        int
	edition         string
	stereo          bool
	videoPenalty    int
	sourceBand      int
	viewerSubtitles bool
}

func cacheBand(c candidate) cacheUsenetBand {
	return cacheUsenetBand{
		audioEvidence: c.audioEvidence, wantedAudio: c.trackPreference > 0, langRank: c.langRank,
		edition: c.rel.Info.Edition, stereo: c.preferredStereo, videoPenalty: c.videoPenalty,
		sourceBand: c.keys.sourceBand, viewerSubtitles: c.hasViewerSubtitles,
	}
}

// cachedUsenetPrecedes protects the cache tie-break during ready-source reuse
// without changing the existing races between different kinds of source.
func cachedUsenetPrecedes(lead, backup candidate) bool {
	return lead.cacheTier > backup.cacheTier && cacheUsenetEligible(lead) && cacheUsenetEligible(backup) && cacheBand(lead) == cacheBand(backup)
}
