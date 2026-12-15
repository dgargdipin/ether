// Package app wires Ether's components into one running server: the Plex
// front end and the owner UI on one port, and the background services
// (catalogue sync, plex.tv registration, prefetch, LAN discovery) behind it.
package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/arrdownload"
	"github.com/braedonsaunders/ether/internal/artwork"
	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/backup"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/cachefill"
	"github.com/braedonsaunders/ether/internal/calendar"
	"github.com/braedonsaunders/ether/internal/cardigann"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/disc/bdj"
	"github.com/braedonsaunders/ether/internal/discovery"
	"github.com/braedonsaunders/ether/internal/episodeorder"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/extras"
	"github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/flows"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/plextimeline"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/handles/capability"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/langfeat"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/liveevents"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/loudness"
	"github.com/braedonsaunders/ether/internal/markers"
	"github.com/braedonsaunders/ether/internal/mdblist"
	"github.com/braedonsaunders/ether/internal/mediaservers"
	"github.com/braedonsaunders/ether/internal/migrate"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/notify"
	"github.com/braedonsaunders/ether/internal/notinterested"
	"github.com/braedonsaunders/ether/internal/onair"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/overlays"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/plexguid"
	plexmeta "github.com/braedonsaunders/ether/internal/plexmeta"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plexwatch"
	"github.com/braedonsaunders/ether/internal/prefetch"
	"github.com/braedonsaunders/ether/internal/prerolls"
	"github.com/braedonsaunders/ether/internal/ramcache"
	"github.com/braedonsaunders/ether/internal/ratings"
	"github.com/braedonsaunders/ether/internal/recommend"
	"github.com/braedonsaunders/ether/internal/releasehealth"
	"github.com/braedonsaunders/ether/internal/remote"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/screens"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/service"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/simkl"
	"github.com/braedonsaunders/ether/internal/spike"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/stats"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/stremio"
	"github.com/braedonsaunders/ether/internal/subtitles"
	"github.com/braedonsaunders/ether/internal/sysload"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/trackprefs"
	"github.com/braedonsaunders/ether/internal/trakt"
	"github.com/braedonsaunders/ether/internal/transcode"
	"github.com/braedonsaunders/ether/internal/trickplay"
	"github.com/braedonsaunders/ether/internal/updater"
	"github.com/braedonsaunders/ether/internal/uploadbudget"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/vault"
	"github.com/braedonsaunders/ether/internal/veladist"
	"github.com/braedonsaunders/ether/internal/watchlist"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Options configure a run.
type Options struct {
	// BreakEvidenceObserver is an opt-in local owner diagnostic hook. It runs
	// synchronously while the analyzed source lease is open; never retain its URL.
	BreakEvidenceObserver func(context.Context, markers.BreakInput, markers.BreakEvidence)
	clusterSetup          *clusterSetup
	// NotificationExecutable enables the independent crash watcher for executable runs.
	NotificationExecutable string
	DataDir                string
	Version                string
	// Logger receives everything; the admin log ring is teed onto it.
	Logger *slog.Logger
	// LogLevel controls the process handler, including existing child loggers.
	LogLevel *slog.LevelVar
	// Spike forces spike mode (local files, no Usenet) on top of config.
	Spike bool
	// SpikeFiles are extra local files for spike mode.
	SpikeFiles []string
	// DBRetryMin / DBRetryMax bound the backoff while a clustered node
	// waits at startup for an unreachable PostgreSQL server (1s / 30s).
	DBRetryMin, DBRetryMax time.Duration
	// FixtureMedia, when set, is the resolver indexer, release health checker,
	// and playback engine. Production leaves it nil.
	FixtureMedia interface {
		core.Indexer
		core.HealthChecker
		core.Engine
	}
	// FixtureTranscoder, when set, replaces the ffmpeg manager so every
	// protocol shares one transcode budget without an encoder binary.
	FixtureTranscoder core.Transcoder
	// CatalogNow, when set, is the catalog clock from construction. Tests
	// pin it so a minute snapshot cannot expire while a background browse runs.
	CatalogNow func() time.Time
	// fixtureNow supplies a shared clock to time-sensitive fixture services.
	fixtureNow func() time.Time
	// fixtureDisablePluginScheduler keeps periodic plugin work out of response fixtures.
	fixtureDisablePluginScheduler bool
	// fixtureDisablePluginWriteChunkBudget lets catalogue fixture writes use
	// the test context without the bulk writer's per-transaction timer.
	fixtureDisablePluginWriteChunkBudget bool
	// fixtureStartupSubtitleWait overrides the broker's foreground wait in tests.
	fixtureStartupSubtitleWait time.Duration
	// FlowActions optionally injects a Flows action registry; nil creates an
	// empty registry ready for dynamic built-in and plugin action registration.
	FlowActions flows.ActionRegistry
	// plextvHTTP, when set, is the HTTP client used by the plex.tv client in tests.
	plextvHTTP *http.Client
	// debridProviderOptions points provider calls at loopback fixtures in tests.
	debridProviderOptions debrid.ProviderOptions
	// urlImages, when set, replaces the untrusted remote image fetcher in tests.
	urlImages frontend.UntrustedImageFetcher
	// diskUsage, when set, replaces the cache volume measurement behind the
	// segment cache's free-space floor, so tests never depend on the free
	// space of the machine running them.
	diskUsage segcache.DiskUsageFunc
	// front is Serve's listener, bound before the database opens; nil
	// when an App is run on its own (tests), which then binds in Run.
	front *frontDoor
	// lock is Serve's hold on the data directory, kept across starts; nil
	// when an App is run on its own, which then takes it itself.
	lock *instanceLock
}

// App is a running Ether server.
type App struct {
	catalogueAdmission *semaphore.Weighted

	badReleaseWake   chan struct{}
	badReleaseBus    *clusterbus.Invalidator
	background       appWork
	proxyAuth        *admin.ProxyAuth
	adminRoutes      *admin.Handler
	deployment       *deploymentRuntime
	brokerPlayback   core.Playback
	bdjRuntime       *bdj.BundleManager
	brokerTranscoder core.Transcoder
	perf             *perfObserver // per-request database cost, budgets and trace
	availability     *availability.Service
	// availabilityLive publishes availability to background workers (the
	// personalization builder) that start before buildAvailability runs.
	availabilityLive atomic.Pointer[availability.Service]
	// built is closed once build has constructed every service, releasing
	// background builders (personalization) that read them.
	built          chan struct{}
	opts           Options
	log            *slog.Logger
	baseLog        *slog.Logger
	logs           *admin.LogBuffer
	playLogs       *stats.SessionLogSink
	support        *diagnostics.Recorder
	cfg            *config.Store
	proxyMu        sync.Mutex
	pluginLiveTVMu sync.Mutex
	arrMu          sync.Mutex
	arrDownloads   *arrdownload.Service
	arrSweeps      map[string]*arrCataloguePass // guarded by arrMu
	arrEvents      chan queuedArrEvent
	catalogueWake  chan struct{}
	prowlarrMu     sync.Mutex
	apiKeysMu      sync.Mutex
	apiKeys        *identity.APIKeys
	prowlarrHealth config.Prowlarr
	prowlarrState  string
	prowlarrKept   bool
	proxyGen       uint64
	proxyReady     bool
	proxyPrefixes  []netip.Prefix
	proxyEntries   []string
	proxyNamed     bool
	// seenFamilies records a client family policy once per process. Playback
	// does not take a write lock to refresh last_seen.
	seenFamilies       map[frontendFamilyKey]string
	familyWrites       *store.Outbox[frontendFamilyKey, string]
	familyMu           sync.Mutex
	familyClosed       bool
	homeArtworkWrites  *store.Outbox[core.RatingKey, struct{}]
	personalHomeWrites *store.Outbox[personalHomeKey, personalHomeWrite]
	db                 *sql.DB
	sqliteMonitor      *store.SQLiteMonitor
	// databaseURL is the cluster database, placed in join tokens
	// (cluster_settings.go); empty on a standalone server.
	databaseURL string
	dbConfig    config.Database

	// cluster is Solo on SQLite and Postgres on a shared database; peers
	// caches the other nodes' URIs for the plex.tv publisher.
	cluster            cluster.Cluster
	peers              *peerSet
	plexRegistrarEpoch atomic.Int64
	remoteCheck        singleflight.Group
	egress             *egressIP // this node's public address, heartbeated when clustered
	outboundDial       string    // last Usenet dial identity; a change drops warm connections
	// clusterFatal receives the error that ended this node's cluster
	// membership (a duplicate node identity); nil on a standalone server.
	clusterFatal chan error
	// dbAvail is this node's view of shared-database reachability: the
	// heartbeat and the outboxes that hold progress, resume and play
	// records through an outage report to it. Nil on a standalone server.
	dbAvail *store.Availability
	// draining is set while this node drains before installing an update
	// (heartbeated; see rolling.go).
	draining atomic.Bool
	// serving is set once the public listener serves requests and cleared
	// when Run returns. A full server without a deployment file reports
	// cluster readiness from it (see fullServerDiagnostics).
	serving atomic.Bool

	tmdb                 *tmdb.Client
	tvmaze               tvmazeVerification
	libraries            *libraries.Service
	localMedia           *localmedia.Service
	localFilesRunner     *localmedia.Runner
	localRootMu          sync.Mutex
	arrFileMigrationDone atomic.Bool
	manualFileBrowser    manualFileBrowser
	libProfiles          *libraryProfiles
	catalog              *catalog.Catalog
	catalogJobs          context.Context
	metadataSources      *core.MetadataSources

	catalogStatusSnapshot atomic.Pointer[catalog.Stats]
	// titleRefresh serves app "Refresh metadata" requests (title_refresh.go).
	titleRefresh     *titleRefresher
	titleRefreshOnce sync.Once
	collections      *collections.Service
	images           *artwork.Images
	// titlePosterRenderer draws generated posters (titlePosters).
	titlePosterOnce     sync.Once
	titlePosterRenderer *artwork.Renderer
	favorites           *favorites.Service
	notInterested       *notinterested.Service
	playlists           core.Playlists
	state               *state.State
	trakt               *trakt.Client
	simklDevice         *simkl.DeviceManager
	mdblistTokens       *mdblist.TokenStore
	llm                 *llm.Service
	llmHealth           llm.HealthTracker
	recommend           *recommend.Recommender
	personalize         *personalize.Engine
	subtitles           *subtitles.Service
	lang                *langfeat.Service
	fetcher             *usenet.Fetcher
	cache               *segcache.Cache
	cacheEvictionMu     sync.Mutex
	memoryCache         *ramcache.Cache
	mediaFiles          *blobcache.Cache
	cacheConfig         atomic.Pointer[config.Cache]
	engine              *stream.Engine
	vault               vault.Store
	providerSpeedRuns   sync.Map
	indexers            *newznab.Manager
	sites               *cardigann.Service // built-in indexer sites from owner-installed definitions
	addons              *stremio.Service   // Stremio stream addons configured as indexers
	// Debrid: torrent releases stream through owner debrid accounts. The
	// wrappers dispatch on the payload and delegate Usenet to engine and
	// indexers, so every consumer uses media and sources.
	debrid              *debrid.Service
	media               *debrid.Engine  // core.Engine + core.HealthChecker over engine
	sources             *debrid.Indexer // core.Indexer over indexers
	resolver            *resolver.Service
	releaseHealth       *releasehealth.Service
	guides              *resolver.TrashGuides
	dictionarry         *resolver.Dictionarry
	qualitySync         *resolver.QualitySyncer
	transcoder          *transcode.Manager
	sourceProber        *transcode.SourceProber
	trickplay           *trickplay.Owner
	load                *sysload.Sampler // machine load for the Overview
	playback            *playback.Manager
	uploadBudget        *uploadbudget.Manager
	tracePlayback       bool // ETHER_TRACE_PLAYBACK, set in buildPlayback
	prefetch            *prefetch.Prefetcher
	cachefill           *cachefill.Manager
	plextv              *plextv.Client
	plexGUID            *plexguid.Service
	plexMeta            *plexmeta.Service
	plexWatch           *plexwatch.Service
	plexServers         *plexwatch.Servers
	mediaServers        *mediaservers.Service
	users               *auth.Service
	sessionEvents       *sessions.EventBus
	sessionCoordination *sessions.Coordination

	certs     *plextv.CertManager
	registrar *plextv.Registrar
	gdm       *remote.GDMResponder

	episodeorder      *episodeorder.Service
	watchlist         *watchlist.Service
	ratings           *ratings.Service
	overlays          *overlays.Service
	discoveryPersonal *personalize.Discovery
	discoveryFeatures *discovery.Features
	stats             *stats.Service
	hostResources     *hoststat.Resources
	notifications     *notify.Service
	livetv            *livetv.Service
	liveDVRLibrary    *dvrLibrary
	calendar          *calendar.Service
	trackprefs        *trackprefs.Service
	markers           *markers.Service
	extras            *extras.Service
	prerolls          *prerolls.Service
	pluginContent     *onair.PluginContentCache
	onair             *onair.Service
	backups           *backup.Service
	migration         *migrate.Service
	safety            *safety.Service
	updates           *updateState
	frontends         *frontendRuntime
	clientsDirOnce    sync.Once
	clientsDir        config.ClientsDirInfo
	velaOnce          sync.Once
	velaDist          *veladist.Manager
	velaSkinsOnce     sync.Once
	velaSkins         *vela.SkinStore
	velaSkinHTTP      *http.Client
	frontendClients   *frontendClients
	artwork           *artworkservice.Source
	downloadRemuxer   core.DownloadRemuxer
	plexMetaMu        sync.Mutex
	plexMetaClose     func()
	spikeLibrary      *spike.Library
	handler           http.Handler
	consoleHandler    http.Handler
	front             atomic.Pointer[frontDoor]
	instanceLock      *instanceLock
	closers           []func()
	closeOnce         sync.Once
	stopPrewarm       context.CancelFunc
	prewarmDone       chan struct{}
	// tracker reports this start's progress on the startup status page.
	tracker *startup.Tracker
	// restored is the report of a restore applied (or rolled back) at this
	// start; boundNow is set when this start bound the front door.
	restored *backup.Report
	boundNow bool
	// dumpImported is set when this start imported a restored dump.
	dumpImported bool
	// readPending reads the restore record (backup.ReadPending when nil).
	readPending func(dataDir string) (*backup.Pending, error)
	// integrity is the database's last integrity check (SQLite).
	integrity         atomic.Pointer[store.Integrity]
	integrityChecking atomic.Bool
	maintenance       maintenanceControl
	vaultCompact      func(context.Context) error

	// compaction is the owner's "Compact database" action (dbcompact.go).
	compaction databaseCompaction
	// restart is an owner-requested restart (restart.go).
	restart restartState
	// Extensibility (docs/extend/SPEC.md). Each runtime type lives in its own
	// file and is owned by one workstream: extend.go, console_stream.go,
	// plugins.go and agent.go.
	extendRT           *extendRuntime
	streamRT           *consoleStreamRuntime
	pluginsRT          *pluginRuntime
	loudness           *loudness.Service
	screenPublish      *screens.PublishStore
	agentRT            *agentRuntime
	eventBus           *events.Bus
	plexWebhooks       *plextv.WebhookDelivery
	eventRegistry      *events.Registry
	adminRolesOnce     sync.Once
	adminRoles         *admins.Store
	auditlogOnce       sync.Once
	auditlog           *auditlog.Store
	problemsRT         problemsRuntime
	systemEvents       *systemEventHooks
	flowsRT            *flowsRuntime
	liveEvents         *liveevents.Hub
	liveWatchMatcher   *liveevents.WatchMatcher
	liveAlertEngine    *liveevents.AlertEngine
	liveAlertScheduler *liveevents.AlertScheduler
	pluginLiveOnce     sync.Once
	pluginLive         *PluginLiveService
}

func (a *App) fixtureClock() func() time.Time {
	if a.opts.fixtureNow != nil {
		return a.opts.fixtureNow
	}
	return parityClock()
}

// newLogStack builds the app logger: base's sink, the in-memory buffer and the
// per-play sink, all behind one redaction layer.
func newLogStack(base *slog.Logger, logs *admin.LogBuffer, playLogs *stats.SessionLogSink, support ...*diagnostics.Recorder) *slog.Logger {
	return slog.New(logredact.Around(base.Handler(), func(sink slog.Handler) slog.Handler {
		handler := playLogs.Wrap(admin.TeeHandler(sink, logs))
		if len(support) > 0 {
			handler = support[0].WrapServerLogs(handler)
		}
		return handler
	}))
}

// New builds every component. Nothing listens until Run.
func New(ctx context.Context, opts Options) (_ *App, err error) {
	if opts.DataDir == "" {
		opts.DataDir = config.DefaultDataDir()
	}
	if opts.Version == "" {
		opts.Version = updater.Version
	}
	a := &App{opts: opts, badReleaseWake: make(chan struct{}, 1), logs: admin.NewLogBuffer(4000), playLogs: stats.NewSessionLogSink()}
	base := opts.Logger
	if base == nil {
		if a.opts.LogLevel == nil {
			a.opts.LogLevel = new(slog.LevelVar)
		}
		base = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: a.opts.LogLevel}))
	}
	// The in-memory buffer behind Logs and the per-play session sink get the same scrubbing as the file.
	// Unwrap any outer redaction handler on base so we scrub once before teeing.
	a.support = diagnostics.New(a.supportDeps())
	a.log = newLogStack(base, a.logs, a.playLogs, a.support)
	a.baseLog = base
	slog.SetDefault(a.log)
	// The log buffer always enables Debug, so the default logger can't tell
	// the store whether anyone wants debug output; the configured sink can.
	debuggate.Set(func(ctx context.Context) bool { return base.Handler().Enabled(ctx, slog.LevelDebug) })
	if opts.front != nil {
		a.proxyAuth = opts.front.proxyAuth
	} else {
		a.proxyAuth = admin.LoadProxyAuth(a.log)
	}
	// Serve holds the data directory's lock across starts, so a retried
	// start never lets another instance in; an App run on its own takes it.
	if opts.lock == nil {
		if a.instanceLock, err = acquireInstanceLock(opts.DataDir); err != nil {
			return nil, err
		}
		a.closers = append(a.closers, a.instanceLock.Release)
	}
	a.perf = newPerfObserver(a.log.With("component", "perf"))
	a.closers = append(a.closers, a.perf.close)
	started := false
	defer func() {
		if !started {
			a.Close()
			// A restore applied at this start that cannot start puts the
			// original files back now, with the reason.
			if a.rollbackUnconfirmed(err) {
				err = fmt.Errorf("%w: %w", errRestoreRolledBack, err)
			}
		}
		if a.built != nil {
			close(a.built)
		}
	}()
	if err := config.ValidateOperatorPolicy(); err != nil {
		return nil, startFail(startup.FailConfig, err)
	}
	if err := a.confirmUpdateStartup(); err != nil {
		return nil, err
	}
	if err := a.prepareDeployment(ctx); err != nil {
		return nil, err
	}
	a.tracker = startup.NewTracker(opts.Version, time.Now)
	if opts.front != nil && (a.deployment == nil || a.deployment.settings.Roles.FullServer()) {
		a.tracker = opts.front.tracker
		a.front.Store(opts.front)
		a.tracker.Begin()
		if err := a.openFrontDoor(); err != nil {
			return nil, err
		}
	}
	// A restore requested before the restart replaces the settings and the
	// database now, before anything has opened them.
	if err := a.applyPendingRestore(); err != nil {
		return nil, err
	}

	ctx = store.WithWorkProgress(ctx, a.upgradeProgress)
	a.tracker.Work("settings", 0, 0)
	// Opening the config may rewrite it for this version, so capture the
	// files as they are now: a pre-migrate database snapshot stores them, so
	// the snapshot can be restored together with its matching settings.
	snapshotFiles, snapshotErr := preUpgradeFiles(opts.DataDir)
	if snapshotErr != nil {
		a.log.Warn("pre-upgrade companion files incomplete; database snapshot alone may not restore settings and credentials", "err", snapshotErr)
	}
	openConfig := config.Open
	if a.restoreApplied() {
		openConfig = config.OpenAfterRestore
	}
	if a.cfg, err = openConfig(opts.DataDir); err != nil {
		return nil, startFail(startup.FailConfig, fmt.Errorf("config: %w", err))
	}
	if declarations := a.cfg.DeclaredSources(); len(declarations.Usenet.Providers)+len(declarations.Debrid.Providers)+len(declarations.Indexers) > 0 {
		if problems := admin.ValidateConfigSections(declarations, []string{"usenet", "debrid", "indexers"}); len(problems) > 0 {
			p := problems[0]
			return nil, startFail(startup.FailConfig, fmt.Errorf("declared sources: %s %s", p.Field, p.Message))
		}
		for i, p := range declarations.Debrid.Providers {
			if !a.cfg.OperatorPolicy().AllowsDebridKind(p.Kind) {
				err := &config.DebridKindPolicyError{Index: i, Kind: p.Kind}
				return nil, startFail(startup.FailConfig, fmt.Errorf("declared sources: %w", err))
			}
		}
	}
	config.SetDebridKindAllowedFunc(a.cfg.OperatorPolicy().AllowsDebridKind)
	a.startTelemetry(ctx)
	// Subscribe independently of playback/source wiring: specialist roles also
	// serve the console. Keep a startup --log-level override until an edit.
	if a.opts.LogLevel != nil {
		if opts.Logger == nil {
			level := slog.LevelInfo
			_ = level.UnmarshalText([]byte(a.cfg.Get().Server.LogLevel))
			a.opts.LogLevel.Set(level)
		}
		a.cfg.Subscribe(func(c config.Config) {
			level := slog.LevelInfo
			if c.Server.LogLevel == "" || level.UnmarshalText([]byte(c.Server.LogLevel)) == nil {
				a.opts.LogLevel.Set(level)
			}
		})
	}
	if warning := config.DataDirWarning(opts.DataDir); warning != "" {
		a.log.Warn(warning)
	}
	warnInvalidEnvTrustedProxies(a.log)
	warnInvalidEnvMetadataEndpoints(a.log)
	a.logClientsDirStatus()
	warnInvalidEnvAIDefault(a.log)
	if err := a.keepListeningPort(); err != nil {
		return nil, startFail(startup.FailConfig, err)
	}
	cfg := a.cfg.Read()
	if opts.Spike {
		_ = a.cfg.Update(func(c *config.Config) error {
			c.Spike.Enabled = true
			c.Spike.LocalFiles = appendUnique(c.Spike.LocalFiles, opts.SpikeFiles...)
			return nil
		})
		cfg = a.cfg.Read()
	}
	dbCfg := cfg.Database.Effective(os.Getenv)
	if a.deployment != nil {
		dbCfg = cfg.Database
	}
	a.dbConfig = dbCfg
	if err := a.validateRuntimeSettings(cfg.Server, dbCfg); err != nil {
		return nil, startFail(startup.FailConfig, fmt.Errorf("node settings: %w", err))
	}
	dirs := []string{cfg.Transcode.TempDir}
	if cfg.Cache.Storage != "shared" {
		dirs = append(dirs, cfg.Cache.Dir)
	}
	for _, dir := range dirs {
		if dir != "" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
		}
	}
	a.tracker.SetDatabase(trackedDatabase(dbCfg))
	var dialect store.Dialect
	// A clustered node whose PostgreSQL server is briefly unreachable at
	// boot waits for it here (logging every attempt) rather than exiting
	// and being restarted in a tight loop by the service manager. Only the
	// startup status page answers meanwhile — on purpose: a node that
	// cannot reach the shared database must not answer Plex clients or GDM
	// discovery, and it is out of the published connections because it is
	// not heartbeating. The hang watchdog only starts in Run. Errors
	// retrying cannot fix (bad password, missing database, invalid URL)
	// still fail at once.
	var gate store.MigrationGate
	if dbCfg.Clustered() {
		id, err := cluster.LoadIdentity(opts.DataDir)
		if err != nil {
			return nil, fmt.Errorf("cluster: %w", err)
		}
		gate = startupMigrationsGate(id.NodeID, cfg.Database.DeferMigrations, clusterLiveAfter, time.Now)
	}
	dbCtx, dbCancel := ctx, func() {}
	if opts.clusterSetup != nil && opts.clusterSetup.move.opening() {
		dbCtx, dbCancel = context.WithTimeout(ctx, 45*time.Second)
	}
	a.db, dialect, err = store.OpenWithRetry(dbCtx, store.Options{
		DataDir: opts.DataDir, Driver: dbCfg.Driver, URL: dbCfg.URL,
		Logger: a.log.With("component", "store"), MigrationGate: gate,
		SnapshotFiles: snapshotFiles, Progress: a.storeProgress,
	}, store.RetryOptions{
		MinBackoff: a.opts.DBRetryMin, MaxBackoff: a.opts.DBRetryMax,
		OnRetry: func(attempt int, wait time.Duration, err error) {
			if errors.Is(err, store.ErrMigrationDeferred) {
				a.tracker.Waiting(startup.PhaseWaitingCluster, attempt, wait, err)
				a.log.Warn("database: waiting before migrating the shared schema", "attempt", attempt, "retry", wait, "reason", err)
				return
			}
			a.tracker.Waiting(startup.PhaseWaitingDatabase, attempt, wait, err)
			a.log.Error("database: PostgreSQL is unreachable; waiting for it before starting",
				"url", dbCfg.Redacted().URL, "attempt", attempt, "retry", wait, "err", err)
		},
	})
	dbCancel()
	if err != nil {
		a.Close() // libera o instance lock (o db não foi aberto)
		return nil, startFail(openFailure(err, dbCfg.IsPostgres()), fmt.Errorf("database: %w", err))
	}
	a.perf.db = a.db
	if dialect == store.Postgres {
		// Share FIFO admission across frontends, including the catalogue work
		// that still needs the primary pool for authorization and writes.
		a.catalogueAdmission = semaphore.NewWeighted(store.PostgresCatalogueCapacity)
		a.perf.catalogueReadDB = store.CatalogueReader(store.WithCatalogueRead(ctx), a.db)
	}
	phaseStart := time.Now()
	phase := func(name string) {
		a.log.Info("startup phase", "phase", name, "duration", time.Since(phaseStart))
		phaseStart = time.Now()
	}
	a.closers = append(a.closers, func() { a.db.Close() })
	a.initHomeArtworkWriter()
	a.initPersonalHomeWriter()
	if dialect == store.SQLite {
		monitor, stop := store.MonitorSQLite(filepath.Join(opts.DataDir, "ether.db"))
		a.sqliteMonitor = monitor
		a.closers = append(a.closers, stop)
	}
	a.closers = append(a.closers, identity.TrackBackgroundWrites(a.db))
	// The rest of construction writes through the gate in startup steps
	// (restored-dump import, credential sealing, seeding). Hold the gate
	// in maintenance mode until New returns so anything already writing
	// beside it queues instead of failing at 10 s (#407).
	if endHold, herr := store.MaintenanceHold(ctx, a.db); herr != nil {
		a.log.Warn("startup maintenance hold", "err", herr)
	} else {
		defer endHold()
	}
	a.cfg.SetPolicyEpoch(a.publishPolicyConfig)
	if err := a.checkRestoredIntegrity(ctx); err != nil {
		return nil, err
	}
	if dialect == store.Postgres {
		a.log.Info("database: using PostgreSQL", "url", dbCfg.Redacted().URL)
		a.warnNewerSchema(ctx)
	}
	if err := a.buildCluster(dialect); err != nil {
		a.Close()
		return nil, fmt.Errorf("cluster: %w", err)
	}
	a.initEventBus()
	// A restored PostgreSQL-style bundle leaves a logical dump to import.
	if err := a.importRestoredDump(ctx); err != nil {
		a.Close()
		return nil, err
	}
	if err := a.revokeRestoredOwnerAPI(ctx); err != nil {
		a.Close()
		return nil, err
	}
	// Libraries (v0.3.8 §1): seed Movies/TV Shows and move the retired
	// config library names onto libraries 1/2 exactly once.
	if a.libraries, err = libraries.New(ctx, a.db, libraries.Options{Logger: a.log.With("component", "libraries"), CompileCataloguePolicy: func(specs []core.LibraryExclusion, fallback string) (*libraryfilter.Filter, error) {
		if a.catalog == nil {
			return nil, fmt.Errorf("catalogue unavailable")
		}
		return a.catalog.CompileLibraryRules(specs, fallback)
	}, CompilePluginPolicy: func(ctx context.Context, id core.LibraryID, specs []core.LibraryExclusion, fallback string) (*libraryfilter.Filter, error) {
		if a.pluginsRT == nil || a.pluginsRT.pluginitems == nil {
			return nil, fmt.Errorf("plugin items unavailable")
		}
		lib, err := a.libraries.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if lib.Source == core.LibraryCollection && lib.IsPluginBacked() {
			kind, err := a.pluginsRT.pluginitems.GetKind(ctx, lib.PluginID, lib.KindKey)
			if err != nil {
				return nil, err
			}
			id = kind.LibraryID
		}
		return a.pluginsRT.pluginitems.CompilePolicy(ctx, id, specs, fallback)
	}}); err != nil {
		a.Close()
		return nil, fmt.Errorf("libraries: %w", err)
	}
	if moviesName, showsName := a.cfg.LegacyLibraryNames(); moviesName != "" || showsName != "" {
		if err := a.libraries.MigrateConfigNames(ctx, moviesName, showsName); err != nil {
			a.Close()
			return nil, fmt.Errorf("libraries: migrate config names: %w", err)
		}
		if err := a.cfg.ClearLegacyLibraryNames(); err != nil {
			a.log.Warn("libraries: could not clear migrated library names", "err", err)
		}
	}
	if err := a.checkCredentialKey(ctx); err != nil {
		a.Close()
		return nil, startFail(startup.FailCredentialKey, err)
	}
	if err := a.migrateCredentialBlobs(ctx); err != nil {
		a.Close()
		return nil, fmt.Errorf("convert credential blobs: %w", err)
	}
	if a.clustered() {
		if err := a.attachCluster(ctx, dbCfg.URL); err != nil {
			a.Close()
			return nil, err
		}
		cfg = a.cfg.Read()
	}
	if err := a.migrateAppOverrides(); err != nil {
		a.Close()
		return nil, fmt.Errorf("migrate app overrides: %w", err)
	}
	cfg = a.cfg.Read()
	if err := a.libraries.MigrateConfigRules(ctx, cfg.Catalog.Exclusions, cfg.Catalog.VisibilityDefault); err != nil {
		a.Close()
		return nil, fmt.Errorf("libraries: migrate config rules: %w", err)
	}
	// Recheck after the shared settings overlay and override migration, before
	// constructing services. Role/address settings remain node-local.
	if err := a.validateRuntimeSettings(cfg.Server, dbCfg); err != nil {
		return nil, startFail(startup.FailConfig, fmt.Errorf("node settings: %w", err))
	}
	phase("database setup and credential blobs")
	a.tracker.Set(startup.PhaseStartingServices)
	for _, problem := range append(admin.ValidateConfig(cfg), validatePlaybackConfig(cfg)...) {
		a.log.Warn("saved configuration needs attention", "field", problem.Field, "reason", problem.Message)
	}
	if a.deployment == nil || cfg.Server.NodeRoles.FullServer() || cfg.Server.NodeRoles.Has(config.RoleSource) || cfg.Server.NodeRoles.Has(config.RoleTranscode) {
		a.memoryCache = ramcache.New()
		a.memoryCache.SetBudget(cfg.Cache.MemoryBytes)
		a.closers = append(a.closers, a.memoryCache.Close)
	}
	if a.deployment != nil && !cfg.Server.NodeRoles.FullServer() {
		if cfg.Server.NodeRoles.Has(config.RoleServer) {
			if err := a.buildServerRole(ctx, cfg); err != nil {
				return nil, err
			}
			a.connectServerHooks()
			a.initUpdates()
			a.wireSystemEvents()
			a.syncOwnerRecovery(ctx)
			started = true
			return a, nil
		}
		if cfg.Server.NodeRoles.Has(config.RoleDelivery) {
			if err := a.buildDeliveryRole(ctx, cfg); err != nil {
				return nil, err
			}
			started = true
			return a, nil
		}
		if cfg.Server.NodeRoles.Has(config.RoleTranscode) {
			if err := a.buildPrivateEncoder(cfg); err != nil {
				return nil, err
			}
		}
		if cfg.Server.NodeRoles.Has(config.RoleSource) {
			if err := a.buildSourceRole(ctx, cfg); err != nil {
				return nil, err
			}
		}
		if err := a.buildPrivateCredentials(); err != nil {
			return nil, err
		}
		if err := a.buildClusterPlayback(ctx, cfg); err != nil {
			return nil, err
		}
		started = true
		return a, nil
	}
	phase("role selection")
	cfg = a.adoptMountedCache(cfg)
	if err := a.build(ctx, cfg); err != nil {
		a.Close()
		return nil, err
	}
	phase("service construction")
	a.connectClusterHooks()
	a.initUpdates()
	a.wireSystemEvents()
	// Keep the owner's recovery sign-in in step with the database.
	a.syncOwnerRecovery(ctx)
	phase("hooks and recovery")
	started = true
	return a, nil
}

func (a *App) build(ctx context.Context, cfg config.Config) error {
	if err := a.buildPrivateCredentials(); err != nil {
		return err
	}
	// One guide client serves the import console and the background sync,
	// so a listing fetched by either is cached for the other.
	ua := httpclient.FormatUserAgent(a.opts.Version)
	a.guides = resolver.NewTrashGuides(resolver.TrashOptions{UserAgent: ua})
	a.dictionarry = resolver.NewDictionarry(resolver.DictionarryOptions{
		UserAgent: ua,
		Client:    (&safefetch.Guard{}).Client(&http.Client{Timeout: 30 * time.Second}),
	})
	a.qualitySync = resolver.NewQualitySyncer(resolver.QualitySyncDeps{
		Guides:      a.guides,
		Dictionarry: a.dictionarry,
		Config:      a.cfg.Read,
		Save:        a.saveValidated,
		Logger:      a.log.With("component", "quality-sync"),
	})
	cfg.Cache = cfg.EffectiveCache()
	var err error
	if a.safety, err = safety.New(ctx, a.db); err != nil {
		return fmt.Errorf("safety: %w", err)
	}
	if err := a.migrateQualityRules(ctx); err != nil {
		return err
	}
	cfg = a.cfg.Read()
	cfg.Cache = cfg.EffectiveCache()
	a.applyOutbound(cfg)
	// Identity precedes model construction: background builders receive a fully
	// initialized auth service. Scorer consumers are built inside the model's
	// dependency phase before its workers start.
	for phase, build := range []func(context.Context, config.Config) error{
		a.buildCatalogue, func(context.Context, config.Config) error {
			a.safety.SetCatalogPolicy(a.catalog.VisibleForViewer, a.catalog.DiscoveryVisibleForViewer)
			a.safety.SetOwnerTags(a.catalog)
			return a.rebuildPolicyInputs(ctx)
		}, a.buildIdentity, a.buildSessionEvents, a.buildPersonalization,
		a.buildSources, a.buildPlayback, a.buildClusterPlayback, a.buildPrefetch, a.buildIntegrations,
	} {
		phaseStart := time.Now()
		if err := build(ctx, cfg); err != nil {
			return err
		}
		a.log.Info("startup phase", "phase", []string{"catalogue", "policy", "identity", "session events", "personalization", "sources", "playback", "cluster playback", "prefetch", "integrations"}[phase], "duration", time.Since(phaseStart))
	}

	return nil
}

// applyConfig pushes an edited config into the running components.
func (a *App) applyConfig(c config.Config) {
	c = admin.RuntimeSourceConfig(c)
	c.Cache = c.EffectiveCache()
	a.applyOutbound(c)
	a.tmdb.UpdateConfig(c.Catalog)
	a.llmHealth.SetConfig(c.LLM)
	a.llm.UpdateConfig(c.LLM)
	a.fetcher.UpdateConfig(c.Usenet)
	a.sites.ApplyConfig(c)
	// Plugin sources join the search manager and the resolver in the one
	// search order, so fan-out and ranking ties follow the same priorities.
	sources := a.withAddonIndexers(c)
	a.indexers.ApplyConfig(sources)
	a.engine.UpdateRepair(c.Usenet.Repair)
	a.engine.UpdateParallelism(c.Usenet.StreamParallelism())
	a.engine.UpdateArticlePrefix(c.Usenet.ServeArticlePrefix)
	a.debrid.UpdateConfig(c.Debrid)
	a.resolver.UpdateConfig(sources)
	a.catalog.UpdateConfig(c.Catalog)
	a.configureCache(c.Cache)
	c.Cache = a.runningCacheConfig()
	a.engine.UpdatePlaybackReadAhead(c.Cache.PlaybackReadAhead())
	if a.cachefill != nil {
		a.cachefill.Wake()
	}
	a.playback.SetConfig(c)
	a.prefetch.SetConfig(c.Cache)
	if a.transcoder != nil {
		a.transcoder.UpdateConfig(c.Transcode)
		a.transcoder.SetPauseRetention(c.Server.PausedStreamRetention())
	}
	if a.state != nil {
		a.state.SetResumeAfter(c.Server.ResumeAfterSeconds)
	}
	timeline.SetResumeAfter(c.Server.ResumeAfterSeconds)
	if a.uploadBudget != nil {
		a.uploadBudget.OnSessionsChanged()
	}
	if a.deployment != nil && a.deployment.encoder != nil {
		a.deployment.encoder.UpdateConfig(privateEncoderConfig(c, a.deployment.settings.Capacity))
		a.deployment.encoder.SetPauseRetention(c.Server.PausedStreamRetention())
	}
	a.trakt.UpdateConfig(c.Trakt)
	a.subtitles.UpdateConfig(c.OpenSubtitles)
	a.subtitles.UpdateSubDL(c.SubDL)
	a.subtitles.UpdateSubSource(c.SubSource)
	a.subtitles.UpdateProviders(c.Subtitles.Providers)
	// Re-publish section titles when Movies / TV Shows library names change.
	a.publishLibrarySections()
	a.registrar.Trigger()
	a.publishDashboard()
}

// protectedReleases is every release that must survive cache eviction:
// live sessions (playback pins those itself) plus pinned in-progress titles.
func (a *App) protectedReleases() map[string]bool {
	out := map[string]bool{}
	for _, s := range a.playback.Sessions() {
		if s.Resolution != nil {
			out[s.Resolution.Release.ID] = true
		}
	}
	return out
}

// Handler is the combined Plex + owner UI handler (tests).
func (a *App) Handler() http.Handler { return a.handler }

// warmPlaybackPolicy initializes optional confirmation state after listening.
func (a *App) warmPlaybackPolicy(ctx context.Context) {
	if a.safety != nil && a.users != nil {
		owner, err := a.users.Owner(ctx)
		if err == nil && owner != nil {
			if _, err := a.safety.ConfirmPlayback(ctx, owner, false, time.Now()); err != nil && !errors.Is(err, core.ErrPolicyUnconfirmed) && !errors.Is(err, core.ErrUnauthorized) {
				a.log.Debug("playback confirm warm-up", "err", err)
			}
		}
	}

}

// Config is the settings store.
func (a *App) Config() *config.Store { return a.cfg }

// Run serves until ctx is cancelled.
func (a *App) Run(ctx context.Context) error {
	ctx, done, admitted := a.background.Enter(ctx)
	if !admitted {
		return context.Canceled
	}
	defer done()
	if a.db != nil && a.resolver != nil && (a.cache != nil || a.playback != nil) {
		workerCtx, stopWorker := context.WithCancel(ctx)
		workerDone := make(chan struct{})
		go func() {
			defer close(workerDone)
			a.runBadReleaseCleanups(workerCtx)
		}()
		defer func() {
			stopWorker()
			<-workerDone
		}()
	}
	runStart := time.Now()
	ctx = store.WithWorkProgress(ctx, a.upgradeProgress)
	if a.deployment != nil && !a.cfg.Get().Server.NodeRoles.FullServer() {
		if roles := a.cfg.Get().Server.NodeRoles; roles.Has(config.RoleServer) || roles.Has(config.RoleDelivery) {
			return a.runPublicRole(ctx)
		}
		return a.runSpecialist(ctx)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.bindRestart(ctx, cancel)
	servePprof(ctx, a.log.With("component", "pprof"))
	cfg := a.cfg.Read()

	// Leave the cluster last, after background work has stopped.
	defer a.cluster.Close()
	if err := a.startCluster(ctx); err != nil {
		if errors.Is(err, context.Canceled) {
			return a.runResult()
		}
		return err
	}
	a.claimFromEnvironment(ctx)
	stopPrivate, err := a.startPrivate(ctx)
	if err != nil {
		return err
	}
	defer stopPrivate()
	a.log.Info("startup phase", "phase", "cluster and private listener", "duration", time.Since(runStart))
	runStart = time.Now()
	// Seal credentials before consumers begin serving requests.
	endHold, holdErr := store.MaintenanceHold(ctx, a.db)
	if holdErr != nil {
		a.log.Warn("startup maintenance hold", "err", holdErr)
		endHold = func() {}
	}
	if err := a.migrateCredentials(ctx); err != nil {
		endHold()
		return fmt.Errorf("convert stored credentials: %w", err)
	}
	endHold()
	a.log.Info("startup phase", "phase", "stored credentials", "duration", time.Since(runStart))
	if err := a.catalog.PrepareSearch(ctx); err != nil {
		return fmt.Errorf("prepare search: %w", err)
	}
	a.log.Info("startup phase", "phase", "search snapshots", "duration", time.Since(runStart))
	runStart = time.Now()
	var background backgroundGroup
	defer background.Wait()
	defer cancel()

	front := a.opts.front
	if front == nil {
		ln, err := a.listen(cfg)
		if err != nil {
			return err
		}
		front = newFrontDoorWithProxyAuth(a.tracker, a.log.With("component", "frontdoor"), a.proxyAuth)
		front.serve(ln)
		defer front.close()
	}
	a.front.Store(front)
	addr := front.ln.Addr()
	a.frontends.start(ctx, addr)
	defer a.frontends.stop()
	cfg = a.cfg.Read() // the port may have moved off a busy default
	front.setTLS(a.certs.TLSConfig)
	front.setProxies(a.cfg.TrustedProxyCIDRs)
	front.setRemote(a.cfg.AllowRemoteConsole)
	var consoleLiveMu sync.Mutex
	var consoleLiveStopped bool
	var published service.LocalEndpoints
	defer func() {
		consoleLiveMu.Lock()
		consoleLiveStopped = true
		consoleLiveMu.Unlock()
	}()
	refreshConsole := func() {
		consoleLiveMu.Lock()
		defer consoleLiveMu.Unlock()
		if consoleLiveStopped {
			return
		}
		// Config callbacks can overlap. Reconcile the latest config and
		// publish its listeners as one snapshot for the desktop user.
		front.reconcileConsole(a.cfg.Read().Server)
		a.frontends.setConsoleAddr(front.consoleAddr(), front.consoleOnMain.Load())
		endpoints := service.LocalEndpoints{
			MainURL: listenerBaseURL(addr), ConsoleURL: listenerBaseURL(front.activeConsoleAddr()),
		}
		if endpoints == published {
			return
		}
		if err := service.PublishLocalEndpoints(a.opts.DataDir, endpoints); err != nil {
			a.log.Warn("publish local tray endpoints", "err", err)
			return
		}
		published = endpoints
	}
	a.cfg.Subscribe(func(config.Config) { refreshConsole() })
	refreshConsole()
	// A restore applied at this start counts from here: the server is
	// about to serve on it. If it cannot be recorded, nothing is served
	// and Serve puts the original data back.
	if err := a.confirmRestore(); err != nil {
		return err
	}
	if a.opts.clusterSetup != nil {
		if err := a.opts.clusterSetup.move.confirm(ctx, a); err != nil {
			return err
		}
	}
	front.open(a.handler, a.consoleHandler)
	a.markPublicReady()
	defer a.serving.Store(false)
	a.log.Info("startup phase", "phase", "public listener", "duration", time.Since(runStart))
	uiURL := fmt.Sprintf("http://localhost:%d/ether/", front.activeConsolePort())
	a.log.Info("Ether listening", "addr", addr.String(), "ui", uiURL,
		"version", a.opts.Version, "spike", cfg.Spike.Enabled)
	if a.dbAvail != nil && !a.clustered() {
		background.start(func() { a.monitorStandalonePostgres(ctx) })
	}
	background.start(func() { lane.Run(ctx, a.log.With("component", "lane")) })
	background.start(func() { a.warmPlaybackPolicy(ctx) })
	background.start(func() { a.catalog.FinishStartup(ctx) })
	background.start(func() { a.playback.FinishStartup(ctx) })
	background.start(func() { a.importLegacyMediaFiles(ctx) })
	background.start(func() { a.startLocalFiles(ctx) })

	background.start(func() { a.runNodeControl(ctx) })
	background.start(func() { a.refreshHomeNetworks(ctx) })
	background.start(func() { a.ensureVelaInstalled(ctx) })
	background.start(func() { a.watchConsoleSessions(ctx) })
	if a.uploadBudget != nil {
		background.start(func() { a.uploadBudget.Run(ctx) })
	}

	// Singleton work runs only on the cluster leader (always, standalone).
	// trakt.Start stays on every node: it delivers this node's own
	// scrobbles, and its import queue is claimed per row.
	// Tracked like every other background loop, so Run returns (and the
	// caller closes the database) only after they have stopped.
	// Every node that serves search keeps its own long-tail index.
	background.start(func() { a.catalog.RunTail(ctx) })
	background.start(func() { a.catalog.RunPostgresSearchIndexes(ctx) })
	if parityRunCatalogueWorkers() {
		background.start(func() { a.cluster.RunAsLeader(ctx, "catalogue sync", a.catalog.RunFeatureWorkers) })
	}
	background.start(func() { a.cluster.RunAsLeader(ctx, "release availability", a.availability.Run) })
	background.start(func() { a.trakt.Start(ctx) })
	if a.plexWatch != nil {
		background.start(func() { a.plexWatch.Run(ctx) })
		background.start(func() { a.cluster.RunAsLeader(ctx, "plex watch imports", a.plexWatch.RunImports) })
	}
	if a.mediaServers != nil {
		background.start(func() { a.mediaServers.Poll(ctx) })
		background.start(func() { a.cluster.RunAsLeader(ctx, "media server sync", a.mediaServers.Run) })
		background.start(func() {
			a.cluster.RunAsLeader(ctx, "media server index", func(ctx context.Context) { a.mediaServers.RunIndex(ctx, a.plexStepAsideHeld) })
		})
	}
	if a.plexServers != nil {
		background.start(func() { a.cluster.RunAsLeader(ctx, "plex media server sync", a.plexServers.Run) })
	}
	background.start(func() {
		a.cluster.RunAsLeader(ctx, "simkl delivery", func(ctx context.Context) {
			simkl.RunDelivery(ctx, a.simklService, a.simklEnabled, a.log.With("component", "simkl"))
		})
	})
	background.start(func() {
		a.cluster.RunAsLeader(ctx, "simkl imports", func(ctx context.Context) {
			simkl.RunImports(ctx, a.simklService, a.simklEnabled, a.log.With("component", "simkl"))
		})
	})
	background.start(func() {
		a.cluster.RunAsLeader(ctx, "mdblist delivery", func(ctx context.Context) {
			mdblist.RunDelivery(ctx, a.mdblistService, func() bool { return a.cfg.Get().MDBList.Enabled }, a.log.With("component", "mdblist"))
		})
	})
	background.start(func() { a.load.Run(ctx) })
	background.start(func() { a.cache.RunAccounting(ctx) })
	if a.cfg.OperatorPolicy().Allows(operatorpolicy.PersistentCache) {
		background.start(func() { a.cachefill.Run(ctx) })
	}
	background.start(func() { a.cluster.RunAsLeader(ctx, "continuation search prefetch", a.runContinuationSearchPrefetch) })

	background.start(func() { a.housekeeping(ctx) })
	background.start(func() { a.checkpointWAL(ctx) })
	if a.catalog != nil {
		background.start(func() { a.catalog.RunPlannerStats(ctx) })
	}
	background.start(func() { a.cluster.RunAsLeader(ctx, "scheduled maintenance", a.runMaintenance) })
	background.start(func() { a.cluster.RunAsLeader(ctx, "poll limiter maintenance", a.maintainPollBuckets) })
	background.start(func() { a.stats.Run(ctx) })
	if a.hostResources != nil {
		background.start(func() { a.hostResources.Run(ctx) })
	}
	background.start(func() { a.cluster.RunAsLeader(ctx, "notification delivery", a.notifications.Run) })
	background.start(func() { a.cluster.RunAsLeader(ctx, "favorite episode alerts", a.runFavoriteEpisodeAlerts) })
	background.start(func() { a.cluster.RunAsLeader(ctx, "viewer push delivery", a.runViewerPush) })
	background.start(func() { a.cluster.RunAsLeader(ctx, "quality profile sync", a.runQualitySync) })
	background.start(func() { a.cluster.RunAsLeader(ctx, "preferred pin upkeep", a.runPinUpkeep) })
	if a.clustered() {
		background.start(func() { a.sampleHealth(ctx) })
	}
	if parityRunCatalogueWorkers() {
		background.start(func() { a.cluster.RunAsLeader(ctx, "watchlist sync", a.watchlist.Run) })
		background.start(func() { a.watchlist.RunAddedChecks(ctx) })
		background.start(func() { a.cluster.RunAsLeader(ctx, "release calendar", a.calendar.Run) })
	}
	background.start(func() { a.ratings.RunQueue(ctx) })
	if a.prerolls != nil {
		background.start(func() { a.prerolls.Run(ctx) })
	}
	background.start(func() { a.discoveryFeatures.Run(ctx) })
	background.start(func() { a.runUpdates(ctx) })
	background.start(func() { a.runClusterSync(ctx) })
	background.start(func() { a.runBudgets(ctx) })
	background.start(func() { a.cluster.RunAsLeader(ctx, "Library catalogue sync", a.runCatalogueSync) })
	background.start(func() { a.cluster.RunAsLeader(ctx, "prowlarr indexer sync", a.runProwlarrSync) })
	background.start(func() { a.runEgress(ctx) })
	background.start(func() { a.runSystemEvents(ctx) })
	background.start(func() { a.runFlows(ctx) })
	background.start(func() { a.runLiveEvents(ctx) })
	// Every node enforces viewers' time limits on its own streams.
	background.start(func() { a.runViewerLimits(ctx) })

	if next := startupNextStep(cfg, uiURL); next != "" {
		a.log.Info(next)
	}
	if a.registrar != nil {
		a.registrar.ListenerReady()
	}
	// Start plex.tv publication and connectivity checks only after the
	// front-end sections are registered and the listener gate is open, so
	// the first servers.xml carries the library list and plex.tv's inbound
	// connectivity probe never races a closed listener.
	if parityRunRegistrar() {
		if a.clustered() {
			background.start(func() { a.runRegistrarAsLeader(ctx) })
			background.start(func() { a.registrar.RunPortMapping(ctx) })
			background.start(func() { a.registrar.RunCertTrust(ctx) })
			background.start(func() { a.runNodeReachability(ctx) })
		} else if err := a.registrar.Start(ctx); err != nil {
			a.log.Warn("plex.tv registrar", "err", err)
		}
	}
	a.emitServerStarted()
	a.notifyLifecycle("server.started", "Ether is online", cfg.Server.FriendlyName+" is ready for connections.")
	// Hang watchdog: restart via the supervisor if we stop answering.
	watchdogErr := make(chan error, 1)
	background.start(func() {
		watchdog := newWatchdog(probeURL(addr), a.log.With("component", "watchdog"))
		probe := watchdog.probe
		watchdog.probe = func(ctx context.Context) error {
			if err := probe(ctx); err != nil {
				return err
			}
			err := a.notifications.Heartbeat(ctx)
			if err != nil && ctx.Err() == nil {
				a.log.Warn("external uptime heartbeat failed")
			}
			if ctx.Err() == nil {
				a.observeHeartbeat(ctx, err)
			}
			return nil
		}
		watchdogErr <- watchdog.run(ctx)
	})
	var runErr error
	var setupStop <-chan struct{}
	if a.opts.clusterSetup != nil {
		setupStop = a.opts.clusterSetup.stop
	}
	select {
	case <-setupStop:
		runErr = errClusterSetup
	case <-ctx.Done():
	case err := <-front.errc:
		if !errors.Is(err, http.ErrServerClosed) {
			runErr = err
		}
	case runErr = <-watchdogErr:
	case runErr = <-a.privateErrors():
	case runErr = <-a.clusterFatal: // nil channel (never ready) when standalone
	}
	a.frontends.plex.StopCompanion()
	if a.deployment != nil {
		a.drainPrivate()
	}
	if runErr == nil {
		a.emitServerStopping("shutdown")
		a.notifyLifecycle("server.stopping", "Ether is stopping", "The server is shutting down or restarting.")
	} else if !errors.Is(runErr, errClusterSetup) {
		a.emitServerCrashed(runErr.Error(), "runtime")
	}
	// Hand leadership over first: another node takes over singleton work
	// and plex.tv publication while this one finishes shutting down.
	a.stepDownForShutdown()
	// New requests now get 503 and the stopping status while those in
	// flight finish (at most 10s, as before).
	shutdown, done := context.WithTimeout(context.Background(), 10*time.Second)
	defer done()
	front.closeGates(shutdown)
	a.registrar.Stop()
	if runErr != nil {
		return runErr
	}
	return a.runResult()
}

// runQualitySync checks once a minute whether the owner's interval is due
// and syncs imported profiles. The guide clients are shared with the import
// console; LastRun and LastError are written by the sync's own save.
func (a *App) runQualitySync(ctx context.Context) {
	if a.qualitySync == nil {
		return
	}
	var lastAttempt time.Time
	run := func(now time.Time) {
		sync := a.cfg.Get().Quality.Sync
		due := resolver.SyncDue(sync, now)
		if sync.LastError != "" {
			// Failed runs keep the last success time. Retry on the same
			// cadence whether or not that success is still within the interval.
			due = sync.Enabled && (lastAttempt.IsZero() || now.Sub(lastAttempt) >= 15*time.Minute)
		}
		if !due {
			return
		}
		lastAttempt = now
		report, err := a.qualitySync.Sync(ctx)
		if err != nil {
			if ctx.Err() == nil {
				a.log.Warn("quality profile sync failed", "err", err)
			}
			return
		}
		if len(report.Warnings) > 0 {
			a.log.Warn("quality profile sync skipped some profiles", "warnings", report.Warnings,
				"profilesUpdated", report.ProfilesUpdated)
			return
		}
		a.log.Info("quality profiles synced", "profilesUpdated", report.ProfilesUpdated,
			"formatsAdded", report.FormatsAdded, "formatsUpdated", report.FormatsUpdated,
			"formatsRemoved", report.FormatsRemoved)
	}
	run(time.Now())
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			run(now)
		}
	}
}

func (a *App) housekeeping(ctx context.Context) {
	pins := time.NewTicker(5 * time.Minute)
	defer pins.Stop()
	receiptTimer := time.NewTicker(5 * time.Second)
	defer receiptTimer.Stop()
	var receiptSweep headerMaintenance
	// The PMS release check is cluster-wide: leader only. Pins and
	// seen-token flushes are this node's own.
	lastCompat := time.Now()
	if a.cluster.IsLeader() {
		a.refreshCompatibility(ctx)
	}
	_ = a.playback.ReconcilePins(ctx)
	for {
		select {
		case <-ctx.Done():
			flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := a.users.FlushSeen(flushCtx); err != nil {
				a.log.Debug("Plex activity flush deferred to shutdown", "err", err)
			}
			cancel()
			return
		case <-receiptTimer.C:
			if a.support != nil {
				a.support.Expire()
			}
			if a.pluginsRT != nil && a.pluginsRT.librarySchedules != nil {
				a.pluginsRT.librarySchedules.check()
			}
			err := receiptSweep.pass(ctx, a.cluster.IsLeader(), time.Now, func(ctx context.Context, now time.Time, shard int64) error {
				_, err := experience.PruneReceiptShard(ctx, a.db, now, shard)
				return err
			})
			if err != nil && ctx.Err() == nil {
				a.log.Warn("receipt maintenance failed", "err", err)
			}

		case <-pins.C:
			if a.cluster.IsLeader() {
				pruneCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				_, err := capability.PruneExpired(pruneCtx, a.db, time.Now())
				cancel()
				if err != nil && ctx.Err() == nil {
					a.log.Warn("ticket maintenance failed", "err", err)
				}
			}
			if a.cluster.IsLeader() && time.Since(lastCompat) > 6*time.Hour {
				lastCompat = time.Now()
				a.refreshCompatibility(ctx)
			}
			_ = a.playback.ReconcilePins(ctx)
			_ = a.users.FlushSeen(ctx)
		}
	}
}

// Close releases every component in reverse order of construction.
func (a *App) Close() {
	a.closeOnce.Do(func() {
		a.background.Close()
		if a.streamRT != nil {
			a.streamRT.closeDashboard()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := a.closeFrontendFamilies(ctx); err != nil {
			a.log.Warn("frontend client family writes still pending at shutdown", "err", err)
		}
		cancel()
		if a.stopPrewarm != nil {
			a.stopPrewarm()
		}
		if a.prewarmDone != nil {
			<-a.prewarmDone
		}
		for i := len(a.closers) - 1; i >= 0; i-- {
			a.closers[i]()
		}
	})
}

func appendUnique(xs []string, more ...string) []string {
	seen := map[string]bool{}
	for _, x := range xs {
		seen[x] = true
	}
	for _, m := range more {
		if m = strings.TrimSpace(m); m != "" && !seen[m] {
			xs = append(xs, m)
			seen[m] = true
		}
	}
	return xs
}

// startupNextStep returns a single actionable startup message for the next
// missing configuration step, or "" when setup and a playback source are ready.
func startupNextStep(cfg config.Config, uiURL string) string {
	if !cfg.SetupComplete {
		return fmt.Sprintf("Open %s to finish setup", uiURL)
	}
	if !hasPlaybackSource(cfg) {
		return "Add a debrid or Usenet account in Sources"
	}
	return ""
}

func hasPlaybackSource(cfg config.Config) bool {
	for _, p := range cfg.Usenet.Providers {
		if p.Enabled && strings.TrimSpace(p.Host) != "" {
			return true
		}
	}
	for _, p := range cfg.Debrid.Providers {
		if p.Enabled && strings.TrimSpace(p.APIKey) != "" {
			return true
		}
	}
	for _, ix := range cfg.Indexers {
		if ix.Enabled && ix.IsStremio() && strings.TrimSpace(ix.URL) != "" {
			return true
		}
	}
	return false
}

// startTelemetry turns on OpenTelemetry export when the Telemetry settings
// (or ETHER_OTEL, which locks them) enable it. It reads the settings once:
// a change in the console takes effect after a restart. Closers run in
// reverse order of registration (see Close), and this one is registered
// before every component that may emit spans, so it runs after they close.
func (a *App) startTelemetry(ctx context.Context) {
	cfg := a.cfg.Read().Telemetry
	shutdown, err := telemetry.Init(ctx, a.log, a.opts.Version, telemetry.Settings{Enabled: cfg.Enabled, Endpoint: cfg.Endpoint})
	if err != nil {
		a.log.Warn("telemetry disabled: init failed", "error", err)
		return
	}
	if !telemetry.Enabled() {
		return
	}
	// Outermost, so records logged under a span carry trace_id and span_id.
	a.log = slog.New(telemetry.WrapHandler(a.log.Handler()))
	slog.SetDefault(a.log)
	a.closers = append(a.closers, func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdown(sctx); err != nil {
			a.log.Warn("telemetry shutdown", "error", err)
		}
	})
}
