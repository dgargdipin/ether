package newznab

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Manager holds all configured indexers and spreads searches across
// them within their budgets. It implements core.Indexer so the
// resolver can treat the fleet as one indexer; FetchNZB routes by
// the release's Indexer name.
type Manager struct {
	events eventBus
	db     *sql.DB
	opts   Options
	log    *slog.Logger
	par    int
	hosts  *HostLimiter

	mu             sync.RWMutex
	clients        []*Client
	retiringUsage  sync.WaitGroup
	usageClosing   bool
	searchTimingMu sync.RWMutex
	searchTimings  []SearchTiming
	timingHistory  map[string]*indexerTimingHistory
	shareLogMu     sync.Mutex
	shareLogDay    map[string]string

	bgMu          sync.Mutex
	bgClosed      bool
	bgNextID      int
	bgCancels     map[int]context.CancelFunc
	detachedCount int
	bgWG          sync.WaitGroup
	flights       searchFlights
	pluginRefs    sync.Map // standalone managers without a database
}

// Close cancels any detached background cache-fill searches started by
// SearchWithOptions and waits for them to finish.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.bgMu.Lock()
	m.bgClosed = true
	cancels := make([]context.CancelFunc, 0, len(m.bgCancels))
	for _, cancel := range m.bgCancels {
		cancels = append(cancels, cancel)
	}
	m.bgMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	m.bgWG.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	var usage sync.WaitGroup
	m.mu.Lock()
	m.usageClosing = true
	clients := slices.Clone(m.clients)
	m.mu.Unlock()
	for _, client := range clients {
		usage.Go(func() { client.closeUsage(ctx) })
	}
	usage.Wait()
	m.retiringUsage.Wait()
	cancel()
	// The cache writer closes the rejected keepers of every client of this
	// manager, removed ones included, after draining what feeds them.
	if m.opts.cacheWriter != nil {
		m.opts.cacheWriter.close()
	} else {
		m.opts.keepers.closeWithin(5 * time.Second)
	}
}

// SearchTiming records the most recent aggregate search's per-indexer cost.
type SearchTiming struct {
	Indexer  string
	Duration time.Duration
	Err      string
}

// SearchTimings returns a copy of the most recent per-indexer search timings.
func (m *Manager) SearchTimings() []SearchTiming {
	m.searchTimingMu.RLock()
	defer m.searchTimingMu.RUnlock()
	return append([]SearchTiming(nil), m.searchTimings...)
}

func (m *Manager) shouldLogSpeculativeShare(key, day string) bool {
	m.shareLogMu.Lock()
	defer m.shareLogMu.Unlock()
	if m.shareLogDay == nil {
		m.shareLogDay = map[string]string{}
	}
	if m.shareLogDay[key] == day {
		return false
	}
	m.shareLogDay[key] = day
	return true
}

func (m *Manager) clearSpeculativeShareLog(key string) {
	m.shareLogMu.Lock()
	delete(m.shareLogDay, key)
	m.shareLogMu.Unlock()
}

var (
	_ core.Indexer                 = (*Manager)(nil)
	_ core.StreamingIndexer        = (*Manager)(nil)
	_ core.ControlledSearchIndexer = (*Manager)(nil)
	_ core.IndexerDirectory        = (*Manager)(nil)
)

// NewManager builds a Manager from indexer configs.
func NewManager(db *sql.DB, cfgs []config.Indexer, opts Options) *Manager {
	if opts.HostLimiter == nil {
		opts.HostLimiter = NewHostLimiter(opts.MaxPerHost)
	}
	opts.keepers = &rejectedKeepers{}
	if db != nil {
		opts.cacheWriter = &searchCacheWriter{db: db, keepers: opts.keepers}
	}
	m := &Manager{db: db, opts: opts, par: opts.MaxParallel, hosts: opts.HostLimiter}
	m.log = opts.Logger
	if m.log == nil {
		m.log = slog.Default()
	}
	if db != nil {
		now := time.Now
		if opts.Now != nil {
			now = opts.Now
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := reapBudgetLeases(ctx, db, now()); err != nil {
			m.log.Warn("could not clear expired indexer budget leases", "outcome", logredact.ErrorKind(err))
		}
	}
	m.Reload(cfgs)
	return m
}

func (m *Manager) prowlarrURL() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.opts.ProwlarrURL
}

// Reload replaces the indexer set (call on config change). Existing
// clients with an unchanged ID keep their in-memory caches.
func (m *Manager) Reload(cfgs []config.Indexer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reloadLocked(cfgs)
}

func (m *Manager) reloadLocked(cfgs []config.Indexer) {
	if m.usageClosing {
		return
	}
	old := map[string]*Client{}
	for _, cl := range m.clients {
		old[cl.indexerID()] = cl
	}
	opts := m.opts
	opts.HostLimiter = m.hosts
	opts.onEvent = m.emitEvent
	next := make([]*Client, 0, len(cfgs))
	for _, cfg := range cfgs {
		id := cfg.ID
		if id == "" {
			id = cfg.Name
		}
		if cl, ok := old[id]; ok {
			delete(old, id)
			cl.setProwlarrURL(m.opts.ProwlarrURL)
			cl.UpdateConfig(cfg)
			cl.SetClientIdentity(m.opts.ClientIdentity)
			cl.setOnEvent(m.emitEvent)
			next = append(next, cl)
			continue
		}
		next = append(next, New(cfg, m.db, opts))
	}
	sort.SliceStable(next, func(i, j int) bool {
		return next[i].Config().Priority < next[j].Config().Priority
	})
	m.clients = next
	for _, client := range old {
		m.retiringUsage.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			client.closeUsage(ctx)
		})
	}
	keep := make(map[string]struct{}, len(next))
	keepPace := make(map[string]struct{}, len(next))
	for _, cl := range next {
		keep[cl.indexerID()] = struct{}{}
		if pk := cl.paceKey(cl.Config().URL); pk != "" {
			keepPace[pk] = struct{}{}
		}
	}
	m.searchTimingMu.Lock()
	for id := range m.timingHistory {
		if _, ok := keep[id]; !ok {
			delete(m.timingHistory, id)
		}
	}
	m.searchTimingMu.Unlock()
	if m.hosts != nil {
		m.hosts.prunePacers(keepPace)
	}
}

// ApplyConfig reloads indexers and the search-cache TTL from a full
// config snapshot; subscribe it to config.Store changes.
func (m *Manager) ApplyConfig(cfg config.Config) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.opts.ClientIdentity = cfg.ClientIdentity
	m.opts.ProwlarrURL = cfg.Prowlarr.URL
	if d := cfg.Resolver.SearchCacheTTL.D(); d > 0 {
		m.opts.SearchCacheTTL = d
		for _, cl := range m.clients {
			cl.SetCacheTTL(d)
		}
	}
	m.reloadLocked(cfg.EffectiveIndexers())
}

// Clients returns the enabled and disabled clients in priority order.
func (m *Manager) Clients() []*Client {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]*Client(nil), m.clients...)
}

// Indexers returns the clients as core.Indexer values.
func (m *Manager) Indexers() []core.Indexer {
	cs := m.Clients()
	out := make([]core.Indexer, len(cs))
	for i, c := range cs {
		out[i] = c
	}
	return out
}

// Name implements core.Indexer.
func (m *Manager) Name() string { return "indexers" }

// MissingSources reports core.ErrNoSources when no indexer is enabled:
// a search would return nothing whatever the title.
func (m *Manager) MissingSources() error {
	for _, cl := range m.Clients() {
		if cfg := cl.Config(); cfg.Enabled && !cfg.OwnLibrary {
			return nil
		}
	}
	return core.ErrNoSources
}

// HasTorrentIndexer reports whether an enabled indexer returns torrents
// (Torznab, a Stremio addon or a torrent built-in site).
func (m *Manager) HasTorrentIndexer() bool {
	for _, cl := range m.Clients() {
		if cfg := cl.Config(); cfg.Enabled && cfg.IsTorrent() && !cfg.OwnLibrary {
			return true
		}
	}
	return false
}

// Remaining returns budget state for every indexer.
func (m *Manager) Remaining(ctx context.Context) ([]Remaining, error) {
	var out []Remaining
	for _, cl := range m.Clients() {
		r, err := cl.Remaining(ctx)
		if err != nil {
			return out, err
		}
		m.searchTimingMu.RLock()
		if health := m.timingHistory[cl.indexerID()]; health != nil {
			r.LastError = health.lastError
		}
		m.searchTimingMu.RUnlock()
		out = append(out, r)
	}
	return out, nil
}

// Search implements core.Indexer: it queries enabled indexers in parallel
// (up to MaxParallel), letting each client check its cache before budgets, merges by priority order
// and de-duplicates by normalised name + size.
func (m *Manager) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return m.SearchWith(ctx, req, nil)
}

// SearchRescue runs a second-pass rescue fan-out across all enabled indexers
// when the primary Search results had no playable candidate.
func (m *Manager) SearchRescue(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return m.SearchRescueWith(ctx, req, nil)
}

// SearchRescueWith is SearchRescue with per-indexer early arrival callbacks.
// A rescue is Play's (or the owner's) second pass and is tagged rescue.
// Speculative work never fans out into one: under the rescue label it would
// escape the speculative share, so it sends nothing.
func (m *Manager) SearchRescueWith(ctx context.Context, req core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	if !rescueAllowed(ctx, lane.SiteRescueManager) {
		return nil, nil
	}
	ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposeRescue)
	clients := m.Clients()
	type slot struct {
		results []core.Release
		err     error
	}
	slots := make([]slot, len(clients))
	parallel := m.par
	if parallel <= 0 {
		parallel = max(1, len(clients))
	}
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, cl := range clients {
		cfg := cl.Config()
		if !cfg.Enabled || skipIndexerForRequest(ctx, req, cfg, cl.indexerID()) {
			continue
		}
		wg.Add(1)
		go func(i int, cl *Client) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				slots[i].err = ctx.Err()
				return
			}
			started := time.Now()
			res, err := cl.SearchRescue(ctx, req)
			if !cl.Config().Enabled {
				return
			}
			if errors.Is(err, core.ErrSourceAuth) {
				m.recordIndexerTiming(cl.indexerID(), time.Since(started), err)
			}
			slots[i].results, slots[i].err = res, err
			if arrived != nil && err == nil && len(res) > 0 {
				arrived(res)
			}
		}(i, cl)
	}
	wg.Wait()
	seen := map[string]int{}
	var merged []core.Release
	var failures fleetSearchFailures
	for i, s := range slots {
		if !clients[i].Config().Enabled {
			continue
		}
		if s.err != nil {
			noteSearchMiss(ctx, s.err)
			if errors.Is(s.err, core.ErrSourceAuth) {
				failures.add(s.err, clients[i].Name())
			}
		}
		for _, r := range s.results {
			key := mergeDedupeKey(r)
			if idx, ok := seen[key]; ok {
				foldDuplicate(&merged[idx], r)
				continue
			}
			seen[key] = len(merged)
			merged = append(merged, r)
		}
	}
	if len(merged) == 0 {
		return nil, failures.err()
	}
	return merged, nil
}

type searchOutcome struct {
	results []core.Release
	err     error
	skipped bool
	name    string
}

// fleetSearchFailures classifies empty results from a completed fan-out.
type fleetSearchFailures struct {
	eligible, budgetErrors int
	firstNonBudgetErr      error
	sourceAuth             *core.SourceAuthError
	budgetCauses           []error
}

func (f *fleetSearchFailures) add(err error, name string) {
	// Category capability skips are ineligible for the fleet's budget and
	// error totals. The raw outcome still feeds coverage tracking.
	if errors.Is(err, ErrCategoryUnsupported) {
		return
	}
	f.eligible++
	if errors.Is(err, core.ErrBudgetExhausted) {
		f.budgetErrors++
		f.budgetCauses = append(f.budgetCauses, namedBudgetError(err, name))
	} else if errors.Is(err, core.ErrSourceAuth) {
		if f.sourceAuth == nil {
			f.sourceAuth = &core.SourceAuthError{Indexer: name}
		}
	} else if err != nil && f.firstNonBudgetErr == nil {
		f.firstNonBudgetErr = err
	}
}

func (f fleetSearchFailures) err() error {
	switch {
	case f.eligible > 0 && f.budgetErrors == f.eligible:
		var earliest *core.SourceCooldownError
		for _, cause := range f.budgetCauses {
			var cooldown *core.SourceCooldownError
			if !errors.As(cause, &cooldown) {
				earliest = nil
				break
			}
			if earliest == nil || cooldown.Until.Before(earliest.Until) {
				earliest = cooldown
			}
		}
		budget := core.PublicIndexerBudget(errors.Join(f.budgetCauses...))
		if earliest != nil {
			return &core.PlaybackCooldownError{SourceCooldownError: &core.SourceCooldownError{Account: earliest.Account, Until: earliest.Until, Cause: budget}}
		}
		return budget
	case f.sourceAuth != nil:
		return f.sourceAuth
	case f.firstNonBudgetErr != nil:
		return f.firstNonBudgetErr
	case f.budgetErrors > 0:
		return fmt.Errorf("indexer coverage incomplete: %w", core.ErrSourceUnavailable)
	default:
		return nil
	}
}

func classifySearchOutcomes(ctx context.Context, outcomes []searchOutcome) ([]core.Release, error) {
	var failures fleetSearchFailures
	seen := map[string]int{}
	var merged []core.Release
	for _, s := range outcomes {
		if s.skipped {
			continue
		}
		failures.add(s.err, s.name)
		if s.err != nil {
			noteSearchMiss(ctx, s.err)
		}
		for _, r := range s.results {
			key := mergeDedupeKey(r)
			if idx, ok := seen[key]; ok {
				foldDuplicate(&merged[idx], r)
				continue
			}
			seen[key] = len(merged)
			merged = append(merged, r)
		}
	}
	if len(merged) == 0 {
		return nil, failures.err()
	}
	return merged, nil
}

func skipIndexerForRequest(ctx context.Context, req core.SearchRequest, cfg config.Indexer, id string) bool {
	return indexerRequestSkipReason(ctx, req, cfg, id) != ""
}

func indexerRequestSkipReason(ctx context.Context, req core.SearchRequest, cfg config.Indexer, id string) string {
	switch {
	case cfg.OwnLibrary && (req.Category == "" || req.SourceLibrary != cfg.Plugin):
		return core.IndexerSkipReasonFiltered
	case core.IndexerSkipped(ctx, id):
		return core.IndexerSkipReasonFiltered
	case core.TorrentOnlySearch(ctx) && !cfg.IsTorrent():
		return core.IndexerSkipReasonTorrentOnly
	case req.UsenetOnly && cfg.IsTorrent() && !cfg.IsAddon() && !cfg.IsStremio():
		return core.IndexerSkipReasonUsenetOnly
	default:
		return ""
	}
}

// SearchWith is Search, also handing each indexer's results to arrived as
// soon as that indexer answers (concurrently, from its own goroutine), so
// callers can start follow-up work, such as debrid cache checks, before
// the slowest indexer is done.
func (m *Manager) SearchWith(ctx context.Context, req core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	clients := m.Clients()
	m.logSearchAdmission(ctx)
	type slot struct {
		results  []core.Release
		err      error
		skipped  bool
		duration time.Duration
	}
	slots := make([]slot, len(clients))
	parallel := m.par
	if parallel <= 0 {
		parallel = max(1, len(clients))
	}
	sem := make(chan struct{}, parallel)
	searchStart := time.Now()
	var wg sync.WaitGroup
	for i, cl := range clients {
		cfg := cl.Config()
		if !cfg.Enabled {
			slots[i].skipped = true
			continue
		}
		id := cl.indexerID()
		name := cl.Name()
		if reason := indexerRequestSkipReason(ctx, req, cfg, id); reason != "" {
			slots[i].skipped = true
			core.ObserveIndexerStatus(ctx, core.IndexerSearchStatus{
				IndexerID: id,
				Indexer:   name,
				Status:    core.IndexerStatusSkipped,
				Reason:    reason,
				MS:        0,
			})
			continue
		}
		wg.Add(1)
		go func(i int, cl *Client, id, name string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				dur := time.Since(searchStart)
				slots[i].duration = dur
				slots[i].err = ctx.Err()
				core.ObserveIndexerStatus(ctx, buildIndexerStatus(ctx, id, name, cfg.Name, nil, slots[i].err, dur))
				m.recordIndexerTiming(id, dur, slots[i].err)
				return
			}
			started := time.Now()
			var res []core.Release
			var err error
			ctx, partial := core.WithSourcePartial(ctx)
			var slotArrived func([]core.Release)
			flush := func() {}
			if arrived != nil {
				slotArrived = func(batch []core.Release) {
					if cl.Config().Enabled {
						arrived(batch)
					}
				}
			}
			if arrived != nil && cfg.IsAddon() && core.HasIndexerStatusObserver(ctx) {
				// An add-on answers in one piece. Its rows follow its status,
				// so a caller that stops on the first rows already knows
				// whether the source called its answer partial.
				var held [][]core.Release
				var heldMu sync.Mutex
				publish := slotArrived
				slotArrived = func(batch []core.Release) {
					heldMu.Lock()
					held = append(held, batch)
					heldMu.Unlock()
				}
				flush = func() {
					heldMu.Lock()
					defer heldMu.Unlock()
					for _, batch := range held {
						publish(batch)
					}
				}
			}
			fallbacks, _ := ctx.Value(searchFallbackKey{}).(searchFallbacks)
			if fallbacks.appliesTo(cl) {
				// A request with a private fallback cutoff must not lead or
				// join a full source search. Exact wire queries still coalesce.
				res, err = cl.SearchWith(ctx, req, slotArrived)
				if errors.Is(err, context.Canceled) && ctx.Err() == nil && fallbacks.stop.Err() != nil {
					core.SearchGatherFrom(ctx).MarkIncomplete()
				}
			} else {
				res, err = m.searchClientCoalescedWith(ctx, cl, req, slotArrived)
			}
			if !cl.Config().Enabled {
				slots[i].skipped = true
				core.ObserveIndexerStatus(ctx, core.IndexerSearchStatus{
					IndexerID: id,
					Indexer:   name,
					Status:    core.IndexerStatusSkipped,
					Reason:    core.IndexerSkipReasonDisabled,
				})
				return
			}
			if fallbacks.stop != nil && err == nil {
				fallbacks.answered(res)
			}
			dur := time.Since(started)
			slots[i].duration = dur
			slots[i].results, slots[i].err = res, err
			st := buildIndexerStatus(ctx, id, name, cfg.Name, res, err, dur)
			st.SourcePartial = err == nil && partial.Load()
			core.ObserveIndexerStatus(ctx, st)
			flush()
			m.recordIndexerTiming(id, dur, err)
		}(i, cl, id, name)
	}
	wg.Wait()
	timings := make([]SearchTiming, 0, len(clients))
	for i, s := range slots {
		if !s.skipped && clients[i].Config().Enabled {
			label := clients[i].Name()
			e := ""
			if s.err != nil {
				e = s.err.Error()
			}
			timings = append(timings, SearchTiming{Indexer: label, Duration: s.duration, Err: e})
		}
	}
	m.searchTimingMu.Lock()
	m.searchTimings = timings
	m.searchTimingMu.Unlock()
	outcomes := make([]searchOutcome, len(slots))
	purpose := usagePurpose(ctx)
	day := time.Now().UTC().Format("2006-01-02")
	for i, s := range slots {
		shareKey := clients[i].Name() + "|" + purpose
		outcomes[i] = searchOutcome{results: s.results, err: s.err, skipped: s.skipped || !clients[i].Config().Enabled, name: clients[i].Name()}
		if s.err != nil {
			if !errors.Is(s.err, errSpeculativeShare) || m.shouldLogSpeculativeShare(shareKey, day) {
				m.logSearchFailure(ctx, clients[i], req, s.err)
			}
		} else if !s.skipped {
			m.clearSpeculativeShareLog(shareKey)
		}
	}
	out, err := classifySearchOutcomes(ctx, outcomes)
	if m.log != nil {
		if debuggate.Enabled(ctx, m.log) {
			m.log.Debug("newznab manager search", append([]any{"indexers", len(clients), "results", len(out), "duration_ms", time.Since(searchStart).Milliseconds(), "outcome", logredact.ErrorKind(err)}, safeRequestLogAttrs(req)...)...)
		}
	}
	return out, err
}

// foldDuplicate adds r, a duplicate of winner, to winner's Fallbacks. When
// both carry the same info hash they are one torrent, so r's cached markers
// join winner's; a name-and-size match proves no such thing.
func foldDuplicate(winner *core.Release, r core.Release) {
	if winner.InfoHash != "" && winner.InfoHash == r.InfoHash {
		for _, kind := range r.DebridCached {
			if !slices.Contains(winner.DebridCached, kind) {
				// Clipped, so append copies: the slice may be shared with a cached result.
				winner.DebridCached = append(slices.Clip(winner.DebridCached), kind)
			}
		}
	}
	dup := r
	dup.Fallbacks = nil
	winner.Fallbacks = append(winner.Fallbacks, dup)
}

func mergeDedupeKey(r core.Release) string {
	if r.Origin != nil {
		return "\x00origin:" + r.ID
	}
	key := strings.ToLower(strings.TrimSpace(r.Name)) + "|" + fmt.Sprint(r.Size)
	if r.Size == 0 {
		key = strings.ToLower(strings.TrimSpace(r.Name))
	}
	if r.Protocol != core.ProtocolUsenet {
		// A torrent and a Usenet post of the same name are distinct
		// sources; torrents dedupe by info hash when known.
		key = r.Protocol + "|" + key
		if r.InfoHash != "" {
			key = r.Protocol + "|" + r.InfoHash
		}
	}
	return key
}

// RefreshAddonStream bypasses the search cache and reselects only the
// original stream from its originating add-on.
func (m *Manager) RefreshAddonStream(ctx context.Context, ref core.AddonStreamRef) (core.Release, error) {
	cl, err := m.releaseClient(core.Release{IndexerID: ref.IndexerID})
	if err != nil {
		return core.Release{}, err
	}
	if cfg := cl.Config(); !cfg.IsStremio() && !cfg.IsAddon() {
		return core.Release{}, core.ErrSourceUnavailable
	}
	req := ref.Search
	req.Fresh = true
	results, err := cl.Search(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback), req)
	if err != nil {
		return core.Release{}, err
	}
	var match core.Release
	matches := 0
	for _, rel := range results {
		if rel.StreamURL == "" || rel.AddonStream == nil {
			continue
		}
		if rel.AddonStream.GUIDHash == ref.GUIDHash {
			return rel, nil
		}
		if ref.Identity != "" && rel.AddonStream.Identity == ref.Identity {
			match = rel
			matches++
		}
	}
	if matches == 1 {
		return match, nil
	}
	return core.Release{}, fmt.Errorf("the add-on did not provide a matching stream: %w", core.ErrSourceUnavailable)
}

// FetchNZB implements core.Indexer by routing to the originating client.
// Events are emitted by the client at the point of cache hit, budget refusal
// or HTTP download.
// DeadHereKey is Client.DeadHereKey for the release's indexer, with the
// release named as Play's fetch names it; "" for a library release, which
// names its record itself.
func (m *Manager) DeadHereKey(ctx context.Context, r core.Release) (vault.Key, error) {
	cl, r, ok := m.indexerUsenetRelease(r)
	if !ok {
		return "", nil
	}
	return cl.DeadHereKey(ctx, r)
}

// indexerUsenetRelease reports whether Play fetches r from one of the
// configured Newznab indexers, and returns that indexer and r as it names
// its own results. Only such a release can name a stored copy through an
// indexer's identities. Play's own classification decides the rest: a
// library record, a plugin's lazy or file stream, a reserved local or
// imported file and a plugin's NZB are not fetched from an indexer, nor is
// anything that is not Usenet. The GUID is otherwise the indexer's own, so
// one such as "plugin:123" is admitted. A release without an indexer id is
// bound by its indexer's name, as Play binds it.
func (m *Manager) indexerUsenetRelease(r core.Release) (*Client, core.Release, bool) {
	if r.Protocol != core.ProtocolUsenet || vault.KeyOf(r) != "" ||
		core.IsPluginStreamGUID(r.GUID) || core.IsReservedLocalGUID(r.GUID) || isPluginSearchNZB(r) {
		return nil, r, false
	}
	cl, bound, err := m.boundClient(r)
	if err != nil || cl.Config().IsAddon() {
		return nil, r, false
	}
	return cl, bound, true
}

// boundClient is the client a release came from, and the release as that
// client names its own results: one without an IndexerID is bound again.
func (m *Manager) boundClient(r core.Release) (*Client, core.Release, error) {
	cl, err := m.releaseClient(r)
	if err != nil {
		return nil, r, err
	}
	if r.IndexerID == "" {
		if cl.Config().UsesBackend() {
			r = cl.bindReleases([]core.Release{r})[0]
		} else {
			r = cl.feedReleases([]core.Release{r})[0]
		}
	}
	return cl, r, nil
}

func (m *Manager) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	if r.ExecutablePayload || releaseparse.HasExecutableName(r) {
		return nil, core.ErrNotMediaFile
	}
	// A library release is answered from the vault, never an indexer.
	if key := vault.KeyOf(r); key != "" {
		if m.opts.Vault == nil {
			return nil, vault.ErrPayloadMissing
		}
		rec, err := m.opts.Vault.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		if rec.Kind != vault.KindUsenet || len(rec.XML) == 0 {
			return nil, vault.ErrPayloadMissing
		}
		if rec.NZB.HasExecutablePayload() {
			return nil, core.ErrNotMediaFile
		}
		touchVaultForRead(ctx, m.opts.Vault, key)
		return rec.XML, nil
	}
	cl, r, err := m.boundClient(r)
	if err != nil {
		return nil, err
	}
	b, _, err := cl.fetchNZBReporting(ctx, r)
	if errors.Is(err, core.ErrSourceAuth) {
		m.searchTimingMu.Lock()
		m.indexerHealthLocked(cl.indexerID()).lastError = "auth_failed"
		m.searchTimingMu.Unlock()
		return nil, &core.SourceAuthError{Indexer: cl.Name()}
	}
	return b, namedBudgetError(err, cl.Config().Name)
}

// SourceCooldown checks the originating account without fetching the NZB.
func (m *Manager) SourceCooldown(ctx context.Context, r core.Release) error {
	if r.Protocol != core.ProtocolUsenet || vault.KeyOf(r) != "" {
		return nil
	}
	c, err := m.releaseClient(r)
	if err != nil {
		return nil
	}
	err = c.activeCooldown()
	c.reportThrottleImpact(ctx, core.SourceRetryAt(err))
	return err
}

func namedBudgetError(err error, name string) error {
	var existing *core.IndexerBudgetError
	if errors.Is(err, core.ErrBudgetExhausted) && !errors.As(err, &existing) {
		var api *APIError
		var rateLimit *RateLimitError
		waiting := errors.As(err, &rateLimit)
		if errors.As(err, &api) {
			waiting = !quotaDescription(api.Description) && api.Code != 500 && api.Code != 501
		}
		return &core.IndexerBudgetError{Names: []string{name}, Waiting: waiting, Cause: err}
	}
	return err
}
