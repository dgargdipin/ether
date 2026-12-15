package personalize

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/recommend"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/schedule"
)

// ---- model cache and background builds ------------------------------------------

const modelRetryDelay = time.Minute

var completedModelFlight = func() *flight {
	done := make(chan struct{})
	close(done)
	return &flight{done: done}
}()

// request invalidates a viewer's model after its inputs change.
func (e *Engine) request(userID int64) *flight {
	return e.requestModel(userID, false)
}

func (e *Engine) requestModel(userID int64, fresh bool) *flight {
	return e.queueModel(userID, fresh, true)
}

// ensureModel joins an existing build without asking it to run again.
func (e *Engine) ensureModel(userID int64) *flight {
	return e.queueModel(userID, false, false)
}

func (e *Engine) queueModel(userID int64, fresh, dirty bool) *flight {
	e.mu.Lock()
	if fresh && (e.flights[userID] == nil || !e.flights[userID].fresh) {
		delete(e.pageModels, userID)
	}
	if f, ok := e.flights[userID]; ok {
		f.fresh = f.fresh || fresh
		if dirty && f.started {
			// The running build may predate what triggered this request
			// (a watch-state change): build again when it finishes.
			f.again = true
		}
		e.mu.Unlock()
		return f
	}
	if e.closed || (!fresh && time.Now().Before(e.modelRetries[userID])) {
		e.mu.Unlock()
		return completedModelFlight
	}
	f := &flight{done: make(chan struct{}), fresh: fresh}
	e.flights[userID] = f
	e.mu.Unlock()
	select {
	case e.queue <- userID:
	default:
		// Queue full: hand off without blocking the caller.
		go func() {
			select {
			case e.queue <- userID:
			case <-e.ctx.Done():
				e.finish(userID)
			}
		}()
	}
	return f
}

func (e *Engine) finish(userID int64) {
	e.mu.Lock()
	f := e.flights[userID]
	delete(e.flights, userID)
	e.mu.Unlock()
	if f != nil {
		close(f.done)
	}
}

func (e *Engine) worker(ctx context.Context) {
	defer e.wg.Done()
	if e.opts.Ready != nil {
		select {
		case <-e.opts.Ready:
		case <-ctx.Done():
			return
		}
	}
	for {
		select {
		case <-ctx.Done():
			// Release anyone waiting on queued builds.
			for {
				select {
				case id := <-e.queue:
					e.finish(id)
				default:
					return
				}
			}
		case id := <-e.queue:
			for {
				e.mu.Lock()
				if f := e.flights[id]; f != nil {
					f.started, f.again = true, false
				}
				e.mu.Unlock()
				m, err := e.buildAndStore(ctx, id)
				// Decide and retire the flight under one lock: a request
				// that lands between the check and the retirement would
				// otherwise set again on a flight about to close, and its
				// rebuild would be lost.
				e.mu.Lock()
				f := e.flights[id]
				again := f != nil && f.again && ctx.Err() == nil && err == nil
				if err != nil || m.degraded {
					if e.modelRetries == nil {
						e.modelRetries = make(map[int64]time.Time)
					}
					e.modelRetries[id] = time.Now().Add(modelRetryDelay)
				} else {
					delete(e.modelRetries, id)
				}
				if !again {
					delete(e.flights, id)
				}
				e.mu.Unlock()
				if !again {
					if f != nil {
						close(f.done)
					}
					break
				}
			}
		}
	}
}

// buildAndStore builds a model and installs it unless a newer one landed
// meanwhile.
func (e *Engine) buildAndStore(ctx context.Context, userID int64) (*userModel, error) {
	start := time.Now()
	bctx, cancel := context.WithTimeout(ctx, e.opts.BuildTimeout)
	defer cancel()
	e.mu.Lock()
	u, ok := e.users[userID]
	e.mu.Unlock()
	if !ok {
		u = core.User{ID: userID}
	}
	if userID == genericID {
		u = core.User{ID: genericID}
	}
	m, err := e.buildModel(bctx, u, userID == genericID)
	if err != nil {
		if ctx.Err() == nil {
			e.log.Warn("personalize: model build failed", "user", userID, "err", err,
				"elapsed", time.Since(start), "budget", e.opts.BuildTimeout, "build_deadline", errors.Is(bctx.Err(), context.DeadlineExceeded))
		}
		return nil, err
	}
	if !m.generic && e.opts.CatalogRulesRevision != nil && m.catalogRulesRevision != e.opts.CatalogRulesRevision(&u) {
		return nil, fmt.Errorf("personalize: catalogue rules changed during build")
	}
	if !m.generic && e.opts.NotInterestedSnapshot != nil {
		signals, revision, err := e.opts.NotInterestedSnapshot(bctx, &u)
		if err != nil {
			return nil, err
		}
		_, signature := snapshotSet(signals, revision)
		if signature != m.preferenceSignature {
			e.request(userID)
			return nil, fmt.Errorf("personalize: preference changed during model build")
		}
	}
	e.mu.Lock()
	if old := e.models[userID]; old == nil || !old.builtAt.After(m.builtAt) {
		if old != nil && m.degraded &&
			old.catalogRulesRevision == m.catalogRulesRevision &&
			old.preferenceSignature == m.preferenceSignature {
			m.rows = mergeDegradedModelRows(m.rows, old.rows)
		}
		e.version++
		m.version = e.version
		e.models[userID] = m
	}
	e.mu.Unlock()
	e.log.Debug("personalize: model built", "user", userID, "rows", len(m.rows), "took", m.took,
		"confidence", fmt.Sprintf("%.2f", m.taste.Confidence))
	if e.opts.OnBuilt != nil && userID != genericID {
		e.mu.Lock()
		if !e.closed {
			e.wg.Go(func() { e.opts.OnBuilt(userID) })
		}
		e.mu.Unlock()
	}
	return m, nil
}

func (e *Engine) modelStale(m *userModel, now time.Time) bool {
	ttl := e.opts.ModelTTL
	if m.degraded {
		ttl = min(ttl, modelRetryDelay)
	}
	return now.Sub(m.builtAt) > ttl
}

// RecommendationRevision identifies the installed candidate model without
// requesting a build or consulting the catalog. A cold viewer follows the
// generic model until their own model is published.
func (e *Engine) RecommendationRevision(viewerID int64) uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	var version uint64
	if m := e.models[viewerID]; m != nil && viewerID > 0 {
		version = m.version
	}
	if m := e.models[genericID]; m != nil {
		version = max(version, m.version)
	}
	return version
}

type pageModel struct {
	minute     int64
	rules      int64
	exclusions string
	model      *userModel
	shared     *userModel
}

func (e *Engine) clearPageModel(viewer int64) {
	e.mu.Lock()
	delete(e.pageModels, viewer)
	e.mu.Unlock()
}

type pageFallbackObserverKey struct{}

func (e *Engine) modelForPage(ctx context.Context, user *core.User, hc core.HubContext, exclusions string) (*userModel, *userModel) {
	if user.ID <= 0 {
		generic := e.readyGenericModel()
		return generic, generic
	}
	model, shared := e.pageModelFor(user, hc.Now, exclusions)
	if pending, ok := ctx.Value(pageFallbackObserverKey{}).(*atomic.Bool); ok && pending != nil && (model == nil || model.generic) {
		pending.Store(true)
	}
	return model, shared
}

// readyViewerModel selects an installed model and triggers a single refresh
// for cold or stale viewers. A pending correction makes the old model unusable.
func (e *Engine) readyViewerModel(user *core.User) *userModel {
	if user == nil || user.ID <= 0 {
		return nil
	}
	var rules int64
	if e.opts.CatalogRulesRevision != nil {
		rules = e.opts.CatalogRulesRevision(user)
	}
	e.mu.Lock()
	e.users[user.ID] = *user
	m, pending := e.models[user.ID], e.flights[user.ID]
	correction := pending != nil && pending.fresh
	e.mu.Unlock()
	if m != nil && (m.catalogRulesRevision != rules || correction) {
		m = nil
	}
	if pending == nil && (m == nil || e.modelStale(m, e.now())) {
		e.ensureModel(user.ID)
	}
	return m
}

func (e *Engine) readyGenericModel() *userModel {
	e.mu.Lock()
	m := e.models[genericID]
	e.mu.Unlock()
	if m == nil || e.modelStale(m, e.now()) {
		e.ensureModel(genericID)
	}
	return m
}

func (e *Engine) pageTasteModel(ctx context.Context, user *core.User, hc core.HubContext) (*userModel, *userModel) {
	_, exclusions, err := e.exclusions(ctx, user)
	if err != nil {
		return nil, nil
	}
	return e.modelForPage(ctx, user, hc, exclusions)
}

// Share the selected model and chart across clients for the minute. A new viewer can
// use their first personal model as soon as it is ready. During a policy
// rebuild, keep the generic selection until the next minute.
func (e *Engine) pageModelFor(user *core.User, at time.Time, exclusions string) (*userModel, *userModel) {
	var rules int64
	if e.opts.CatalogRulesRevision != nil {
		rules = e.opts.CatalogRulesRevision(user)
	}
	minute := at.Unix() / 60
	now := e.now()
	e.mu.Lock()
	e.users[user.ID] = *user
	if selected, ok := e.pageModels[user.ID]; ok &&
		selected.minute == minute && selected.rules == rules && selected.exclusions == exclusions {
		e.mu.Unlock()
		return selected.model, selected.shared
	}
	pending := e.flights[user.ID]
	m := e.models[user.ID]
	shared := e.models[genericID]
	if pending != nil && pending.fresh || m == nil || m.catalogRulesRevision != rules ||
		(e.opts.NotInterestedSnapshot != nil && m.preferenceSignature != exclusions) {
		m = shared
	}
	if m != nil && (!m.generic || pending != nil && pending.fresh) && minute == now.Unix()/60 {
		if e.pageModels == nil {
			e.pageModels = make(map[int64]pageModel)
		}
		e.pageModels[user.ID] = pageModel{minute: minute, rules: rules, exclusions: exclusions, model: m, shared: shared}
	}
	e.mu.Unlock()
	if pending == nil && (m == nil || m.generic || e.modelStale(m, now)) {
		e.ensureModel(user.ID)
	}
	if shared == nil || e.modelStale(shared, now) {
		e.ensureModel(genericID)
	}
	return m, shared
}

// PreparePageListing selects the model before a cached listing can bypass
// row assembly. The manifest is keyed by the model this visit will use.
func (e *Engine) PreparePageListing(ctx context.Context, viewer *core.User, at time.Time) (string, error) {
	_, exclusions, err := e.exclusions(core.WithCatalogViewer(ctx, viewer), viewer)
	if err != nil {
		return "", err
	}
	model, shared := e.pageModelFor(viewer, at, exclusions)
	_, intent := e.intentFor(viewer.ID, at)
	revision := e.pageListingRevision(at, model, shared)
	return revision + "." + strconv.FormatUint(intent, 36), nil
}

// PageListingRevision identifies the selected model and the hourly ranking
// window for new visits. Existing row cursors keep their original snapshots.
func (e *Engine) PageListingRevision(viewer int64, at time.Time) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.models[viewer]
	shared := e.models[genericID]
	if selected, ok := e.pageModels[viewer]; ok && selected.minute == at.Unix()/60 {
		m, shared = selected.model, selected.shared
	} else if pending := e.flights[viewer]; m == nil || pending != nil && pending.fresh {
		m = shared
	}
	return e.pageListingRevision(at, m, shared)
}

func (e *Engine) pageListingRevision(at time.Time, m, shared *userModel) string {
	var version uint64
	if m != nil {
		version = m.version
	}
	var chart uint64
	if shared != nil {
		chart = shared.version
	}
	return at.In(e.loc).Format("2006010215-0700") + "." + strconv.FormatUint(version, 36) + "." + strconv.FormatUint(chart, 36)
}

// ModelReady reports whether a request has a fresh viewer or generic model.
func (e *Engine) ModelReady(userID int64) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	fresh := func(m *userModel) bool {
		return m != nil && now.Sub(m.builtAt) <= e.opts.ModelTTL
	}
	return fresh(e.models[userID]) || fresh(e.models[genericID])
}

// modelFor returns the viewer's model for a request. A stale model is
// served while a rebuild runs. A viewer without a model gets the generic
// model (and their own is queued); with wait set (owner preview) the call
// waits for the viewer's own build instead.
func (e *Engine) modelFor(ctx context.Context, user *core.User, wait bool) *userModel {
	ctx = core.WithCatalogViewer(ctx, user)
	if user == nil || user.ID <= 0 {
		// Unidentified callers and the Home Designer's "Typical viewer"
		// preview (user.ID == 0) have no personal history: serve the
		// pre-warmed generic model instead of queuing a separate user 0 build.
		e.mu.Lock()
		g := e.models[genericID]
		stale := g != nil && e.modelStale(g, e.now())
		e.mu.Unlock()
		if g != nil && !stale {
			return g
		}
		gf := e.ensureModel(genericID)
		if g != nil {
			return g
		}
		if wait {
			select {
			case <-gf.done:
			case <-ctx.Done():
			}
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.models[genericID]
		}
		e.mu.Lock()
		first := e.coldDeadline.IsZero()
		if first {
			e.coldDeadline = time.Unix(1, 0)
		}
		e.mu.Unlock()
		if !first {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.models[genericID]
		}
		waitFor := e.opts.ColdWait
		if waitFor > 50*time.Millisecond {
			waitFor = 50 * time.Millisecond
		}
		t := time.NewTimer(waitFor)
		defer t.Stop()
		select {
		case <-gf.done:
		case <-t.C:
		case <-ctx.Done():
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.models[genericID]
	}
	e.mu.Lock()
	pending := e.flights[user.ID]
	waitForCorrection := pending != nil && pending.fresh
	e.mu.Unlock()
	if waitForCorrection {
		select {
		case <-pending.done:
		case <-ctx.Done():
			return nil
		case <-e.ctx.Done():
			return nil
		}
	}
	var signature string
	revisionOK := true
	if e.opts.NotInterestedSnapshot != nil && user != nil && user.ID > 0 {
		var err error
		_, signature, err = e.exclusions(ctx, user)
		revisionOK = err == nil
	}
	e.mu.Lock()
	if user.ID != 0 || user.Username != "" {
		e.users[user.ID] = *user
	}
	m := e.models[user.ID]
	if m != nil && e.opts.CatalogRulesRevision != nil && m.catalogRulesRevision != e.opts.CatalogRulesRevision(user) {
		// Invalidate immediately, but keep client reads non-blocking. The
		// generic model still passes the current viewer policy below; only
		// explicit owner previews may wait for a replacement model.
		m = nil
	}
	if !revisionOK || (m != nil && e.opts.NotInterestedSnapshot != nil && m.preferenceSignature != signature) {
		m = nil
	}
	stale := m != nil && e.modelStale(m, e.now())
	e.mu.Unlock()
	if m != nil && !stale {
		return m
	}
	f := e.ensureModel(user.ID)
	if m != nil {
		return m
	}
	if wait {
		select {
		case <-f.done:
		case <-ctx.Done():
		}
		e.mu.Lock()
		m = e.models[user.ID]
		e.mu.Unlock()
		if m != nil && (e.opts.CatalogRulesRevision == nil || m.catalogRulesRevision == e.opts.CatalogRulesRevision(user)) && revisionOK && (e.opts.NotInterestedSnapshot == nil || m.preferenceSignature == signature) {
			return m
		}
	}
	e.mu.Lock()
	g := e.models[genericID]
	e.mu.Unlock()
	if g != nil {
		return g
	}
	// One page calls this several times. Only the first caller waits for
	// the generic model; a later call returns whatever is already stored
	// so a slow build cannot hold Home for a multiple of ColdWait. A fast
	// build still unblocks that first caller through gf.done.
	gf := e.ensureModel(genericID)
	e.mu.Lock()
	first := e.coldDeadline.IsZero()
	if first {
		e.coldDeadline = time.Unix(1, 0)
	}
	e.mu.Unlock()
	if !wait && !first {
		e.mu.Lock()
		defer e.mu.Unlock()
		if m := e.models[user.ID]; m != nil && (e.opts.CatalogRulesRevision == nil || m.catalogRulesRevision == e.opts.CatalogRulesRevision(user)) && revisionOK && (e.opts.NotInterestedSnapshot == nil || m.preferenceSignature == signature) {
			return m
		}
		return e.models[genericID]
	}
	waitFor := e.opts.ColdWait
	// Home (wait == false) must not sit out a full ColdWait while the
	// generic build is blocked on a provider. A model that is actually
	// ready still arrives through gf.done before this cap.
	if !wait && waitFor > 50*time.Millisecond {
		waitFor = 50 * time.Millisecond
	}
	t := time.NewTimer(waitFor)
	defer t.Stop()
	select {
	case <-gf.done:
	case <-f.done:
	case <-t.C:
	case <-ctx.Done():
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if m := e.models[user.ID]; m != nil && (e.opts.CatalogRulesRevision == nil || m.catalogRulesRevision == e.opts.CatalogRulesRevision(user)) && revisionOK && (e.opts.NotInterestedSnapshot == nil || m.preferenceSignature == signature) {
		return m
	}
	return e.models[genericID]
}

// Rebuild builds a viewer's model now and waits for it (owner refresh,
// tests).
func (e *Engine) Rebuild(ctx context.Context, user *core.User) error {
	ctx = core.WithCatalogViewer(ctx, user)
	if user == nil {
		return fmt.Errorf("personalize: no user")
	}
	e.mu.Lock()
	e.users[user.ID] = *user
	e.mu.Unlock()
	_, err := e.buildAndStore(ctx, user.ID)
	return err
}

// scheduler keeps active viewers' models fresh and applies retention.
func (e *Engine) scheduler(ctx context.Context) {
	defer e.wg.Done()
	lastPurge := time.Time{}
	tick := func() {
		e.refreshActive(ctx)
		if !e.opts.ScheduleMaintenanceExternally && e.now().Round(0).Sub(lastPurge.Round(0)) > 24*time.Hour {
			lastPurge = e.now()
			if n, err := e.store.purge(ctx, e.now(), e.opts.Retention); err != nil {
				e.log.Warn("personalize: retention failed", "err", err)
			} else if n > 0 {
				e.log.Info("personalize: retention removed old rows", "rows", n)
			}
		}
	}
	for ctx.Err() == nil {
		tick()
		if !schedule.Wait(ctx, e.now, e.opts.RefreshEvery) {
			return
		}
	}
}

// refreshActive queues builds for viewers active in the last 30 days whose
// model is missing or stale, and for the generic model.
func (e *Engine) refreshActive(ctx context.Context) {
	now := e.now()
	seen, err := e.store.lastSeen(ctx)
	if err != nil {
		e.log.Debug("personalize: last seen failed", "err", err)
		return
	}
	var users []core.User
	if e.opts.Users != nil {
		if us, err := e.opts.Users.Users(ctx); err == nil {
			users = us
		}
	}
	e.mu.Lock()
	for _, u := range users {
		e.users[u.ID] = u
	}
	type cand struct {
		id   int64
		seen time.Time
	}
	var due []cand
	for id := range e.users {
		last := seen[id]
		if m := e.models[id]; m != nil && !e.modelStale(m, now) {
			continue
		}
		if last.IsZero() || now.Sub(last) > 30*24*time.Hour {
			continue
		}
		due = append(due, cand{id, last})
	}
	g := e.models[genericID]
	e.mu.Unlock()
	if g == nil || e.modelStale(g, now) {
		e.ensureModel(genericID)
	}
	sort.Slice(due, func(i, j int) bool { return due[i].seen.After(due[j].seen) })
	for _, c := range due {
		e.ensureModel(c.id)
	}
}

// ---- building --------------------------------------------------------------------

// buildModel gathers a viewer's evidence, builds the taste model and runs
// every generator.
func (e *Engine) buildModel(ctx context.Context, user core.User, generic bool) (*userModel, error) {
	ctx = core.WithCatalogViewer(ctx, &user)
	start := e.now()
	var ruleRevision int64
	if e.opts.CatalogRulesRevision != nil {
		ruleRevision = e.opts.CatalogRulesRevision(&user)
	}
	b := &builder{e: e, ctx: ctx, user: user, generic: generic, now: start, touched: map[core.RatingKey]bool{},
		statuses: map[core.RatingKey]core.WatchStatus{}, memo: map[string][]core.Title{}, fits: map[core.RatingKey]fitMemo{},
		hydrateLeft: hydrateBudget}
	fatigue := map[core.RatingKey]float64{}
	var preferenceRevision uint64
	var preferenceSignature string
	if generic {
		b.taste = buildTaste(tasteInput{userID: user.ID, now: start, loc: e.loc})
	} else {
		in, touched, err := e.gatherTaste(ctx, user)
		if err != nil {
			return nil, err
		}
		b.taste = buildTaste(in)
		preferenceRevision = in.preferenceRevision
		preferenceSignature = in.preferenceSignature
		b.touched = touched
		for k, days := range in.shownDays {
			if days >= 2 {
				fatigue[k] = clamp(float64(days-1)/5, 0, 1)
			}
		}
	}
	var rows []*candRow
	for _, g := range generators {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		rows = append(rows, e.runGenerator(g, b)...)
	}
	m := &userModel{catalogRulesRevision: ruleRevision, user: user, generic: generic, taste: b.taste, rows: rows, fatigue: fatigue, builtAt: start, preferenceRevision: preferenceRevision, preferenceSignature: preferenceSignature,
		degraded: b.sourceFailed, crowd: b.crowd().features(), buzz: b.buzz().scores()}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.took = e.now().Sub(start)
	return m, nil
}

func (e *Engine) runGenerator(g generator, b *builder) (rows []*candRow) {
	defer func() {
		if v := recover(); v != nil {
			e.log.Error("personalize: row generator panicked", "kind", g.kind, "panic", v)
			rows = nil
		}
	}()
	stats := &rowFilterStats{}
	b.tally = stats
	defer func() { b.tally = nil }()
	rows = g.run(b)
	// Counts are only unambiguous for a generator's single row.
	if len(rows) == 1 && rows[0].filtered == nil {
		rows[0].filtered = stats
	}
	return rows
}

// buildTaste builds only the taste model (owner views, PersonalScorer).
func (e *Engine) buildTaste(ctx context.Context, user core.User) (*Taste, map[core.RatingKey]int, error) {
	type result struct {
		taste *Taste
		shown map[core.RatingKey]int
	}
	// The same detail request scores several related hubs. Reuse its evidence
	// only within that request and viewer, never across requests or engines.
	r, err := reqmemo.Do(ctx, fmt.Sprintf("personalize:taste:%p:%#v", e, user), func() (result, error) {
		in, _, err := e.gatherTaste(ctx, user)
		if err != nil {
			return result{}, err
		}
		return result{taste: buildTaste(in), shown: in.shownDays}, nil
	})
	return r.taste, r.shown, err
}

// gatherTaste collects a viewer's evidence: history, statuses, plays,
// impressions without plays, Trakt history and overrides, and resolves
// the titles involved.
func (e *Engine) gatherTaste(ctx context.Context, user core.User) (tasteInput, map[core.RatingKey]bool, error) {
	now := e.now()
	in := tasteInput{userID: user.ID, now: now, loc: e.loc, halfLife: e.opts.HalfLife,
		statuses: map[core.RatingKey]core.WatchStatus{}, titles: map[core.RatingKey]core.Title{}}
	if e.opts.Favorites != nil {
		favorites, err := e.opts.Favorites(ctx, &user)
		if err != nil {
			return in, nil, fmt.Errorf("favorites: %w", err)
		}
		in.favorites = favorites
	}
	if e.opts.NotInterestedSnapshot != nil {
		signals, revision, err := e.opts.NotInterestedSnapshot(ctx, &user)
		if err != nil {
			return in, nil, fmt.Errorf("not interested: %w", err)
		}
		in.notInterested, in.preferenceRevision = signals, revision
		_, in.preferenceSignature = snapshotSet(signals, revision)
	} else if e.opts.NotInterested != nil {
		signals, err := e.opts.NotInterested(ctx, &user)
		if err != nil {
			return in, nil, fmt.Errorf("not interested: %w", err)
		}
		in.notInterested = signals
	}
	touched := map[core.RatingKey]bool{}
	var err error
	if e.state != nil {
		if in.history, err = e.state.History(ctx, user.ID, time.Time{}, 1500); err != nil {
			return in, nil, fmt.Errorf("history: %w", err)
		}
		inprog, err := e.state.InProgress(ctx, user.ID, 100)
		if err != nil {
			return in, nil, fmt.Errorf("in progress: %w", err)
		}
		keySet := map[core.RatingKey]bool{}
		for _, h := range in.history {
			keySet[h.Key], keySet[tasteKey(h.Key)] = true, true
		}
		for _, ws := range inprog {
			keySet[ws.Key], keySet[tasteKey(ws.Key)] = true, true
		}
		keys := make([]core.RatingKey, 0, len(keySet))
		for k := range keySet {
			keys = append(keys, k)
		}
		if in.statuses, err = e.state.GetMany(ctx, user.ID, keys); err != nil {
			return in, nil, fmt.Errorf("statuses: %w", err)
		}
	}
	// Plays on Trakt from other apps count as completions for titles the
	// local log has never seen.
	if th, ok := e.trakt.(recommend.TraktHistorySource); ok && e.trakt != nil {
		tctx, cancel := context.WithTimeout(ctx, e.opts.SourceTimeout)
		hist, err := th.PullHistory(tctx, user.ID, 300)
		cancel()
		if err != nil {
			e.log.Debug("personalize: trakt history failed", "user", user.ID, "err", err)
		}
		local := map[core.RatingKey]bool{}
		for _, h := range in.history {
			local[tasteKey(h.Key)] = true
		}
		for _, h := range hist {
			if !local[tasteKey(h.Key)] {
				h.Completed = true
				in.history = append(in.history, h)
			}
		}
		sort.SliceStable(in.history, func(i, j int) bool { return in.history[i].ViewedAt.After(in.history[j].ViewedAt) })
	}
	if in.plays, err = e.store.plays(ctx, user.ID, now.AddDate(-1, 0, 0)); err != nil {
		return in, nil, fmt.Errorf("plays: %w", err)
	}
	shown, err := e.store.shownDays(ctx, user.ID, now.AddDate(0, 0, -30))
	if err != nil {
		return in, nil, fmt.Errorf("impressions: %w", err)
	}
	if in.overrides, err = e.store.overrides(ctx, user.ID); err != nil {
		return in, nil, fmt.Errorf("overrides: %w", err)
	}

	for _, h := range in.history {
		touched[tasteKey(h.Key)] = true
	}
	for k, ws := range in.statuses {
		if ws.ViewCount > 0 || ws.ViewOffset > 0 || ws.UserRating > 0 {
			touched[tasteKey(k)] = true
		}
	}
	for _, p := range in.plays {
		touched[p.tasteKey] = true
	}
	in.shownDays = map[core.RatingKey]int{}
	for k, d := range shown {
		if !touched[tasteKey(k)] {
			in.shownDays[k] = d
		}
	}

	// Resolve titles: most recent activity first, then the most-ignored.
	type kt struct {
		k  core.RatingKey
		at time.Time
	}
	latest := map[core.RatingKey]time.Time{}
	for _, h := range in.history {
		if tk := tasteKey(h.Key); h.ViewedAt.After(latest[tk]) {
			latest[tk] = h.ViewedAt
		}
	}
	for k, ws := range in.statuses {
		tk := tasteKey(k)
		if _, ok := latest[tk]; !ok && (ws.ViewCount > 0 || ws.ViewOffset > 0 || ws.UserRating > 0) {
			latest[tk] = ws.LastViewedAt
		}
	}
	for _, p := range in.plays {
		if p.updated.After(latest[p.tasteKey]) {
			latest[p.tasteKey] = p.updated
		}
	}
	for _, favorite := range in.favorites {
		if favorite.Key != 0 {
			key := tasteKey(favorite.Key)
			if _, ok := latest[key]; !ok || favorite.AddedAt.After(latest[key]) {
				latest[key] = favorite.AddedAt
			}
		}
	}
	for _, signal := range in.notInterested {
		if signal.Key != 0 {
			key := tasteKey(signal.Key)
			if _, ok := latest[key]; !ok || signal.AddedAt.After(latest[key]) {
				latest[key] = signal.AddedAt
			}
		}
	}
	order := make([]kt, 0, len(latest))
	for k, at := range latest {
		order = append(order, kt{k, at})
	}
	sort.Slice(order, func(i, j int) bool {
		if !order[i].at.Equal(order[j].at) {
			return order[i].at.After(order[j].at)
		}
		return order[i].k < order[j].k
	})
	if len(order) > 250 {
		order = order[:250]
	}
	ignored := make([]kt, 0, len(in.shownDays))
	for k, d := range in.shownDays {
		if d >= 3 {
			ignored = append(ignored, kt{tasteKey(k), time.Unix(int64(d), 0)})
		}
	}
	sort.Slice(ignored, func(i, j int) bool {
		if !ignored[i].at.Equal(ignored[j].at) {
			return ignored[i].at.After(ignored[j].at)
		}
		return ignored[i].k < ignored[j].k
	})
	if len(ignored) > 60 {
		ignored = ignored[:60]
	}
	requested := append(order, ignored...)
	keys := make([]core.RatingKey, 0, len(requested))
	for _, x := range requested {
		keys = append(keys, x.k)
	}
	cached := mirroredTitles(ctx, e.catalog, keys)
	for _, x := range requested {
		if ctx.Err() != nil {
			return in, nil, ctx.Err()
		}
		if _, ok := in.titles[x.k]; ok {
			continue
		}
		if t, err := historyTitle(ctx, e.catalog, cached, x.k); err == nil && t != nil {
			in.titles[x.k] = *t
		}
	}
	return in, touched, nil
}

// ---- server-wide row statistics ---------------------------------------------------

type statsSnapshot struct {
	at     time.Time
	global map[string]arm           // by prior kind
	users  map[int64]map[string]arm // by user, kind
}

// statsWindow is how far back row engagement counts for the bandit.
const statsWindow = 90 * 24 * time.Hour

// statsFor returns cached row statistics, refreshing them every few
// minutes. They are small aggregate queries over local tables.
func (e *Engine) statsFor(ctx context.Context) *statsSnapshot {
	e.statsMu.Lock()
	defer e.statsMu.Unlock()
	if e.stats != nil && e.now().Sub(e.stats.at) < 10*time.Minute {
		return e.stats
	}
	s, err := e.computeStats(ctx)
	if err != nil {
		e.log.Debug("personalize: row stats failed", "err", err)
		if e.stats != nil {
			return e.stats
		}
		return &statsSnapshot{at: e.now(), global: map[string]arm{}, users: map[int64]map[string]arm{}}
	}
	e.stats = s
	return s
}

func (e *Engine) invalidateStats() {
	e.statsMu.Lock()
	e.stats = nil
	e.statsMu.Unlock()
}

func (e *Engine) computeStats(ctx context.Context) (*statsSnapshot, error) {
	since := e.now().Add(-statsWindow)
	shows, err := e.store.kindShows(ctx, since)
	if err != nil {
		return nil, err
	}
	plays, err := e.store.plays(ctx, 0, since)
	if err != nil {
		return nil, err
	}
	plays = sessions(plays, e.loc)
	s := &statsSnapshot{at: e.now(), global: map[string]arm{}, users: map[int64]map[string]arm{}}
	user := func(id int64) map[string]arm {
		if s.users[id] == nil {
			s.users[id] = map[string]arm{}
		}
		return s.users[id]
	}
	for uid, kinds := range shows {
		for kind, n := range kinds {
			u := user(uid)
			a := u[kind]
			a.shows += n
			u[kind] = a
			g := s.global[priorKind(kind)]
			g.shows += n
			s.global[priorKind(kind)] = g
		}
	}
	// (surface, kind) arms (surfaces.go): the same evidence split by the
	// screen it was served on.
	surf, err := e.store.surfaceShows(ctx, since)
	if err != nil {
		return nil, err
	}
	for uid, keys := range surf {
		for key, n := range keys {
			surface, kind, _ := strings.Cut(key, "|")
			u := user(uid)
			a := u[key]
			a.shows += n
			u[key] = a
			gk := surfaceKey(surface, priorKind(kind))
			g := s.global[gk]
			g.shows += n
			s.global[gk] = g
		}
	}
	for _, p := range plays {
		if p.kind == "" {
			continue
		}
		u := user(p.userID)
		a := u[p.kind]
		a.reward += p.reward()
		u[p.kind] = a
		g := s.global[priorKind(p.kind)]
		g.reward += p.reward()
		s.global[priorKind(p.kind)] = g
		surface := surfaceOfHub(p.hubID)
		sk := surfaceKey(surface, p.kind)
		a = u[sk]
		a.reward += p.reward()
		u[sk] = a
		gk := surfaceKey(surface, priorKind(p.kind))
		g = s.global[gk]
		g.reward += p.reward()
		s.global[gk] = g
	}
	// A kind cannot earn more reward than it had row-days (several plays
	// from one row on one day are one success for the Beta posterior).
	clampArm := func(a arm) arm {
		if a.reward > a.shows {
			a.shows = a.reward
		}
		return a
	}
	for k, a := range s.global {
		s.global[k] = clampArm(a)
	}
	for _, kinds := range s.users {
		for k, a := range kinds {
			kinds[k] = clampArm(a)
		}
	}
	return s, nil
}

// ---- owner collection rows ---------------------------------------------------------

type ownerEntry struct {
	rows      []core.CollectionRow
	at        time.Time
	nextRetry time.Time
	partial   bool
	loading   bool
	done      chan struct{}
}

type ownerGoodEntry struct {
	row         core.CollectionRow // last complete data
	at          time.Time
	partial     *core.CollectionRow // served only before a complete result exists
	outcome     core.RowRefreshOutcome
	lastAttempt time.Time
	nextRetry   time.Time
	attempt     uint64
	day         string
	gone        bool
}

func candRowEmpty(r *candRow) bool {
	if r == nil {
		return true
	}
	if r.hub != nil && len(r.hub.Items) > 0 {
		return false
	}
	if len(r.items) > 0 {
		return false
	}
	for _, list := range r.typed {
		if len(list) > 0 {
			return false
		}
	}
	return true
}

func mergeDegradedModelRows(dst, prev []*candRow) []*candRow {
	if len(prev) == 0 {
		return dst
	}
	type rowKey struct{ kind, id string }
	idx := make(map[rowKey]int, len(dst))
	out := slices.Clone(dst)
	for i, r := range out {
		idx[rowKey{r.kind, r.id}] = i
	}
	for _, old := range prev {
		if candRowEmpty(old) {
			continue
		}
		switch old.kind {
		case KindContinue, KindUpNext, KindFavorites:
			continue
		}
		k := rowKey{old.kind, old.id}
		if i, ok := idx[k]; ok {
			if candRowEmpty(out[i]) {
				out[i] = old
			}
		} else {
			idx[k] = len(out)
			out = append(out, old)
		}
	}
	return out
}

// ownerRowsTTL is how long owner collection rows are reused per context.
const ownerRowsTTL = 5 * time.Minute
const ownerRowsRetryTTL = 15 * time.Second

// InvalidateOwnerRows drops cached owner collection rows and assembled-page
// memos so collection creates, edits, deletes and rebuilds take effect on the
// next Home or section request.
func (e *Engine) InvalidateOwnerRows() {
	e.clearOwnerRows()
	e.notify("owner_rows")
}

func (e *Engine) clearOwnerRows() {
	e.mu.Lock()
	for _, ent := range e.owner {
		ent.rows, ent.at = nil, time.Time{}
	}
	clear(e.owner)
	for key, source := range e.ownerGood {
		source.nextRetry = time.Time{}
		e.ownerGood[key] = source
	}
	e.layoutVer++
	e.ownerVer++
	e.mu.Unlock()
	e.memoMu.Lock()
	e.memo = map[memoKey]*memoEntry{}
	e.memoMu.Unlock()
}

// InvalidateViewerOwnerRows refreshes placed rows affected by a viewer's watchlist.
func (e *Engine) InvalidateViewerOwnerRows(viewerID int64) {
	if viewerID <= 0 {
		return
	}
	e.clearViewerOwnerRows(viewerID)
	e.notify("owner_rows:" + strconv.FormatInt(viewerID, 10))
}

func (e *Engine) clearViewerOwnerRows(viewerID int64) {
	prefix := strconv.FormatInt(viewerID, 10) + "|"
	e.mu.Lock()
	defer e.mu.Unlock()
	for key, ent := range e.owner {
		if strings.HasPrefix(key, prefix) {
			ent.rows, ent.at = nil, time.Time{}
			delete(e.owner, key)
		}
	}
	for key := range e.ownerGood {
		if strings.HasPrefix(key, prefix) {
			delete(e.ownerGood, key)
		}
	}
	e.layoutVer++
	e.ownerVer++
}

func (e *Engine) ownerViewerScope(user *core.User, pl *pagePlan) (prefix, viewerScope string) {
	var ruleRevision int64
	if e.opts.CatalogRulesRevision != nil {
		ruleRevision = e.opts.CatalogRulesRevision(user)
	}
	viewerScope = fmt.Sprint("|rules:", ruleRevision) + "|" + string(pl.key) + "|" + fmt.Sprint(user.MaxContentRating, user.AllowedLibraries, user.IsOwner) + "|"
	prefix = strconv.FormatInt(user.ID, 10) + "|"
	return prefix, viewerScope
}

func (e *Engine) ownerScopeKey(user *core.User, pl *pagePlan) (prefix, scope string) {
	placed := slices.Clone(pl.placedCollections(user.ID, nil))
	slices.Sort(placed)
	hash := fnv.New64a()
	for _, id := range placed {
		_, _ = hash.Write([]byte(id + "\x00"))
	}
	prefix, viewerScope := e.ownerViewerScope(user, pl)
	return prefix, viewerScope + strconv.FormatUint(hash.Sum64(), 10)
}

// standInOwnerRowsLocked reuses already-fetched collection and plugin rows for
// the same viewer, page and policy scope while a new placed set is loading.
func (e *Engine) standInOwnerRowsLocked(prefix, day, prevDay, viewerScope string, placed []string, scopes ...map[string]core.CollectionRowScopes) ([]core.CollectionRow, time.Time) {
	byID := make(map[string]core.CollectionRow, len(placed))
	atByID := make(map[string]time.Time, len(placed))
	missing := make(map[string]bool, len(placed))
	for _, id := range placed {
		baseKey := prefix + viewerScope + id
		key := baseKey
		if len(scopes) > 0 {
			key = ownerRowSourceKey(baseKey, scopes[0][id].CacheKey)
		}
		g, ok := e.ownerGood[key]
		if !ok && key != baseKey {
			g, ok = e.ownerGood[baseKey]
		}
		if row, at, found := g.served(); found {
			byID[id], atByID[id] = row, at
		} else if !ok {
			missing[id] = true
		}
	}
	collect := func(keyPrefix string) {
		for k, ent := range e.owner {
			if ent == nil || ent.at.IsZero() || !strings.HasPrefix(k, keyPrefix) {
				continue
			}
			for _, cr := range ent.rows {
				if !missing[cr.CollectionID] {
					continue
				}
				if prevAt := atByID[cr.CollectionID]; prevAt.IsZero() || ent.at.After(prevAt) {
					byID[cr.CollectionID] = cr
					atByID[cr.CollectionID] = ent.at
				}
			}
		}
		for id := range byID {
			delete(missing, id)
		}
	}
	if len(missing) > 0 {
		collect(prefix + day + viewerScope)
	}
	if len(missing) > 0 {
		collect(prefix + prevDay + viewerScope)
	}
	if len(byID) == 0 {
		return nil, time.Time{}
	}
	out := make([]core.CollectionRow, 0, len(placed))
	var latest time.Time
	for _, id := range placed {
		if cr, ok := byID[id]; ok {
			out = append(out, cr)
			if crAt := atByID[id]; crAt.After(latest) {
				latest = crAt
			}
		}
	}
	return out, latest
}

func (e *Engine) cachedOwnerCollection(user *core.User, hc core.HubContext, pl *pagePlan, collID string) (core.CollectionRow, bool) {
	if user == nil || collID == "" || e.opts.Collections == nil {
		return core.CollectionRow{}, false
	}
	prefix, viewerScope := e.ownerViewerScope(user, pl)
	requests, _ := e.ownerRowScopes(pl, user)
	day := hc.Now.Format("2006-01-02")
	prevDay := hc.Now.AddDate(0, 0, -1).Format("2006-01-02")
	e.mu.Lock()
	rows, _ := e.standInOwnerRowsLocked(prefix, day, prevDay, viewerScope, []string{collID}, requests)
	e.mu.Unlock()
	if len(rows) > 0 {
		return rows[0], true
	}
	return core.CollectionRow{}, false
}

// ownerRows returns the collection and plugin list rows the page places,
// for the viewer, from a cache. The fetched rows do not depend on the hour,
// daypart or weekend (row schedules apply per request), so the
// cache is keyed by viewer, page, the placed set and local day only: a new
// hour or daypart reuses the stored rows. A new day serves the previous
// day's rows while it refreshes in the background, and a page that has
// never been fetched waits at most OwnerRowsWait (SourceTimeout for
// previews) for its first fetch.
func (e *Engine) ownerRows(ctx context.Context, user *core.User, hc core.HubContext, section core.MediaType, pl *pagePlan, wait bool, model *userModel) ([]*candRow, int64) {
	ctx = core.WithCatalogViewer(ctx, user)
	placed := pl.placedCollections(user.ID, nil)
	for _, r := range pl.derived {
		if r.Source == core.RowSourceSeasonal && (!pl.onlyFixed() || r.Status == "always") {
			r.seasonalCollection = r.seasonalCollectionAt(user.ID, hc)
			if id := r.seasonalCollection; id != "" && !slices.Contains(placed, id) {
				pl.seasonalOnly = id
				placed = append(placed, id)
			}
		}
	}
	if e.opts.Collections == nil || len(placed) == 0 {
		return nil, 0
	}
	prefix, scope := e.ownerScopeKey(user, pl)
	_, viewerScope := e.ownerViewerScope(user, pl)
	requests, scopeKey := e.ownerRowScopes(pl, user)
	scope += scopeKey
	day := hc.Now.Format("2006-01-02")
	prevDay := hc.Now.AddDate(0, 0, -1).Format("2006-01-02")
	leadRead, _ := ctx.Value(homeLeadReadKey{}).(bool)
	cachedOnly := false
	e.mu.Lock()
	if pl.seasonalOnly != "" {
		seasonalScope := scope + "|seasonal:" + pl.seasonalOnly
		ent := e.owner[prefix+day+seasonalScope]
		switch {
		case !leadRead:
			scope = seasonalScope
		case ent != nil && !ent.at.IsZero():
			scope, cachedOnly = seasonalScope, true
		default:
			// A library's dedupe pass can reuse a Home result, but cannot
			// start fetching a holiday collection on Home's behalf.
			placed = placed[:len(placed)-1]
			if len(placed) == 0 {
				e.mu.Unlock()
				return nil, 0
			}
		}
	}
	key := prefix + day + scope
	ent := e.owner[key]
	now := e.now()
	if ent == nil {
		ent = &ownerEntry{}
		e.owner[key] = ent
	}
	fresh := !ent.at.IsZero() && now.Before(ent.nextRetry)
	goodPrefix := prefix + viewerScope
	if !e.closed && !cachedOnly && !fresh && !ent.loading {
		ent.loading = true
		ent.done = make(chan struct{})
		u, loading := *user, ent
		e.wg.Go(func() { e.fetchOwnerRows(key, goodPrefix, &u, hc, loading, placed, requests) })
	}
	done, have := ent.done, !ent.at.IsZero()
	if !have {
		// The previous day's rows stand in while today's first fetch runs.
		if prev := e.owner[prefix+prevDay+scope]; prev != nil && !prev.at.IsZero() {
			have = true
		}
	}
	hasStandIn := false
	if !have {
		standIn, _ := e.standInOwnerRowsLocked(prefix, day, prevDay, viewerScope, placed, requests)
		hasStandIn = len(standIn) > 0
	}
	e.mu.Unlock()
	if !have && done != nil {
		delay := e.opts.OwnerRowsWait
		if wait {
			delay = e.opts.SourceTimeout
		}
		if _, preview := previewKey(ctx); preview {
			delay = min(delay, 100*time.Millisecond)
		} else if hasStandIn && !wait {
			delay = min(delay, 50*time.Millisecond)
		}
		t := time.NewTimer(delay)
		select {
		case <-done:
		case <-t.C:
		case <-ctx.Done():
		}
		t.Stop()
	}
	e.mu.Lock()
	rows, _ := e.standInOwnerRowsLocked(prefix, day, prevDay, viewerScope, placed, requests)
	version := int64(e.ownerVer)
	e.mu.Unlock()
	var taste *Taste
	if model != nil {
		taste = model.taste
	}
	out := make([]*candRow, 0, len(rows))
	for _, cr := range rows {
		if c := e.ownerCandidate(cr, section, taste); c != nil {
			out = append(out, c)
		}
	}
	return out, version
}

func (g ownerGoodEntry) served() (core.CollectionRow, time.Time, bool) {
	if g.gone {
		return core.CollectionRow{}, time.Time{}, false
	}
	if !g.at.IsZero() {
		return g.row, g.at, true
	}
	if g.partial != nil {
		return *g.partial, g.lastAttempt, true
	}
	return core.CollectionRow{}, time.Time{}, false
}

type fetchedOwnerRow struct {
	id    string
	scope string
	row   *core.CollectionRow
	err   error
}

func (e *Engine) readOwnerRow(user *core.User, hc core.HubContext, id string, scopes core.CollectionRowScopes) (res fetchedOwnerRow) {
	res.id, res.scope = id, scopes.CacheKey
	defer func() {
		if v := recover(); v != nil {
			res.err = fmt.Errorf("owner row panicked: %v", v)
		}
	}()
	ctx, cancel := context.WithTimeout(core.WithCatalogViewer(e.ctx, user), e.opts.SourceTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		res.err = err
		return res
	}
	if scopes.Select != nil {
		ctx = core.WithCollectionRowScopes(ctx, scopes)
	}
	res.row, res.err = e.layoutCollectionRow(ctx, user, hc, id)
	if res.row == nil && res.err == nil {
		res.err = ctx.Err()
	}
	return res
}

func (e *Engine) fetchOwnerRows(key, goodPrefix string, user *core.User, hc core.HubContext, ent *ownerEntry, placed []string, requests ...map[string]core.CollectionRowScopes) {
	e.mu.Lock()
	e.ownerVer++
	attempt := e.ownerVer
	day := hc.Now.Format("2006-01-02")
	now := e.now()
	jobs := make(chan string, len(placed))
	var scopes map[string]core.CollectionRowScopes
	if len(requests) > 0 {
		scopes = requests[0]
	}
	for _, id := range placed {
		src := e.ownerGood[ownerRowSourceKey(goodPrefix+id, scopes[id].CacheKey)]
		if !now.Before(src.nextRetry) || src.day != day {
			jobs <- id
		}
	}
	close(jobs)
	e.mu.Unlock()

	// Give each source its own deadline, and publish completed reads even
	// while another worker is still waiting on a slow source.
	pending := len(jobs)
	results := make(chan fetchedOwnerRow, pending)
	var workers sync.WaitGroup
	for range min(4, pending) {
		workers.Go(func() {
			for id := range jobs {
				results <- e.readOwnerRow(user, hc, id, scopes[id])
			}
		})
	}
	for range pending {
		res := <-results
		if res.err != nil && !errors.Is(res.err, core.ErrNotFound) {
			e.log.Debug("personalize: placed collection unavailable", "id", res.id, "err", res.err)
		}
		e.mu.Lock()
		e.publishOwnerRowLocked(key, goodPrefix, day, attempt, ent, res)
		e.mu.Unlock()
	}
	workers.Wait()

	e.mu.Lock()
	defer e.mu.Unlock()
	ent.loading = false
	close(ent.done)
	if e.owner[key] != ent {
		return
	}
	ent.rows, ent.at, ent.partial = nil, e.now(), false
	ent.nextRetry = ent.at.Add(ownerRowsTTL)
	for _, id := range placed {
		src := e.ownerGood[ownerRowSourceKey(goodPrefix+id, scopes[id].CacheKey)]
		if row, _, ok := src.served(); ok {
			ent.rows = append(ent.rows, row)
		}
		ent.partial = ent.partial || src.outcome == core.RowRefreshPartial || src.outcome == core.RowRefreshError
		if src.day != day {
			if retry := ent.at.Add(ownerRowsRetryTTL); retry.Before(ent.nextRetry) {
				ent.nextRetry = retry
			}
		} else if src.nextRetry.Before(ent.nextRetry) {
			ent.nextRetry = src.nextRetry
		}
	}
	e.trimOwnerRowsLocked(key, goodPrefix, placed, scopes)
}

func (e *Engine) publishOwnerRowLocked(key, goodPrefix, day string, attempt uint64, ent *ownerEntry, res fetchedOwnerRow) {
	if e.owner[key] != ent {
		return
	}
	baseKey := goodPrefix + res.id
	gk := ownerRowSourceKey(baseKey, res.scope)
	src := e.ownerGood[gk]
	base := e.ownerGood[baseKey]
	if src.attempt > attempt || base.gone && base.attempt > attempt {
		return
	}
	now := e.now()
	src.attempt, src.lastAttempt, src.day = attempt, now, day
	src.nextRetry = now.Add(ownerRowsRetryTTL)
	src.partial = nil
	switch {
	case errors.Is(res.err, core.ErrNotFound):
		src.row, src.at, src.gone = core.CollectionRow{}, time.Time{}, true
		src.outcome = core.RowRefreshEmpty
		src.nextRetry = now.Add(ownerRowsTTL)
		if base.attempt <= attempt {
			e.ownerGood[baseKey] = src
		}
		for key, other := range e.ownerGood {
			if strings.HasPrefix(key, baseKey+"\x00") && other.attempt <= attempt {
				delete(e.ownerGood, key)
			}
		}
	case res.err != nil:
		src.outcome = core.RowRefreshError
	case res.row == nil || len(res.row.Hub.Items) == 0 && (res.row.Scoped == nil || len(res.row.Scoped.Titles) == 0):
		src.outcome = core.RowRefreshEmpty
		if strings.HasPrefix(res.id, "plugin:") {
			src.outcome = core.RowRefreshPartial
		}
	default:
		row := *res.row
		row.CollectionID = res.id
		src.gone = false
		switch row.Refresh {
		case core.RowRefreshPartial:
			src.partial = &row
			src.outcome = core.RowRefreshPartial
		case core.RowRefreshError, core.RowRefreshEmpty:
			src.outcome = row.Refresh
		default:
			src.row, src.at = row, now
			src.outcome = core.RowRefreshComplete
			src.nextRetry = now.Add(ownerRowsTTL)
		}
	}
	if !src.gone && src.outcome == core.RowRefreshComplete && base.gone && base.attempt <= attempt {
		delete(e.ownerGood, baseKey)
	}
	e.ownerGood[gk] = src
	e.ownerVer++
}

func ownerRowSourceKey(base, scope string) string {
	if scope == "" {
		return base
	}
	return base + "\x00" + scope
}

func (e *Engine) trimOwnerRowsLocked(key, goodPrefix string, placed []string, scopes map[string]core.CollectionRowScopes) {
	if len(e.owner) > 5000 {
		for k, v := range e.owner {
			if k != key && !v.loading {
				delete(e.owner, k)
			}
		}
	}
	if len(e.ownerGood) > 5000 {
		kept := make(map[string]ownerGoodEntry, len(placed))
		for _, id := range placed {
			gk := ownerRowSourceKey(goodPrefix+id, scopes[id].CacheKey)
			if src, ok := e.ownerGood[gk]; ok {
				kept[gk] = src
			}
		}
		e.ownerGood = kept
	}
}

const collectionMinItems = 3

func (e *Engine) ownerCandidate(cr core.CollectionRow, section core.MediaType, taste *Taste) *candRow {
	hasScopedItems := cr.Scoped != nil && len(cr.Scoped.Titles) > 0
	if len(cr.Hub.Items) == 0 && !hasScopedItems {
		return nil
	}
	hub := cr.Hub
	if section != "" {
		if hub.Type == "" {
			hub.Key = core.SectionCollectionKey(hub.Key, section)
		}
		hub.Items = make([]core.Title, 0, len(cr.Hub.Items))
		for _, item := range cr.Hub.Items {
			if item.Type == section {
				hub.Items = append(hub.Items, item)
			}
		}
		if len(hub.Items) == 0 && !hasScopedItems {
			return nil
		}
	}
	kind := KindCollectionPrefix + cr.CollectionID
	if strings.HasPrefix(cr.CollectionID, "plugin:") {
		kind = cr.CollectionID
		if hub.ID == "" {
			hub.ID = cr.CollectionID
		}
	} else if hub.ID == "" {
		hub.ID = "collection." + cr.CollectionID
	}
	items := make([]candItem, 0, len(hub.Items))
	for i, t := range hub.Items {
		fit, why := taste.Fit(&t)
		if why == "" {
			why = "In " + hub.Title
		}
		items = append(items, candItem{t: t, base: rankScore(i, len(hub.Items)), fit: fit, qual: quality(&t), reason: why})
	}
	desc := hub.Title
	c := &candRow{kind: kind, id: hub.ID, title: hub.Title,
		reason: "Owner collection “" + desc + "”, targeted at this viewer.", context: "collection",
		source: core.RowSourceOwner, items: items, minItems: collectionMinItems, keepOrder: true, scale: 1, hub: &hub, scoped: cr.Scoped}
	return c
}
