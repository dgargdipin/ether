package newznab

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
)

const warmingIndexerSkipReason = "Background warming uses saved releases so it leaves indexer requests for Play."

func (m *Manager) logSearchAdmission(ctx context.Context) {
	if core.CachedIndexerSearch(ctx) && debuggate.Enabled(ctx, m.log) {
		reason := core.IndexerSkipReasonCacheOnly
		if core.WarmingUsesKnownSources(ctx) {
			reason = warmingIndexerSkipReason
		}
		m.log.DebugContext(ctx, "background search admitted no live indexer requests", "purpose", usagePurpose(ctx), "reason", reason)
	}
}

func (m *Manager) logSearchFailure(ctx context.Context, c *Client, req core.SearchRequest, err error) {
	if errors.Is(err, ErrCategoryUnsupported) {
		return
	}
	cacheOnly := core.CachedIndexerSearch(ctx)
	if cacheOnly && errors.Is(err, core.ErrForegroundOnly) {
		// No request was admitted. The warm-up policy logs cache-only
		// admission separately, and a cache miss is an expected result.
		return
	}
	if debuggate.Enabled(ctx, m.log) {
		m.log.DebugContext(ctx, "indexer search failed", "purpose", core.IndexerPurpose(ctx),
			"cache_only", cacheOnly, "outcome", logredact.ErrorKind(err))
	}
}
