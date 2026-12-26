// Package collections is Ether's collection engine. It implements
// core.Collections (what Plex sees in the Collections tab), core.CollectionRows
// (owner collections offered to the personalization engine as Home and
// section rows) and the Collection Studio behind the owner UI.
//
// A collection is a core.CollectionSpec: candidates gathered from sources
// (the catalogue, TMDB lists, collections, discover, keywords, companies,
// networks, people and streaming services, public Trakt, Letterboxd and
// MDBList lists, hand-picked titles), filtered by rules, sorted, limited,
// optionally rotated, and published with generated artwork. External titles
// join the browsable catalogue so every member is playable. Specs refresh
// on a schedule in the background, or live on request.
//
// TMDB franchises (the catalogue's TMDB collections with two or more
// titles) are listed alongside, as before.
package collections

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/flight"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/store"
)

var (
	_ core.Collections            = (*Service)(nil)
	_ core.CollectionLayoutSource = (*Service)(nil)
)

// TitleUpserter adds titles to the catalogue mirror; *catalog.Catalog
// satisfies it. Collection members found outside the catalogue are joined
// to the browsable set through it.
type TitleUpserter interface {
	UpsertTitle(ctx context.Context, t core.Title, browsable bool) error
}

// Service is the collection engine.
type Service struct {
	background         *lifecycle.Group
	watchOrderWarnings sync.Map

	db       *sql.DB
	mirror   *catalog.Mirror
	cat      core.Catalog
	log      *slog.Logger
	now      func() time.Time
	upserter TitleUpserter
	api      *tmdbAPI
	names    *nameResolver
	web      *webClient
	bases    ExternalBases
	anime    animeIDCache
	depsMu   sync.RWMutex
	state    core.State
	auth     core.Auth
	chat     Chatter
	plugins  PluginCatalog
	// Ephemeral vibe-search collections (vibe_ephemeral.go).
	describeMu                sync.Mutex
	describeJobs              map[string]*describeJob
	describeDrafts            map[string]*describeDraft
	describeActive            int
	describeAgent             CollectionDraftAgent
	withCollectionPageCleanup func(context.Context, func() error) error
	vibe                      *vibeRegistry
	// Plugin list rows placed directly on pages (plugin_list_rows.go).
	listRowsOnce        sync.Once
	listRows            *listRows
	vibeTTL             time.Duration
	vibeMax             int
	scorer              atomic.Pointer[scorerBox]
	onBuilt             atomic.Pointer[func()]
	onRebuilt           atomic.Pointer[func(RebuildEvent)]
	art                 *artwork.Renderer
	pluginMemberPoster  func(context.Context, core.RatingKey) string
	posterSamples       map[string]etherPosterSample
	posterSampleFlights flight.Group[string, []core.Title]
	images              *artwork.Images
	catCfg              func() config.Catalog
	scopeMembers        func(context.Context, core.LibraryID, []core.RatingKey) (map[core.RatingKey]bool, error)
	pluginCardPolicy    func(context.Context, *core.User) (string, []any, error)
	pluginMemberAccess  func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error)
	librarySections     func(context.Context) map[int]core.MediaType
	homeNetworkNames    func() []string
	networkArtwork      networkArtworkCache
	homeNetworkFilters  func(context.Context, *core.User) ([]core.Filter, error)
	cardFilter          func(context.Context, *core.User, core.MediaType) (core.Filter, bool, error)
	kinds               *KindRegistry
	rowPlugins          func(context.Context) (map[string]EtherRowPlugin, error)
	traktCfg            func() config.Trakt
	sealer              config.FieldSealer

	liveTTL                time.Duration
	tick                   time.Duration
	buildBudget            time.Duration
	maxPluginBuildsPerTick int

	mu            sync.Mutex
	airGate       chan struct{} // context-aware admission to serialized air-date refreshes
	remoteGate    chan struct{} // bounds concurrent background remote-list builds
	members       map[int64]*memberSet
	failed        map[buildKey]time.Time
	pluginRetries map[int64]pluginRefreshRetry
	// scan keeps the next scheduled refresh of each collection.
	scan            dueScan
	providerRefresh map[string]time.Time
	flights         flight.Group[buildKey, *buildFlightResult]
	// readFlights shares a read request's read-only evaluation of a
	// never-built row; unsaved holds it until the detached save lands.
	readFlights flight.Group[buildKey, *memberSet]
	unsaved     map[buildKey]*memberSet
	personal    map[string]personalEntry

	invalMu       sync.Mutex
	inval         *clusterbus.Invalidator // nil on a standalone server
	repairedTiers atomic.Bool
	recordedPlain atomic.Bool

	// settings captured from options before New finishes.
	opts options
}

type scorerBox struct{ s core.PersonalScorer }

type options struct {
	tmdb       TMDB
	httpClient *http.Client
	userAgent  string
	bases      *ExternalBases
}

// Option customises a Service.
type Option func(*Service)

// WithNow sets the clock (tests).
func WithNow(fn func() time.Time) Option { return func(s *Service) { s.now = fn } }

// WithTMDB enables TMDB-backed sources, lookups and rule pushdown.
func WithTMDB(c TMDB) Option { return func(s *Service) { s.opts.tmdb = c } }

// WithState enables per-user rules (watched, in progress).
func WithState(st core.State) Option { return func(s *Service) { s.SetState(st) } }

// WithAuth lets previews evaluate per-user rules as the owner.
func WithAuth(a core.Auth) Option { return func(s *Service) { s.SetAuth(a) } }

// WithScorer sets the personal scorer used by the "personal" sort.
func WithScorer(sc core.PersonalScorer) Option {
	return func(s *Service) { s.scorer.Store(&scorerBox{sc}) }
}

// WithLLM enables the natural-language collection generator.
func WithLLM(c Chatter) Option { return func(s *Service) { s.SetLLM(c) } }

// WithArtwork enables generated collection posters.
func WithArtwork(r *artwork.Renderer, im *artwork.Images) Option {
	return func(s *Service) { s.art, s.images = r, im }
}

// WithPluginMemberAccess checks exact viewer grants before publishing plugin
// collection members or selecting them for generated artwork.
func WithPluginMemberAccess(fn func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error)) Option {
	return func(s *Service) { s.pluginMemberAccess = fn }
}

// WithLibrarySections supplies the live map of library section IDs to their
// content kinds ("movie", "show", or "plugin:<plugin_id>:<kind_key>") so
// viewer AllowedLibraries checks and scope checks recognize all libraries.
func WithLibrarySections(fn func(context.Context) map[int]core.MediaType) Option {
	return func(s *Service) { s.librarySections = fn }
}

// WithCatalogConfig supplies the catalogue settings (region for streaming
// services, whether unreleased titles are shown).
func WithCatalogConfig(fn func() config.Catalog) Option { return func(s *Service) { s.catCfg = fn } }

// WithTraktConfig supplies the Trakt client id used to read public lists.
func WithTraktConfig(fn func() config.Trakt) Option { return func(s *Service) { s.traktCfg = fn } }

// WithUserAgent identifies Ether to list sites.
func WithUserAgent(ua string) Option { return func(s *Service) { s.opts.userAgent = ua } }

// WithMaxPluginBuildsPerTick overrides the per-add-on scheduled build budget
// per RunDue tick (default 12). Useful in tests.
func WithMaxPluginBuildsPerTick(n int) Option {
	return func(s *Service) { s.maxPluginBuildsPerTick = n }
}

// New creates the collection engine and seeds the built-in discovery feeds.
// It creates no owner collections; owners add them from templates.
func New(db *sql.DB, cat core.Catalog, log *slog.Logger, opts ...Option) (*Service, error) {
	if db == nil {
		return nil, fmt.Errorf("collections: nil *sql.DB")
	}
	if cat == nil {
		return nil, fmt.Errorf("collections: nil Catalog")
	}
	if log == nil {
		log = slog.Default()
	}
	s := &Service{db: db, cat: cat, log: log, now: time.Now, kinds: NewKindRegistry(),
		liveTTL: 2 * time.Minute, tick: time.Minute, buildBudget: 20 * time.Second, maxPluginBuildsPerTick: defaultMaxPluginBuildsPerTick,
		members: map[int64]*memberSet{}, failed: map[buildKey]time.Time{}, personal: map[string]personalEntry{}, airGate: make(chan struct{}, 1), remoteGate: make(chan struct{}, 2)}
	for _, fn := range opts {
		fn(s)
	}
	if u, ok := cat.(TitleUpserter); ok {
		s.upserter = u
	}
	s.api = newTMDBAPI(s.opts.tmdb, s.now)
	s.names = newNameResolver(db, s.api, s.now)
	s.mirror = catalog.NewMirror(db, s.now)
	ua := s.opts.userAgent
	if ua == "" {
		ua = httpclient.UserAgent()
	}
	s.web = newWebClient(s.opts.httpClient, ua, s.now)
	s.bases = defaultBases()
	if s.opts.bases != nil {
		s.bases = s.opts.bases.withDefaults()
	}
	ctx := context.Background()
	if err := s.purgeSpecs(ctx, `slug LIKE 'plugin:%' AND builtin=0`); err != nil {
		return nil, fmt.Errorf("collections: retire plugin row collections: %w", err)
	}
	if err := s.adoptLibraryDefaultTemplates(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// SetScorer installs (or replaces) the personal scorer after construction,
// for when the personalization engine is built after the collections.
func (s *Service) SetScorer(sc core.PersonalScorer) { s.scorer.Store(&scorerBox{sc}) }

// RebuildEvent describes a completed collection rebuild.
type RebuildEvent struct {
	CollectionID   string
	CollectionName string
	SourceKind     string
	ItemCount      int
	Added          int
	Removed        int
	DurationMS     int64
}

// WithBackground registers detached collection work with the store owner's lifetime.
func WithBackground(group *lifecycle.Group) Option {
	return func(s *Service) { s.background = group }
}

// BackgroundIdle returns nil when no detached collection work (background
// builds, index refreshes, plugin list reads) is running, or a signal for
// the drain of the work running now. Without WithBackground the work is
// untracked and this is always nil.
func (s *Service) BackgroundIdle() <-chan struct{} {
	if s.background == nil {
		return nil
	}
	return s.background.Idle()
}

// WithOnRebuilt registers a non-blocking observer notified when any collection finishes rebuilding.
func WithOnRebuilt(fn func(RebuildEvent)) Option {
	return func(s *Service) { s.SetOnRebuilt(fn) }
}

// SetOnRebuilt installs or clears the rebuild observer after construction.
func (s *Service) SetOnRebuilt(fn func(RebuildEvent)) {
	if fn == nil {
		s.onRebuilt.Store(nil)
		return
	}
	s.onRebuilt.Store(&fn)
}

// SetOnBuilt registers a callback invoked whenever a collection build changes
// stored membership, so downstream Home/section row caches invalidate as soon
// as asynchronous remote-source builds complete.
func (s *Service) SetOnBuilt(fn func()) {
	if fn == nil {
		s.onBuilt.Store(nil)
		return
	}
	s.onBuilt.Store(&fn)
}

func (s *Service) notifyBuilt() {
	if fn := s.onBuilt.Load(); fn != nil && *fn != nil {
		(*fn)()
		return
	}
	if inv, ok := s.personalScorer().(interface{ InvalidateOwnerRows() }); ok {
		inv.InvalidateOwnerRows()
	}
}

// SetState installs watch state for per-user rules (watched, in progress).
func (s *Service) SetState(st core.State) {
	s.depsMu.Lock()
	s.state = st
	s.depsMu.Unlock()
}

// SetAuth lets previews apply per-user rules as the owner.
func (s *Service) SetAuth(a core.Auth) {
	s.depsMu.Lock()
	s.auth = a
	s.depsMu.Unlock()
}

// SetLLM installs the model the collection generator drafts with.
func (s *Service) SetLLM(c Chatter) {
	s.depsMu.Lock()
	s.chat = c
	s.depsMu.Unlock()
}

func (s *Service) stateDep() core.State {
	s.depsMu.RLock()
	defer s.depsMu.RUnlock()
	return s.state
}

func (s *Service) authDep() core.Auth {
	s.depsMu.RLock()
	defer s.depsMu.RUnlock()
	return s.auth
}

func (s *Service) chatDep() Chatter {
	s.depsMu.RLock()
	defer s.depsMu.RUnlock()
	return s.chat
}

func (s *Service) personalScorer() core.PersonalScorer {
	if b := s.scorer.Load(); b != nil {
		return b.s
	}
	return nil
}

// ---------------------------------------------------------------------------
// Members: built, cached and served per user.

// memberSet is a collection's built members plus what serving needs.
type memberSet struct {
	setOnce      sync.Once
	set          map[core.RatingKey]struct{}
	keys         []core.RatingKey
	itemRefs     []string // aligned with keys when the build includes plugin items
	personal     []*rule
	personalX    []*rule
	unshared     map[core.RatingKey]bool // see buildResult.unshared
	spec         core.CollectionSpec
	builtAt      time.Time
	changedAt    time.Time
	hash         string
	loadedAt     time.Time
	partialBuild bool
	deferredKeys bool // a scheduled delta published the build without reading the full member list
	unchanged    bool // a scheduled evaluation confirmed the existing empty build
}

// has reports membership; the lookup set is built once per member set.
func (ms *memberSet) has(key core.RatingKey) bool {
	ms.setOnce.Do(func() {
		ms.set = make(map[core.RatingKey]struct{}, len(ms.keys))
		for _, k := range ms.keys {
			ms.set[k] = struct{}{}
		}
	})
	_, ok := ms.set[key]
	return ok
}

// Contains reports whether key is a member of owner collection id (an id
// from the Collection Studio). It never builds a collection on the
// caller's path: an unbuilt collection contains nothing yet. Genre and
// studio facets read the one title's index entry.
func (s *Service) Contains(ctx context.Context, id string, key core.RatingKey) bool {
	row, err := s.rowByID(ctx, id)
	if err != nil {
		return false
	}
	if facet, ok := localFacetSpec(row.spec); ok {
		has, err := s.facetHas(ctx, facet, key)
		return err == nil && has
	}
	ms, err := s.membersFor(ctx, row, false)
	if err != nil || ms == nil {
		return false
	}
	return ms.has(key)
}

func (ms *memberSet) personalRules() personalRules {
	return personalRules{include: ms.personal, exclude: ms.personalX, any: ms.spec.Match == MatchAny, unshared: ms.unshared}
}

// ErrBuiltIn is returned when deleting a built-in collection.
var ErrBuiltIn = errors.New("built-in collections cannot be deleted")

// conflictError marks errors the API reports as 409.
type conflictError struct{ error }

func (conflictError) Conflict() bool  { return true }
func (e conflictError) Unwrap() error { return e.error }

func (s *Service) cached(id int64) *memberSet {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.members[id]
}

func (s *Service) invalidate(id int64) {
	s.invalidateMany(map[int64]struct{}{id: {}})
}

func (s *Service) invalidateMany(ids map[int64]struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scan.resetLocked()
	for id := range ids {
		delete(s.members, id)
		delete(s.pluginRetries, id)
	}
	for k := range s.failed {
		if _, ok := ids[k.id]; ok {
			delete(s.failed, k)
		}
	}
	for k, pe := range s.personal {
		if _, ok := ids[pe.id]; ok {
			delete(s.personal, k)
		}
	}
}

func (s *Service) recentlyFailed(bk buildKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, ok := s.failed[bk]
	if !ok {
		return false
	}
	ttl := s.liveTTL
	if ttl <= 0 {
		ttl = 2 * time.Minute
	}
	if s.now().Sub(at) < ttl {
		return true
	}
	delete(s.failed, bk)
	return false
}

// membersFor returns a row's members, building when it never was built,
// was edited, or (live) the cached evaluation expired.
func (s *Service) membersFor(ctx context.Context, row *specRow, wait bool) (*memberSet, error) {
	ms, err := s.membersForRaw(ctx, row, wait)
	if err != nil {
		return nil, err
	}
	return s.resolveMemberSet(ctx, ms)
}

func (s *Service) membersForRaw(ctx context.Context, row *specRow, wait bool) (*memberSet, error) {
	if key, ok := localFacetSpec(row.spec); ok {
		// A facet's members are read from the catalogue's facet index;
		// there is nothing to build first.
		keys, err := s.facetMembers(ctx, key)
		if err != nil {
			return nil, err
		}
		return s.newMemberSet(row.spec, keys, nil, s.now(), row.changedAt, "local-facet"), nil
	}
	ms := s.cached(row.id)
	published := core.PublishedCollectionReads(ctx)
	if published && ms != nil && (!ms.builtAt.Equal(row.lastBuilt) || row.buildHash != "" && ms.hash != row.buildHash) {
		ms = nil
	}
	fresh := ms != nil && ms.builtAt.Equal(row.lastBuilt) && row.buildHash != "" && ms.hash == row.buildHash
	if row.spec.Refresh == RefreshLive {
		fresh = ms != nil && row.buildHash != "" && ms.hash == row.buildHash && s.now().Sub(ms.loadedAt) < s.liveTTL
		if min := s.minimumSourceRefresh(row.spec); min > 0 {
			fresh = ms != nil && row.buildHash != "" && ms.hash == row.buildHash && s.now().Sub(row.lastBuilt) < min
		}
	}
	hasPartialBuild := row.partialBuild && row.buildHash != ""
	retryPartial := !published && hasPartialBuild && s.partialBuildDue(row) && !s.pluginRefreshWaiting(row)
	if fresh && !retryPartial {
		return ms, nil
	}
	if ms == nil && !row.lastBuilt.IsZero() && (row.buildHash != "" || published) {
		keys, itemRefs, unshared, err := s.loadMembersWithRefs(ctx, row.id)
		if err != nil {
			return nil, err
		}
		ms = s.newMemberSet(row.spec, keys, unshared, row.lastBuilt, row.changedAt, row.buildHash)
		ms.itemRefs = itemRefs
		if row.spec.Refresh == RefreshLive {
			ms.loadedAt = row.lastBuilt
		}
		s.mu.Lock()
		s.members[row.id] = ms
		s.mu.Unlock()
		if row.spec.Refresh != RefreshLive && !retryPartial {
			return ms, nil
		}
		if min := s.minimumSourceRefresh(row.spec); !retryPartial && min > 0 && s.now().Sub(row.lastBuilt) < min {
			return ms, nil
		}
	}
	if published {
		if ms != nil {
			return ms, nil
		}
		return nil, errNotBuilt
	}
	bk := buildKey{row.id, row.rawSpec}
	if hasPartialBuild && !retryPartial || !hasPartialBuild && s.recentlyFailed(bk) {
		if ms != nil {
			return ms, nil
		}
		return nil, errNotBuilt
	}
	// A browse can serve the last saved membership while a refresh runs on
	// the collection worker. A first build uses the same background path.
	if frontend.QuietIdentity(ctx) {
		wait = false
	}
	viewerAirBuild := needsAirDateHydration(row.spec)
	if viewerAirBuild && ms != nil {
		wait = false // serve existing membership while air dates refresh
	}
	for _, src := range row.spec.Sources {
		// Remote lists can require an identity or detail lookup per item, so
		// refresh them in the background even if the viewer asked to wait.
		switch src.Kind {
		case "tmdbUserList", "traktList", "letterboxdList", "mdblist", "anilistList", "stevenlu":
			wait = false
		default:
			wait = wait && !backgroundOnlySource(src)
		}
		if !wait {
			break
		}
	}
	// Opening a screen never writes. A read request serves the saved
	// membership while the refresh runs detached. Upcoming builds store each
	// refreshed title as they fetch it, so they build detached too.
	read := core.ReadRequest(ctx)
	if read && (ms != nil || row.spec.ReleaseMode == "upcoming" || row.spec.ReleaseMode == "mixed") {
		wait = false
	}
	if !wait {
		s.background.Start(func(parent context.Context) {
			// Whoever opened a list that was never built sees nothing until
			// this is done, so only a rebuild is background work.
			if ms != nil {
				parent = store.MaintenanceWrite(parent)
			} else {
				parent = store.WithSQLiteWriterTurn(parent)
			}
			bctx, cancel := context.WithTimeout(parent, 2*time.Minute)
			defer cancel()
			_, _ = s.build(bctx, row)
		})
		if ms != nil {
			return ms, nil // stale while revalidating
		}
		return nil, errNotBuilt
	}
	if viewerAirBuild {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, requestAirTimeout)
		defer cancel()
	}
	if read {
		// A first open evaluates read-only; a detached saver stores it.
		return s.readBuild(ctx, row, viewerAirBuild)
	}
	built, err := s.buildWithViewerAirBudget(ctx, row, viewerAirBuild)
	if err != nil && ms != nil {
		s.log.Debug("collections: refresh failed; serving the previous build", "id", row.id, "err", err)
		return ms, nil
	}
	return built, err
}

var errNotBuilt = errors.New("collection not built yet")

func (s *Service) newMemberSet(sp core.CollectionSpec, keys []core.RatingKey, unshared map[core.RatingKey]bool, builtAt, changedAt time.Time, hash string) *memberSet {
	ms := &memberSet{keys: keys, unshared: unshared, spec: sp, builtAt: builtAt, changedAt: changedAt, hash: hash, loadedAt: s.now()}
	if rs, err := compileRules(sp.Rules); err == nil {
		splitPersonal(rs, &ms.personal)
	}
	if xs, err := compileRules(sp.Exclude); err == nil {
		splitPersonal(xs, &ms.personalX)
	}
	return ms
}

type buildKey struct {
	id   int64
	spec string
}

var errBuildSuperseded = errors.New("collection changed during build")

type buildFlightResult struct {
	members *memberSet
	fresh   bool
}

// build evaluates a row and persists the result. Concurrent builds of the
// same row share one evaluation. A fresh rebuild waits for an older cached
// evaluation to finish before fetching, so the two cannot race to publish.
func (s *Service) build(ctx context.Context, row *specRow) (*memberSet, error) {
	return s.buildWithViewerAirBudget(ctx, row, false)
}

func (s *Service) buildWithViewerAirBudget(ctx context.Context, row *specRow, viewerAirBuild bool) (*memberSet, error) {
	bk := buildKey{row.id, row.rawSpec}
	fresh := freshLists(ctx)
	for {
		result, err := s.flights.DoDetached(ctx, bk, func(ctx context.Context) (*buildFlightResult, error) {
			ctx, cancel := context.WithTimeout(ctx, evaluationBudget(row.spec))
			defer cancel()
			ms, err := s.buildNow(ctx, row, viewerAirBuild)
			s.noteBuild(row, bk, ms, err, viewerAirBuild)
			return &buildFlightResult{members: ms, fresh: fresh}, err
		})
		if result == nil {
			return nil, err
		}
		if !fresh || result.fresh {
			if err == nil && result.members.deferredKeys && ctx.Value(scanBuildKey{}) == nil {
				keys, _, err := s.loadMembers(ctx, row.id)
				if err != nil {
					return nil, err
				}
				ms := result.members
				return s.newMemberSet(row.spec, keys, nil, ms.builtAt, ms.changedAt, ms.hash), nil
			}
			return result.members, err
		}
		// A completed evaluation can resolve a source and rewrite the spec.
		current, err := s.rowByID(ctx, idString(row.id))
		if err != nil {
			return nil, err
		}
		if current.rawSpec != row.rawSpec {
			return nil, errBuildSuperseded
		}
		row = current
	}
}

// noteBuild records a build's outcome: the members it stored, or a failure
// the next read does not retry at once.
func (s *Service) noteBuild(row *specRow, bk buildKey, ms *memberSet, err error, viewerAirBuild bool) {
	if pluginAddonID(row.spec) != "" && !errors.Is(err, context.Canceled) {
		firstFailure := s.recordPluginRefresh(row, err != nil || ms.partialBuild)
		if err != nil {
			if firstFailure {
				s.log.Warn("collections: refresh failed", "collection", row.spec.Name, "err", err)
			} else {
				s.log.Debug("collections: refresh retry failed", "collection", row.spec.Name, "err", err)
			}
		}
	}
	s.mu.Lock()
	if err == nil {
		if ms.deferredKeys {
			delete(s.members, row.id)
		} else {
			s.members[row.id] = ms
		}
		delete(s.failed, bk)
	} else if !errors.Is(err, context.Canceled) && !(viewerAirBuild && errors.Is(err, context.DeadlineExceeded)) {
		s.failed[bk] = s.now()
	}
	s.mu.Unlock()
}

func (s *Service) buildNow(ctx context.Context, row *specRow, viewerAirBuild bool) (*memberSet, error) {
	// A refresh keeps a catalogue build from what changed since (delta.go).
	// A forced rebuild evaluates in full.
	if !freshLists(ctx) {
		d, err := s.refreshDelta(ctx, row)
		if err == nil {
			return s.deltaMembers(ctx, row, d)
		}
		if errors.Is(err, errBuildSuperseded) {
			return nil, err
		}
		if !errors.Is(err, errNoDelta) {
			s.log.Debug("collections: delta refresh failed; evaluating in full", "id", row.publicID(), "err", err)
		}
	}
	pb, err := s.evaluateBuild(ctx, row, viewerAirBuild, nil)
	if err != nil {
		return nil, err
	}
	return s.storeBuild(ctx, pb)
}

// pendingBuild is an evaluated build that is not stored yet.
type pendingBuild struct {
	row      *specRow
	res      *buildResult
	resolved string
	started  time.Time
	at       time.Time
	// writes holds what a read request's evaluation left for the detached
	// saver to store; nil when the evaluation stored as it went.
	writes *deferredWrites
}

// evaluateBuild evaluates a row. With writes set it stores nothing and
// records what a build stores along the way in writes instead.
func (s *Service) evaluateBuild(ctx context.Context, row *specRow, viewerAirBuild bool, writes *deferredWrites) (*pendingBuild, error) {
	started := time.Now()
	persist := writes == nil
	if writes != nil {
		ctx = withDeferredWrites(ctx, writes)
	}
	var prior []core.RatingKey
	if row.spec.ReleaseMode == "upcoming" || row.spec.ReleaseMode == "mixed" {
		keys, _, err := s.loadMembers(ctx, row.id)
		if err != nil {
			return nil, err
		}
		catKeys, _ := splitPluginKeys(keys)
		titles, err := loadCollectionTitles(ctx, s.db, catKeys)
		if err != nil {
			return nil, err
		}
		for _, title := range titles {
			// Refresh former placeholders even after their scheduled date passes.
			// Already-released members of a mixed collection do not depend on
			// upcoming metadata refresh availability or consume its budget.
			if title.Released.IsZero() || title.Released.After(row.lastBuilt) {
				prior = append(prior, title.Key)
			}
		}
	}
	res, err := s.evaluate(ctx, row.spec, evalOptions{seed: row.spec.Name, persist: persist, prior: prior, boundAirFetch: viewerAirBuild})
	if err != nil {
		return nil, err
	}
	if res.partialList != "" && (!row.lastBuilt.IsZero() || len(res.keys) == 0) {
		return nil, &partialListError{msg: res.partialList}
	}
	// A useful partial list can seed a collection. saveBuildWithRefs checks
	// last_built_at in the write transaction before publishing it.
	if res.rulesIncomplete {
		if pluginAddonID(row.spec) == "" {
			s.log.Warn("collections: rule lookup failed", "id", row.publicID(), "warnings", res.warnings)
		}
		return nil, errIncompleteBuild
	}
	for _, w := range row.warnings {
		if strings.Contains(w, "has a damaged value and was skipped") && !slices.Contains(res.warnings, w) {
			res.warnings = append(res.warnings, w)
		}
	}
	resolved := row.rawSpec
	if !row.builtin && resolvedChanged(row.spec, res.resolved) {
		if js, err := specJSON(res.resolved); err == nil {
			resolved = js
		}
	}
	at := s.now().UTC().Truncate(time.Second)
	if res.changePos > 0 {
		// Moving date rules were evaluated at this instant. A release
		// that crosses an edge before the build commits still needs a delta.
		at = res.builtAt.UTC().Truncate(time.Second)
	}
	return &pendingBuild{row: row, res: res, resolved: resolved, started: started, at: at, writes: writes}, nil
}

// storeBuild stores an evaluated build: first what a read request's
// evaluation deferred, then the membership.
func (s *Service) storeBuild(ctx context.Context, pb *pendingBuild) (*memberSet, error) {
	row, res, resolved, started, at := pb.row, pb.res, pb.resolved, pb.started, pb.at
	if pb.writes != nil {
		if err := s.storeDeferred(ctx, pb.writes, res.builtAt); err != nil {
			return nil, err
		}
	}
	unchanged := ctx.Value(scanBuildKey{}) != nil && !freshLists(ctx) && resolved == row.rawSpec &&
		!row.lastBuilt.IsZero() && !row.partialBuild && !res.incomplete && res.partialList == "" &&
		len(res.keys) == 0 && res.itemCount() == 0 && res.hash == row.buildHash && res.changeEpoch == 0 && res.changePos == 0 &&
		s.storedEmptyBuildMatches(ctx, row, res.warnings)
	changedAt := row.changedAt
	var itemRefs []string
	var addedCount, removedCount int
	if unchanged {
		at = row.lastBuilt
	} else {
		prevKeys := s.previousBuildKeys(ctx, row)
		addedCount, removedCount = diffCollectionKeys(prevKeys, res.keys)
		var err error
		changedAt, itemRefs, err = s.saveBuildWithRefs(ctx, row.id, row.rawSpec, resolved, res.keys, res.unshared, res.itemCount(), res.warnings, res.hash, at, res.incomplete, res.partialList != "", memberSave{sortKeys: res.sortKeys, changeEpoch: res.changeEpoch, changePos: res.changePos})
		if err != nil {
			if errors.Is(err, errIncompleteBuild) && pluginAddonID(row.spec) == "" {
				s.log.Warn("collections: kept the saved build", "id", row.publicID(), "warnings", res.warnings)
			}
			return nil, err
		}
		if res.changePos > 0 {
			s.advanceDeltaConsumer(ctx, res.changeEpoch)
		}
		s.promoteMembers(ctx, res.keys)
	}
	took := time.Since(started)
	s.log.Debug("collections: built", "id", row.publicID(), "name", row.spec.Name, "items", res.itemCount(),
		"warnings", len(res.warnings), "took", took.Round(time.Millisecond))
	ms := &memberSet{keys: res.keys, itemRefs: itemRefs, personal: res.personal, personalX: res.personalX, unshared: res.unshared, spec: row.spec,
		builtAt: at, changedAt: changedAt, hash: res.hash, loadedAt: s.now(), partialBuild: res.partialList != "", unchanged: unchanged}
	changed := row.buildHash != res.hash
	if changed {
		s.notifyBuilt()
	}
	if fn := s.onRebuilt.Load(); fn != nil && *fn != nil {
		sourceKind := ""
		if len(row.spec.Sources) > 0 {
			sourceKind = row.spec.Sources[0].Kind
		}
		(*fn)(RebuildEvent{
			CollectionID:   row.publicID(),
			CollectionName: row.spec.Name,
			SourceKind:     sourceKind,
			ItemCount:      res.itemCount(),
			Added:          addedCount,
			Removed:        removedCount,
			DurationMS:     took.Milliseconds(),
		})
	}
	return ms, nil
}

func (s *Service) previousBuildKeys(ctx context.Context, row *specRow) []core.RatingKey {
	s.mu.Lock()
	var keys []core.RatingKey
	if existing := s.members[row.id]; existing != nil {
		keys = existing.keys
	}
	s.mu.Unlock()
	if keys == nil && !row.lastBuilt.IsZero() {
		keys, _, _ = s.loadMembers(ctx, row.id)
	}
	return keys
}

func diffCollectionKeys(prev, next []core.RatingKey) (added, removed int) {
	if len(prev) == 0 {
		return len(next), 0
	}
	prevSet := make(map[core.RatingKey]struct{}, len(prev))
	for _, k := range prev {
		prevSet[k] = struct{}{}
	}
	nextSet := make(map[core.RatingKey]struct{}, len(next))
	for _, k := range next {
		nextSet[k] = struct{}{}
		if _, ok := prevSet[k]; !ok {
			added++
		}
	}
	for k := range prevSet {
		if _, ok := nextSet[k]; !ok {
			removed++
		}
	}
	return added, removed
}

func resolvedChanged(a, b core.CollectionSpec) bool {
	if len(a.Sources) != len(b.Sources) {
		return false
	}
	for i := range a.Sources {
		if a.Sources[i].ID != b.Sources[i].ID || a.Sources[i].Label != b.Sources[i].Label {
			return true
		}
	}
	return false
}

// personalEntry caches a user's personal ordering of a collection.
type personalEntry struct {
	id    int64
	hash  string
	keys  []core.RatingKey
	input []core.RatingKey
	at    time.Time
}

// serve returns the members a user sees: content-rating and personal
// rules applied, personal order, limit, rotation.
func (s *Service) serve(ctx context.Context, row *specRow, user *core.User, wait bool) ([]core.RatingKey, error) {
	keys, _, err := s.serveWithMembers(ctx, row, user, wait)
	return keys, err
}

func (s *Service) serveWithMembers(ctx context.Context, row *specRow, user *core.User, wait bool) ([]core.RatingKey, *memberSet, error) {
	if _, dynamic := etherSource(row.spec); dynamic {
		items, err := s.etherRowTitles(ctx, row.view(), user)
		if err != nil {
			return nil, nil, err
		}
		keys := make([]core.RatingKey, len(items))
		for i, item := range items {
			keys[i] = item.Key
		}
		return keys, s.newMemberSet(row.spec, keys, nil, row.updatedAt, row.updatedAt, ""), nil
	}
	ms, err := s.membersFor(ctx, row, wait)
	if err != nil {
		return nil, nil, err
	}
	snap, err := s.snapshotForServe(ctx, ms.keys, includesFuture(row.spec))
	if err != nil {
		return nil, nil, err
	}
	return s.serveMembers(ctx, row, user, ms, snap), ms, nil
}

func includesFuture(spec core.CollectionSpec) bool {
	return spec.ReleaseMode == "upcoming" || spec.ReleaseMode == "mixed"
}

// withMembership pairs a header with the same build used to serve its items.
func (row *specRow) withMembership(ms *memberSet) *specRow {
	if ms == nil || ms.hash == "local-facet" {
		return row
	}
	header := *row
	header.buildHash, header.changedAt = ms.hash, ms.changedAt
	return &header
}

func (s *Service) serveMembers(ctx context.Context, row *specRow, user *core.User, ms *memberSet, snap *snapshot) []core.RatingKey {
	return s.serveMembersWithStatuses(ctx, row, user, ms, snap, nil, false)
}

func (s *Service) serveMembersWithStatuses(ctx context.Context, row *specRow, user *core.User, ms *memberSet, snap *snapshot, statuses map[core.RatingKey]core.WatchStatus, preloaded bool) []core.RatingKey {
	now := s.now()
	keys := s.membersBeforeRotation(ctx, row, user, ms, snap, statuses, preloaded, now)
	sp := ms.spec
	if rotatingCollection(sp) {
		keys = rotate(keys, sp.Rotate.Size, sp.Rotate.Every, row.publicID(), now)
	}
	return keys
}

func (s *Service) membersBeforeRotation(ctx context.Context, row *specRow, user *core.User, ms *memberSet, snap *snapshot, statuses map[core.RatingKey]core.WatchStatus, preloaded bool, now time.Time) []core.RatingKey {
	present := make([]core.RatingKey, 0, len(ms.keys))
	for _, k := range ms.keys {
		if snap.entries[k] != nil {
			present = append(present, k)
		}
	}
	keys := s.filterForUserWithStatuses(ctx, present, ms.personalRules(), user, snap, statuses, preloaded)
	if includesFuture(row.spec) {
		filtered := make([]core.RatingKey, 0, len(keys))
		for _, k := range keys {
			e := snap.entries[k]
			if e == nil {
				continue
			}
			if k.IsPluginKey() && e.released == 0 && row.spec.ReleaseMode != "upcoming" {
				filtered = append(filtered, k)
				continue
			}
			if e.released == 0 {
				continue
			}
			future := e.released > now.Unix()
			if row.spec.ReleaseMode == "upcoming" && !future {
				continue
			}
			if future && e.released > now.AddDate(0, 0, row.spec.LookaheadDays).Unix() {
				continue
			}
			filtered = append(filtered, k)
		}
		keys = filtered
	}
	return s.orderAndLimitMembers(ctx, row.id, ms.hash, ms.spec, user, keys)
}

func (s *Service) orderAndLimitMembers(ctx context.Context, id int64, hash string, sp core.CollectionSpec, user *core.User, keys []core.RatingKey) []core.RatingKey {
	if sp.Sort == "personal" && user != nil {
		keys = s.personalOrder(ctx, id, hash, user, keys, includesFuture(sp))
	}
	if sp.Limit > 0 && len(keys) > sp.Limit {
		keys = keys[:sp.Limit]
	}
	return keys
}

const personalTTL = 10 * time.Minute

// personalOrder re-ranks members by the user's taste model.
func (s *Service) personalOrder(ctx context.Context, id int64, hash string, user *core.User, keys []core.RatingKey, includeFuture bool) []core.RatingKey {
	sc := s.personalScorer()
	if sc == nil || len(keys) < 2 {
		return keys
	}
	ck := fmt.Sprintf("%d|%d", id, user.ID)
	s.mu.Lock()
	if pe, ok := s.personal[ck]; ok && pe.hash == hash && s.now().Sub(pe.at) < personalTTL && slices.Equal(pe.input, keys) {
		s.mu.Unlock()
		return pe.keys
	}
	s.mu.Unlock()
	const maxScored = 500
	head := keys
	if len(head) > maxScored {
		head = keys[:maxScored]
	}
	titles, err := s.snapshotMemberTitles(ctx, head, includeFuture)
	if err != nil {
		return keys
	}
	scores, err := sc.ScoreTitles(ctx, user, titles)
	if err != nil || len(scores) == 0 {
		return keys
	}
	pos := make(map[core.RatingKey]int, len(head))
	for i, k := range head {
		pos[k] = i
	}
	ranked := append([]core.RatingKey(nil), head...)
	sort.SliceStable(ranked, func(i, j int) bool {
		si, sj := scores[ranked[i]], scores[ranked[j]]
		if si != sj {
			return si > sj
		}
		return pos[ranked[i]] < pos[ranked[j]]
	})
	out := append(ranked, keys[len(head):]...)
	s.mu.Lock()
	if len(s.personal) > 2000 {
		s.personal = map[string]personalEntry{}
	}
	s.personal[ck] = personalEntry{id: id, hash: hash, keys: out, input: append([]core.RatingKey(nil), keys...), at: s.now()}
	s.mu.Unlock()
	return out
}

// ---------------------------------------------------------------------------
// core.Collections

// visible reports whether a user may see a collection at all.
func visible(row *specRow, user *core.User) bool {
	if row.owner != 0 {
		return user != nil && user.ID == row.owner
	}
	return true
}

func typeMatches(sp core.CollectionSpec, t core.MediaType) bool {
	if canonical, ok := canonicalPluginMediaType(string(t)); ok {
		return sp.MediaType == canonical || (sp.MediaType == MediaMixed && (len(sp.ContentScope) == 0 || slices.Contains(sp.ContentScope, "all") || slices.Contains(sp.ContentScope, canonical) || sp.HasLibraryScope() || hasPluginHandPick(sp)))
	}
	switch t {
	case "":
		return true
	case core.TypeMovie:
		return sp.MediaType == MediaMovie || sp.MediaType == MediaMixed
	case core.TypeShow:
		return sp.MediaType == MediaShow || sp.MediaType == MediaMixed
	}
	return false
}

func sectionKeys(keys []core.RatingKey, typ core.MediaType) []core.RatingKey {
	if typ == "" {
		return keys
	}
	out := make([]core.RatingKey, 0, len(keys))
	for _, key := range keys {
		if typ == core.TypeMovie && key.Kind() == core.KindMovie || typ == core.TypeShow && key.Kind() == core.KindShow {
			out = append(out, key)
		}
	}
	return out
}

func (s *Service) collectionFor(ctx context.Context, row *specRow, user *core.User, t core.MediaType, keys []core.RatingKey) core.Collection {
	return s.collectionWithArt(ctx, row, t, keys, nil)
}

func (s *Service) collectionWithArt(ctx context.Context, row *specRow, t core.MediaType, keys []core.RatingKey, art map[core.RatingKey]core.Title) core.Collection {
	if row.spec.MediaType == MediaMixed && t != "" {
		keys = s.sectionKeysFor(ctx, keys, t)
	}
	c := core.Collection{PreviewOnFocus: row.spec.PreviewOnFocus, RankedTop10: row.spec.RankedTop10, Key: row.key(), Title: row.spec.Name, SortTitle: strings.TrimSpace(row.spec.SortTitle), Summary: row.spec.Description, Kind: "smart",
		MemberLimit: row.spec.Limit, Folder: row.spec.Folder, OwnerUserID: row.owner, CreatedAt: row.createdAt, ChildCount: len(keys), Upcoming: row.spec.ReleaseMode == "upcoming" || row.spec.ReleaseMode == "mixed",
		SharedCatalogueMembers: row.sharedCatalogueMembers()}
	if !row.spec.WatchOrder && !row.spec.SortDesc && !rotatingCollection(row.spec) {
		c.Sort = core.SortOrder(row.spec.Sort)
	}
	if c.RankedTop10 {
		c.ChildCount = min(c.ChildCount, 10)
	}
	if row.spec.MediaType == MediaMixed && t != "" {
		c.Key = s.sectionCollectionKey(ctx, c.Key, t)
	}
	if row.builtin {
		c.Kind = "trending"
	}
	switch row.spec.MediaType {
	case MediaMovie:
		c.Type = core.TypeMovie
	case MediaShow:
		c.Type = core.TypeShow
	default:
		c.Type = t
		if c.Type == "" && isPluginMediaType(row.spec.MediaType) {
			c.Type = core.MediaType(row.spec.MediaType)
		}
	}
	if c.Type != "" && core.RequestedCollectionListOptions(ctx).CountOnly {
		return c
	}
	if row.spec.Artwork.Mode == "custom" && row.spec.Artwork.URL != "" {
		u := row.spec.Artwork.URL
		c.PosterPath = u
		c.BackdropPath = u
	}
	if row.spec.Artwork.Mode == "" || row.spec.Artwork.Mode == "auto" {
		applyNetworkArtwork(&c, s.networkCollectionArtwork(ctx, row.spec))
	}
	if (c.PosterPath == "" || c.BackdropPath == "" || c.Type == "") && len(keys) > 0 {
		head := keys[:min(len(keys), 4)]
		var ts []core.Title
		if art == nil {
			ts, _ = s.artSummaryTitles(ctx, head)
		} else {
			for _, key := range head {
				if title, ok := art[key]; ok {
					ts = append(ts, title)
				}
			}
		}
		for _, mt := range ts {
			if c.Type == "" {
				if mt.ContentKind != "" {
					c.Type = core.MediaType(mt.ContentKind)
				} else {
					c.Type = mt.Type
				}
			}
			if c.PosterPath == "" && mt.PosterPath != "" {
				c.PosterPath = mt.PosterPath
			}
			if c.BackdropPath == "" && mt.BackdropPath != "" {
				c.BackdropPath = mt.BackdropPath
			}
			if c.PosterPath != "" && c.BackdropPath != "" {
				break
			}
		}
	}
	if c.Type == "" {
		c.Type = core.TypeMovie
	}
	c.UpdatedAt = row.stamp()
	c.MembershipRevision = row.buildHash
	return c
}

// List returns the collections a user sees in a section's Collections tab:
// owner collections targeted at them, built-ins, and TMDB franchises.
func (s *Service) List(ctx context.Context, user *core.User, t core.MediaType) ([]core.Collection, error) {
	return s.list(ctx, user, t, true, nil)
}

// ListOwned is List without the derived movie franchises.
func (s *Service) ListOwned(ctx context.Context, user *core.User, t core.MediaType) ([]core.Collection, error) {
	return s.list(ctx, user, t, false, nil)
}

// ListOwnedMatching avoids resolving members for specs that cannot match
// the caller's title search.
func (s *Service) ListOwnedMatching(ctx context.Context, user *core.User, typ core.MediaType, foldedName string, match func(string) bool) ([]core.Collection, error) {
	rows, err := s.loadNameCandidates(ctx, foldedName)
	if err != nil {
		return nil, err
	}
	return s.listFromSpecs(ctx, user, typ, false, match, rows)
}

// ListPage returns one page [offset, offset+limit) of a section's Collections
// tab along with the total count, without materializing every TMDB franchise.
// A zero limit returns no items with the total count (for Plex Size=0 probes).
func (s *Service) ListPage(ctx context.Context, user *core.User, t core.MediaType, offset, limit int) ([]core.Collection, int, error) {
	return s.ListPageAdjusted(ctx, user, t, offset, limit, nil)
}

// ListPageAdjusted applies release-scope corrections to collection exceptions
// before offset and total are calculated. The adjustment must leave ordinary
// persisted collections and franchises unchanged.
func (s *Service) ListPageAdjusted(ctx context.Context, user *core.User, t core.MediaType, offset, limit int, adjust func([]core.Collection) []core.Collection) ([]core.Collection, int, error) {
	if offset < 0 {
		offset = 0
	}
	if limit < 0 {
		limit = 500
	}
	if order := core.RequestedCollectionOrder(ctx); order.Mode.Valid() && order.Mode != core.CollectionOrderExisting && order.Mode != core.CollectionOrderCustom {
		all, err := s.List(ctx, user, t)
		if err != nil {
			return nil, 0, err
		}
		if adjust != nil {
			all = adjust(all)
		}
		start := min(offset, len(all))
		return all[start : start+min(limit, len(all)-start)], len(all), nil
	}
	out, ownedN, handled, err := s.indexedOwnedCollections(ctx, user, t, nil, offset, limit, nil, adjust)
	if err != nil {
		return nil, 0, err
	}
	if !handled {
		owned, err := s.list(ctx, user, t, false, nil)
		if err != nil {
			return nil, 0, err
		}
		if adjust != nil {
			owned = adjust(owned)
		}
		ownedN = len(owned)
		if limit > 0 && offset < ownedN {
			out = owned[offset:min(offset+limit, ownedN)]
		}
	}
	hideFranchises := s.catCfg != nil && s.catCfg().HideFranchiseCollections
	if hideFranchises || (t != "" && t != core.TypeMovie) {
		return out, ownedN, nil
	}
	frOffset := max(0, offset-ownedN)
	frNeed := limit - len(out)
	if user == nil || user.MaxContentRating == "" {
		frTotal, err := s.mirror.FranchiseTotal(ctx)
		if err != nil {
			s.log.Debug("collections: franchise total unavailable", "err", err)
			return out, ownedN, nil
		}
		if frNeed > 0 && frOffset < frTotal {
			fr, err := s.mirror.FranchisesPage(ctx, frOffset, frNeed)
			if err != nil {
				s.log.Debug("collections: franchise page unavailable", "err", err)
			} else {
				out = append(out, fr...)
			}
		}
		return out, ownedN + frTotal, nil
	}
	level := contentrating.EnforceLevelOf(user.MaxContentRating)
	if level == contentrating.Unrated {
		return out, ownedN, nil
	}
	if frOffset > 0 {
		if frTotal, err := s.mirror.FranchiseTotal(ctx); err == nil && frOffset >= frTotal {
			return out, ownedN + frTotal, nil
		}
	}
	target := frOffset + frNeed + 1
	batchSize := min(max(frNeed*2, 128), 400)
	afterCount, afterID := 0, 0
	matched := 0
	hasMore := false
	for {
		batch, err := s.mirror.FranchisesCursor(ctx, afterCount, afterID, batchSize)
		if err != nil {
			s.log.Debug("collections: franchise cursor unavailable", "err", err)
			return out, ownedN + matched, nil
		}
		if len(batch) == 0 {
			break
		}
		ids := make([]int, len(batch))
		for i, c := range batch {
			ids[i] = int(c.Key.TMDB())
		}
		last := batch[len(batch)-1]
		afterCount, afterID = last.ChildCount, int(last.Key.TMDB())
		counts, err := s.mirror.FranchiseRatedCountsBatch(ctx, int(level), ids)
		if err != nil {
			s.log.Debug("collections: franchise rated counts unavailable", "err", err)
			return out, ownedN + matched, nil
		}
		for _, c := range batch {
			n := counts[c.Key.TMDB()]
			if n <= 0 {
				continue
			}
			c.ChildCount = n
			if matched >= frOffset && len(out) < limit {
				out = append(out, c)
			}
			matched++
			if matched >= target {
				hasMore = true
				break
			}
		}
		if hasMore || len(batch) < batchSize {
			break
		}
	}
	total := ownedN + matched
	if hasMore {
		total = ownedN + frOffset + (len(out) - max(0, min(ownedN, offset+limit)-min(ownedN, offset))) + 1
		if total < ownedN+matched {
			total = ownedN + matched
		}
	}
	return out, total, nil
}

func (s *Service) list(ctx context.Context, user *core.User, t core.MediaType, withFranchises bool, match func(string) bool) ([]core.Collection, error) {
	rows, err := s.loadRows(ctx)
	if err != nil {
		return nil, err
	}
	return s.listFromSpecs(ctx, user, t, withFranchises, match, rows)
}

func (s *Service) listFromSpecs(ctx context.Context, user *core.User, t core.MediaType, withFranchises bool, match func(string) bool, rows []*specRow) ([]core.Collection, error) {
	out := []core.Collection{}
	deadline := time.Now().Add(2 * time.Second)
	// Built-ins first, as Plex has always listed them.
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].builtin && !rows[j].builtin })
	listOne := func(row *specRow) {
		if col, ok := s.listCollection(ctx, user, t, row, deadline); ok {
			out = append(out, col)
		}
	}
	var batch []*specRow
	flush := func() {
		if len(batch) == 0 {
			return
		}
		bctx, cancel := context.WithDeadline(ctx, deadline.Add(3*time.Second))
		cols, err := s.collectionHeaders(bctx, batch, user, t)
		cancel()
		if err == nil {
			for _, col := range cols {
				if col.ChildCount > 0 {
					out = append(out, col)
				}
			}
		} else {
			for _, row := range batch {
				listOne(row)
			}
		}
		batch = batch[:0]
	}
	for _, row := range rows {
		if !visible(row, user) || !row.spec.BrowseInApps || !typeMatches(row.spec, t) || match != nil && !match(row.spec.Name) {
			continue
		}
		if !row.lastBuilt.IsZero() && row.buildHash != "" && row.spec.Refresh != RefreshLive {
			batch = append(batch, row)
			if len(batch) == 100 {
				flush()
			}
			continue
		}
		flush()
		listOne(row)
	}
	flush()

	order, err := s.tabOrder(ctx)
	if err != nil {
		return nil, err
	}
	if order.Mode != core.CollectionOrderExisting {
		if err := s.OrderCollectionHeaders(core.WithCollectionOrder(ctx, order), out); err != nil {
			return nil, err
		}
	}
	for _, ephemeral := range s.listEphemeral(user, t) {
		if match == nil || match(ephemeral.Title) {
			out = append(out, ephemeral)
		}
	}
	hideFranchises := s.catCfg != nil && s.catCfg().HideFranchiseCollections
	if withFranchises && !hideFranchises && (t == "" || t == core.TypeMovie) {
		fr, err := s.listFranchises(ctx, user)
		if err == nil {
			out = append(out, fr...)
		} else {
			s.log.Debug("collections: franchise list unavailable", "err", err)
		}
	}
	core.SortCollectionHeaders(out, core.RequestedCollectionOrder(ctx))
	return out, nil
}

func (s *Service) listCollection(ctx context.Context, user *core.User, t core.MediaType, row *specRow, deadline time.Time) (core.Collection, bool) {
	wait := row.spec.Refresh == RefreshLive || time.Now().Before(deadline)
	bctx, cancel := context.WithDeadline(ctx, deadline.Add(3*time.Second))
	keys, ms, err := s.serveWithMembers(bctx, row, user, wait)
	cancel()
	if err != nil {
		if !errors.Is(err, errNotBuilt) {
			s.log.Debug("collections: list", "id", row.publicID(), "err", err)
		}
		return core.Collection{}, false
	}
	if len(keys) == 0 {
		return core.Collection{}, false
	}
	if row.spec.MediaType == MediaMixed && t != "" && len(s.sectionKeysFor(ctx, keys, t)) == 0 {
		return core.Collection{}, false
	}
	return s.collectionFor(ctx, row.withMembership(ms), user, t, keys), true
}

// Get returns one collection by key.
func (s *Service) Get(ctx context.Context, user *core.User, key core.RatingKey) (*core.Collection, error) {
	if key.IsHomeNetwork() {
		cards, err := s.CollectionCardHeaders(ctx, user, []core.RatingKey{key})
		if card := cards[key]; card != nil || err != nil {
			return card, err
		}
		return nil, core.ErrNotFound
	}
	base, section := s.collectionSection(ctx, key)
	if key.IsEphemeral() {
		return s.getEphemeral(ctx, user, key)
	}
	switch key.Kind() {
	case core.KindCollection:
		return s.getFranchise(ctx, user, key)
	case core.KindSmart:
		row, err := s.rowByKey(ctx, base)
		if err != nil {
			return nil, err
		}
		if !visible(row, user) || section != "" && (row.spec.MediaType != MediaMixed || !typeMatches(row.spec, section)) {
			return nil, core.ErrNotFound
		}
		keys, ms, err := s.serveWithMembers(ctx, row, user, true)
		if err != nil {
			return nil, err
		}
		c := s.collectionFor(ctx, row.withMembership(ms), user, section, keys)
		return &c, nil
	}
	return nil, core.ErrNotFound
}

// Items returns a page of a collection's titles as the user sees them.
func (s *Service) Items(ctx context.Context, user *core.User, key core.RatingKey, offset, limit int) (core.Page, error) {
	base, section := s.collectionSection(ctx, key)
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	if key.IsHomeNetwork() {
		_, window, err := s.networkWindow(ctx, user, key)
		if err != nil {
			return core.Page{}, err
		}
		start := min(offset, len(window))
		keys := make([]core.RatingKey, 0, min(limit, len(window)-start))
		for _, t := range window[start:pageEnd(start, limit, len(window))] {
			keys = append(keys, t.Key)
		}
		items, err := s.memberTitles(ctx, keys, false)
		return core.Page{Items: items, Total: len(window)}, err
	}
	if key.IsEphemeral() {
		return s.ephemeralItems(ctx, user, key, offset, limit)
	}
	switch key.Kind() {
	case core.KindCollection:
		return s.franchiseItems(ctx, user, key, offset, limit)
	case core.KindSmart:
		row, err := s.rowByKey(ctx, base)
		if err != nil {
			return core.Page{}, err
		}
		if !visible(row, user) || section != "" && row.spec.MediaType != MediaMixed {
			return core.Page{}, core.ErrNotFound
		}
		if _, dynamic := etherSource(row.spec); dynamic {
			items, err := s.etherRowTitles(ctx, row.view(), user)
			if err != nil {
				return core.Page{}, err
			}
			if section != "" {
				items = slices.DeleteFunc(items, func(title core.Title) bool {
					return title.Type != section && !(section == core.TypeShow && (title.Type == core.TypeEpisode || title.Type == core.TypeSeason))
				})
			}
			total := len(items)
			start := min(offset, total)
			return core.Page{Items: items[start:pageEnd(start, limit, total)], Total: total}, nil
		}
		keys, err := s.serve(ctx, row, user, true)
		if err != nil {
			return core.Page{}, err
		}
		keys = s.sectionKeysFor(ctx, keys, section)
		upcoming := row.spec.ReleaseMode == "upcoming" || row.spec.ReleaseMode == "mixed"
		total := len(keys)
		if offset >= total {
			return core.Page{Items: []core.Title{}, Total: total}, nil
		}
		pageKeys := keys[offset:pageEnd(offset, limit, total)]
		items, err := s.memberTitles(ctx, pageKeys, upcoming)
		if err != nil {
			return core.Page{}, err
		}
		if len(items) < len(pageKeys) {
			// The mirror changed after the serving snapshot. Reconcile the
			// offset space before refilling so later pages don't repeat cards.
			keys, err = s.validMemberKeys(ctx, keys, upcoming)
			if err != nil {
				return core.Page{}, err
			}
			total = len(keys)
			start := min(offset, total)
			items, err = s.memberTitles(ctx, keys[start:pageEnd(start, limit, total)], upcoming)
			if err != nil {
				return core.Page{}, err
			}
		}
		return core.Page{Items: items, Total: total}, nil
	}
	return core.Page{}, core.ErrNotFound
}

// CollectionSelectionRows supplies lightweight admission facts for a retained
// collection grid. The frontend can freeze discovery and count the admitted
// members without loading credits or aired counts for every series.
func (s *Service) CollectionSelectionRows(ctx context.Context, user *core.User, key core.RatingKey) ([]core.Title, bool, error) {
	row, err := s.selectionRow(ctx, key)
	if err != nil || row == nil {
		return nil, row != nil, err
	}
	if !visible(row, user) {
		return nil, true, core.ErrNotFound
	}
	keys, err := s.serve(ctx, row, user, true)
	if err != nil {
		return nil, true, err
	}
	_, section := s.collectionSection(ctx, key)
	items, err := s.serveMemberTitles(ctx, s.sectionKeysFor(ctx, keys, section), false)
	return items, true, err
}

func (s *Service) selectionRow(ctx context.Context, key core.RatingKey) (*specRow, error) {
	if key.Kind() != core.KindSmart || key.IsEphemeral() {
		return nil, nil
	}
	base, section := s.collectionSection(ctx, key)
	row, err := s.rowByKey(ctx, base)
	if err != nil {
		return nil, err
	}
	if section != "" && row.spec.MediaType != MediaMixed {
		return nil, core.ErrNotFound
	}
	if _, dynamic := etherSource(row.spec); dynamic || includesFuture(row.spec) {
		return nil, nil
	}
	return row, nil
}

// CollectionSelectionDetails adds full presentation facts for a selected
// window while keeping the retained order and its discovery decisions.
func (s *Service) CollectionSelectionDetails(ctx context.Context, key core.RatingKey, page []core.Title) ([]core.Title, error) {
	row, err := s.selectionRow(ctx, key)
	if err != nil || row == nil || len(page) == 0 {
		return page, err
	}
	keys := make([]core.RatingKey, len(page))
	for i := range page {
		keys[i] = page[i].Key
	}
	return s.memberTitles(ctx, keys, false)
}

// CheckMembers verifies that key is visible to user and that every key in want
// belongs to the collection's first scanLimit served items, without hydrating
// full item metadata (credits, keywords, aired counts).
func (s *Service) CheckMembers(ctx context.Context, user *core.User, key core.RatingKey, want []core.RatingKey, scanLimit int) (*core.Collection, bool, error) {
	if len(want) == 0 || scanLimit <= 0 {
		return nil, false, nil
	}
	wantSet := make(map[core.RatingKey]bool, len(want))
	wantList := make([]core.RatingKey, 0, len(want))
	for _, k := range want {
		if !wantSet[k] {
			wantSet[k] = true
			wantList = append(wantList, k)
		}
	}
	if key.Kind() == core.KindCollection && core.DetailCollectionPolicy(ctx) {
		if stored, ok := s.cat.(interface {
			DetailCollection(context.Context, *core.User, int64) (string, []core.Title, error)
		}); ok {
			name, items, err := stored.DetailCollection(ctx, user, key.TMDB())
			if err != nil {
				return nil, false, err
			}
			for _, title := range filterTitlesByRating(items, user) {
				delete(wantSet, title.Key)
			}
			return &core.Collection{Key: key, Title: name, Kind: "franchise", Type: core.TypeMovie}, len(wantSet) == 0, nil
		}
	}
	if key.IsHomeNetwork() {
		card, titles, err := s.networkWindow(ctx, user, key)
		if err != nil {
			return nil, false, err
		}
		for _, title := range titles[:min(len(titles), scanLimit)] {
			delete(wantSet, title.Key)
		}
		return &card, len(wantSet) == 0, nil
	}
	base, section := s.collectionSection(ctx, key)
	if key.IsEphemeral() {
		e, ok := s.vibeReg().get(key, s.now())
		if !ok || e.owner != vibeOwner(user) {
			return nil, false, core.ErrNotFound
		}
		if e.promoted != 0 {
			return s.CheckMembers(ctx, user, e.promoted, wantList, scanLimit)
		}
		c, err := s.getEphemeral(ctx, user, key)
		if err != nil {
			return nil, false, err
		}
		for offset := 0; offset < scanLimit; {
			page, err := s.ephemeralItems(ctx, user, key, offset, 100)
			if err != nil {
				return c, false, err
			}
			for _, it := range page.Items {
				delete(wantSet, it.Key)
			}
			if len(wantSet) == 0 {
				return c, true, nil
			}
			if len(page.Items) == 0 {
				return c, false, nil
			}
			offset += len(page.Items)
			if offset >= page.Total {
				return c, false, nil
			}
		}
		return c, false, nil
	}
	switch key.Kind() {
	case core.KindCollection:
		c, err := s.getFranchise(ctx, user, key)
		if err != nil {
			return nil, false, err
		}
		_, items, err := s.cat.Collection(ctx, key.TMDB())
		if err != nil {
			return c, false, err
		}
		items = filterTitlesByRating(items, user)
		sort.SliceStable(items, func(i, j int) bool { return items[i].Released.Before(items[j].Released) })
		limit := min(len(items), scanLimit)
		for _, it := range items[:limit] {
			delete(wantSet, it.Key)
		}
		return c, len(wantSet) == 0, nil
	case core.KindSmart:
		row, err := s.rowByKey(ctx, base)
		if err != nil {
			return nil, false, err
		}
		if !visible(row, user) || section != "" && (row.spec.MediaType != MediaMixed || !typeMatches(row.spec, section)) {
			return nil, false, core.ErrNotFound
		}
		keys, ms, err := s.serveWithMembers(ctx, row, user, true)
		if err != nil {
			return nil, false, err
		}
		c := s.collectionFor(ctx, row.withMembership(ms), user, section, keys)
		keys = s.sectionKeysFor(ctx, keys, section)
		inServed := make(map[core.RatingKey]bool, len(keys))
		for _, k := range keys {
			inServed[k] = true
		}
		for _, k := range wantList {
			if !inServed[k] {
				return &c, false, nil
			}
		}
		upcoming := row.spec.ReleaseMode == "upcoming" || row.spec.ReleaseMode == "mixed"
		if len(keys) <= scanLimit {
			valid, err := s.validMemberKeys(ctx, wantList, upcoming)
			if err != nil {
				return &c, false, err
			}
			return &c, len(valid) == len(wantList), nil
		}
		valid, err := s.validMemberKeys(ctx, keys, upcoming)
		if err != nil {
			return &c, false, err
		}
		for _, k := range valid[:min(len(valid), scanLimit)] {
			delete(wantSet, k)
		}
		return &c, len(wantSet) == 0, nil
	}
	return nil, false, core.ErrNotFound
}

// CheckMembersBatch evaluates multiple collections for one policy pass in
// bounded queries: one collections_specs query for all smart collections and
// at most two validMemberKeys queries across all wanted title keys. When
// want[key] is empty, the returned map still carries the visible collection
// header for visibility checks (matched[key] stays false).
func (s *Service) CheckMembersBatch(ctx context.Context, user *core.User, keys []core.RatingKey, want map[core.RatingKey][]core.RatingKey, scanLimit int) (map[core.RatingKey]*core.Collection, map[core.RatingKey]bool, error) {
	cols := make(map[core.RatingKey]*core.Collection, len(keys))
	matched := make(map[core.RatingKey]bool, len(keys))
	if len(keys) == 0 {
		return cols, matched, nil
	}
	seenKey := make(map[core.RatingKey]bool, len(keys))
	uniqueKeys := make([]core.RatingKey, 0, len(keys))
	var smartIDs []int64
	var networkKeys []core.RatingKey
	for _, k := range keys {
		if k == 0 || seenKey[k] {
			continue
		}
		seenKey[k] = true
		if k.IsHomeNetwork() && (len(want[k]) == 0 || scanLimit <= 0) {
			networkKeys = append(networkKeys, k)
			continue
		}
		uniqueKeys = append(uniqueKeys, k)
		base, _ := k.CollectionSection()
		if !k.IsEphemeral() && base.Kind() == core.KindSmart {
			smartIDs = append(smartIDs, base.TMDB())
		}
	}
	if len(networkKeys) > 0 {
		cards, err := s.CollectionCardHeaders(ctx, user, networkKeys)
		if err != nil {
			return nil, nil, err
		}
		maps.Copy(cols, cards)
	}
	rowsByID, err := s.rowsByIDs(ctx, smartIDs)
	if err != nil {
		return nil, nil, err
	}
	if len(want) == 0 || scanLimit <= 0 {
		bySection := make(map[core.MediaType][]*specRow)
		for _, key := range uniqueKeys {
			base, section := s.collectionSection(ctx, key)
			if key.IsEphemeral() || base.Kind() != core.KindSmart {
				if c, err := s.Get(ctx, user, key); err == nil && c != nil {
					cols[key] = c
				}
				continue
			}
			row := rowsByID[base.TMDB()]
			if row == nil || !visible(row, user) || section != "" && (row.spec.MediaType != MediaMixed || !typeMatches(row.spec, section)) {
				continue
			}
			if _, dynamic := etherSource(row.spec); dynamic {
				// Header-only policy checks (want == nil) only inspect collection
				// ownership and media type; avoid re-running the live row generator.
				c := s.collectionWithArt(ctx, row, section, nil, nil)
				cols[c.Key] = &c
				continue
			}
			bySection[section] = append(bySection[section], row)
		}
		for section, rows := range bySection {
			headers, err := s.collectionHeaders(ctx, rows, user, section)
			if err != nil {
				return nil, nil, err
			}
			for i := range headers {
				cols[headers[i].Key] = &headers[i]
			}
		}
		return cols, matched, nil
	}
	// Load native collection membership and its title facts in sets before
	// walking individual proofs. Plugin and live specifications retain their
	// existing per-source serving path.
	var persisted []*specRow
	persistedIndex := make(map[int64]int)
	for _, key := range uniqueKeys {
		base, section := s.collectionSection(ctx, key)
		if key.IsEphemeral() || base.Kind() != core.KindSmart {
			continue
		}
		row := rowsByID[base.TMDB()]
		if row == nil || !visible(row, user) || !persistedNativeMembers(row) ||
			section != "" && (row.spec.MediaType != MediaMixed || !typeMatches(row.spec, section)) {
			continue
		}
		if _, exists := persistedIndex[row.id]; !exists {
			persistedIndex[row.id] = len(persisted)
			persisted = append(persisted, row)
		}
	}
	var batchedKeys [][]core.RatingKey
	var batchedMembers []*memberSet
	var art map[core.RatingKey]core.Title
	if len(persisted) > 0 {
		batchedKeys, batchedMembers, err = s.servedMembersBatch(ctx, persisted, user)
		if err != nil {
			// Keep per-collection recovery when the shared read fails.
			batchedKeys, batchedMembers = nil, nil
		} else {
			var heads []core.RatingKey
			for _, key := range uniqueKeys {
				base, section := s.collectionSection(ctx, key)
				if index, ok := persistedIndex[base.TMDB()]; ok && base.Kind() == core.KindSmart && !key.IsEphemeral() {
					served := s.sectionKeysFor(ctx, batchedKeys[index], section)
					heads = append(heads, served[:min(len(served), 4)]...)
				}
			}
			titles, err := s.artSummaryTitles(ctx, heads)
			if err == nil {
				art = make(map[core.RatingKey]core.Title, len(titles))
				for _, title := range titles {
					art[title.Key] = title
				}
			}
		}
	}
	type pendingSmart struct {
		key         core.RatingKey
		wantList    []core.RatingKey
		prefix      []core.RatingKey
		deduplicate bool
		upcoming    bool
	}
	var pending []pendingSmart
	var regularWant, upcomingWant []core.RatingKey
	seenRegular := map[core.RatingKey]bool{}
	seenUpcoming := map[core.RatingKey]bool{}
	for _, key := range uniqueKeys {
		base, section := s.collectionSection(ctx, key)
		w := want[key]
		if key.IsEphemeral() || base.Kind() != core.KindSmart {
			if len(w) > 0 && scanLimit > 0 {
				c, ok, err := s.CheckMembers(ctx, user, key, w, scanLimit)
				if err == nil && c != nil {
					cols[key] = c
					matched[key] = ok
				}
			} else if c, err := s.Get(ctx, user, key); err == nil && c != nil {
				cols[key] = c
			}
			continue
		}
		row := rowsByID[base.TMDB()]
		if row == nil || !visible(row, user) || section != "" && (row.spec.MediaType != MediaMixed || !typeMatches(row.spec, section)) {
			continue
		}
		var served []core.RatingKey
		var ms *memberSet
		var cardArt map[core.RatingKey]core.Title
		if index, ok := persistedIndex[row.id]; ok && batchedMembers != nil {
			served, ms, cardArt = batchedKeys[index], batchedMembers[index], art
			if ms == nil {
				continue
			}
		} else {
			var err error
			served, ms, err = s.serveWithMembers(ctx, row, user, true)
			if err != nil {
				continue
			}
		}
		c := s.collectionWithArt(ctx, row.withMembership(ms), section, served, cardArt)
		cols[key] = &c
		if len(w) == 0 || scanLimit <= 0 {
			continue
		}
		served = s.sectionKeysFor(ctx, served, section)
		inServed := make(map[core.RatingKey]bool, len(served))
		for _, k := range served {
			inServed[k] = true
		}
		wantSet := make(map[core.RatingKey]bool, len(w))
		wantList := make([]core.RatingKey, 0, len(w))
		allInServed := true
		for _, k := range w {
			if !inServed[k] {
				allInServed = false
				break
			}
			if !wantSet[k] {
				wantSet[k] = true
				wantList = append(wantList, k)
			}
		}
		if !allInServed || len(wantList) == 0 {
			continue
		}
		upcoming := row.spec.ReleaseMode == "upcoming" || row.spec.ReleaseMode == "mixed"
		proof := pendingSmart{key: key, wantList: wantList, upcoming: upcoming}
		check := wantList
		if len(served) > scanLimit {
			// Membership in the served prefix depends on all valid predecessors.
			// Share their validity read with the other rows in the same release mode.
			proof.prefix = served
			check = served
			proof.deduplicate = slices.ContainsFunc(served, core.RatingKey.IsPluginKey)
		}
		pending = append(pending, proof)
		for _, k := range check {
			if upcoming {
				if !seenUpcoming[k] {
					seenUpcoming[k] = true
					upcomingWant = append(upcomingWant, k)
				}
			} else if !seenRegular[k] {
				seenRegular[k] = true
				regularWant = append(regularWant, k)
			}
		}
	}
	validRegular := map[core.RatingKey]bool{}
	if len(regularWant) > 0 {
		valid, err := s.validMemberKeys(ctx, regularWant, false)
		if err != nil {
			return nil, nil, err
		}
		for _, k := range valid {
			validRegular[k] = true
		}
	}
	validUpcoming := map[core.RatingKey]bool{}
	if len(upcomingWant) > 0 {
		valid, err := s.validMemberKeys(ctx, upcomingWant, true)
		if err != nil {
			return nil, nil, err
		}
		for _, k := range valid {
			validUpcoming[k] = true
		}
	}
	for _, p := range pending {
		set := validRegular
		if p.upcoming {
			set = validUpcoming
		}
		if p.prefix != nil {
			prefix := make(map[core.RatingKey]bool)
			count := 0
			for _, k := range p.prefix {
				if !set[k] || p.deduplicate && prefix[k] {
					continue
				}
				prefix[k] = true
				count++
				if count == scanLimit {
					break
				}
			}
			set = prefix
		}
		ok := true
		for _, k := range p.wantList {
			if !set[k] {
				ok = false
				break
			}
		}
		matched[p.key] = ok
	}
	return cols, matched, nil
}

func (s *Service) AllowsPlaceholders(ctx context.Context, user *core.User, collection core.RatingKey, device string) bool {
	collection, _ = collection.CollectionSection()
	if collection.Kind() != core.KindSmart || collection.IsEphemeral() {
		return false
	}
	row, err := s.rowByKey(ctx, collection)
	return err == nil && visible(row, user) && (row.spec.ReleaseMode == "upcoming" || row.spec.ReleaseMode == "mixed")
}

func (s *Service) Placeholder(ctx context.Context, user *core.User, collection, key core.RatingKey, device string) (*core.Title, error) {
	if key.IsPluginKey() {
		return nil, core.ErrNotFound
	}
	var section core.MediaType
	collection, section = s.collectionSection(ctx, collection)
	if section != "" && len(s.sectionKeysFor(ctx, []core.RatingKey{key}, section)) == 0 {
		return nil, core.ErrNotFound
	}
	if collection.Kind() != core.KindSmart || collection.IsEphemeral() {
		return nil, core.ErrNotFound
	}
	row, err := s.rowByKey(ctx, collection)
	if err != nil || !visible(row, user) || (row.spec.ReleaseMode != "upcoming" && row.spec.ReleaseMode != "mixed") {
		return nil, core.ErrNotFound
	}
	keys, err := s.serve(ctx, row, user, true)
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		if k == key {
			titles, err := loadCollectionTitles(ctx, s.db, []core.RatingKey{k})
			if err != nil {
				return nil, err
			}
			if len(titles) == 1 && !titles[0].Released.IsZero() && titles[0].Released.After(s.now()) {
				return &titles[0], nil
			}
		}
	}
	return nil, core.ErrNotFound
}

func (s *Service) FindPlaceholder(ctx context.Context, user *core.User, key core.RatingKey, device string) (*core.Title, core.RatingKey, error) {
	if key.IsPluginKey() {
		return nil, 0, core.ErrNotFound
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT m.spec_id FROM collections_members m JOIN collections_specs s ON s.id=m.spec_id WHERE m.key=? AND s.browse_mode<>0 ORDER BY m.spec_id LIMIT 256`, int64(key))
	if err != nil {
		return nil, 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, 0, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, 0, err
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		ck := core.SmartKey(id)
		t, err := s.Placeholder(ctx, user, ck, key, device)
		if err == nil {
			return t, ck, nil
		}
		if !errors.Is(err, core.ErrNotFound) {
			return nil, 0, err
		}
	}
	return nil, 0, core.ErrNotFound
}

// CreateSmart persists a filter-based smart collection (core.Filter) as a spec.
// OwnerUserID 0 = server-wide; otherwise only that user sees it.
func (s *Service) CreateSmart(ctx context.Context, c core.Collection) (*core.Collection, error) {
	if c.Title == "" {
		return nil, fmt.Errorf("collections: smart collection needs a title")
	}
	if c.Filter == nil {
		return nil, fmt.Errorf("collections: smart collection needs a filter")
	}
	if c.Filter.Group != nil {
		return nil, fmt.Errorf("collections: grouped smart collection filters are not supported")
	}
	sp := specFromFilter(c)
	if err := Validate(&sp); err != nil {
		return nil, err
	}
	row, err := s.insertRow(ctx, sp, c.OwnerUserID)
	if err != nil {
		return nil, err
	}
	// Build on create, so opening it reads a saved build.
	bctx, cancel := context.WithTimeout(ctx, s.buildBudget)
	if _, err := s.build(bctx, row); err != nil {
		s.log.Debug("collections: initial build did not finish", "id", row.publicID(), "err", err)
	}
	cancel()
	out := c
	out.Key = row.key()
	out.Kind = "smart"
	if out.Type == "" {
		out.Type = c.Filter.Type
	}
	if out.Sort == "" {
		out.Sort = core.SortPopularity
	}
	f := *c.Filter
	out.Filter = &f
	return &out, nil
}

// DeleteSmart removes an owner or user collection. Built-ins and
// franchises cannot be deleted.
func (s *Service) DeleteSmart(ctx context.Context, key core.RatingKey) error {
	row, err := s.rowByKey(ctx, key)
	if err != nil {
		return err
	}
	if row.builtin {
		return core.ErrNotFound
	}
	if err := s.deleteRow(ctx, row.id); err != nil {
		return err
	}
	s.forgetRowMemo(ctx)
	s.changed(row.id)
	return nil
}

// ---------------------------------------------------------------------------
// Franchises (TMDB collections in the catalogue)

func (s *Service) listFranchises(ctx context.Context, user *core.User) ([]core.Collection, error) {
	out, err := s.mirror.Franchises(ctx)
	if err != nil {
		return nil, err
	}
	if user != nil && user.MaxContentRating != "" {
		// Child counts must reflect what this user may watch: the
		// franchises' members in the mirror at or below the cap, counted in
		// one grouped read (each franchise's titles were read one franchise
		// at a time, thousands on a full mirror, and from TMDB when it is
		// configured).
		level := contentrating.EnforceLevelOf(user.MaxContentRating)
		counts := map[int64]int{}
		if level != contentrating.Unrated {
			if counts, err = s.mirror.FranchiseRatedCounts(ctx, int(level)); err != nil {
				return nil, err
			}
		}
		for i := range out {
			out[i].ChildCount = counts[out[i].Key.TMDB()]
		}
		kept := out[:0]
		for _, c := range out {
			if c.ChildCount > 0 {
				kept = append(kept, c)
			}
		}
		out = kept
	}
	return out, nil
}

func (s *Service) getFranchise(ctx context.Context, user *core.User, key core.RatingKey) (*core.Collection, error) {
	var name string
	var items []core.Title
	var err error
	stored, ok := s.cat.(interface {
		DetailCollection(context.Context, *core.User, int64) (string, []core.Title, error)
	})
	if ok && core.DetailCollectionPolicy(ctx) {
		name, items, err = stored.DetailCollection(ctx, user, key.TMDB())
		if err == nil && len(items) == 0 {
			err = core.ErrNotFound
		}
		if err != nil {
			return nil, err
		}
	} else {
		name, items, err = s.cat.Collection(ctx, key.TMDB())
	}
	if err != nil {
		fr, ferr := s.listFranchises(ctx, nil)
		if ferr == nil {
			for _, c := range fr {
				if c.Key == key {
					c := c
					return &c, nil
				}
			}
		}
		return nil, err
	}
	allowed := filterTitlesByRating(items, user)
	c := &core.Collection{Key: key, Title: name, Kind: "franchise", Type: core.TypeMovie, ChildCount: len(allowed)}
	if art, err := s.mirror.CollectionArt(ctx, key.TMDB()); err == nil {
		c.PosterPath, c.BackdropPath, c.Summary = art.PosterPath, art.BackdropPath, art.Summary
	}
	if c.PosterPath == "" && len(allowed) > 0 {
		c.PosterPath = allowed[0].PosterPath
	}
	if c.BackdropPath == "" && len(allowed) > 0 {
		c.BackdropPath = allowed[0].BackdropPath
	}
	return c, nil
}

func (s *Service) franchiseItems(ctx context.Context, user *core.User, key core.RatingKey, offset, limit int) (core.Page, error) {
	_, items, err := s.cat.Collection(ctx, key.TMDB())
	if err != nil {
		return core.Page{}, err
	}
	items = filterTitlesByRating(items, user)
	sort.SliceStable(items, func(i, j int) bool { return items[i].Released.Before(items[j].Released) })
	total := len(items)
	if offset >= total {
		return core.Page{Items: []core.Title{}, Total: total}, nil
	}
	return core.Page{Items: items[offset:pageEnd(offset, limit, total)], Total: total}, nil
}

// pageEnd is the end of the page [offset, offset+limit) clipped to total,
// for 0 <= offset < total and limit > 0, without overflowing on huge limits.
func pageEnd(offset, limit, total int) int {
	if limit >= total-offset {
		return total
	}
	return offset + limit
}

func filterTitlesByRating(items []core.Title, user *core.User) []core.Title {
	if user == nil || user.MaxContentRating == "" {
		return items
	}
	out := make([]core.Title, 0, len(items))
	for _, t := range items {
		enf := contentrating.EffectiveEnforcement(t.EnforcementRating, t.ContentRating, t.Adult, t.Keywords)
		if !t.Adult && !ratingExceeds(enf, user.MaxContentRating) {
			out = append(out, t)
		}
	}
	return out
}

func idString(id int64) string { return strconv.FormatInt(id, 10) }
