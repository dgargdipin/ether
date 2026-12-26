package personalize

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/homepublish"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	libraryPoolEntries     = 24
	libraryPoolPageSize    = 240
	libraryPoolBuildBudget = 2500 * time.Millisecond
	libraryPoolRetryDelay  = time.Minute
)

type libraryPoolKey struct {
	id         core.LibraryID
	media      core.MediaType
	sharedGate bool
}

type libraryCandidateSource struct {
	catalogue, availability uint64
}

type libraryPoolRevision struct {
	source    libraryCandidateSource
	gate      string
	libraries uint64
	input     uint64
	library   int64
	day       int
}

type libraryPool struct {
	revision libraryPoolRevision
	version  uint64
	rows     []*candRow
	recent   []core.Title
	retryAt  time.Time
	at       time.Time
}

type libraryPools struct {
	mu       sync.Mutex
	cache    *lru.Cache[libraryPoolKey, *libraryPool]
	building map[libraryPoolKey]bool
	slots    chan struct{}
	retry    *lru.Cache[libraryPoolKey, time.Time]
}

func (e *Engine) libraryCandidateSource() libraryCandidateSource {
	var source libraryCandidateSource
	if generation := e.opts.LibraryCandidateGeneration; generation != nil {
		source.catalogue, source.availability = generation()
	} else if cat, ok := e.catalog.(interface{ WriteGeneration() uint64 }); ok {
		source.catalogue = cat.WriteGeneration()
	}
	return source
}

func (e *Engine) libraryPoolRevision(library int64, gate string) libraryPoolRevision {
	rev := libraryPoolRevision{source: e.libraryCandidateSource(), gate: gate, library: library, day: dayOf(e.now(), e.loc)}
	if e.opts.LibraryGeneration != nil {
		rev.libraries = e.opts.LibraryGeneration()
	}
	return rev
}

const libraryPoolOutputKind = "library-pool-v1"

type outputLibraryPool struct {
	LibraryRevision int64
	Input           uint64
	Gate            string
	Day             int
	Rows            []*outputRow
	Recent          []outputTitle
}

func libraryPoolScope(key libraryPoolKey) string {
	if key.sharedGate {
		return fmt.Sprintf("%d:%s:shared-gate", key.id, key.media)
	}
	return fmt.Sprintf("%d:%s", key.id, key.media)
}

func (e *Engine) loadPublishedPool(ctx context.Context, key libraryPoolKey, known *libraryPool, local libraryPoolRevision) (*libraryPool, error) {
	var revision uint64
	if known != nil {
		revision = known.version
	}
	var output outputLibraryPool
	stamp, err := homepublish.Read(ctx, e.opts.DB, libraryPoolOutputKind, libraryPoolScope(key), revision, &output)
	if err != nil || stamp.Revision == revision {
		return known, err
	}
	if stamp.Revision == 0 {
		return nil, nil
	}
	local.library, local.day, local.input, local.gate = output.LibraryRevision, output.Day, output.Input, output.Gate
	return &libraryPool{revision: local, version: stamp.Revision, at: stamp.At,
		rows: mapOutput(output.Rows, decodeOutputRow), recent: mapOutput(output.Recent, decodeOutputTitle)}, nil
}

// Read only the published window for this library and media kind. Local
// catalogue generations detect changes since the node observed a publication.
func (e *Engine) scopedLibraryPool(ctx context.Context, id core.LibraryID, media core.MediaType, refreshBuiltin bool) (pool *libraryPool, scoped bool) {
	defer func() {
		if scoped && pool == nil {
			reportRecommendationPending(ctx)
		}
	}()
	if id <= 0 || media == "" || e.opts.BrowsePageLibrary == nil || e.opts.LibraryMembers == nil {
		return nil, false
	}
	_, revision, scoped, err := e.opts.LibraryMembers(ctx, id, nil)
	if err != nil {
		return nil, true
	}
	if !scoped && !refreshBuiltin {
		return nil, false
	}
	scope := frontend.SectionHubScopeFrom(ctx)
	key := libraryPoolKey{id: id, media: media, sharedGate: scope.SharedGate}
	// One stamp covers the committed gate used to read the windows and
	// library input publications, which can both advance on another node.
	rev := e.libraryPoolRevision(revision, scope.GateRevision)
	rev.input, err = e.libraryInput(ctx)
	if err != nil {
		return nil, true
	}
	p := &e.libraryPools
	p.mu.Lock()
	if p.cache == nil {
		p.cache = lru.New(lru.Options[libraryPoolKey, *libraryPool]{MaxEntries: libraryPoolEntries})
		p.building = make(map[libraryPoolKey]bool)
		p.slots = make(chan struct{}, 2)
		p.retry = lru.New(lru.Options[libraryPoolKey, time.Time]{MaxEntries: libraryPoolEntries})
	}
	known, _ := p.cache.Get(key)
	p.mu.Unlock()
	pool, err = e.loadPublishedPool(ctx, key, known, rev)
	now := e.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	current, _ := p.cache.Get(key)
	if current != nil && current != known && (pool == nil || current.version > pool.version) {
		pool = current
	}
	if pool != nil {
		p.cache.Add(key, pool)
		if current == nil {
			// Published elsewhere or before this process started.
			core.HomeWorkSettled()
		}
	} else if err == nil {
		p.cache.Remove(key)
	}
	if err != nil {
		return pool, true
	}
	if pool != nil && pool.revision == rev && now.Sub(pool.at) < e.opts.ModelTTL {
		return pool, scoped
	}
	retry, _ := p.retry.Get(key)
	if p.building[key] || pool != nil && time.Now().Before(retry) {
		return pool, scoped
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return pool, scoped
	}
	p.building[key] = true
	e.work.Add()
	e.wg.Go(func() {
		defer e.work.Done()
		work := frontend.WithSectionHubScope(homeBuildDB(e.ctx, pool == nil), scope)
		e.runLibraryPool(work, key, rev, retry, refreshBuiltin, pool)
	})
	// The caller always has the last good publication while this runs.
	return pool, scoped
}

// Keep one queued job per key. Only active builds occupy the two slots,
// so backoff and capacity contention never require a second client visit.
func (e *Engine) runLibraryPool(ctx context.Context, key libraryPoolKey, rev libraryPoolRevision, retry time.Time, refreshBuiltin bool, previous *libraryPool) {
	p := &e.libraryPools
	defer func() {
		p.mu.Lock()
		delete(p.building, key)
		p.mu.Unlock()
	}()
	if delay := time.Until(retry); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
	select {
	case <-ctx.Done():
		return
	case p.slots <- struct{}{}:
	}
	defer func() { <-p.slots }()
	if !e.finishLibraryPool(ctx, key, rev, refreshBuiltin, previous) && ctx.Err() == nil {
		p.mu.Lock()
		p.retry.Add(key, time.Now().Add(libraryPoolRetryDelay))
		p.mu.Unlock()
	}
}

func (e *Engine) finishLibraryPool(ctx context.Context, key libraryPoolKey, rev libraryPoolRevision, refreshBuiltin bool, previous *libraryPool) bool {
	p := &e.libraryPools
	build, cancelBuild := context.WithTimeout(ctx, e.opts.BuildTimeout)
	defer cancelBuild()
	unlock, acquired, err := store.TrySessionLock(build, e.opts.DB, "home-library:"+libraryPoolScope(key))
	if err != nil || !acquired {
		return false
	}
	if unlock != nil {
		defer unlock()
	}
	latest, err := e.loadPublishedPool(build, key, previous, rev)
	if err != nil {
		return false
	}
	if latest != nil && latest != previous && (previous == nil || latest.revision == rev && e.now().Sub(latest.at) < e.opts.ModelTTL) {
		return true
	}
	pool := e.buildLibraryPool(build, key, refreshBuiltin)
	// Publish the gate and library input captured before reading. Imports
	// can advance them during a build. The next visit refreshes the stale
	// publication while serving with current membership and policy.
	if build.Err() != nil || !pool.retryAt.IsZero() {
		return false
	}
	cancelBuild()
	output := outputLibraryPool{LibraryRevision: rev.library, Day: rev.day, Input: rev.input, Gate: rev.gate,
		Rows: mapOutput(pool.rows, encodeOutputRow), Recent: mapOutput(pool.recent, encodeOutputTitle)}
	pool.at, pool.revision = e.now(), rev
	// Publish opens its own short transaction after encoding the artifact.
	// Keep its place between import chunks within the publication budget.
	publish, cancelPublish := context.WithTimeout(store.WithSQLiteWriterTurn(ctx), e.opts.BuildTimeout)
	defer cancelPublish()
	err = store.RetryWrite(publish, e.opts.BuildTimeout, func(attempt context.Context) error {
		var err error
		pool.version, err = homepublish.Publish(attempt, e.opts.DB, libraryPoolOutputKind, libraryPoolScope(key), pool.at, output)
		return err
	})
	if err != nil {
		e.log.Debug("personalize: publish library pool", "err", err)
		return false
	}
	p.mu.Lock()
	p.cache.Add(key, pool)
	p.mu.Unlock()
	// Library rows built without this pool reported it as pending.
	core.HomeWorkSettled()
	return true
}

type libraryWindows struct {
	popular, rated, released []core.Title
	trends                   map[string][]core.Title
}

func (e *Engine) buildLibraryPool(ctx context.Context, key libraryPoolKey, refreshBuiltin bool) *libraryPool {
	rank := &core.SearchCandidates{Facts: core.VisibilityFacts}
	ctx = core.WithRankingCandidates(core.WithSearchLocalOnly(core.WithLocalResponse(core.WithoutCatalogViewer(ctx))), rank)
	now := e.now()
	pool := &libraryPool{}
	read := func(sort core.SortOrder, f core.Filter) []core.Title {
		if ctx.Err() != nil {
			return nil
		}
		f.Type = key.media
		limit := libraryPoolPageSize
		if refreshBuiltin && sort == core.SortReleased {
			limit = 400
		}
		page, err := e.opts.BrowsePageLibrary(ctx, key.id, core.BrowseQuery{
			Filter: f, Sort: sort, Desc: true, Limit: limit, NoTotal: true,
		})
		if err != nil {
			pool.retryAt = now.Add(libraryPoolRetryDelay)
			return nil
		}
		return page.Items
	}
	// Exactly four browse windows at most. Generators below run against
	// these slices and cannot introduce another query shape.
	released := read(core.SortReleased, core.Filter{})
	pool.recent = read(core.SortAdded, core.Filter{KnownAddedDate: true})
	windows := &libraryWindows{
		popular:  read(core.SortPopularity, core.Filter{}),
		rated:    read(core.SortPopularity, core.Filter{MinRating: 7}),
		released: released,
		trends:   make(map[string][]core.Title, 2),
	}
	b := &builder{
		e: e, ctx: ctx, now: now, generic: true, library: key.id, media: key.media, libraryWindows: windows,
		taste: buildTaste(tasteInput{now: now, loc: e.loc}),
		memo:  map[string][]core.Title{}, fits: map[core.RatingKey]fitMemo{},
	}
	// Up to two point reads of stored charts (at most 200 candidates each),
	// with bounded title hydration and one membership batch per chart.
	if source, ok := e.catalog.(interface {
		CachedTrend(context.Context, string, core.MediaType) ([]core.Title, error)
	}); ok {
		for _, name := range []string{"trending_week", "trending_day"} {
			if ctx.Err() != nil {
				break
			}
			titles, err := source.CachedTrend(ctx, name, key.media)
			if err == nil {
				windows.trends[name], err = b.scopeStoredTitles(titles)
			}
			if err != nil {
				pool.retryAt = now.Add(libraryPoolRetryDelay)
			}
		}
	}
	for _, gen := range generators {
		switch gen.kind {
		case KindTop10Today, KindPopular, KindTopRated, KindNewReleases, KindHiddenGems,
			KindShowcase, KindTrending, KindTrendingTaste:
		case KindAcclaimed:
			if key.media != core.TypeMovie {
				continue
			}
		case KindStartNew, KindBinge, KindLimited, KindAiringTaste:
			if key.media != core.TypeShow {
				continue
			}
		default:
			// Personal generators continue to run in the viewer's warm
			// model build, with their usual sources and taste evidence.
			continue
		}
		pool.rows = append(pool.rows, e.runGenerator(gen, b)...)
	}
	return pool
}

func (e *Engine) canReadLibraryTopRated(section core.MediaType, hc core.HubContext) bool {
	return !hc.HomeScoped && hc.SectionID > 0 && e.opts.BrowsePageLibrary != nil &&
		(section == "" || section == core.TypeMovie || section == core.TypeShow)
}

// Read just the bounded catalogue windows used by Top Rated. The existing
// generator still applies its vote floor and weighted rating to these titles.
func (e *Engine) readLibraryTopRated(ctx context.Context, user *core.User, section core.MediaType, hc core.HubContext, pl *pagePlan) (*candRow, string) {
	if !e.canReadLibraryTopRated(section, hc) {
		return nil, ""
	}
	identity := core.HomeRow{HubID: sectionPrefix(section) + ".toprated", Kind: KindTopRated}
	matchedRule := pl.match(identity)
	if (matchedRule == nil || !matchedRule.active(user.ID, hc)) && !pl.canFillSuggestion(identity, user.ID, hc) &&
		!slices.ContainsFunc(pl.derived, func(r *rule) bool { return r.Source == KindTopRated && r.active(user.ID, hc) }) {
		return nil, ""
	}
	ctx = core.WithSearchLocalOnly(core.WithLocalResponse(ctx))
	id := core.LibraryID(hc.SectionID)
	var row *candRow
	if section != "" {
		row = e.readLibraryTopRatedType(ctx, user, id, section, hc.Now)
	} else {
		movies := e.readLibraryTopRatedType(ctx, user, id, core.TypeMovie, hc.Now)
		shows := e.readLibraryTopRatedType(ctx, user, id, core.TypeShow, hc.Now)
		if movies != nil && shows != nil {
			combined := *movies
			items := append(slices.Clone(movies.items), shows.items...)
			sortItems(items)
			combined.items = capItems(items, 40)
			row = withTyped(&combined, items)
		} else {
			row = movies
			if row == nil {
				row = shows
			}
		}
	}
	if row == nil {
		return nil, ""
	}
	var keys []core.RatingKey
	for _, media := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		for _, item := range row.typed[media] {
			keys = append(keys, item.t.Key)
		}
	}
	return row, fmt.Sprint("|rated:", e.libraryCandidateSource(), keys)
}

func (e *Engine) readLibraryTopRatedType(ctx context.Context, user *core.User, id core.LibraryID, section core.MediaType, now time.Time) *candRow {
	rated, err := e.opts.BrowsePageLibrary(ctx, id, core.BrowseQuery{
		Filter: core.Filter{Type: section, MinRating: 7, MaxContentRating: user.MaxContentRating},
		Sort:   core.SortRating, Desc: true, Limit: libraryPoolPageSize, NoTotal: true,
	})
	if err != nil {
		return nil
	}
	var keys []core.RatingKey
	var titles []core.Title
	allowed := e.policyFor(ctx, user, rated.Items)
	for _, title := range rated.Items {
		if allowed == nil || allowed(&title) {
			titles = append(titles, title)
			keys = append(keys, title.Key)
		}
	}
	windows := &libraryWindows{rated: titles}
	if len(titles) > 0 {
		popular, err := e.opts.BrowsePageLibrary(ctx, id, core.BrowseQuery{
			Filter: core.Filter{Type: section}, Sort: core.SortPopularity, Desc: true, Limit: 200, NoTotal: true,
			VoteCountSample: true,
		})
		if err != nil {
			return nil
		}
		windows.popular = popular.Items
	}
	var statuses map[core.RatingKey]core.WatchStatus
	if e.state != nil && user.ID > 0 && len(keys) > 0 {
		statuses, err = e.state.GetMany(ctx, user.ID, keys)
		if err != nil {
			return nil
		}
	}
	b := builder{
		e: e, ctx: ctx, user: *user, now: now, generic: true, library: id, media: section,
		statuses: statuses, fits: make(map[core.RatingKey]fitMemo),
		libraryWindows: windows,
	}
	return b.genTopRated()[0]
}

func withLibraryTopRated(model *userModel, row *candRow, section core.MediaType) *userModel {
	if row == nil {
		return model
	}
	out := *model
	out.rows = slices.Clone(model.rows)
	if i := slices.IndexFunc(out.rows, func(c *candRow) bool { return c.id == row.id }); i >= 0 {
		original := out.rows[i]
		out.rows[i] = mergeLibraryRow(original, row, section)
		if section == "" {
			out.rows[i].typed = make(map[core.MediaType][]candItem, 2)
			for _, media := range []core.MediaType{core.TypeMovie, core.TypeShow} {
				items := mergeLibraryRow(original, row, media).items
				out.rows[i].typed[media] = slices.DeleteFunc(items, func(item candItem) bool { return item.t.Type != media })
			}
		}
	} else {
		out.rows = append(out.rows, row)
	}
	return &out
}

func (e *Engine) libraryCandidates(ctx context.Context, user *core.User, section core.MediaType, hc core.HubContext, model *userModel) (*userModel, uint64, string) {
	if hc.HomeScoped {
		return model, 0, ""
	}
	id := core.LibraryID(hc.SectionID)
	refreshBuiltin := false
	if e.opts.LibraryCandidateGeneration != nil && core.IsBuiltinLibrary(id) {
		source := e.libraryCandidateSource()
		if model != nil && !model.generic && !model.degraded {
			// Catalogue writes after model selection must not cause a warm
			// page to suddenly borrow cold candidates mid-minute. Availability
			// changes still refresh candidates as soon as they are published.
			e.mu.Lock()
			selected, ok := e.pageModels[user.ID]
			e.mu.Unlock()
			if ok && selected.model != nil && selected.model.version == model.version && selected.minute == hc.Now.Unix()/60 {
				source.catalogue = selected.libraryCatalogue
			}
		}
		scope := frontend.SectionHubScopeFrom(ctx)
		// The shared gate can advance independently of the viewer model.
		refreshBuiltin = model == nil || model.degraded || model.librarySource != source ||
			(scope.SharedGate && scope.GateRevision != "" && model.sharedGateRevision(section) != scope.GateRevision)
	}
	pool, _ := e.scopedLibraryPool(ctx, id, section, refreshBuiltin)
	if pool == nil || len(pool.rows) == 0 {
		return model, 0, ""
	}
	if model == nil {
		model = &userModel{user: *user, generic: true, taste: buildTaste(tasteInput{now: hc.Now, loc: e.loc})}
	}
	supplements, watched := e.libraryViewerRows(ctx, user, model, pool.rows)
	index := make(map[string]*candRow, len(supplements))
	for _, row := range supplements {
		index[row.id] = row
	}
	out := *model
	out.rows = slices.Clone(model.rows)
	for i, original := range out.rows {
		if local := index[original.id]; local != nil {
			out.rows[i] = mergeLibraryRow(original, local, section)
			delete(index, original.id)
		}
	}
	for _, row := range supplements {
		if index[row.id] != nil {
			out.rows = append(out.rows, row)
		}
	}
	return &out, pool.version, watched
}

// Apply the viewer's history and taste to borrowed candidates before handing
// them to the usual availability, membership, safety and presentation gates.
func (e *Engine) libraryViewerRows(ctx context.Context, user *core.User, model *userModel, rows []*candRow) ([]*candRow, string) {
	var keys []core.RatingKey
	titles := map[core.RatingKey]core.Title{}
	for _, row := range rows {
		for _, title := range row.candidateTitles(nil) {
			if _, seen := titles[title.Key]; !seen {
				keys = append(keys, title.Key)
				titles[title.Key] = title
			}
		}
	}
	var statuses map[core.RatingKey]core.WatchStatus
	if e.state != nil && user.ID > 0 {
		var err error
		statuses, err = e.state.GetMany(ctx, user.ID, keys)
		if err != nil {
			return nil, ""
		}
	}
	candidates := make([]core.Title, 0, len(keys))
	for _, key := range keys {
		candidates = append(candidates, titles[key])
	}
	allowed := e.policyFor(ctx, user, candidates)
	var blocked []core.RatingKey
	fits := make(map[core.RatingKey]float64, len(keys))
	for _, key := range keys {
		title, status := titles[key], statuses[key]
		if status.ViewCount != 0 || status.ViewOffset != 0 || allowed != nil && !allowed(&title) {
			blocked = append(blocked, key)
			continue
		}
		fits[key], _ = model.taste.Fit(&title)
	}
	slices.Sort(blocked)
	filter := func(items []candItem) []candItem {
		out := make([]candItem, 0, len(items))
		for _, item := range items {
			fit, allowed := fits[item.t.Key]
			if !allowed {
				continue
			}
			item.fit = fit
			item.base += 0.2 * item.fit
			out = append(out, item)
		}
		return out
	}
	out := make([]*candRow, 0, len(rows))
	for _, row := range rows {
		c := *row
		c.items, c.typed = filter(row.items), nil
		if row.relaxed != nil {
			c.relaxed, c.relaxedTyped = filter(row.relaxed), nil
		}
		out = append(out, &c)
	}
	return out, "|" + fmt.Sprint(blocked)
}

func mergeLibraryRow(original, local *candRow, section core.MediaType) *candRow {
	items := func(row *candRow, relaxed bool) []candItem {
		pool, typed := row.items, row.typed
		if relaxed && row.relaxed != nil {
			pool, typed = row.relaxed, row.relaxedTyped
		}
		if own, ok := typed[section]; ok {
			return own
		}
		return pool
	}
	merge := func(relaxed bool) []candItem {
		warm, scoped := items(original, relaxed), items(local, relaxed)
		// Preserve the warm model's taste score when both pools have a title.
		first, second := warm, scoped
		out := make([]candItem, 0, len(first)+len(second))
		seen := make(map[core.RatingKey]bool, cap(out))
		for _, pool := range [][]candItem{first, second} {
			for _, item := range pool {
				if !seen[item.t.Key] {
					out = append(out, item)
					seen[item.t.Key] = true
				}
			}
		}
		return out
	}
	row := *original
	row.items, row.typed = merge(false), nil
	if original.relaxed != nil || local.relaxed != nil {
		row.relaxed, row.relaxedTyped = merge(true), nil
	}
	return &row
}

func reportRecommendationPending(ctx context.Context) {
	core.ReportHomeWorkPending(ctx)
	responseexpiry.From(ctx).MarkPartial()
}
