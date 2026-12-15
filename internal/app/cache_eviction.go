package app

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/ramcache"
	"github.com/braedonsaunders/ether/internal/segcache"
)

type cacheEvictionPolicy uint8

const (
	clearAllCache cacheEvictionPolicy = iota
	clearOneCache
	blockReleaseCache
)

type cacheEvictionResult struct {
	freed    int64
	retained []string
}

func (r *cacheEvictionResult) record(layer string, freed int64, retained bool) {
	r.freed += freed
	if retained {
		r.retained = append(r.retained, layer)
	}
}

func (r cacheEvictionResult) complete() bool { return len(r.retained) == 0 }

type cachePlaybackProtection struct {
	ids     map[string]bool
	playing bool
}

func (a *App) cachePlaybackProtection(ctx context.Context, releaseID string) cachePlaybackProtection {
	p := cachePlaybackProtection{ids: make(map[string]bool)}
	if a.playback != nil {
		for _, sessions := range [][]*core.PlaySession{a.playback.Sessions(), a.playback.RemoteSessions(ctx)} {
			for _, s := range sessions {
				id := s.SourceReleaseID()
				if id != "" {
					p.ids[id] = true
				}
				p.playing = p.playing || releaseID == "" || id == releaseID
			}
		}
	}
	return p
}

func (a *App) evictCachedRelease(ctx context.Context, id string, policy cacheEvictionPolicy, protected map[string]bool) cacheEvictionResult {
	a.cacheEvictionMu.Lock()
	defer a.cacheEvictionMu.Unlock()
	result := cacheEvictionResult{}
	var releases []segcache.ReleaseUsage
	if a.cache != nil && policy == clearAllCache {
		releases = a.cache.Releases()
		for _, release := range releases {
			if slices.Contains(release.Pins, playback.PinReasonLive) {
				protected[release.ReleaseID] = true
			}
		}
	} else if a.cache != nil {
		_, pins, _, err := a.cache.EvictionTarget(id)
		if err != nil || slices.Contains(pins, playback.PinReasonLive) {
			protected[id] = true
		}
	}
	if a.cache != nil {
		var freed int64
		var retained bool
		clear := func(id string, before int64) {
			n, kept := a.evictCachedSegments(id, policy, before, protected[id])
			freed += n
			retained = retained || kept
		}
		if policy == clearAllCache {
			for _, release := range releases {
				clear(release.ReleaseID, release.Bytes)
			}
		} else {
			clear(id, a.cache.ReleaseBytes(id))
		}
		result.record("segments", freed, retained)
	}
	var targets map[string]bool
	if policy != clearAllCache {
		targets = map[string]bool{id: true}
	}
	var ramBytes int64
	var ramRetained bool
	if a.engine != nil {
		decoded := a.engine.EvictIdleDecoded(id, protected)
		result.record("decodedSegments", decoded.HotBytes, decoded.HotRetained)
		ramBytes, ramRetained = decoded.MemoryBytes, decoded.MemoryRetained
	} else if policy == clearAllCache {
		ramBytes, ramRetained = a.memoryCache.Evict(ramcache.Usenet, nil, protected)
	}
	var bytes int64
	var retained bool
	if a.media != nil {
		bytes, retained = a.media.EvictIdleMemory(targets, protected)
	} else {
		bytes, retained = a.memoryCache.Evict(ramcache.Debrid, targets, protected)
	}
	ramBytes += bytes
	ramRetained = ramRetained || retained
	if policy == clearAllCache {
		if a.cachePlaybackProtection(ctx, "").playing {
			ramRetained = true
		} else {
			bytes, retained = a.memoryCache.Evict(ramcache.Transcode, nil, nil)
			ramBytes += bytes
			ramRetained = ramRetained || retained
		}
	}
	result.record("memory", ramBytes, ramRetained)
	if policy == clearAllCache && a.mediaFiles != nil {
		bytes, err := a.mediaFiles.ClearFiles()
		result.record("files", bytes, err != nil)
	}
	return result
}

func (a *App) evictCachedSegments(id string, policy cacheEvictionPolicy, before int64, busy bool) (int64, bool) {
	if busy {
		return 0, true
	}
	if a.engine != nil {
		release, idle := a.engine.HoldIdleDisk(id)
		if !idle {
			return 0, true
		}
		defer release()
	}
	if a.media != nil {
		release, idle := a.media.HoldIdleDisk(id)
		if !idle {
			return 0, true
		}
		defer release()
	}
	var err error
	switch policy {
	case clearAllCache:
		err = a.cache.ClearWithPinOverrides(id, playback.PinReasonInProgress)
	case clearOneCache:
		err = a.cache.ClearWithPinOverrides(id, "owner")
	case blockReleaseCache:
		err = a.cache.ClearBlockedRelease(id)
	}
	return max(0, before-a.cache.ReleaseBytes(id)), err != nil
}
