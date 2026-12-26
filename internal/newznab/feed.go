package newznab

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// maxDailyFeedHits bounds the single-page recent-release poll per source.
const maxDailyFeedHits = 48

// FeedSources reports capabilities without making a request. Built-in sites
// remain searchable but are not treated as paginated feeds without that contract.
func (m *Manager) FeedSources() []core.ReleaseFeed {
	return m.feedSources(false)
}

// FeedSourcesForUpgrade includes fingerprints used by older binaries.
func (m *Manager) FeedSourcesForUpgrade() []core.ReleaseFeed {
	return m.feedSources(true)
}

// FeedPolicySources uses the saved runtime rows so the policy relabel
// can include stream add-ons even when the plugin host could not start.
func FeedPolicySources(rows []config.Indexer) []core.ReleaseFeed {
	var feeds []core.ReleaseFeed
	for _, cfg := range rows {
		if cfg.Enabled {
			feeds = append(feeds, core.ReleaseFeed{
				ID: indexerIDFor(cfg), Protocol: cfg.Protocol,
				Generation: feedGeneration(cfg), LegacyGeneration: legacyFeedGeneration(cfg),
			})
		}
	}
	return feeds
}

func (m *Manager) feedSources(upgrade bool) []core.ReleaseFeed {
	out := []core.ReleaseFeed{}
	for _, c := range m.Clients() {
		cfg := c.Config()
		if !cfg.Enabled {
			continue
		}
		c.capsMu.Lock()
		page := 0
		caps := c.caps
		if caps != nil {
			page = caps.LimitMax
		}
		c.capsMu.Unlock()
		anime := animeOnly(cfg, caps)
		movies, tv := recentMovieAndTVCategories(cfg)
		var mediaTypes []core.MediaType
		if len(supportedCategories(movies, caps)) > 0 {
			mediaTypes = append(mediaTypes, core.TypeMovie)
		}
		if len(supportedCategories(tv, caps)) > 0 {
			mediaTypes = append(mediaTypes, core.TypeEpisode)
		}
		categories := supportedCategories(recentCategories(cfg), caps)
		feedLimit := maxDailyFeedHits
		if cfg.UnlimitedDailyLimit {
			feedLimit = 0
		}
		f := core.ReleaseFeed{
			ID: indexerIDFor(cfg), Name: indexerName(cfg), Protocol: cfg.Protocol,
			Generation: feedGeneration(cfg),
			Categories: categories, MediaTypes: mediaTypes, Supported: hasRecentFeed(cfg) && caps.allowsMode("search") && !anime && len(categories) > 0,
			DailyLimit: c.DailyAPILimit(), UnlimitedDailyLimit: cfg.UnlimitedDailyLimit,
			PageMax: page, DailyFeedLimit: feedLimit,
			SinglePage: cfg.UsesBackend(), AnimeOnly: anime,
		}
		if upgrade {
			f.LegacyGeneration = legacyFeedGeneration(cfg)
			f.FirstResultGeneration = resultFingerprint(cfg, true)
		}
		if !f.Supported {
			f.Reason = "This source has no recent-release listing; Ether searches it for a title when needed."
		}
		out = append(out, f)
	}
	return out
}

// Recent fetches one page, charging the same account-wide limits as Search.
// Caps disambiguate category support before a Newznab feed is read.
func (m *Manager) Recent(ctx context.Context, id string, offset, limit int) ([]core.Release, error) {
	if core.WarmingUsesKnownSources(ctx) {
		m.logSearchAdmission(ctx)
		return nil, core.ErrForegroundOnly
	}
	for _, c := range m.Clients() {
		if c.indexerID() != id {
			continue
		}
		cfg := c.Config()
		if !cfg.Enabled || !hasRecentFeed(cfg) || namedAnimeSource(cfg) {
			return nil, fmt.Errorf("recent-release feed is not enabled")
		}
		ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposeFeed)
		if cfg.UsesBackend() {
			if offset > 0 {
				return nil, nil
			}
			return c.backendRecent(ctx)
		}
		return c.recent(ctx, offset, limit)
	}
	return nil, fmt.Errorf("release-feed source no longer configured")
}

// hasRecentFeed reports whether an indexer lists its recent releases: a
// Newznab/Torznab API, or a built-in site's latest-releases page. Stremio
// addons and plugin sources only answer title searches.
func hasRecentFeed(cfg config.Indexer) bool {
	return !cfg.UsesBackend() || cfg.Kind == config.IndexerKindCardigann
}

func recentCategories(cfg config.Indexer) []int {
	movies, tv := recentMovieAndTVCategories(cfg)
	return append(append([]int{}, movies...), tv...)
}

func recentMovieAndTVCategories(cfg config.Indexer) (movies, tv []int) {
	movies, tv = cfg.MovieCategories, cfg.TVCategories
	if len(movies) == 0 {
		movies = []int{2000}
	}
	if len(tv) == 0 {
		tv = []int{5000}
	}
	return movies, tv
}

func (c *Client) recent(ctx context.Context, offset, limit int) ([]core.Release, error) {
	// Its own record of private copies, stored with the cached feed page.
	ctx, _ = core.WithPrivateHashes(ctx)
	cfg := c.Config()
	caps, err := c.Caps(ctx)
	if ctx.Err() != nil || errors.Is(err, core.ErrBudgetExhausted) || errors.Is(err, core.ErrIndexerHostBusy) {
		return nil, err
	}
	cats := supportedCategories(recentCategories(cfg), caps)
	if !caps.allowsMode("search") || animeOnly(cfg, caps) || len(cats) == 0 {
		return nil, nil
	}
	q := url.Values{"t": {"search"}, "extended": {"1"}, "limit": {strconv.Itoa(caps.maxResults(min(100, max(1, limit))))}, "cat": {joinCats(cats)}, "offset": {strconv.Itoa(max(0, offset))}}
	rs, err := c.doSearch(ctx, q, c.clientIdentity(), config.IdentityMediaAny)
	if err == nil && offset == 0 && len(rs) > 0 {
		c.cachePut(ctx, c.indexerID()+"|feed|"+searchIdentity(cfg), rs)
	}
	return rs, err
}

// Category listings reuse a bounded set of paid-for releases. Categories
// with no cached results can still be searched by title.
func (c *Client) cachedCategoryListing(ctx context.Context, cats []int) ([]core.Release, error) {
	if c.db == nil {
		return nil, nil
	}
	var out []core.Release
	seen := map[string]bool{}
	add := func(rs []core.Release) {
		core.NotePrivate(ctx, rs)
		for _, r := range rs {
			inCategory := slices.ContainsFunc(cats, func(cat int) bool {
				return r.Category == cat || (cat%1000 == 0 && r.Category/1000 == cat/1000)
			})
			if inCategory && !seen[r.ID] {
				out = append(out, r)
				seen[r.ID] = true
			}
		}
	}
	now := c.now()
	hot := map[string]bool{}
	for _, job := range c.cacheWriter.recentSearches(now, c.indexerID(), 16) {
		if rs, ok := c.readSearchWrite(ctx, job); ok {
			hot[job.key] = true
			add(rs)
		}
	}
	rows, err := c.db.QueryContext(ctx, `SELECT cache_key,`+searchCacheResultsSQL+` FROM newznab_cache WHERE indexer_id=? AND expires_at>? ORDER BY expires_at DESC LIMIT 16`, c.indexerID(), now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key, raw string
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, err
		}
		if hot[key] {
			continue
		}
		if rs, private, ok := c.decodeCachedPrivate(raw); ok {
			core.NotePrivateHashes(ctx, private)
			add(rs)
		}
	}
	slices.SortStableFunc(out, func(a, b core.Release) int { return b.PubDate.Compare(a.PubDate) })
	return out[:min(100, len(out))], rows.Err()
}

// CachedReleases reuses a bounded set of already-paid-for search/feed results.
// It performs no requests, capability discovery, cache refresh, or downloads.
func (m *Manager) CachedReleases(ctx context.Context) ([]core.Release, error) {
	if m.db == nil {
		return nil, nil
	}
	clients := map[string]*Client{}
	for _, c := range m.Clients() {
		if c.Config().Enabled {
			clients[c.indexerID()] = c
		}
	}
	var out []core.Release
	seen := map[string]bool{}
	add := func(rs []core.Release) bool {
		core.NotePrivate(ctx, rs)
		for _, r := range rs {
			if !seen[r.ID] {
				seen[r.ID] = true
				out = append(out, r)
				if len(out) == 5000 {
					return true
				}
			}
		}
		return false
	}
	now := time.Now()
	hot := map[string]bool{}
	for _, job := range m.opts.cacheWriter.recentSearches(now, "", 100) {
		if c := clients[job.indexer]; c != nil {
			if rs, ok := c.readSearchWrite(ctx, job); ok {
				hot[job.key] = true
				if add(rs) {
					return out, nil
				}
			}
		}
	}
	rows, err := m.db.QueryContext(ctx, `SELECT cache_key,indexer_id,`+searchCacheResultsSQL+` FROM newznab_cache WHERE expires_at>? ORDER BY expires_at DESC LIMIT 100`, now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key, id, raw string
		if err = rows.Scan(&key, &id, &raw); err != nil {
			return nil, err
		}
		c := clients[id]
		if c == nil || hot[key] {
			continue
		}
		if rs, private, ok := c.decodeCachedPrivate(raw); ok {
			core.NotePrivateHashes(ctx, private)
			if add(rs) {
				return out, nil
			}
		}
	}
	return out, rows.Err()
}
