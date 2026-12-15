// Package cachefill maintains an opt-in, bounded local shelf of complete media
// sources. It fills sequentially at background priority and never writes watch
// history. The manifest and pins may be shared by cluster nodes.
package cachefill

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

const pinReason = "preloaded"
const chunkBytes int64 = 16 << 20

type Cache interface {
	core.SegmentCache
	ReleaseBytes(string) int64
	Pins() map[string][]string
	Describe(string, string, int64)
}
type Catalog interface {
	Browse(context.Context, core.BrowseQuery) (core.Page, error)
	CachedTitle(context.Context, core.RatingKey) (*core.Title, error)
	Children(context.Context, core.RatingKey) ([]core.Title, error)
}
type Engine interface {
	core.Engine
	// DurablePrefetch reports verified slots through core.ReportDurableSlot.
	// Engines that store one chunk at its byte offset can omit the report.
	DurablePrefetch(context.Context, string, []byte, int64, int64) error
}

type Deps struct {
	WatchlistPosition func(context.Context, int64, core.RatingKey) (core.WatchStatus, error)
	Allowed           func(*core.User, *core.Title) bool
	WatchlistIntents  func(context.Context) ([]WarmIntent, error)
	WatchlistDone     func(context.Context, WarmIntent) error
	WatchlistDefer    func(context.Context, []WarmIntent) error
	Shared            *SharedStore // nil for a node-local shelf
	// Household returns active members of the configured household scope.
	Household func(context.Context, string) ([]core.User, error)
	State     WatchReader
	Now       func() time.Time
	Catalog   Catalog
	Resolver  core.Resolver
	Engine    Engine
	Cache     Cache
	Owner     func(context.Context) (*core.User, error)
	Config    func() config.Cache
	Active    func() bool
	FreeBytes func() (int64, error)
	Remember  func(context.Context, *core.User, core.RatingKey, core.ClientCaps, *core.Resolution) error
	Logger    *slog.Logger
}
type Item struct {
	Key            core.RatingKey     `json:"key"`
	Title          string             `json:"title"`
	ReleaseID      string             `json:"releaseId"`
	Size           int64              `json:"size"`
	Complete       bool               `json:"complete"`
	Reason         string             `json:"reason,omitempty"`
	Score          float64            `json:"score,omitempty"`
	StoredBytes    int64              `json:"storedBytes"`
	RequestedBytes int64              `json:"requestedBytes,omitempty"`
	Slots          []core.DurableSlot `json:"slots,omitempty"`
	SourceBytes    int64              `json:"sourceBytes,omitempty"`
	Updated        time.Time          `json:"updated"`
	State          string             `json:"state,omitempty"` // cached | queued | failed
}

// failureBackoff is how long a title waits after its nth consecutive failed
// fill: 1h, doubling, at most a day. A pass every 15 minutes used to resolve
// every failing title again (71 times a day each on production), and each
// resolve can search and grab.
func failureBackoff(failures int) time.Duration {
	if failures <= 0 {
		return 0
	}
	return min(24*time.Hour, time.Hour<<min(failures-1, 5))
}

// pauseError is a fill stopped by the preload conditions (live playback,
// disk reserve, pause): not a failure of the title.
type pauseError struct{ error }

func (e pauseError) Unwrap() error { return e.error }

type Status struct {
	State     string      `json:"state"`
	Message   string      `json:"message"`
	Title     string      `json:"title"`
	Fetched   int64       `json:"fetched"`
	Size      int64       `json:"size"`
	Allocated int64       `json:"allocated"`
	Ready     int         `json:"ready"`
	Failed    int         `json:"failed"`
	Paused    bool        `json:"paused"`
	Selection []Selection `json:"selection"`
	Viewers   int         `json:"viewers"`
	Items     []Item      `json:"items"`
}
type Manager struct {
	deps   Deps
	path   string
	mu     sync.Mutex
	saveMu sync.Mutex
	status Status
	items  map[core.RatingKey]Item
	cancel context.CancelFunc
	wake   chan struct{}
	// settings is the preload configuration of the last pass: a change
	// gives failed titles another try at once.
	settings   string
	intentPass bool
	// failed holds titles waiting out failureBackoff (guarded by mu).
	failed         map[core.RatingKey]failure
	prefixFailures map[core.RatingKey]failure
	receipts       []warmReceipt
}

// failure is a title's consecutive failed fills and the last one's time.
type failure struct {
	count int
	at    time.Time
	need  int64 // reservation that did not fit below higher-ranked titles
}

// minOverhead is the least a reservation adds to its source size.
const minOverhead = 32 << 20

// roomError is a source that would not fit even after evicting every
// lower-ranked shelf entry.
type roomError struct{ need int64 }

func (roomError) Error() string { return "higher-ranked sources already fill the allocation" }

func New(dir string, d Deps) (*Manager, error) {
	if d.Catalog == nil || d.Resolver == nil || d.Engine == nil || d.Cache == nil || d.Config == nil || d.Owner == nil || d.FreeBytes == nil {
		return nil, errors.New("cachefill: missing dependency")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	m := &Manager{deps: d, path: filepath.Join(dir, "preload.json"), wake: make(chan struct{}, 1)}
	st := Status{State: "idle"}
	var b []byte
	var err error
	if d.Shared != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		b, st, err = d.Shared.load(ctx)
		cancel()
	} else {
		b, err = os.ReadFile(m.path)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err = m.initialize(b, st); err != nil {
		if d.Shared != nil {
			return nil, err
		}
		d.Logger.Warn("ignoring invalid preload manifest", "err", err)
		// Start paused so damaged metadata cannot initiate a fill.
		st.Paused = true
		_ = m.initialize(nil, st)
	}

	return m, nil
}

type manifest struct {
	Items          []Item                        `json:"items"`
	Paused         bool                          `json:"paused"`
	Settings       string                        `json:"retrySettings,omitempty"`
	Failures       map[core.RatingKey]retryState `json:"failures,omitempty"`
	PrefixFailures map[core.RatingKey]retryState `json:"prefixFailures,omitempty"`
	Receipts       []warmReceipt                 `json:"watchlistReceipts,omitempty"`
}

type retryState struct {
	Count int       `json:"count"`
	At    time.Time `json:"at"`
	Need  int64     `json:"need,omitempty"`
}

func retryStates(failures map[core.RatingKey]failure) map[core.RatingKey]retryState {
	out := make(map[core.RatingKey]retryState, len(failures))
	for key, f := range failures {
		out[key] = retryState{Count: f.count, At: f.at, Need: f.need}
	}
	return out
}

func restoreFailures(states map[core.RatingKey]retryState) map[core.RatingKey]failure {
	out := make(map[core.RatingKey]failure, len(states))
	for key, st := range states {
		out[key] = failure{count: st.Count, at: st.At, need: st.Need}
	}
	return out
}

func wantsPrefix(reasons []string) bool { return slices.Contains(reasons, "watchlist") }

func coverageBytes(sourceBytes int64, prefix bool) int64 {
	if prefix {
		return min(sourceBytes, 8<<20)
	}
	return sourceBytes
}

func (it Item) covers(prefix bool) bool {
	return it.Complete && it.SourceBytes > 0 && it.RequestedBytes >= coverageBytes(it.SourceBytes, prefix)
}

func (m *Manager) Status() Status {
	if m.deps.Shared == nil {
		return m.localStatus()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b, st, err := m.deps.Shared.load(ctx)
	var doc manifest
	if err != nil || (len(b) > 0 && json.Unmarshal(b, &doc) != nil) {
		return Status{State: "waiting", Message: "Shared preload database is unavailable"}
	}
	return m.shelfStatus(st, doc.Items)
}

func (m *Manager) localStatus() Status {
	st, items := m.localSnapshot()
	return m.shelfStatus(st, items)
}

func (m *Manager) localSnapshot() (Status, []Item) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := make([]Item, 0, len(m.items))
	for _, it := range m.items {
		items = append(items, it)
	}
	return m.status, items
}

func (m *Manager) shelfStatus(st Status, items []Item) Status {
	shelf := m.shelfSnapshot(items)
	st.Allocated, _ = shelf.usage()
	keepWarm := m.deps.Config().KeepWarmTitles
	pins := make(map[core.RatingKey]bool, len(keepWarm))
	for _, key := range keepWarm {
		pins[key] = true
	}
	st.Items = items
	st.Ready = 0
	st.Selection = append([]Selection(nil), st.Selection...)
	byKey := make(map[core.RatingKey]Item, len(items))
	for i := range items {
		it := &items[i]
		it.Complete = m.retained(*it, shelf[it.ReleaseID])
		it.Slots = nil
		byKey[it.Key] = *it
		// Keep watchlist prefixes ready after their intent is acknowledged,
		// unless the owner now requires the whole source.
		prefix := it.RequestedBytes < it.SourceBytes && !pins[rootKey(it.Key)]
		it.Complete = it.covers(prefix)
		it.State = it.fillState(it.Complete)
		if it.Complete {
			st.Ready++
		}
	}
	for i := range st.Selection {
		sel := &st.Selection[i]
		it := byKey[sel.Key]
		prefix := wantsPrefix(sel.ReasonCodes) && !pins[rootKey(sel.Key)]
		sel.State = it.fillState(it.covers(prefix))
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Title == items[j].Title {
			return items[i].Key < items[j].Key
		}
		return items[i].Title < items[j].Title
	})
	return st
}

func (it Item) fillState(complete bool) string {
	if it.State == "failed" {
		return "failed"
	}
	if complete {
		return "cached"
	}
	return "queued"
}

// Wake cancels an old-policy job before scheduling a pass with current settings.
func (m *Manager) Wake() {
	if m.deps.Shared != nil {
		m.deps.Shared.wake()
	}
	m.mu.Lock()
	if m.cancel != nil {
		m.cancel()
	}
	m.mu.Unlock()
	select {
	case m.wake <- struct{}{}:
	default:
	}
}
func (m *Manager) Pause(v bool) error {
	if m.deps.Shared != nil {
		err := m.deps.Shared.pause(v)
		m.Wake()
		return err
	}
	m.mu.Lock()
	m.status.Paused = v
	m.mu.Unlock()
	m.Wake()
	return m.save()
}
func (m *Manager) state(state, message string) {
	m.mu.Lock()
	m.status.State, m.status.Message = state, message
	m.mu.Unlock()
	m.publishStatus()
}

func (m *Manager) publishStatus() {
	if m.deps.Shared != nil {
		m.mu.Lock()
		st := m.status
		m.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := m.deps.Shared.save(ctx, nil, st); err != nil {
			m.deps.Logger.Debug("shared preload status", "err", err)
		}
	}
}
func (m *Manager) Run(ctx context.Context) {
	every := 15 * time.Minute
	if m.deps.Shared != nil {
		every = 30 * time.Second
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		run, cancel := context.WithCancel(ctx)
		m.mu.Lock()
		m.cancel = cancel
		m.mu.Unlock()
		err := m.runPass(run)
		cancel()
		m.mu.Lock()
		m.cancel = nil
		m.mu.Unlock()
		if reportPassError(ctx, err) {
			if errors.Is(err, errPlaybackActive) {
				m.deps.Logger.Debug("cache preload pass", "err", err)
			} else {
				m.deps.Logger.Warn("cache preload pass", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-m.wake:
		}
	}
}

func reportPassError(ctx context.Context, err error) bool {
	return err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, errLease)
}

func enabled(c config.Cache) bool {
	return !c.DisableSpeculation && c.Mode != "off" && ((c.PreloadEnabled && c.PreloadBudgetBytes > 0) || len(c.KeepWarmTitles) > 0)
}

var errPlaybackActive = errors.New("Waiting for live playback to finish")

func (m *Manager) allowed() error {
	c := m.deps.Config()
	m.mu.Lock()
	paused := m.status.Paused
	m.mu.Unlock()
	if m.deps.Shared != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, st, err := m.deps.Shared.load(ctx)
		cancel()
		if err != nil {
			return err
		}
		paused = st.Paused
	}
	if paused {
		return errors.New("Preloading is paused")
	}
	if !m.enabled(c) {
		return errors.New("Managed preloading is disabled")
	}
	if !c.PreloadDuringPlayback && m.deps.Active != nil && m.deps.Active() {
		return errPlaybackActive
	}
	free, err := m.deps.FreeBytes()
	if err != nil {
		return errors.New("Could not measure free disk space")
	}
	reserve := c.PreloadMinFreeBytes
	if reserve <= 0 {
		reserve = 5 << 30
	}
	if free < reserve+chunkBytes*2 {
		return errors.New("Waiting for free space above the disk reserve")
	}
	return nil
}
func (m *Manager) save() error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	m.mu.Lock()
	st := m.status
	items := slices.Collect(maps.Values(m.items))
	doc := manifest{Items: items, Paused: st.Paused, Settings: m.settings, Failures: retryStates(m.failed), PrefixFailures: retryStates(m.prefixFailures), Receipts: slices.Clone(m.receipts)}
	m.mu.Unlock()
	b, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	if m.deps.Shared != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return m.deps.Shared.save(ctx, b, st)
	}
	return atomicfile.Write(m.path, b, 0600)
}
func releaseLabel(r core.Release) string {
	if r.Name != "" {
		return r.Name
	}
	return r.Indexer
}

func shelfOrigin(src core.MediaSource, protocol string) string {
	if o, ok := src.(core.OriginSource); ok {
		return o.Origin()
	}
	if protocol == core.ProtocolTorrent {
		return "Debrid"
	}
	if protocol == core.ProtocolHTTP {
		return "HTTP"
	}
	return "Usenet"
}

// noteShelf records the selection reason and file behind a shelf entry.
func (m *Manager) noteShelf(key core.RatingKey, r core.Release, src core.MediaSource, file, title string, size int64, detail core.CacheShelfDetail) {
	rec, ok := m.deps.Cache.(core.CacheProvenanceRecorder)
	if !ok {
		return
	}
	rec.RecordProvenance(core.CacheProvenance{ReleaseID: r.ID, RatingKey: key, File: file, Size: size, Source: releaseLabel(r), Indexer: r.Indexer, Origin: shelfOrigin(src, r.Protocol), Title: title, Cause: core.CacheCauseShelf, Shelf: &detail})
}

// fail keeps a failed title in the manifest so the selection list can show it.
func (m *Manager) fail(key core.RatingKey, c candidate, cause error) error {
	m.mu.Lock()
	it := m.items[key]
	failures := m.failuresFor(wantsPrefix(c.ReasonCodes))
	f := failure{count: failures[key].count + 1, at: m.deps.Now()}
	var room roomError
	if errors.As(cause, &room) {
		f.need = room.need
	}
	failures[key] = f
	if it.Complete {
		m.mu.Unlock()
		return m.save()
	}
	it.Key = key
	it.Title = displayTitle(c.Title)
	it.Reason = c.Reason
	it.Score = c.Score
	it.State = "failed"
	it.Complete = false
	it.Updated = time.Now()
	m.items[key] = it
	m.mu.Unlock()
	return m.save()
}

// failuresFor is called with mu held.
func (m *Manager) failuresFor(prefix bool) map[core.RatingKey]failure {
	if prefix {
		if m.prefixFailures == nil {
			m.prefixFailures = make(map[core.RatingKey]failure)
		}
		return m.prefixFailures
	}
	if m.failed == nil {
		m.failed = make(map[core.RatingKey]failure)
	}
	return m.failed
}

func (m *Manager) forget(key core.RatingKey) error {
	return m.forgetExcept(key, "")
}

func (m *Manager) forgetExcept(key core.RatingKey, reservedRelease string) error {
	m.mu.Lock()
	it, found := m.items[key]
	delete(m.items, key)
	m.mu.Unlock()
	if !found {
		return nil
	}
	if err := m.save(); err != nil {
		m.mu.Lock()
		m.items[key] = it
		m.mu.Unlock()
		return err
	}
	if it.ReleaseID == reservedRelease {
		return nil
	}
	return m.unpinUnused(it.ReleaseID)
}

func (m *Manager) pass(ctx context.Context) (passErr error) {
	m.mu.Lock()
	m.status.Failed = 0
	m.status.Title, m.status.Fetched, m.status.Size = "", 0, 0
	m.status.Selection, m.status.Viewers = nil, 0
	m.mu.Unlock()
	cfg := m.deps.Config()

	ackErr := m.retryReceipts(ctx)
	defer func() {
		if ackErr != nil {
			m.state("waiting", "Waiting for the next pass")
			passErr = errors.Join(passErr, ackErr)
		} else if passErr != nil && ctx.Err() == nil {
			m.publishStatus()
		}
	}()
	var intents []WarmIntent
	if m.deps.WatchlistIntents != nil && cfg.Mode != "off" && !cfg.DisableSpeculation {
		var err error
		intents, err = m.deps.WatchlistIntents(ctx)
		if err != nil {
			return err
		}
		m.mu.Lock()
		m.intentPass = len(intents) > 0
		m.mu.Unlock()
		defer func() { m.mu.Lock(); m.intentPass = false; m.mu.Unlock() }()
	}
	limit := cfg.PreloadBudgetBytes
	if !cfg.PreloadEnabled || limit <= 0 {
		limit = cfg.BudgetBytes
	}
	if limit <= 0 {
		limit = 1<<63 - 1
	} // zero cache budget means unlimited
	if cfg.BudgetBytes > 0 {
		limit = min(limit, cfg.BudgetBytes)
	}
	maxTitles := cfg.PreloadMaxTitles
	if maxTitles <= 0 {
		maxTitles = 200
	}
	raw, _ := json.Marshal(cfg) // values, not pointer addresses
	settings := fmt.Sprintf("%x", sha256.Sum256(raw))
	m.mu.Lock()
	retryChanged := m.settings != settings && (len(m.failed) > 0 || len(m.prefixFailures) > 0)
	if m.settings != settings {
		m.failed, m.prefixFailures = nil, nil
	}
	for _, failures := range []map[core.RatingKey]failure{m.failed, m.prefixFailures} {
		for k, f := range failures {
			keep := 2 * failureBackoff(f.count)
			if f.need > 0 {
				keep = 48 * time.Hour // a pass can wait hours behind one long fill
			}
			if m.deps.Now().Sub(f.at) > keep {
				delete(failures, k)
				retryChanged = true
			}
		}
	}
	m.settings = settings
	m.mu.Unlock()
	defer func() {
		if retryChanged {
			passErr = errors.Join(passErr, m.save())
		}
	}()
	// Retire excess reservations first, even while disabled/paused. Cached bytes
	// become ordinary retention candidates, never a forced deletion.
	_, items := m.localSnapshot()
	shelf := m.shelfSnapshot(items)
	sort.Slice(items, func(i, j int) bool { return items[i].Updated.Before(items[j].Updated) })
	for _, it := range items {
		r := shelf[it.ReleaseID]
		if r == nil {
			continue
		}
		allocated, count := shelf.usage()
		if !m.enabled(cfg) || (!contentAllowed(cfg, it.Key) && !keptWarm(cfg, it.Key)) || allocated > limit || count > maxTitles || (r.stored == 0 && it.State == "failed") {
			if err := m.forget(it.Key); err != nil {
				return err
			}
			shelf.remove(it)
		}
	}
	if err := m.reconcilePins(); err != nil {
		return err
	}
	if !m.enabled(cfg) {
		m.state("disabled", "Enable a preload allocation to build a local shelf")
		return nil
	}
	if err := m.allowed(); err != nil {
		return err
	}
	owner, err := m.deps.Owner(ctx)
	if err != nil || owner == nil {
		return errors.New("Waiting for a signed-in server owner")
	}
	m.state("selecting", "Blending catalogue demand with household viewing")
	if len(intents) > 0 && m.deps.WatchlistDefer != nil {
		if err := m.deps.WatchlistDefer(ctx, intents); err != nil {
			return err
		}
	}
	// Defer the entire page so receipts with failing acknowledgments cannot
	// keep later requests out of the next pass.
	intents = slices.DeleteFunc(slices.Clone(intents), m.hasReceipt)
	plan, err := m.selectCandidates(ctx, cfg, maxTitles, intents...)
	ackErr = errors.Join(ackErr, plan.CompletionError)
	if err != nil {
		return err
	}
	candidates := plan.Candidates
	wantedKeys := map[core.RatingKey]bool{}
	for _, c := range candidates {
		wantedKeys[c.Title.Key] = true
	}
	// Slide each successfully planned show's shelf forward. Old episodes
	// return to ordinary retention; transient metadata failures preserve pins.
	_, items = m.localSnapshot()
	for _, it := range items {
		if !wantedKeys[it.Key] && !plan.UnavailableShows[rootKey(it.Key)] {
			if err := m.forget(it.Key); err != nil {
				return err
			}
		}
	}
	ranks := map[core.RatingKey]int{}
	for i, title := range candidates {
		if _, exists := ranks[title.Title.Key]; !exists {
			ranks[title.Title.Key] = i
		}
	}
	_, items = m.localSnapshot()
	for _, it := range items {
		if plan.UnavailableShows[rootKey(it.Key)] {
			ranks[it.Key] = -1
		}
	}
	attempted := make(map[core.RatingKey]bool)
	warmedByWatchlist := map[core.RatingKey]bool{}
	for _, candidate := range candidates {
		title := candidate.Title
		prefix := wantsPrefix(candidate.ReasonCodes)
		if err := ctx.Err(); err != nil {
			return err
		}
		// A watchlist fill takes priority over speculation for this pass.
		// Keep warm and active continuations are planned ahead of watchlist.
		if candidate.priority == 0 && warmedByWatchlist[title.Key] {
			continue
		}
		m.mu.Lock()
		existing, ok := m.items[title.Key]
		m.mu.Unlock()
		if ok && existing.covers(prefix) && m.retained(existing, nil) {
			if candidate.intent != nil {
				warmedByWatchlist[title.Key] = true
				ackErr = errors.Join(ackErr, m.finishIntent(ctx, *candidate.intent))
			}
			continue
		}
		m.mu.Lock()
		failures := m.failuresFor(prefix)
		f, waiting := failures[title.Key]
		m.mu.Unlock()
		if waiting && m.deps.Now().Before(f.at.Add(failureBackoff(f.count))) {
			continue
		}
		// Resolving searches indexers and may grab an NZB. Skip a title that
		// cannot be admitted even after evicting every lower-ranked entry:
		// no source fits in its bare overhead, nor in less than the
		// reservation its last source needed.
		if _, err := m.victims(title.Key, max(minOverhead+1, f.need), limit, maxTitles, ranks); err != nil {
			if waiting {
				m.mu.Lock()
				f.at = m.deps.Now() // still waiting for room, not a new failure
				failures[title.Key] = f
				m.mu.Unlock()
				retryChanged = true
			}
			m.deps.Logger.Debug("preload deferred until higher-ranked sources leave room", "key", title.Key, "need", max(minOverhead+1, f.need))
			continue
		}
		if err := m.allowed(); err != nil {
			return err
		}
		if !attempted[title.Key] && len(attempted) >= maxTitles {
			continue
		}
		attempted[title.Key] = true
		job, cancel := context.WithTimeout(ctx, 6*time.Hour)
		viewer := owner
		if candidate.intent != nil {
			viewer = &candidate.intent.User
		}
		err = m.fill(job, viewer, &title, limit, maxTitles, ranks, core.CacheShelfDetail{ReasonCodes: candidate.ReasonCodes, Score: candidate.Score, State: "reserved"})
		if err == nil {
			m.mu.Lock()
			delete(failures, title.Key)
			it := m.items[title.Key]
			it.Reason = candidate.Reason
			it.Score = candidate.Score
			m.items[title.Key] = it
			m.mu.Unlock()
			err = m.save()
			if err == nil && candidate.intent != nil {
				warmedByWatchlist[title.Key] = true
				ackErr = errors.Join(ackErr, m.finishIntent(ctx, *candidate.intent))
			}
		}
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var pause pauseError
		if errors.As(err, &pause) {
			return pause.error
		}
		if err != nil {
			m.mu.Lock()
			m.status.Failed++
			m.mu.Unlock()
			m.deps.Logger.Debug("preload skipped", "key", title.Key, "err", err)
			if dropErr := m.fail(title.Key, candidate, err); dropErr != nil {
				return dropErr
			}
		}
	}
	if ackErr == nil {
		m.state("ready", "Catalogue pass finished; checking again in 15 minutes")
	}
	return nil
}
func (m *Manager) fill(ctx context.Context, owner *core.User, title *core.Title, limit int64, maxTitles int, ranks map[core.RatingKey]int, shelf core.CacheShelfDetail) error {
	m.mu.Lock()
	previous := m.items[title.Key]
	m.status.Title = displayTitle(*title)
	m.status.Fetched = 0
	m.status.Size = 0
	m.mu.Unlock()
	m.state("resolving", "Selecting a release using the owner's quality rules")
	resolveCtx, cancel := context.WithTimeout(core.WithIndexerPurpose(ctx, core.IndexerPurposeWarmup), 90*time.Second)
	caps := core.ClientCaps{ClientID: "ether-managed-cache", Product: "Ether Managed Cache"}
	req := core.ResolveRequest{Title: title, User: owner, Client: caps, Prefer: previous.ReleaseID}
	// A retry keeps its earlier release so cached segments are reused. That
	// explicit pick would skip the owner's preference, so resolve through Auto
	// when the preference may be tried now or names the earlier release.
	if pins, ok := m.deps.Resolver.(interface {
		PreferredRelease(core.ResolveRequest) (string, bool)
	}); ok && previous.ReleaseID != "" {
		auto := req
		auto.Prefer = ""
		if id, eligible := pins.PreferredRelease(auto); eligible || id == previous.ReleaseID {
			req = auto
		}
	}
	// Nobody waits on a preload: fallback queries go one at a time.
	res, err := m.deps.Resolver.Resolve(core.WithSpeculativeGrabs(core.WithUnattendedSearch(resolveCtx)), req)
	cancel()
	if err != nil {
		return err
	}
	if res == nil {
		return errors.New("no release")
	}
	// Open determines playable size (release size can include archives/extras).
	// Nobody waits on it either: a link refresh it needs stays background work.
	src, err := m.deps.Engine.Open(core.WithUnattendedSearch(ctx), res.Release.ID, res.NZB)
	if err != nil {
		return err
	}
	defer src.Close()
	sourceBytes := src.Size()
	size := coverageBytes(sourceBytes, wantsPrefix(shelf.ReasonCodes))
	if size <= 0 {
		return errors.New("source size unknown")
	}
	// Remember all positive sizes that cannot fit, including sources larger
	// than the entire allocation. Check before retiring an existing source.
	overhead := max(size/20, minOverhead)
	if size > (1<<63-1)-overhead {
		return errors.New("source reservation overflow")
	}
	reservation := size + overhead
	if reservation > limit {
		return roomError{need: reservation}
	}
	it := Item{Key: title.Key, Title: displayTitle(*title), ReleaseID: res.Release.ID, Size: reservation, RequestedBytes: size, SourceBytes: sourceBytes, Updated: time.Now(), State: "queued"}
	victims, err := m.shelfVictims(it, limit, maxTitles, ranks)
	if err != nil {
		return err
	}
	if err := m.pin(it.ReleaseID, true); err != nil {
		return err
	}
	defer func() {
		if err := m.unpinUnused(it.ReleaseID); err != nil {
			m.deps.Logger.Warn("release unused preload pin", "err", err)
		}
	}()
	for _, victim := range victims {
		if err := m.forgetExcept(victim.Key, it.ReleaseID); err != nil {
			return err
		}
	}
	m.mu.Lock()
	m.status.Size = size
	m.mu.Unlock()
	if !previous.Complete {
		if err := m.replaceItem(previous, it); err != nil {
			return err
		}
		previous = it
	}
	m.noteShelf(title.Key, res.Release, src, src.Name(), displayTitle(*title), size, shelf)
	m.state("filling", "Fetching complete source at background priority")
	overheadLimit := max(reservation, m.deps.Cache.ReleaseBytes(it.ReleaseID))
	slots := make(map[int]core.DurableSlot)
	for off := int64(0); off < size; {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := m.allowed(); err != nil {
			return pauseError{err}
		}
		n := min(chunkBytes, size-off)
		started := time.Now()
		reported := false
		fetch := core.ObserveDurableSlots(core.WithUnattendedSearch(ctx), func(slot core.DurableSlot) {
			reported = true
			slots[slot.Index] = slot
		})
		if err := m.deps.Engine.DurablePrefetch(fetch, res.Release.ID, res.NZB, off, n); err != nil {
			return err
		}
		if !reported {
			// A byte-offset keyed engine stores the chunk at its opening offset.
			slots[int(off)] = core.DurableSlot{Index: int(off)}
		}
		off += n
		m.mu.Lock()
		m.status.Fetched = off
		m.mu.Unlock()
		if m.deps.Cache.ReleaseBytes(res.Release.ID) > overheadLimit {
			return errors.New("source overhead exceeded its reservation")
		}
		if rate := m.deps.Config().PreloadRateMiB; rate > 0 {
			delay := time.Duration(float64(n)/float64(int64(rate)<<20)*float64(time.Second)) - time.Since(started)
			if delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
			}
		}
	}
	// Prefetch failure is not a complete item. Successful coverage is protected
	// by its preload pin; changing profiles may still select a different release.
	it.Complete = true
	it.State = "cached"
	it.Slots = slices.Collect(maps.Values(slots))
	slices.SortFunc(it.Slots, func(a, b core.DurableSlot) int { return cmp.Compare(a.Index, b.Index) })
	if !m.retained(it, nil) {
		return errors.New("preloaded data is missing from disk")
	}
	it.StoredBytes = m.deps.Cache.ReleaseBytes(it.ReleaseID)
	it.Updated = time.Now()
	if err := m.replaceItem(previous, it); err != nil {
		return err
	}
	shelf.State = "fetched"
	m.noteShelf(title.Key, res.Release, src, src.Name(), displayTitle(*title), size, shelf)
	if m.deps.Remember != nil {
		if err := m.deps.Remember(ctx, owner, title.Key, caps, res); err != nil {
			m.deps.Logger.Warn("remember preloaded source", "err", err)
		}
	}
	return nil
}

func (m *Manager) initialize(b []byte, st Status) error {
	var doc manifest
	if len(b) > 0 {
		if err := json.Unmarshal(b, &doc); err != nil {
			return fmt.Errorf("invalid preload manifest: %w", err)
		}
		if m.deps.Shared == nil {
			st.Paused = doc.Paused
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items = make(map[core.RatingKey]Item, len(doc.Items))
	m.receipts = doc.Receipts
	for _, it := range doc.Items {
		if it.Key != 0 {
			m.items[it.Key] = it
		}
	}
	m.settings = doc.Settings
	// Older shelf manifests stored the config JSON directly.
	if strings.HasPrefix(doc.Settings, "{") {
		m.settings = fmt.Sprintf("%x", sha256.Sum256([]byte(doc.Settings)))
	}
	m.failed = restoreFailures(doc.Failures)
	m.prefixFailures = restoreFailures(doc.PrefixFailures)
	m.status = st
	return nil
}

func keptWarm(cfg config.Cache, k core.RatingKey) bool {
	for _, pin := range cfg.KeepWarmTitles {
		if pin == rootKey(k) {
			return true
		}
	}
	return false
}
