package newznab

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

type warmSearchKey struct{}

// Warm-ups can reuse every source's answer, even when Play returned before
// the rest of the fleet finished. A cold warm-up may use at most two sources.
func (m *Manager) reuseWarmSearch(ctx context.Context, req core.SearchRequest, clients []*Client) context.Context {
	if core.CachedIndexerSearch(ctx) {
		// An explicit viewer detail refresh can still search live.
		if !req.Fresh || core.IsUnattendedSearch(ctx) {
			m.logNoLiveBackgroundSearch(ctx, "cache-only context")
		}
		return ctx
	}
	if !core.IsUnattendedSearch(ctx) || usagePurpose(ctx) != core.IndexerPurposeWarmup || core.ContinuationSearch(ctx) {
		return ctx
	}
	cats, err := core.SearchCategories(req.Category)
	if err != nil {
		return ctx // Client.Search reports the invalid category.
	}
	const maxWarmSources = 2
	allowed := make(map[*Client]bool, maxWarmSources)
	for _, c := range clients {
		cfg := c.Config()
		if !cfg.Enabled || core.IndexerSkipped(ctx, c.indexerID()) || (core.TorrentOnlySearch(ctx) && !cfg.IsTorrent()) {
			continue
		}
		c.capsMu.Lock()
		caps := c.caps
		c.capsMu.Unlock()
		if (animeOnly(cfg, caps) && !isAnimeSearch(req)) ||
			(!cfg.UsesBackend() && len(routedCategories(cfg, caps, req)) == 0) ||
			!c.supportsSearchCategory(ctx, cfg, req.Category, cats) {
			continue
		}
		if !req.Fresh {
			key := cacheKey(c, req)
			if _, ready := c.cacheGet(ctx, key); ready {
				m.logNoLiveBackgroundSearch(ctx, "cached answer")
				return context.WithValue(ctx, warmSearchKey{}, map[*Client]bool(nil))
			}
			if _, recentMiss := c.cacheGet(ctx, key+primaryMissKey); recentMiss {
				m.logNoLiveBackgroundSearch(ctx, "recent miss")
				return context.WithValue(ctx, warmSearchKey{}, map[*Client]bool(nil))
			}
		}
		if len(allowed) < maxWarmSources {
			allowed[c] = true
		}
	}
	if len(allowed) == 0 {
		m.logNoLiveBackgroundSearch(ctx, "no eligible source")
	}
	return context.WithValue(ctx, warmSearchKey{}, allowed)
}

func (m *Manager) logNoLiveBackgroundSearch(ctx context.Context, reason string) {
	m.log.DebugContext(ctx, "background search admitted no live indexer requests", "purpose", usagePurpose(ctx), "reason", reason)
}

func cacheOnlySearch(ctx context.Context, c *Client) bool {
	if core.CachedIndexerSearch(ctx) {
		return true
	}
	allowed, ok := ctx.Value(warmSearchKey{}).(map[*Client]bool)
	return ok && core.IsUnattendedSearch(ctx) && !allowed[c]
}
