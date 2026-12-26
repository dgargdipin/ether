package app

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/plugins"
)

const (
	maxTitleDetailPlugins      = 3
	maxTitleDetailCategories   = 12
	maxTitleDetailItems        = 200
	maxTitleDetailItemText     = 1200
	maxTitleDetailSummaryText  = 1200
	maxTitleDetailShortText    = 120
	maxTitleDetailTagText      = 64
	maxTitleDetailConcurrency  = 4
	maxTitleDetailCacheEntries = 2048
	titleDetailCallTimeout     = 8 * time.Second
	titleDetailFreshTTL        = 6 * time.Hour
	titleDetailErrorRetry      = 5 * time.Minute
	titleDetailEmptyRetry      = 15 * time.Minute
)

// surfaceTitleDetails serves cached read-only title.detail plugin payloads on
// opened item pages without ever blocking on plugin execution.
type surfaceTitleDetails struct{ app *App }

var _ frontend.TitleDetailSource = surfaceTitleDetails{}

func (s surfaceTitleDetails) TitleDetails(_ context.Context, viewer *core.Viewer, title core.Title) ([]frontend.TitleDetail, bool) {
	if s.app == nil || s.app.pluginsRT == nil || s.app.pluginsRT.titleDetails == nil {
		return nil, false
	}
	return s.app.pluginsRT.titleDetails.TitleDetails(viewer, title)
}

type titleDetailTarget struct {
	pluginID   string
	pluginName string
	version    string
	route      string
}

type titleDetailCacheKey struct {
	pluginID string
	version  string
	route    string
	titleKey string
}

type titleDetailEntry struct {
	detail     frontend.TitleDetail
	hasValue   bool
	fetched    time.Time
	retryAfter time.Time
	lastUsed   time.Time
}

// titleDetailCache owns the host-side cache and bounded, deduplicated
// background lookups for title.detail plugin slots. Item-page reads inspect
// only in-memory state and never wait on plugin execution or DB queries.
type titleDetailCache struct {
	mu          sync.Mutex
	targets     map[string]titleDetailTarget
	ordered     []titleDetailTarget
	entries     map[titleDetailCacheKey]titleDetailEntry
	inflight    map[titleDetailCacheKey]struct{}
	pluginEpoch map[string]uint64

	sem         chan struct{}
	call        func(context.Context, string, plugins.Request) (plugins.Response, error)
	start       func(func(context.Context)) bool
	now         func() time.Time
	callTimeout time.Duration
	freshTTL    time.Duration
	errorRetry  time.Duration
	emptyRetry  time.Duration
	maxEntries  int
	maxPlugins  int
}

func newTitleDetailCache(mgr *plugins.Manager, bg *lifecycle.Group, clock func() time.Time) *titleDetailCache {
	if clock == nil {
		clock = time.Now
	}
	var callFn func(context.Context, string, plugins.Request) (plugins.Response, error)
	if mgr != nil {
		callFn = mgr.Call
	}
	var startFn func(func(context.Context)) bool
	if bg != nil {
		startFn = bg.Start
	}
	return &titleDetailCache{
		targets:     map[string]titleDetailTarget{},
		entries:     map[titleDetailCacheKey]titleDetailEntry{},
		inflight:    map[titleDetailCacheKey]struct{}{},
		pluginEpoch: map[string]uint64{},
		sem:         make(chan struct{}, maxTitleDetailConcurrency),
		call:        callFn,
		start:       startFn,
		now:         clock,
		callTimeout: titleDetailCallTimeout,
		freshTTL:    titleDetailFreshTTL,
		errorRetry:  titleDetailErrorRetry,
		emptyRetry:  titleDetailEmptyRetry,
		maxEntries:  maxTitleDetailCacheEntries,
		maxPlugins:  maxTitleDetailPlugins,
	}
}

func titleDetailTargetFor(ctx context.Context, mgr *plugins.Manager, r plugins.Record) (titleDetailTarget, bool) {
	if !r.Enabled || r.Shadow || r.Manifest.Ether == nil || !r.Manifest.HasCapability(plugins.CapUI) {
		return titleDetailTarget{}, false
	}
	var route string
	for _, slot := range r.Manifest.Ether.Contributes.Slots {
		if slot.Slot == "title.detail" && strings.HasPrefix(slot.Route, "/") {
			route = slot.Route
			break
		}
	}
	if route == "" {
		return titleDetailTarget{}, false
	}
	if mgr != nil {
		if g, err := mgr.GrantsOf(ctx, r.ID); err == nil && slices.Contains(g.Revoked, string(plugins.CapUI)) {
			return titleDetailTarget{}, false
		}
	}
	return titleDetailTarget{
		pluginID:   r.ID,
		pluginName: r.Name,
		version:    r.Version,
		route:      route,
	}, true
}

func (c *titleDetailCache) syncRecord(ctx context.Context, mgr *plugins.Manager, r plugins.Record) {
	if c == nil || r.ID == "" {
		return
	}
	target, ok := titleDetailTargetFor(ctx, mgr, r)
	c.mu.Lock()
	defer c.mu.Unlock()
	if ok {
		c.targets[r.ID] = target
	} else {
		delete(c.targets, r.ID)
	}
	c.pluginEpoch[r.ID]++
	c.evictPluginLocked(r.ID)
	c.rebuildOrderedLocked()
}

func (c *titleDetailCache) removePlugin(id string) {
	if c == nil || id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.targets, id)
	c.pluginEpoch[id]++
	c.evictPluginLocked(id)
	c.rebuildOrderedLocked()
}

func (c *titleDetailCache) reloadFromManager(ctx context.Context, mgr *plugins.Manager) {
	if c == nil || mgr == nil {
		return
	}
	records, err := mgr.List(ctx)
	if err != nil {
		return
	}
	next := make(map[string]titleDetailTarget)
	for _, r := range records {
		if target, ok := titleDetailTargetFor(ctx, mgr, r); ok {
			next[r.ID] = target
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	changed := false
	for id, old := range c.targets {
		cur, ok := next[id]
		if !ok || cur != old {
			delete(c.targets, id)
			c.pluginEpoch[id]++
			c.evictPluginLocked(id)
			changed = true
		}
	}
	for id, cur := range next {
		old, ok := c.targets[id]
		if !ok || cur != old {
			c.targets[id] = cur
			c.pluginEpoch[id]++
			c.evictPluginLocked(id)
			changed = true
		}
	}
	if changed {
		c.rebuildOrderedLocked()
	}
}

func (c *titleDetailCache) evictPluginLocked(pluginID string) {
	for k := range c.entries {
		if k.pluginID == pluginID {
			delete(c.entries, k)
		}
	}
}

func (c *titleDetailCache) rebuildOrderedLocked() {
	ordered := make([]titleDetailTarget, 0, len(c.targets))
	for _, target := range c.targets {
		ordered = append(ordered, target)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].pluginName != ordered[j].pluginName {
			return ordered[i].pluginName < ordered[j].pluginName
		}
		return ordered[i].pluginID < ordered[j].pluginID
	})
	if c.maxPlugins > 0 && len(ordered) > c.maxPlugins {
		ordered = ordered[:c.maxPlugins]
	}
	c.ordered = ordered
}

func titleDetailIdentity(title core.Title) string {
	return string(title.Type) + "|" + strconv.FormatInt(title.IDs.TMDB, 10) + "|" + strings.ToLower(strings.TrimSpace(title.IDs.IMDB))
}

func titleDetailQuery(title core.Title) map[string]string {
	query := map[string]string{"type": string(title.Type), "title": title.Title}
	if title.Year > 0 {
		query["year"] = strconv.Itoa(title.Year)
	}
	if title.IDs.IMDB != "" {
		query["imdbId"] = title.IDs.IMDB
	}
	if title.IDs.TMDB > 0 {
		query["tmdbId"] = strconv.FormatInt(title.IDs.TMDB, 10)
	}
	return query
}

func (c *titleDetailCache) TitleDetails(viewer *core.Viewer, title core.Title) ([]frontend.TitleDetail, bool) {
	if c == nil || viewer == nil ||
		(title.Type != core.TypeMovie && title.Type != core.TypeShow) ||
		(title.IDs.IMDB == "" && title.IDs.TMDB <= 0) {
		return nil, false
	}
	now := c.now()
	titleKey := titleDetailIdentity(title)

	type pendingLookup struct {
		target titleDetailTarget
		key    titleDetailCacheKey
		epoch  uint64
	}

	c.mu.Lock()
	targets := c.ordered
	if len(targets) == 0 {
		c.mu.Unlock()
		return nil, false
	}
	var out []frontend.TitleDetail
	firstLookupPending := false
	var pending []pendingLookup
	for _, target := range targets {
		key := titleDetailCacheKey{
			pluginID: target.pluginID,
			version:  target.version,
			route:    target.route,
			titleKey: titleKey,
		}
		entry, ok := c.entries[key]
		needsRefresh := false
		if ok {
			entry.lastUsed = now
			c.entries[key] = entry
			if entry.hasValue {
				out = append(out, cloneTitleDetail(entry.detail))
				if now.Sub(entry.fetched) >= c.freshTTL && !now.Before(entry.retryAfter) {
					needsRefresh = true
				}
			} else if !now.Before(entry.retryAfter) {
				needsRefresh = true
			}
		} else {
			needsRefresh = true
			firstLookupPending = firstLookupPending || (c.call != nil && c.start != nil)
		}
		if needsRefresh && c.call != nil && c.start != nil {
			if _, busy := c.inflight[key]; !busy {
				c.inflight[key] = struct{}{}
				pending = append(pending, pendingLookup{
					target: target,
					key:    key,
					epoch:  c.pluginEpoch[target.pluginID],
				})
			}
		}
	}
	c.mu.Unlock()

	if len(pending) > 0 {
		query := titleDetailQuery(title)
		for _, item := range pending {
			c.scheduleLookup(item.target, item.key, item.epoch, cloneQuery(query))
		}
	}
	return out, firstLookupPending
}

func (c *titleDetailCache) scheduleLookup(target titleDetailTarget, key titleDetailCacheKey, startEpoch uint64, query map[string]string) {
	select {
	case c.sem <- struct{}{}:
	default:
		// Concurrency cap reached: drop speculative refresh without blocking
		// or queueing goroutines; the next open will try again.
		c.mu.Lock()
		delete(c.inflight, key)
		c.mu.Unlock()
		return
	}

	started := c.start(func(bg context.Context) {
		defer func() {
			<-c.sem
			c.mu.Lock()
			delete(c.inflight, key)
			c.mu.Unlock()
		}()
		c.runLookup(bg, target, key, startEpoch, query)
	})
	if !started {
		<-c.sem
		c.mu.Lock()
		delete(c.inflight, key)
		c.mu.Unlock()
	}
}

func (c *titleDetailCache) runLookup(bg context.Context, target titleDetailTarget, key titleDetailCacheKey, startEpoch uint64, query map[string]string) {
	refreshCtx, done := context.WithTimeout(plugins.WithBackgroundCall(bg), c.callTimeout)
	defer done()
	resp, err := c.call(refreshCtx, target.pluginID, plugins.Request{
		Method:      http.MethodGet,
		Path:        target.route,
		Query:       query,
		TitleDetail: true,
	})
	now := c.now()

	var (
		detail   frontend.TitleDetail
		hasValue bool
		isEmpty  bool
		isError  bool
	)
	switch {
	case err != nil:
		isError = true
	case resp.Status == http.StatusNoContent || resp.Status == http.StatusNotFound:
		isEmpty = true
	case resp.Status < 200 || resp.Status >= 300:
		isError = true
	case len(strings.TrimSpace(string(resp.Body))) == 0:
		isEmpty = true
	default:
		var envelope struct {
			Detail *frontend.TitleDetail `json:"detail"`
		}
		if json.Unmarshal(resp.Body, &envelope) != nil {
			isError = true
		} else if envelope.Detail == nil {
			isEmpty = true
		} else if bounded, ok := boundTitleDetail(*envelope.Detail); ok {
			detail = bounded
			hasValue = true
		} else {
			isEmpty = true
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	cur, active := c.targets[target.pluginID]
	if !active || cur != target || c.pluginEpoch[target.pluginID] != startEpoch {
		return
	}
	switch {
	case hasValue:
		c.putEntryLocked(key, titleDetailEntry{
			detail:   detail,
			hasValue: true,
			fetched:  now,
			lastUsed: now,
		})
	case isEmpty:
		c.putEntryLocked(key, titleDetailEntry{
			hasValue:   false,
			fetched:    now,
			retryAfter: now.Add(c.emptyRetry),
			lastUsed:   now,
		})
	case isError:
		if existing, ok := c.entries[key]; ok && existing.hasValue {
			// Keep serving the last known good detail while backing off retries.
			existing.retryAfter = now.Add(c.errorRetry)
			existing.lastUsed = now
			c.entries[key] = existing
			return
		}
		c.putEntryLocked(key, titleDetailEntry{
			hasValue:   false,
			fetched:    now,
			retryAfter: now.Add(c.errorRetry),
			lastUsed:   now,
		})
	}
}

func (c *titleDetailCache) putEntryLocked(key titleDetailCacheKey, entry titleDetailEntry) {
	if _, exists := c.entries[key]; !exists && c.maxEntries > 0 && len(c.entries) >= c.maxEntries {
		var (
			oldestKey titleDetailCacheKey
			oldestAt  time.Time
			found     bool
		)
		for k, v := range c.entries {
			if !found || v.lastUsed.Before(oldestAt) {
				oldestKey = k
				oldestAt = v.lastUsed
				found = true
			}
		}
		if found {
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = entry
}

func boundTitleDetail(in frontend.TitleDetail) (frontend.TitleDetail, bool) {
	in.Key = clipTitleDetailText(in.Key, maxTitleDetailShortText)
	in.Title = clipTitleDetailText(in.Title, maxTitleDetailShortText)
	if in.Key == "" || in.Title == "" {
		return frontend.TitleDetail{}, false
	}
	in.Summary = clipTitleDetailText(in.Summary, maxTitleDetailSummaryText)
	in.Source = clipTitleDetailText(in.Source, maxTitleDetailShortText)
	in.UpdatedAt = clipTitleDetailText(in.UpdatedAt, maxTitleDetailTagText)
	in.Categories = boundTitleDetailCategories(in.Categories)
	if len(in.Categories) == 0 {
		return frontend.TitleDetail{}, false
	}
	return in, true
}

func boundTitleDetailCategories(in []frontend.TitleDetailCategory) []frontend.TitleDetailCategory {
	out := make([]frontend.TitleDetailCategory, 0, min(len(in), maxTitleDetailCategories))
	remaining := maxTitleDetailItems
	for _, category := range in {
		if len(out) >= maxTitleDetailCategories {
			break
		}
		category.Key = clipTitleDetailText(category.Key, maxTitleDetailShortText)
		category.Name = clipTitleDetailText(category.Name, maxTitleDetailShortText)
		if category.Name == "" {
			continue
		}
		category.Severity = clipTitleDetailText(category.Severity, maxTitleDetailTagText)
		var items []frontend.TitleDetailItem
		if remaining > 0 && len(category.Items) > 0 {
			items = make([]frontend.TitleDetailItem, 0, min(len(category.Items), remaining))
			for _, item := range category.Items {
				if remaining == 0 {
					break
				}
				item.Text = clipTitleDetailText(item.Text, maxTitleDetailItemText)
				if item.Text == "" {
					continue
				}
				items = append(items, item)
				remaining--
			}
		}
		category.Items = items
		out = append(out, category)
	}
	return out
}

func clipTitleDetailText(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" || maxRunes <= 0 {
		return ""
	}
	if text := []rune(s); len(text) > maxRunes {
		return string(text[:maxRunes])
	}
	return s
}

func cloneTitleDetail(in frontend.TitleDetail) frontend.TitleDetail {
	out := in
	if len(in.Categories) > 0 {
		out.Categories = make([]frontend.TitleDetailCategory, len(in.Categories))
		for i, cat := range in.Categories {
			out.Categories[i] = cat
			if len(cat.Items) > 0 {
				out.Categories[i].Items = slices.Clone(cat.Items)
			}
		}
	}
	return out
}

func cloneQuery(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
