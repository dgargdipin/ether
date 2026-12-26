package adapters

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins"
)

const (
	MaxKindExpandPages        = 20
	MaxKindExpandItems        = 2000
	containerExpandFacet      = "__container__"
	containerHydrateBGTimeout = 2 * time.Minute
)

// expansionErrorCooldown suppresses immediately re-launching a facet or
// container expansion after a failed attempt, so repeated opens of a failing
// upstream slice do not block for firstOpenWait on every request.
var expansionErrorCooldown = 15 * time.Minute

type expandWaitState struct {
	firstPage chan struct{}
	startedAt time.Time
}

// firstOpenWait bounds how long the first page of a studio or performer
// waits for its fill's first page: the plugin returns the newest titles first,
// so once that page is stored the first screen is already right, and the rest
// of the catalogue keeps filling in behind the viewer's scroll.
var firstOpenWait = 1800 * time.Millisecond

var (
	_              experience.PluginSliceExpander = (*KindCatalog)(nil)
	expandLaunchMu sync.Mutex
	// expandReady holds one channel per running fill (dedup key), closed once
	// the fill has stored its first page (or ended), so first-page readers
	// can wait for it.
	expandReady sync.Map
)

type expandTarget struct {
	facet    string
	valueKey string
	req      core.KindExpandRequest
}

// MaybeExpand checks whether viewer browse query q opens a single declared
// expandable facet bucket or a plugin person's credits on lib. When no fresh
// expansion exists within ttlHours it launches one in the viewer expansion pool.
// The first page of the slice then waits (at most firstOpenWait) for the
// fill's first stored page, so the first open shows the newest titles. It
// reports whether the fill is pending. MediaBrowser reads the stored page
// immediately and later pages never wait.
func (c *KindCatalog) MaybeExpand(ctx context.Context, lib core.Library, q frontend.ItemQuery) bool {
	if f := q.PluginTitleFilter; f != nil {
		// Expansion uses the plugin's facet names, while the browse
		// predicates use the projected title facts.
		q.Filter.Genres = f.Genres
		q.Filter.Studio = f.Studio
	}

	if c == nil || c.items == nil || c.mgr == nil || lib.Source != core.LibraryPlugin {
		return false
	}
	if q.SuppressExpand || strings.TrimSpace(q.Filter.Query) != "" {
		return false
	}
	if !c.IsPluginLibraryActive(ctx, lib) {
		return false
	}
	rec, err := c.items.GetKindByLibrary(ctx, lib.ID)
	if err != nil || rec.Decl.Browse.Expand == nil || len(rec.Decl.Browse.Expand.Facets) == 0 {
		return false
	}

	expandable := make(map[string]bool, len(rec.Decl.Browse.Expand.Facets))
	for _, fk := range rec.Decl.Browse.Expand.Facets {
		expandable[fk] = true
	}
	peopleFields := make(map[string]bool)
	for _, fd := range rec.Decl.Fields {
		if fd.Type == "people" {
			peopleFields[fd.Key] = true
		}
	}

	var targets []expandTarget
	switch {
	case q.Filter.Person == 0:
		mapped := mapFilterToFacets(rec.Decl, q.Filter)
		if len(mapped) != 1 {
			return false
		}
		for field, vals := range mapped {
			if !expandable[field] || len(vals) != 1 {
				return false
			}
			val := strings.TrimSpace(vals[0])
			if val == "" {
				return false
			}
			if peopleFields[field] {
				if pid, canonName, ok, _ := c.items.LookupPersonFacetByName(ctx, lib.ID, field, val); ok && core.IsPluginPersonID(pid) {
					targets = append(targets, expandTarget{
						facet:    field,
						valueKey: strconv.FormatInt(pid, 10),
						req: core.KindExpandRequest{
							Facet:   field,
							Value:   canonName,
							ValueID: pid,
						},
					})
					break
				}
			}
			targets = append(targets, expandTarget{
				facet:    field,
				valueKey: val,
				req: core.KindExpandRequest{
					Facet: field,
					Value: val,
				},
			})
		}

	case core.IsPluginPersonID(q.Filter.Person) && len(q.Filter.Facets) == 0 && len(q.Filter.Genres) == 0 && q.Filter.Studio == "":
		var expandPeople []string
		for _, fk := range rec.Decl.Browse.Expand.Facets {
			if peopleFields[fk] && !slices.Contains(expandPeople, fk) {
				expandPeople = append(expandPeople, fk)
			}
		}
		if len(expandPeople) == 0 {
			return false
		}
		matches, err := c.items.LookupPersonFacetsByID(ctx, lib.ID, expandPeople, q.Filter.Person)
		if err != nil || len(matches) == 0 {
			return false
		}
		pidKey := strconv.FormatInt(q.Filter.Person, 10)
		for _, m := range matches {
			targets = append(targets, expandTarget{
				facet:    m.Field,
				valueKey: pidKey,
				req: core.KindExpandRequest{
					Facet:   m.Field,
					Value:   m.Name,
					ValueID: q.Filter.Person,
				},
			})
		}
	}

	if len(targets) == 0 {
		return false
	}

	ttl := time.Duration(rec.Decl.Browse.Expand.EffectiveTTLHours()) * time.Hour
	errCooldown := expansionErrorCooldown
	if ttl > 0 && ttl < errCooldown {
		errCooldown = ttl
	}
	var waits []*expandWaitState
	capacityPending := false
	now := c.items.Now()
	routePath := "/ether/v1/kinds/" + rec.KindKey + "/expand"
	anyRunning := false
	hasExpiredInflight := false

	for _, t := range targets {
		dedupKey := rec.KindKey + "\x00" + t.facet + "\x00" + t.valueKey
		exp, ok, err := c.items.GetFacetExpansion(ctx, rec.PluginID, rec.KindKey, t.facet, t.valueKey)
		expandLaunchMu.Lock()
		if c.mgr.JoinExpandJob(rec.PluginID, dedupKey, true) {
			if v, ok := expandReady.Load(dedupKey); ok {
				ws := v.(*expandWaitState)
				if firstOpenWait > 0 && time.Since(ws.startedAt) < firstOpenWait {
					waits = append(waits, ws)
				} else {
					hasExpiredInflight = true
				}
			} else {
				hasExpiredInflight = true
			}
			expandLaunchMu.Unlock()
			anyRunning = true
			continue
		}
		if ctx.Err() != nil || (err == nil && ok && (exp.IsFresh(now, ttl) || exp.IsInErrorCooldown(now, errCooldown))) {
			expandLaunchMu.Unlock()
			continue
		}
		ready := make(chan struct{})
		firstPage := make(chan struct{})
		var firstOnce sync.Once
		signal := func() { firstOnce.Do(func() { close(firstPage) }) }
		ws := &expandWaitState{firstPage: firstPage, startedAt: time.Now()}
		target := t
		started, startErr := c.mgr.StartExpandJobPriority(rec.PluginID, routePath, dedupKey, true, func(jobCtx context.Context, run *plugins.ExpandJobRunner) error {
			defer signal()
			<-ready
			return c.runFacetExpansion(jobCtx, run, rec, lib.ID, routePath, target, signal)
		}, func() {
			<-ready
			expandReady.CompareAndDelete(dedupKey, ws)
			signal()
		})
		if startErr == nil && !started {
			close(ready)
			expandLaunchMu.Unlock()
			anyRunning = true
			hasExpiredInflight = true
			continue
		}
		if startErr != nil {
			close(ready)
			expandLaunchMu.Unlock()
			capacityPending = capacityPending || errors.Is(startErr, core.ErrJobsBusy)
			c.log.Debug("facet expansion deferred", "plugin", rec.PluginID, "kind", rec.KindKey, "facet", t.facet, "err", startErr)
			continue
		}
		expandReady.Store(dedupKey, ws)
		waits = append(waits, ws)
		close(ready)
		expandLaunchMu.Unlock()
		anyRunning = true
	}

	if !anyRunning {
		return capacityPending
	}
	// The first page waits at most once per running fill (remaining time from
	// startedAt up to firstOpenWait) for the first stored page; callers arriving
	// after that initial window and later pages never block.
	if q.MediaBrowserTypes || q.Offset != 0 || q.StartAt != 0 || q.AdjacentTo != 0 || len(waits) == 0 || firstOpenWait <= 0 {
		return true
	}
	var wait time.Duration
	for _, ws := range waits {
		if rem := firstOpenWait - time.Since(ws.startedAt); rem > wait {
			wait = rem
		}
	}
	if wait <= 0 {
		return true
	}
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem <= 0 {
			return true
		} else if rem < wait {
			wait = rem
		}
	}
	timedOut := true
	// The viewer's admission is free for its other pages while the plugin answers.
	waitErr := core.DuringPublicationWait(ctx, func() error {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		for _, ws := range waits {
			select {
			case <-ws.firstPage:
			case <-timer.C:
				return nil
			case <-ctx.Done():
				return nil
			}
		}
		timedOut = false
		return nil
	})
	return timedOut || waitErr != nil || hasExpiredInflight || capacityPending
}

func (c *KindCatalog) runFacetExpansion(ctx context.Context, run *plugins.ExpandJobRunner, rec pluginitems.KindRecord, libID core.LibraryID, routePath string, target expandTarget, firstPage func()) error {
	rootLevel := "item"
	if len(rec.Decl.Levels) > 0 {
		rootLevel = rec.Decl.Levels[0].Key
	}
	prepare := func(_ int, items []core.KindItem) ([]core.KindItem, error) {
		normalized := slices.Clone(items)
		for i := range normalized {
			if normalized[i].Level == "" && normalized[i].ParentID == "" {
				normalized[i].Level = rootLevel
			}
		}
		return normalized, nil
	}
	return c.runManagedExpansion(ctx, run, rec, libID, routePath, target.facet, target.valueKey, target.req, nil, prepare,
		func(bool) { firstPage() })
}

// Music previously stored square covers as backdrops. Give its artist and
// album opens a fresh expansion record so existing libraries can fetch real
// backgrounds on the first open after upgrading.
func containerExpansionFacet(rec pluginitems.KindRecord, level string) string {
	if rec.PluginID == "ether.music" && rec.KindKey == "music" && (level == "artist" || level == "album") {
		return "__container_music_background__"
	}
	return containerExpandFacet
}

func containerExpandDedupKey(pluginID, kindKey string, itemRef core.ItemRef) string {
	return pluginID + "\x00" + kindKey + "\x00" + containerExpandFacet + "\x00" + string(itemRef)
}

// maybeExpandContainer checks whether an opened container at a level declared
// in browse.expand.levels needs on-demand expansion via
// POST /ether/v1/kinds/{kind}/expand ({parentId, level, cursor?}).
//
// It triggers only when no fresh expansion exists within ttlHours OR the
// container currently has 0 stored direct children, unless a recent failure
// recorded on plugin_facet_expansions is still within expansionErrorCooldown.
// Concurrent opens of the same (plugin, kind, itemRef) share one single-flight
// expand job via the manager. A container with stored children never waits:
// the refresh runs at background priority and publishes behind the viewer.
// A container with nothing stored waits at most the remaining firstOpenWait
// window from the job's start (clamped by ctx.Deadline()) for page 1 to
// upsert, without holding the request's admission, while later pages
// continue in the background through the expand job.
//
// Returns (didExpand, pending): didExpand is true if an expand job was
// launched or joined (so Item callers should re-read the container for any
// self-refresh), and pending is true when the response misses work that is
// still queued or running.
func (c *KindCatalog) maybeExpandContainer(ctx context.Context, rec pluginitems.KindRecord, lib core.Library, container core.KindItem) (bool, bool) {
	if c == nil || c.items == nil || c.mgr == nil || core.NoContainerExpand(ctx) {
		return false, false
	}
	if !rec.Decl.Browse.Expand.ExpandsLevel(container.Level) {
		return false, false
	}
	if !c.IsPluginLibraryActive(ctx, lib) {
		return false, false
	}

	ttl := time.Duration(rec.Decl.Browse.Expand.EffectiveTTLHours()) * time.Hour
	errCooldown := expansionErrorCooldown
	if ttl > 0 && ttl < errCooldown {
		errCooldown = ttl
	}
	routePath := "/ether/v1/kinds/" + rec.KindKey + "/expand"
	dedupKey := containerExpandDedupKey(rec.PluginID, rec.KindKey, container.Ref)

	current, published := c.containerExpansionCurrent(ctx, rec, lib.ID, container, ttl, errCooldown, false)
	if current {
		return false, false
	}

	// A container with published children serves them and refreshes behind
	// the viewer at background priority (#1566: sixteen album opens each
	// waited on a refresh that added nothing, holding the viewer's listing
	// slots). Only a container with nothing to show waits for its first page.
	interactive := !published && (rec.PluginID != "ether.music" || !core.LocalResponse(ctx))
	started, waited, _ := c.startContainerFill(ctx, rec, dedupKey, routePath, interactive, func(jobCtx context.Context, run *plugins.ExpandJobRunner, signal func()) error {
		return c.runContainerExpansion(jobCtx, run, rec, lib.ID, routePath, container, signal)
	})
	return started, waited || started && published
}

func (c *KindCatalog) startContainerFill(ctx context.Context, rec pluginitems.KindRecord, dedupKey, routePath string, interactive bool, fill func(context.Context, *plugins.ExpandJobRunner, func()) error) (bool, bool, error) {
	expandLaunchMu.Lock()
	if err := ctx.Err(); err != nil {
		expandLaunchMu.Unlock()
		return false, interactive, err
	}
	if c.mgr.JoinExpandJob(rec.PluginID, dedupKey, interactive) {
		v, _ := expandReady.Load(dedupKey)
		ws, _ := v.(*expandWaitState)
		expandLaunchMu.Unlock()
		return true, interactive && (ws == nil || c.awaitFirstPage(ctx, ws)), nil
	}

	ready := make(chan struct{})
	firstPage := make(chan struct{})
	ws := &expandWaitState{firstPage: firstPage, startedAt: time.Now()}
	signal := sync.OnceFunc(func() { close(firstPage) })
	started, err := c.mgr.StartExpandJobPriority(rec.PluginID, routePath, dedupKey, interactive, func(jobCtx context.Context, run *plugins.ExpandJobRunner) error {
		defer signal()
		<-ready
		return fill(jobCtx, run, signal)
	}, func() {
		<-ready
		expandReady.CompareAndDelete(dedupKey, ws)
		signal()
	})
	if started {
		expandReady.Store(dedupKey, ws)
	}
	close(ready)
	expandLaunchMu.Unlock()
	if err != nil || !started {
		return false, interactive, err
	}
	return true, interactive && c.awaitFirstPage(ctx, ws), nil
}

// awaitFirstPage waits for a fill's first stored page without holding the
// request's admission, so the viewer's other pages are served while the
// plugin answers. It reports whether the page is still missing.
func (c *KindCatalog) awaitFirstPage(ctx context.Context, ws *expandWaitState) bool {
	if ws == nil || ws.firstPage == nil {
		return false
	}
	select {
	case <-ws.firstPage:
		return false
	default:
	}
	timedOut := true
	err := core.DuringPublicationWait(ctx, func() error {
		timedOut = c.waitFirstOpen(ctx, ws)
		return nil
	})
	return timedOut || err != nil
}

// Expansion state is persisted by the admitted job. The viewer's request
// can join the first page without waiting on SQLite while holding the launch lock.
func (c *KindCatalog) markExpansionRunning(ctx context.Context, rec pluginitems.KindRecord, libID core.LibraryID, facet, value string) (pluginitems.ExpansionAttempt, error) {
	if rec.LibraryID != libID {
		return pluginitems.ExpansionAttempt{}, fmt.Errorf("expansion library %d does not match kind library %d", libID, rec.LibraryID)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return c.items.MarkFacetExpansionRunning(ctx, rec, facet, value)
}

func (c *KindCatalog) waitFirstOpen(ctx context.Context, ws *expandWaitState) bool {
	if ws == nil || ws.firstPage == nil {
		return false
	}
	select {
	case <-ws.firstPage:
		return false
	default:
	}
	if firstOpenWait <= 0 {
		return true
	}
	wait := firstOpenWait
	if !ws.startedAt.IsZero() {
		wait -= time.Since(ws.startedAt)
		if wait <= 0 {
			return true
		}
	}
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem <= 0 {
			return true
		} else if rem < wait {
			wait = rem
		}
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ws.firstPage:
		return false
	case <-timer.C:
		return true
	case <-ctx.Done():
		return true
	}
}

func (c *KindCatalog) validateContainerExpandItems(ctx context.Context, rec pluginitems.KindRecord, container core.KindItem, knownAncestors map[string]string, items []core.KindItem) ([]core.KindItem, error) {
	_, containerAt, _ := rec.Decl.Level(container.Level)
	out := make([]core.KindItem, len(items))
	batchItems := make(map[string]core.KindItem, len(items))
	for i, it := range items {
		if it.ID == container.ID {
			if it.Level == "" {
				it.Level = container.Level
			}
			if it.Level != container.Level {
				return nil, fmt.Errorf("%w: container self-refresh %q: expected level %q, got %q",
					pluginitems.ErrInvalidItem, it.ID, container.Level, it.Level)
			}
			// Refresh the container's own fields in place while keeping its
			// stored parent: a collaboration album stored under a featured
			// artist may return its primary artist as parentId (which might
			// not even be stored). Never reparent out of the opened parent or
			// fail the expansion and drop its children.
			if it.ParentID != container.ParentID && (container.ParentID != "" || containerAt == 0) {
				if it.ParentID != "" {
					c.log.Debug("container self-refresh kept stored parent",
						"plugin", rec.PluginID, "kind", rec.KindKey, "container", container.ID,
						"stored_parent", container.ParentID, "incoming_parent", it.ParentID)
				}
				it.ParentID = container.ParentID
			}
			out[i] = it
			continue
		}
		_, at, ok := rec.Decl.Level(it.Level)
		if !ok {
			return nil, fmt.Errorf("%w: item %q: undeclared level %q", pluginitems.ErrInvalidItem, it.ID, it.Level)
		}
		if at == 0 {
			return nil, fmt.Errorf("%w: item %q: root-level item cannot be returned when expanding container %q",
				pluginitems.ErrInvalidItem, it.ID, container.ID)
		}
		if it.ParentID == "" {
			return nil, fmt.Errorf("%w: item %q: level %q needs a parentId", pluginitems.ErrInvalidItem, it.ID, it.Level)
		}
		batchItems[it.ID] = it
		out[i] = it
	}

	maxHops := max(len(rec.Decl.Levels), 1)
	dbParents := make(map[string]core.KindItem)
	for _, it := range out {
		if it.ID == container.ID {
			continue
		}
		curID := it.ID
		curLevel := it.Level
		parentID := it.ParentID
		visited := map[string]bool{curID: true}
		reached := false
		for hops := 0; hops < maxHops && parentID != ""; hops++ {
			if visited[parentID] {
				return nil, fmt.Errorf("%w: item %q: cyclic parentId chain at %q", pluginitems.ErrInvalidItem, it.ID, parentID)
			}
			visited[parentID] = true
			expectedParent := rec.Decl.LevelParent(curLevel)
			if expectedParent == "" {
				return nil, fmt.Errorf("%w: item %q: level %q has no declared parent level", pluginitems.ErrInvalidItem, curID, curLevel)
			}
			if pLevel, ok := knownAncestors[parentID]; ok {
				if pLevel != expectedParent {
					return nil, fmt.Errorf("%w: item %q: level %q requires parent level %q, got %q",
						pluginitems.ErrInvalidItem, curID, curLevel, expectedParent, pLevel)
				}
				reached = true
				break
			}
			if pItem, ok := batchItems[parentID]; ok {
				if pItem.Level != expectedParent {
					return nil, fmt.Errorf("%w: item %q: level %q requires parent level %q, got %q",
						pluginitems.ErrInvalidItem, curID, curLevel, expectedParent, pItem.Level)
				}
				curID = pItem.ID
				curLevel = pItem.Level
				parentID = pItem.ParentID
				continue
			}
			stored, cached := dbParents[parentID]
			if !cached {
				var err error
				stored, _, err = c.items.GetByExternal(ctx, rec.PluginID, rec.KindKey, parentID)
				if err != nil {
					return nil, fmt.Errorf("%w: item %q: parentId %q not found", pluginitems.ErrInvalidItem, curID, parentID)
				}
				dbParents[parentID] = stored
			}
			if stored.Level != expectedParent {
				return nil, fmt.Errorf("%w: item %q: level %q requires parent level %q, got %q",
					pluginitems.ErrInvalidItem, curID, curLevel, expectedParent, stored.Level)
			}
			curID = stored.ID
			curLevel = stored.Level
			parentID = stored.ParentID
		}
		if !reached {
			return nil, fmt.Errorf("%w: item %q: parentId %q is outside container %q",
				pluginitems.ErrInvalidItem, it.ID, it.ParentID, container.ID)
		}
	}

	for _, it := range out {
		if it.ID != container.ID && it.ID != "" {
			knownAncestors[it.ID] = it.Level
		}
	}
	return out, nil
}

func (c *KindCatalog) runContainerExpansion(ctx context.Context, run *plugins.ExpandJobRunner, rec pluginitems.KindRecord, libID core.LibraryID, routePath string, container core.KindItem, firstPage func()) error {
	knownAncestors := map[string]string{container.ID: container.Level}
	prepare := func(_ int, items []core.KindItem) ([]core.KindItem, error) {
		return c.validateContainerExpandItems(ctx, rec, container, knownAncestors, items)
	}
	req := core.KindExpandRequest{ParentID: container.ID, Level: container.Level}
	return c.runManagedExpansion(ctx, run, rec, libID, routePath, containerExpansionFacet(rec, container.Level), container.ID, req, &container, prepare,
		func(more bool) {
			if more {
				firstPage()
			}
		})
}

// containerExpansionCurrent checks failure cooldown separately from child
// completeness. The parent tally has one row per child level, so checking
// declared counts stays bounded even for very large containers. published
// reports whether the stored children are a whole set to serve while a
// refresh runs: an earlier expansion stored them, or every child the
// container declares is stored. A few children stored by search or sync
// before the first open are not.
func (c *KindCatalog) containerExpansionCurrent(ctx context.Context, rec pluginitems.KindRecord, libID core.LibraryID,
	parent core.KindItem, ttl, cooldown time.Duration, allowStored bool,
) (current, published bool) {
	now := c.items.Now()
	exp, hasExp, err := c.items.GetFacetExpansion(ctx, rec.PluginID, rec.KindKey, containerExpansionFacet(rec, parent.Level), parent.ID)
	if err != nil {
		return false, false
	}
	if hasExp && exp.IsInErrorCooldown(now, cooldown) {
		return true, false
	}
	counts, err := c.items.ParentCountsMany(ctx, libID, []core.ItemRef{parent.Ref})
	if err != nil {
		return false, false
	}
	stored := counts[parent.Ref].ChildCount
	published = stored > 0 && (hasExp || stored >= parent.ChildCount)
	if (hasExp && !exp.IsFresh(now, ttl)) || (!hasExp && !allowStored) {
		return false, published
	}
	if hasExp {
		// A terminal response can confirm an overstated child count. Reopen
		// when the provider announces more children or stored children disappear.
		if stored < parent.ChildCount && (parent.ChildCount > exp.DeclaredChildren || stored < exp.StoredChildren) {
			return false, published
		}
		return allowStored || published, published
	}
	if stored < max(1, parent.ChildCount) {
		return false, published
	}
	_, sampleAt, err := c.items.ChildrenFreshness(ctx, libID, parent.Ref)
	return err == nil && !sampleAt.IsZero() && now.Sub(sampleAt) < ttl, published
}

// maybeHydrateContainer checks in O(1) whether an opened container (with
// ChildCount > 0) has missing or stale children past the kind's expand TTL.
// When hydration is needed, it launches a per-container deduplicated fetch
// via POST /ether/v1/kinds/{kind}/expand with {parentId, level} (falling back
// to POST /ether/v1/kinds/{kind}/browse with parentId). Stored children are
// served while a refresh runs behind the viewer; a container with none waits
// up to firstOpenWait (clamped by ctx, without holding admission) for the
// first page to commit, and lets remaining pages finish in the background.
func (c *KindCatalog) maybeHydrateContainer(ctx context.Context, rec pluginitems.KindRecord, lib core.Library, parentItem core.KindItem, levelIdx int) bool {
	if c == nil || c.items == nil || c.mgr == nil {
		return false
	}
	if parentItem.ChildCount <= 0 || levelIdx < 0 || levelIdx >= len(rec.Decl.Levels) {
		return false
	}
	isContainer := rec.Decl.HasChildLevels(parentItem.Level) || rec.Decl.Levels[levelIdx].Container
	if !isContainer || !c.IsPluginLibraryActive(ctx, lib) {
		return false
	}

	ttlHours := plugins.DefaultKindExpandTTLHours
	if rec.Decl.Browse.Expand != nil {
		ttlHours = rec.Decl.Browse.Expand.EffectiveTTLHours()
	}
	ttl := time.Duration(ttlHours) * time.Hour
	errCooldown := expansionErrorCooldown
	if ttl > 0 && ttl < errCooldown {
		errCooldown = ttl
	}

	current, published := c.containerExpansionCurrent(ctx, rec, lib.ID, parentItem, ttl, errCooldown, true)
	if current {
		return false
	}

	dedupKey := containerExpandDedupKey(rec.PluginID, rec.KindKey, parentItem.Ref)
	routePath := "/ether/v1/kinds/" + rec.KindKey + "/expand"
	// Published children are served while the refresh runs behind the viewer.
	started, waited, _ := c.startContainerFill(ctx, rec, dedupKey, routePath, !published, func(jobCtx context.Context, run *plugins.ExpandJobRunner, signalFirst func()) error {
		bgCtx, cancel := context.WithTimeout(jobCtx, containerHydrateBGTimeout)
		defer cancel()
		return c.runContainerHydration(bgCtx, run, rec, lib.ID, parentItem, signalFirst)
	})
	return waited || started && published
}

func (c *KindCatalog) runContainerHydration(
	bgCtx context.Context,
	run *plugins.ExpandJobRunner,
	rec pluginitems.KindRecord,
	libID core.LibraryID,
	parentItem core.KindItem,
	signalFirst func(),
) error {
	childLevels := rec.Decl.ChildLevels(parentItem.Level)
	levels := make([]string, 0, len(childLevels))
	for _, lv := range childLevels {
		levels = append(levels, lv.Key)
	}
	if len(levels) == 0 {
		levels = []string{""}
	}
	expandPath := "/ether/v1/kinds/" + rec.KindKey + "/expand"
	browsePath := "/ether/v1/kinds/" + rec.KindKey + "/browse"
	fetch := func(branch int, pos *expansionPosition) (expansionPage, error) {
		level := levels[branch]
		if !pos.Browse {
			req := core.KindExpandRequest{ParentID: parentItem.ID, Level: level, Cursor: pos.Cursor}
			page, unsupported, err := fetchExpansionPage(bgCtx, run.Call, rec.PluginID, expandPath, req, true)
			if err != nil {
				return expansionPage{}, err
			}
			if !unsupported && (pos.Cursor != "" || pos.Skip > 0 || len(page.Items) > 0 || page.Next != "" || page.Job != "") {
				return page, nil
			}
			if pos.Cursor != "" || pos.Skip > 0 {
				return expansionPage{}, errExpansionRoute
			}
			pos.Browse = true
		}
		req := core.KindBrowseRequest{
			ParentID: parentItem.ID, Level: level, Cursor: pos.Cursor, Limit: pluginitems.DefaultWalkPageLimit,
		}
		page, unsupported, err := fetchExpansionPage(bgCtx, run.Call, rec.PluginID, browsePath, req, false)
		if unsupported && (pos.Cursor != "" || pos.Skip > 0) {
			return expansionPage{}, errExpansionRoute
		}
		return page, err
	}
	prepare := func(branch int, items []core.KindItem) ([]core.KindItem, error) {
		normalized := slices.Clone(items)
		for i := range normalized {
			if normalized[i].ParentID == "" {
				normalized[i].ParentID = parentItem.ID
			}
			if normalized[i].Level == "" {
				normalized[i].Level = levels[branch]
			}
		}
		return normalized, nil
	}

	// Each branch gets its first page before the viewer is unblocked.
	// This fallback path requires inline pages from the plugin.
	return c.runExpansionPages(bgCtx, rec, libID, containerExpansionFacet(rec, parentItem.Level), parentItem.ID, &parentItem, len(levels),
		fetch, prepare, nil, nil, signalFirst)
}

// FillChildren opens a container for a frontend adapter's viewer
// (kinds.expand) exactly as opening it in an Ether app does: an expanding
// level starts or joins its expansion on the interactive path and waits as
// long as an open does; any other level hydrates missing children. pending
// reports children still arriving.
func (c *KindCatalog) FillChildren(ctx context.Context, lib core.Library, externalID string) (bool, error) {
	if c == nil || c.items == nil {
		return false, plugins.ErrUnavailable
	}
	rec, err := c.items.GetKindByLibrary(ctx, lib.ID)
	if err != nil {
		return false, err
	}
	item, libID, err := c.items.GetByExternal(ctx, lib.PluginID, lib.KindKey, externalID)
	if err != nil {
		return false, err
	}
	if libID != lib.ID {
		return false, core.ErrNotFound
	}
	if core.NoContainerExpand(ctx) {
		return false, nil
	}
	if rec.Decl.Browse.Expand.ExpandsLevel(item.Level) {
		_, pending := c.maybeExpandContainer(ctx, rec, lib, item)
		return pending, nil
	}
	if _, levelIdx, ok := rec.Decl.Level(item.Level); ok {
		return c.maybeHydrateContainer(ctx, rec, lib, item, levelIdx), nil
	}
	return false, nil
}

// SearchCount runs an app's search of lib for a frontend adapter's viewer
// (kinds.search): local matches plus the kind's bounded live search, whose
// finds Ether stores. It returns how many matches the library holds.
func (c *KindCatalog) SearchCount(ctx context.Context, lib core.Library, query string, limit int) (int, error) {
	titles, err := c.Search(ctx, lib, query, frontend.ItemQuery{}, limit)
	return len(titles), err
}
