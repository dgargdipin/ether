package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/lru"
)

// Store a strip of ordered keys for successive pages, with independently
// bounded memory. Full title payloads use the regular browse page cache.
const titleUnionWindowSize = 2048

type titleUnionStamp struct {
	catalogue uint64
	viewer    int64
	durable   string
	release   int64
}

type titleUnionCountKey struct {
	stamp titleUnionStamp
	scope string
	gate  int64
}

type titleUnionWindowKey struct {
	count  titleUnionCountKey
	sort   core.SortOrder
	desc   bool
	viewed bool
	user   int64
	start  int
	gate   int64
}

func (c *Catalog) titleUnionRevision(ctx context.Context, plan titleUnionPlan) (titleUnionStamp, bool) {
	stamp := titleUnionStamp{catalogue: c.writeGen.Load(), viewer: core.CatalogViewerID(ctx)}
	values := []string{
		"generation",
		"COALESCE((SELECT committed FROM state_watch_listing WHERE user_id=?),0)",
		"COALESCE((SELECT generation FROM watchlist_items_revision WHERE user_id=?),0)",
	}
	args := []any{stamp.viewer, stamp.viewer}
	if plan.hasPlugins {
		values = append(values,
			"COALESCE((SELECT revision FROM plugin_catalogue_revision WHERE id=1),0)",
			"COALESCE((SELECT revision FROM plugin_catalogue_schema_revision WHERE id=1),0)")
	}
	for _, id := range plan.collections {
		values = append(values, "COALESCE((SELECT revision FROM plugin_collection_revisions WHERE collection_id=?),0)")
		args = append(args, id)
	}
	// Probe both sides of the release boundary with the revision read. A
	// pending date can appear after a scope was cached, and a request may
	// first encounter it after it airs. Either edge changing invalidates
	// the count, windows and pages without a periodic clock bucket.
	releaseOffset := len(values)
	for _, typ := range plan.clock.native {
		values, args = appendTitleUnionReleaseEdges(values, args, "released_ts", "catalog_titles", "type", typ, plan.clock.at)
	}
	if plan.clock.at != 0 {
		seen := make(map[core.LibraryID]bool)
		for _, source := range plan.sources {
			id := source.PluginLibrary
			if id == 0 || seen[id] {
				continue
			}
			seen[id] = true
			// Collections read the release date from their source item.
			// This probe also covers a library visible only through a pick.
			values, args = appendTitleUnionReleaseEdges(values, args, "released", "plugin_items", "library_id", id, plan.clock.at)
		}
	}
	revisions := make([]int64, len(values))
	dest := make([]any, len(values))
	for i := range revisions {
		dest[i] = &revisions[i]
	}
	if err := c.db.QueryRowContext(ctx, "SELECT "+strings.Join(values, ",")+" FROM viewer_policy_generation WHERE id=1", args...).Scan(dest...); err != nil {
		// Partial binaries may omit one of the durable revision sources.
		return titleUnionStamp{}, false
	}
	stamp.durable = fmt.Sprint(revisions)
	for i := releaseOffset; i < len(revisions); i += 2 {
		if next := revisions[i]; next != 0 && (stamp.release == 0 || next < stamp.release) {
			stamp.release = next
		}
	}
	return stamp, true
}

func appendTitleUnionReleaseEdges(values []string, args []any, column, table, scope string, id any, now int64) ([]string, []any) {
	from := " FROM " + table + " WHERE " + scope + "=? AND " + column
	values = append(values,
		"COALESCE((SELECT MIN("+column+")"+from+">?),0)",
		"COALESCE((SELECT MAX("+column+")"+from+"<=?),0)")
	return values, append(args, id, now, id, now)
}

func titleUnionScope(filters []string, ranks []core.TitleBrowseRank) (string, bool) {
	h := sha256.New()
	enc := json.NewEncoder(h)
	if err := enc.Encode(filters); err != nil {
		return "", false
	}
	for _, rank := range ranks {
		args := rank.CacheArgs
		if args == nil {
			args = rank.MembershipArgs
		}
		if rank.MembershipSQL == "" {
			return "", false
		}
		if err := enc.Encode(rank.MembershipSQL); err != nil {
			return "", false
		}
		if err := enc.Encode(args); err != nil {
			return "", false
		}
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

func (c *Catalog) cachedTitleUnionPage(ctx context.Context, q core.BrowseQuery, plan titleUnionPlan, filterKeys []string, plugins []core.TitleBrowseRank, stamp titleUnionStamp) (core.Page, error) {
	scope, ok := titleUnionScope(filterKeys, plugins)
	if !ok {
		return c.readTitleUnionPage(ctx, q, plan)
	}
	countKey := titleUnionCountKey{stamp: stamp, scope: scope}
	noteTitleUnionExpiry(ctx, stamp.release)
	if gate, err := c.titleUnionBoundary(ctx, countKey, plan.clock.at, plan.clock.membership, plan.sources); err != nil {
		return core.Page{}, err
	} else {
		countKey.gate = gate
		noteTitleUnionExpiry(ctx, gate)
	}
	responseexpiry.ReportScope(ctx)
	if core.BoundedItemTotals(ctx) {
		return c.cachedBoundedTitleUnionPage(ctx, q, plan, countKey)
	}
	c.cacheMu.Lock()
	if c.titleUnionCounts == nil {
		c.titleUnionCounts = lru.New(lru.Options[titleUnionCountKey, int]{MaxEntries: 512})
		c.titleUnionRanks = lru.New(lru.Options[titleUnionWindowKey, []titleUnionRow]{
			MaxEntries: 128, MaxCost: 16 << 20,
			Cost: func(_ titleUnionWindowKey, rows []titleUnionRow) int64 { return 256 + int64(cap(rows))*96 },
		})
	}
	total, counted := c.titleUnionCounts.Get(countKey)
	c.cacheMu.Unlock()
	if !counted {
		var err error
		total, err = c.titleUnionReads.Do(ctx, countKey, func(ctx context.Context) (int, error) {
			c.cacheMu.Lock()
			total, ok := c.titleUnionCounts.Get(countKey)
			c.cacheMu.Unlock()
			if ok {
				return total, nil
			}
			total, err := c.countTitleUnion(ctx, plan)
			if err == nil {
				c.rememberTitleUnion(ctx, plan, countKey, total, nil, nil, "", core.Page{})
			}
			return total, err
		})
		if err != nil {
			return core.Page{}, err
		}
	}
	if q.Limit <= 0 || q.Offset >= total {
		return core.Page{Items: []core.Title{}, Total: total, TotalExact: true}, nil
	}

	start := q.Offset / titleUnionWindowSize * titleUnionWindowSize
	take := min(q.Limit, total-q.Offset)
	windowKey, err := c.titleUnionPageWindowKey(ctx, q, plan, countKey, start)
	if err != nil {
		return core.Page{}, err
	}
	pageKey := fmt.Sprintf("title-union:%+v:%d:%d", windowKey, q.Offset, q.Limit)
	c.cacheMu.Lock()
	entry, pageHit := c.browseCache.Get(pageKey)
	window, windowHit := c.titleUnionRanks.Get(windowKey)
	var after *titleUnionRow
	if start > 0 && !windowHit && titleUnionCanSeek(q.Sort) {
		prev := windowKey
		prev.start -= titleUnionWindowSize
		if rows, ok := c.titleUnionRanks.Get(prev); ok && len(rows) >= titleUnionWindowSize {
			after = &rows[titleUnionWindowSize-1]
		}
	}
	c.cacheMu.Unlock()
	if pageHit {
		if entry.page.Total == total && len(entry.page.Items) == take {
			return cloneTitleUnionPage(entry.page), nil
		}
		return c.recoverTitleUnionPage(ctx, q, plan, windowKey, pageKey)
	}
	end := q.Offset - start + take
	if !windowHit || len(window) < end {
		query := q
		query.Offset, query.Limit = start, min(total-start, max(titleUnionWindowSize, end))
		var err error
		window, err = c.rankTitleUnion(ctx, plan, query, total, after)
		if err != nil {
			return core.Page{}, err
		}
	}
	if len(window) < end {
		return c.recoverTitleUnionPage(ctx, q, plan, windowKey, pageKey)
	}
	rows := window[q.Offset-start : end]
	page, err := c.hydrateTitleUnionPage(ctx, q, total, rows)
	if err != nil {
		return core.Page{}, err
	}
	if page.Total != total || len(page.Items) != take {
		return c.recoverTitleUnionPage(ctx, q, plan, windowKey, pageKey)
	}
	c.rememberTitleUnion(ctx, plan, countKey, total, &windowKey, window, pageKey, page)
	return page, nil
}

func (c *Catalog) cachedBoundedTitleUnionPage(ctx context.Context, q core.BrowseQuery, plan titleUnionPlan, countKey titleUnionCountKey) (core.Page, error) {
	key, err := c.titleUnionPageWindowKey(ctx, q, plan, countKey, 0)
	if err != nil {
		return core.Page{}, err
	}
	// The bounded total and its exactness depend on the page's lookahead.
	// Infuse's first page can also use a maintained upper bound.
	pageKey := fmt.Sprintf("title-union-bounded:%+v:%d:%d:%t", key, q.Offset, q.Limit, q.Offset == 0 && core.FirstPageItemTotal(ctx))
	c.cacheMu.Lock()
	entry, hit := c.browseCache.Get(pageKey)
	c.cacheMu.Unlock()
	if hit {
		return cloneTitleUnionPage(entry.page), nil
	}
	page, err := c.readTitleUnionPage(ctx, q, plan)
	if err == nil && c.titleUnionCacheCurrent(ctx, plan, countKey, key.gate) {
		c.cacheMu.Lock()
		c.browseCache.Add(pageKey, cachedBrowse{page: cloneTitleUnionPage(page), gen: countKey.stamp.catalogue})
		c.cacheMu.Unlock()
	}
	return page, err
}

func (c *Catalog) titleUnionPageWindowKey(ctx context.Context, q core.BrowseQuery, plan titleUnionPlan, countKey titleUnionCountKey, start int) (titleUnionWindowKey, error) {
	key := titleUnionWindowKey{count: countKey, sort: q.Sort, desc: q.Desc, viewed: q.SortLastViewed, user: q.SortViewerID, start: start}
	if len(plan.clock.order.parts) != 0 {
		orderScope := countKey
		orderScope.scope += ":added"
		gate, err := c.titleUnionBoundary(ctx, orderScope, plan.clock.at, plan.clock.order, nil)
		if err != nil {
			return titleUnionWindowKey{}, err
		}
		key.gate = gate
		noteTitleUnionExpiry(ctx, gate)
	}
	return key, nil
}

func noteTitleUnionExpiry(ctx context.Context, boundary int64) {
	if boundary != 0 {
		responseexpiry.Note(ctx, time.Unix(boundary, 0))
	}
}

// Recover from an incomplete window without treating its length as an end
// marker. The retry reads the exact offset from the entire ranked union.
func (c *Catalog) recoverTitleUnionPage(ctx context.Context, q core.BrowseQuery, plan titleUnionPlan, key titleUnionWindowKey, pageKey string) (core.Page, error) {
	c.cacheMu.Lock()
	c.titleUnionCounts.Remove(key.count)
	c.titleUnionRanks.Remove(key)
	c.browseCache.Remove(pageKey)
	c.cacheMu.Unlock()
	q.DirectTitleUnion = true
	return c.readTitleUnionPage(ctx, q, plan)
}

func (c *Catalog) titleUnionCacheCurrent(ctx context.Context, plan titleUnionPlan, countKey titleUnionCountKey, orderGate int64) bool {
	// Rank and count queries are separate statements. Publish only when
	// the generations still describe the rows we started reading.
	if current, ok := c.titleUnionRevision(ctx, plan); !ok || current != countKey.stamp {
		return false
	}
	now := c.now().Unix()
	return (countKey.stamp.release == 0 || now < countKey.stamp.release) &&
		(countKey.gate == 0 || now < countKey.gate) && (orderGate == 0 || now < orderGate)
}

func (c *Catalog) rememberTitleUnion(ctx context.Context, plan titleUnionPlan, countKey titleUnionCountKey, total int, windowKey *titleUnionWindowKey, window []titleUnionRow, pageKey string, page core.Page) {
	var orderGate int64
	if windowKey != nil {
		orderGate = windowKey.gate
	}
	if !c.titleUnionCacheCurrent(ctx, plan, countKey, orderGate) {
		return
	}
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	c.titleUnionCounts.Add(countKey, total)
	if windowKey != nil {
		if existing, ok := c.titleUnionRanks.Get(*windowKey); !ok || len(existing) < len(window) {
			c.titleUnionRanks.Add(*windowKey, window)
		}
	}
	if pageKey != "" {
		c.browseCache.Add(pageKey, cachedBrowse{page: cloneTitleUnionPage(page), gen: countKey.stamp.catalogue})
	}
}

func cloneTitleUnionPage(page core.Page) core.Page {
	items := make([]core.Title, len(page.Items))
	for i := range items {
		items[i] = cloneTitle(page.Items[i])
	}
	page.Items = items
	return page
}
