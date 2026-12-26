package resolver

import (
	"context"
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

func (s *Service) SetActiveCachedReleases(fn func([]string) map[string]bool) {
	s.cfgMu.Lock()
	s.activeCachedReleases = fn
	s.cfgMu.Unlock()
}

// preferCachedUsenetPeers ranks cached copies after the profile and device
// gates. Only eligible Usenet slots are reordered, preserving the positions
// reserved for local files, other sources and explicitly preferred editions.
func (s *Service) preferCachedUsenetPeers(ctx context.Context, req core.ResolveRequest, cands []candidate, trace *Trace) {
	if ctx.Value(cacheAutoKey{}) == nil || !core.IsAutoVersionSelector(req.Prefer) || req.PreferVideoCodec != "" || len(cands) == 0 {
		return
	}
	s.cfgMu.RLock()
	load, active := s.localCacheStates, s.activeCachedReleases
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
		if !cacheUsenetCopy(c) {
			continue
		}
		if cacheUsenetEligible(c) {
			band := cacheBand(c)
			groups[band] = append(groups[band], i)
		}
		if !seen[c.rel.ID] {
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
	var playing map[string]bool
	if active != nil {
		playing = active(ids)
	}
	states := read.read(ctx, ids, load)
	if len(states) == 0 && len(playing) == 0 {
		return
	}
	var newest string
	var tied bool
	var lastPlayed time.Time
	for i := range cands {
		c := &cands[i]
		if !cacheUsenetCopy(*c) {
			continue
		}
		state := states[c.rel.ID]
		if state.Bytes <= 0 && !playing[c.rel.ID] {
			continue
		}
		if block := cacheEligibilityBlock(*c, tallest); block != "" {
			noteCacheBlock(trace, *c, block)
			continue
		}
		switch {
		case playing[c.rel.ID]:
			c.cacheTier = 3
		case core.CacheComplete(state.Bytes, state.Size):
			c.cacheTier = 2
		case state.Bytes <= 0 || state.LastPlayed.IsZero():
		case newest == "" || state.LastPlayed.After(lastPlayed):
			newest, lastPlayed, tied = c.rel.ID, state.LastPlayed, false
		case state.LastPlayed.Equal(lastPlayed) && c.rel.ID != newest:
			tied = true
		}
	}
	lead := cands[0]
	for _, slots := range groups {
		for j, slot := range slots {
			c := &cands[slot]
			if !tied && c.rel.ID == newest {
				c.cacheTier = 1
			}
			if c.cacheTier == 0 {
				continue
			}
			if lead.rel.ID != c.rel.ID {
				noteCacheBlock(trace, *c, cacheBandBlock(*c, lead))
			}
			// Subtitle evidence is compared pairwise. Move through this band's
			// slots without crossing a peer with a conflicting subtitle fact.
			for k := j; k > 0; k-- {
				prev := slots[k-1]
				if cands[prev].cacheTier >= cands[slot].cacheTier {
					break
				}
				if !sameCacheSubtitles(cands[slot], cands[prev]) {
					noteCacheBlock(trace, cands[slot], "subtitles")
					break
				}
				if trace != nil {
					ct := &trace.Candidates[cands[slot].trace]
					ct.CachePromoted = true
					if prev == 0 {
						ct.CacheBlock = ""
					}
				}
				cands[prev].sourcePreferred, cands[slot].sourcePreferred = cands[slot].sourcePreferred, cands[prev].sourcePreferred
				cands[prev], cands[slot] = cands[slot], cands[prev]
				slot = prev
			}
		}
	}
}

func noteCacheBlock(trace *Trace, c candidate, block string) {
	if trace != nil && block != "" {
		trace.Candidates[c.trace].CacheBlock = block
	}
}

func cacheUsenetCopy(c candidate) bool {
	return c.rel.ID != "" && c.rel.Protocol == core.ProtocolUsenet &&
		!c.keys.pack && !c.rel.UsenetEpisodePack() && !c.rel.OpensOnDemand() && !c.localFirst &&
		c.keys.addonOrder == 0
}

func cacheUsenetEligible(c candidate) bool {
	return cacheUsenetCopy(c) && cacheProfileEligible(c)
}

func cacheEligibilityBlock(c candidate, height int) string {
	switch {
	case c.identityWeak || c.identityConflict:
		return "title"
	case c.audioUnverified || c.audioKnownWrong || !c.langOK:
		return "audioLanguage"
	case c.belowScore:
		return "score"
	case c.fallback:
		return "quality"
	case c.policy.Fallback != 0:
		return "profile"
	case c.keys.height != height:
		return "height"
	default:
		return ""
	}
}

func cacheProfileEligible(c candidate) bool {
	return !c.identityWeak && !c.identityConflict && !c.audioUnverified && !c.audioKnownWrong && c.langOK &&
		!c.belowScore && !c.fallback && c.policy.Fallback == 0
}

type cacheUsenetBand struct {
	audioEvidence core.AudioEvidence
	wantedAudio   bool
	langRank      int
	edition       string
	stereo        bool
	videoPenalty  int
	hybridDV      bool
	sourceBand    int
	height        int
}

func cacheBand(c candidate) cacheUsenetBand {
	return cacheUsenetBand{
		audioEvidence: min(core.AudioUnknown, c.audioEvidence), wantedAudio: c.trackPreference > 0, langRank: c.langRank,
		edition: c.rel.Info.Edition, stereo: c.preferredStereo, videoPenalty: c.videoPenalty, hybridDV: c.hybridDV,
		sourceBand: c.keys.sourceBand, height: c.keys.height,
	}
}

func sameCacheSubtitles(a, b candidate) bool {
	if a.subtitlesProbed != b.subtitlesProbed {
		return !a.subtitlesMissing
	}
	return a.hasViewerSubtitles == b.hasViewerSubtitles
}

func cacheBandBlock(a, b candidate) string {
	x, y := cacheBand(a), cacheBand(b)
	switch {
	case x.height != y.height:
		return "height"
	case x.audioEvidence != y.audioEvidence || x.wantedAudio != y.wantedAudio || x.langRank != y.langRank:
		return "audioLanguage"
	case x.edition != y.edition:
		return "edition"
	case x.stereo != y.stereo || x.videoPenalty != y.videoPenalty || x.hybridDV != y.hybridDV:
		return "device"
	case x.sourceBand != y.sourceBand || !cacheUsenetCopy(b):
		return "source"
	case !sameCacheSubtitles(a, b):
		return "subtitles"
	default:
		return ""
	}
}

// cachedUsenetPrecedes protects the cache tie-break during ready-source reuse
// without changing the existing races between different kinds of source.
func cachedUsenetPrecedes(lead, backup candidate) bool {
	return lead.cacheTier > backup.cacheTier && cacheUsenetEligible(lead) && cacheUsenetEligible(backup) && cacheBandBlock(lead, backup) == ""
}
