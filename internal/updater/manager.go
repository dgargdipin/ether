package updater

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// Manager states reported by Status.
const (
	StateIdle          = "idle"
	StateDownloading   = "downloading"
	StateStaged        = "staged"
	StateWaitingWindow = "waiting-for-window"
	StateWaitingIdle   = "waiting-for-idle"
	StateApplying      = "applying"
	StateRolledBack    = "rolled-back"
	// StateWaitingRollout: a staged rollout holds this server's automatic
	// install until Status().InstallAfter.
	StateWaitingRollout = "waiting-for-rollout"
	// Clustered nodes only (see Coordinator).
	StateWaitingTurn = "waiting-for-turn" // another node holds the update lease
	StateDraining    = "draining"         // lease held; waiting for this node's sessions to end
)

// Capabilities reported by Status.
const (
	CapabilitySelfApply  = "self-apply"
	CapabilityNotifyOnly = "notify-only"
	CapabilityDisabled   = "disabled"
)

// Manager defaults.
const (
	// DefaultPollInterval: the feed is one small static signed file, so
	// checking every few hours costs nothing and lets a fix (or a pulled
	// release) reach servers the same day.
	DefaultPollInterval = 6 * time.Hour
	// DefaultPollJitter spreads checks of servers that started together
	// (a power cut, a fleet reboot) so they never stampede the feed.
	DefaultPollJitter      = 30 * time.Minute
	DefaultFirstCheckDelay = 5 * time.Minute
	DefaultRetryInterval   = time.Hour
	DefaultQuietPeriod     = 10 * time.Minute
	DefaultHealthPeriod    = 10 * time.Minute
	DefaultTick            = 30 * time.Second
	DefaultWindowStart     = "03:00"
	DefaultWindowEnd       = "06:00"
	// DefaultMaxDrain bounds a clustered node's drain before an install.
	DefaultMaxDrain = 30 * time.Minute
	// DefaultDrainPropagationGrace bounds how long a draining node waits for
	// peers, plex.tv, and load balancers to observe draining=true before
	// restarting, even when active sessions are zero.
	DefaultDrainPropagationGrace = 5 * time.Second
	// drainPropagateTimeout bounds synchronous drain propagation.
	drainPropagateTimeout = 3 * time.Second
	// DefaultRecheckBefore: an automatic install first re-reads the feed
	// when the last good check is older than this, so a release pulled
	// meanwhile is never installed.
	DefaultRecheckBefore = time.Hour
	// installedNoticeFor bounds how long Status reports a finished update.
	installedNoticeFor = 7 * 24 * time.Hour
	// bootNoticeFor: a record older than this at start is not announced.
	bootNoticeFor = 24 * time.Hour
)

var (
	// ErrUpdatesDisabled: this build cannot verify updates (no release key)
	// or the feed settings are unusable.
	ErrUpdatesDisabled = errors.New("updater: updates are disabled in this build")
	// ErrNotSelfApplicable: the install is notify-only (package manager,
	// container, macOS app bundle, read-only install dir, ...).
	ErrNotSelfApplicable = errors.New("updater: this installation cannot update itself")
	// ErrClusterRolledBack is returned by Coordinator.AcquireUpdate for a
	// release that rolled back on another node of the cluster.
	ErrClusterRolledBack = errors.New("updater: this release was rolled back on another cluster node")
)

// Coordinator serialises self-updates across a cluster (rolling updates).
// With a Coordinator the manager installs a release only while holding the
// cluster-wide update lease, so nodes restart one at a time; before
// installing it drains this node (no new sessions, out of the published
// connections) and waits for this node's own sessions to end, up to
// Updates.MaxDrain. The lease stays held through the restart: the new
// process renews it while confirming its health and releases it once
// confirmed. A process that finds no update to confirm releases a lease
// this node still holds; one that rolled back reports the failed release
// so the other nodes skip it.
type Coordinator interface {
	// AcquireUpdate takes, or renews, the update lease for version. ok is
	// false while another node (holder) holds it; err wraps
	// ErrClusterRolledBack for a release that rolled back elsewhere.
	AcquireUpdate(ctx context.Context, version string) (ok bool, holder string, err error)
	// ReleaseUpdate gives the lease back if this node holds it.
	ReleaseUpdate(ctx context.Context) error
	// ReportFailed records that version rolled back on this node.
	ReportFailed(ctx context.Context, version string) error
	// SetDraining takes this node out of (true) or back into (false) the
	// rotation for new sessions.
	SetDraining(draining bool)
}

// DrainPropagator is an optional Coordinator extension that synchronously
// publishes draining=true to the cluster before a node restarts.
type DrainPropagator interface {
	PropagateDrain(ctx context.Context) error
}

// Checker is the slice of *Client the Manager needs.
type Checker interface {
	Check(ctx context.Context) (*Update, error)
	Download(ctx context.Context, upd *Update, dir string, progress ProgressFunc) (string, error)
}

// ManagerOptions configures a Manager. Only Dir and Config are required.
type ManagerOptions struct {
	// NewClient builds the feed client for the current settings; it is
	// rebuilt when channel/feed change. Nil or failing at construction:
	// update checks are disabled (startup confirmation still runs).
	NewClient func(config.Updates) (Checker, error)
	// Config returns the live Updates settings.
	Config func() config.Updates
	// CurrentVersion is the running version (default: Version).
	CurrentVersion string
	// Dir is <dataDir>/updates: downloads and marker files.
	Dir string
	// Target is the running server executable that a binary update
	// replaces (default: os.Executable()).
	Target string
	// SelfApply reports whether this install may replace its own binary;
	// NotifyReason explains why not. See SelfApplyCapability.
	SelfApply    bool
	NotifyReason string
	// ActiveSessions returns how many playback / transcode / live TV
	// sessions are in progress. Nil: always idle.
	ActiveSessions func() int
	// RequestRestart asks the app to shut down gracefully and exit so the
	// service manager starts the new binary. Called at most once.
	RequestRestart func(reason string)
	// Boot is the result of ConfirmStartup for this process.
	Boot StartupResult
	// VersionRecordError blocks automatic installs if startup could not save version history.
	VersionRecordError error
	// Coordinator, when set (a clustered node that can self-apply),
	// coordinates installs with the other nodes; nil keeps the standalone
	// behaviour (install after the server has been idle for QuietPeriod).
	Coordinator Coordinator
	// NodeName labels this node in status (the lease holder is compared
	// with it); optional.
	NodeName string
	// OnAvailable, when set, hears each release version a check finds,
	// without the manager's lock held. Once it returns nil for a version it
	// is not called for that version again in this process; an error makes
	// the next check that finds the version call it again.
	OnAvailable func(version string) error
	// OnInstalled / OnRolledBack, when set, hear an update confirmed
	// healthy and a rolled-back one, without the manager's lock held. An
	// error retries on the next step; implementations dedupe by version.
	OnInstalled    func(u InstalledUpdate) error
	OnRolledBack   func(f FailedUpdate) error
	OnStatusChange func()
	// InstallID is a stable identity of this server (its machine
	// identifier). It is hashed locally into the staged-rollout bucket and
	// never sent anywhere. Empty: bucket 0 (no rollout wait).
	InstallID string
	// NotifyKind classifies a notify-only install (see SelfApplyMode) so
	// the console can show the exact way to update it.
	NotifyKind string
	// GOOS/GOARCH pick the download shown to notify-only installs
	// (default: runtime).
	GOOS, GOARCH string

	Now             func() time.Time
	Location        *time.Location // maintenance window zone (default time.Local)
	PollInterval    time.Duration
	PollJitter      time.Duration // < 0: none
	FirstCheckDelay time.Duration
	RetryInterval   time.Duration
	QuietPeriod     time.Duration
	HealthPeriod    time.Duration
	Tick            time.Duration
	RecheckBefore   time.Duration
	// DrainPropagationGrace waits after entering drain before restarting, even
	// at zero active sessions, so peers and load balancers observe draining=true.
	// Negative disables; zero defaults to DefaultDrainPropagationGrace when
	// Coordinator implements DrainPropagator (otherwise 0).
	DrainPropagationGrace time.Duration
	// Rand returns a uniform value in [0,1) for poll jitter (default
	// math/rand/v2).
	Rand func() float64
	// ApplyBinary / CleanupOld default to the package functions.
	ApplyBinary func(newPath, target string) error
	CleanupOld  func(target string) error
	Logger      *slog.Logger
}

// Manager polls the signed feed and, when allowed, downloads a release
// early and installs it at a safe moment: inside the maintenance window
// (unless the owner pressed "Update now") and after the server has been
// idle for the quiet period (unless forced).
type Manager struct {
	opts ManagerOptions
	log  *slog.Logger
	kick chan struct{}

	mu sync.Mutex

	automatic         automaticState
	automaticStateErr error

	announced      map[string]struct{} // releases OnAvailable accepted in this process
	client         Checker
	clientKey      string
	attemptedKey   string
	disabledReason string
	noKey          bool // build has no release key: never check
	state          string
	available      *Update
	failed         *FailedUpdate
	staged         string // verified download for available
	requested      bool
	force          bool
	lastCheck      time.Time
	lastOK         time.Time // last check that read the feed
	nextCheck      time.Time
	bucket         float64 // staged-rollout position in [0,1)
	installed      *InstalledUpdate
	announceDone   *InstalledUpdate // still to report through OnInstalled
	announceFailed *FailedUpdate    // still to report through OnRolledBack
	downloadAfter  time.Time
	applyAfter     time.Time
	lastErr        string
	lastActive     int
	lastSample     time.Time
	idleSince      time.Time
	startedAt      time.Time
	confirmed      bool
	restarting     bool
	checking       bool
	checkPending   bool

	// Rolling updates (Coordinator set).
	leaseHeld      bool      // lease taken by this process for a pending install
	draining       bool      // SetDraining(true) in effect
	drainStart     time.Time // when draining began
	holder         string    // node holding the lease, as last seen
	releasePending bool      // a lease from a previous update must be released
	reportFailed   string    // a rolled-back version still to report
}

const disabledBySettingsReason = "update checks are turned off in Maintenance › Updates"

// NewManager builds a Manager; it does not start polling (see Run).
func NewManager(opts ManagerOptions) *Manager {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Location == nil {
		opts.Location = time.Local
	}
	if opts.CurrentVersion == "" {
		opts.CurrentVersion = Version
	}
	if opts.Target == "" {
		if exe, err := os.Executable(); err == nil {
			opts.Target = exe
		}
	}
	if opts.Config == nil {
		opts.Config = func() config.Updates { return config.Updates{Enabled: true, Channel: ChannelStable} }
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&opts.PollInterval, DefaultPollInterval)
	def(&opts.FirstCheckDelay, DefaultFirstCheckDelay)
	def(&opts.RetryInterval, DefaultRetryInterval)
	def(&opts.QuietPeriod, DefaultQuietPeriod)
	def(&opts.HealthPeriod, DefaultHealthPeriod)
	def(&opts.Tick, DefaultTick)
	def(&opts.RecheckBefore, DefaultRecheckBefore)
	switch {
	case opts.PollJitter == 0:
		opts.PollJitter = DefaultPollJitter
	case opts.PollJitter < 0:
		opts.PollJitter = 0
	}
	switch {
	case opts.DrainPropagationGrace < 0:
		opts.DrainPropagationGrace = 0
	case opts.DrainPropagationGrace == 0:
		if _, ok := opts.Coordinator.(DrainPropagator); ok {
			opts.DrainPropagationGrace = DefaultDrainPropagationGrace
		}
	}
	if opts.Rand == nil {
		opts.Rand = rand.Float64
	}
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	if opts.GOARCH == "" {
		opts.GOARCH = runtime.GOARCH
	}
	if opts.ApplyBinary == nil {
		opts.ApplyBinary = ApplyBinary
	}
	if opts.CleanupOld == nil {
		opts.CleanupOld = CleanupOld
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.SelfApply && opts.Target == "" {
		opts.SelfApply, opts.NotifyReason = false, "cannot locate the running executable"
	}
	m := &Manager{opts: opts, log: opts.Logger, kick: make(chan struct{}, 1), state: StateIdle,
		bucket: RolloutBucket(opts.InstallID)}
	m.automatic, _, m.automaticStateErr = readAutomaticState(opts.Dir)
	m.automaticStateErr = errors.Join(m.automaticStateErr, opts.VersionRecordError)
	if m.automaticStateErr != nil {
		m.log.Warn("could not load automatic update settings", "err", m.automaticStateErr)
	}
	if opts.Boot.Confirming == nil {
		m.confirmed = true
	}
	var f FailedUpdate
	if ok, _ := readJSON(FailedPath(opts.Dir), &f); ok {
		m.failed = &f
	}
	if opts.Boot.RolledBack != nil {
		m.failed = opts.Boot.RolledBack
	}
	var inst InstalledUpdate
	if ok, _ := readJSON(InstalledPath(opts.Dir), &inst); ok && sameVersion(inst.To, opts.CurrentVersion) {
		m.installed = &inst
	}
	// Re-announce recent outcomes a previous process may not have
	// delivered (it restarted, or the rollback process exited at once);
	// the hooks dedupe by version.
	now := opts.Now()
	if m.installed != nil && now.Sub(m.installed.At) < bootNoticeFor {
		cp := *m.installed
		m.announceDone = &cp
	}
	if m.failed != nil && now.Sub(m.failed.At) < bootNoticeFor {
		cp := *m.failed
		m.announceFailed = &cp
	}
	if opts.NewClient == nil {
		m.disabledReason = ErrUpdatesDisabled.Error()
	} else {
		cfg := opts.Config()
		if !cfg.Enabled {
			m.disabledReason = disabledBySettingsReason
		} else {
			m.attemptedKey = clientKey(cfg)
			if c, err := opts.NewClient(cfg); err != nil {
				m.disabledReason = err.Error()
				m.noKey = errors.Is(err, ErrNoPublicKey)
				m.nextCheck = now.Round(0).Add(opts.RetryInterval)
			} else {
				m.client, m.clientKey = c, m.attemptedKey
			}
		}
	}
	return m
}

func clientKey(u config.Updates) string { return u.Channel + "\x00" + u.FeedURL }

// Enabled reports whether update checks run.
func (m *Manager) Enabled() bool {
	cfg := m.opts.Config()
	m.mu.Lock()
	defer m.mu.Unlock()
	return cfg.Enabled && m.client != nil && clientKey(cfg) == m.clientKey
}

// Wake prompts the manager to re-evaluate settings immediately.
func (m *Manager) Wake() {
	m.wake()
}

func (m *Manager) statusSig() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var avail, inst, fail string
	if m.available != nil {
		avail = m.available.Version()
	}
	if m.installed != nil {
		inst = m.installed.To
	}
	if m.failed != nil {
		fail = m.failed.Version + "|" + m.failed.Reason
	}
	return fmt.Sprintf("%s|%s|%t|%t|%t|%t|%t|%s|%s|%s|%s|%s|%t",
		m.state, m.lastErr, m.checking, m.checkPending, m.confirmed, m.requested, m.force,
		m.disabledReason, m.staged, avail, inst, fail, m.automatic.Hold != nil)
}

func (m *Manager) notifyStatusChanged(prev string) {
	if m.opts.OnStatusChange != nil && m.statusSig() != prev {
		m.opts.OnStatusChange()
	}
}

// CheckNow schedules a feed check, coalescing concurrent requests.
func (m *Manager) CheckNow() error {
	prev := m.statusSig()
	defer func() { m.notifyStatusChanged(prev) }()
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.opts.Config().Enabled || m.noKey || m.opts.NewClient == nil {
		return ErrUpdatesDisabled
	}
	if !m.checking && !m.checkPending {
		m.checkPending = true
		m.nextCheck = time.Time{}
		m.wake()
	}
	return nil
}

// Run drives the manager until ctx ends or a restart has been requested.
func (m *Manager) Run(ctx context.Context) {
	m.begin()
	t := time.NewTicker(m.opts.Tick)
	defer t.Stop()
	for {
		m.step(ctx)
		if m.isRestarting() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-m.kick:
		}
	}
}

func (m *Manager) begin() {
	now := m.opts.Now().Round(0)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.startedAt = now
	m.idleSince = now
	if m.opts.Coordinator != nil {
		switch {
		case m.opts.Boot.RolledBack != nil:
			m.reportFailed = m.opts.Boot.RolledBack.Version
		case m.opts.Boot.Confirming == nil:
			// Nothing to confirm: a lease this node still holds is left over
			// (an update that did not take effect, or a crash) — free it.
			m.releasePending = true
			// The rollback process restarted before it could tell the
			// cluster: report the restored-from release now, before the
			// lease goes back to nodes that would install it next.
			if m.failed != nil && m.failed.ReportPending {
				m.reportFailed = m.failed.Version
			}
		}
	}
	if m.nextCheck.IsZero() && !m.requested && !m.checkPending { // Keep initial retry deadlines and requests before Run
		m.nextCheck = now.Add(m.opts.FirstCheckDelay)
	}
}

func (m *Manager) isRestarting() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.restarting
}

func (m *Manager) wake() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// step is one evaluation of the state machine at the injected clock.
func (m *Manager) step(ctx context.Context) {
	prev := m.statusSig()
	defer func() { m.notifyStatusChanged(prev) }()
	now := m.opts.Now().Round(0)
	m.confirmIfHealthy(now)
	m.coordinate(ctx)
	m.announce()
	cfg := m.opts.Config()
	feedKey := clientKey(cfg)
	now, active := m.samplePlayback()
	m.mu.Lock()
	m.observePlaybackLocked(now, active)
	validSource := m.reconcileSourceLocked(cfg)
	enabled := cfg.Enabled && m.opts.NewClient != nil && !m.noKey
	due := !now.Before(m.nextCheck) || (!validSource && feedKey != m.attemptedKey)
	stop := m.restarting
	m.mu.Unlock()
	if !validSource {
		m.stopDrain(ctx)
	}
	if stop || !enabled {
		return
	}
	if due {
		m.check(ctx)
	}
	m.advance(ctx)
}

func (m *Manager) samplePlayback() (time.Time, int) {
	active := 0
	if m.opts.ActiveSessions != nil {
		active = m.opts.ActiveSessions()
	}
	return m.opts.Now().Round(0), active
}

func (m *Manager) observePlaybackLocked(now time.Time, active int) {
	if now.Before(m.lastSample) || now.Before(m.lastCheck) {
		m.idleSince = time.Time{}
		if m.draining {
			m.drainStart = now
		}
		m.lastCheck, m.lastOK, m.nextCheck = time.Time{}, time.Time{}, time.Time{}
		m.wake()
		m.downloadAfter = minTime(m.downloadAfter, now.Add(m.opts.RetryInterval))
		m.applyAfter = minTime(m.applyAfter, now.Add(m.opts.RetryInterval))
	}
	m.lastSample, m.lastActive = now, active
	if active > 0 {
		m.idleSince = time.Time{}
	} else if m.idleSince.IsZero() || now.Before(m.idleSince) {
		m.idleSince = now
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// confirmIfHealthy finishes a self-update once the new version has run for
// the health period: drop the marker, the rollback copy and old downloads.
func (m *Manager) confirmIfHealthy(now time.Time) {
	m.mu.Lock()
	if m.confirmed || m.startedAt.IsZero() || now.Sub(m.startedAt) < m.opts.HealthPeriod {
		m.mu.Unlock()
		return
	}
	p := m.opts.Boot.Confirming
	// A newer release may already be staged (checks run while confirming);
	// it must survive the cleanup of the confirmed update's download.
	keep := m.staged
	m.mu.Unlock()

	if err := removeIfExists(PendingPath(m.opts.Dir)); err != nil {
		m.log.Warn("updater: remove update marker", "err", err)
		return // Retry on the next step so the marker cannot count another start after confirmation.
	}
	target := p.Target
	if target == "" {
		target = m.opts.Target
	}
	cleanupLeftovers(target, m.opts.CleanupOld, m.log)
	if err := refreshInstallerVersion(target, strings.TrimPrefix(p.To, "v")); err != nil {
		m.log.Warn("updater: refresh Windows installer version", "err", err)
	}
	m.cleanDownloads(keep)
	forgetFailedIfSuperseded(m.opts.Dir, m.opts.CurrentVersion, m.log)
	inst := &InstalledUpdate{From: p.From, To: p.To, At: p.AppliedAt}
	if inst.At.IsZero() {
		inst.At = now
	}
	if err := writeJSONAtomic(InstalledPath(m.opts.Dir), inst); err != nil {
		m.log.Warn("updater: record the finished update", "err", err)
	}
	m.mu.Lock()
	m.confirmed = true
	if m.failed != nil && !Newer(m.failed.Version, m.opts.CurrentVersion) {
		m.failed = nil
	}
	m.installed = inst
	cp := *inst
	m.announceDone = &cp
	if m.opts.Coordinator != nil {
		m.releasePending = true // the next node may update now
	}
	m.mu.Unlock()
	m.log.Info("updater: update confirmed healthy", "from", p.From, "version", p.To)
}

// announce reports a finished or rolled-back update through the owner's
// notification hooks; a failed delivery is retried on the next step.
func (m *Manager) announce() {
	m.mu.Lock()
	done, failed := m.announceDone, m.announceFailed
	m.mu.Unlock()
	if done != nil && m.opts.OnInstalled != nil {
		if err := m.opts.OnInstalled(*done); err != nil {
			m.log.Debug("updater: announce finished update", "version", done.To, "err", err)
		} else {
			m.mu.Lock()
			if m.announceDone == done {
				m.announceDone = nil
			}
			m.mu.Unlock()
		}
	}
	if failed != nil && m.opts.OnRolledBack != nil {
		if err := m.opts.OnRolledBack(*failed); err != nil {
			m.log.Debug("updater: announce rolled-back update", "version", failed.Version, "err", err)
		} else {
			m.mu.Lock()
			if m.announceFailed == failed {
				m.announceFailed = nil
			}
			m.mu.Unlock()
		}
	}
}

// DismissInstalled hides the "Updated to X" note in Status.
func (m *Manager) DismissInstalled() error {
	prev := m.statusSig()
	defer func() { m.notifyStatusChanged(prev) }()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.installed = nil
	return removeIfExists(InstalledPath(m.opts.Dir))
}

// reconcileSourceLocked invalidates offers and manual requests from a feed
// that is no longer selected, even if the new client cannot be built.
func (m *Manager) reconcileSourceLocked(cfg config.Updates) bool {
	if cfg.Enabled && m.client != nil && m.clientKey == clientKey(cfg) {
		return true
	}
	m.client, m.clientKey = nil, ""
	if !cfg.Enabled {
		m.attemptedKey = ""
		m.disabledReason = disabledBySettingsReason
		m.checkPending = false
	}
	m.resetAvailableLocked()
	m.requested, m.force = false, false
	m.state = StateIdle
	return false
}

func (m *Manager) check(ctx context.Context) {
	cfg := m.opts.Config()
	key := clientKey(cfg)
	m.mu.Lock()
	validSource := m.reconcileSourceLocked(cfg)
	m.checkPending = false
	m.checking = cfg.Enabled
	client := m.client
	if cfg.Enabled {
		m.attemptedKey = key
	}
	m.mu.Unlock()
	if !validSource {
		m.stopDrain(ctx)
	}
	if !cfg.Enabled {
		return
	}
	defer func() { m.mu.Lock(); m.checking = false; m.mu.Unlock() }()
	if client == nil {
		c, err := m.opts.NewClient(cfg)
		now := m.opts.Now().Round(0)
		if err == nil && c == nil {
			err = errors.New("update feed is unavailable")
		}
		m.mu.Lock()
		if err != nil {
			m.noKey = errors.Is(err, ErrNoPublicKey)
			if m.noKey {
				m.disabledReason = err.Error()
			} else {
				m.lastErr = "update feed settings: " + err.Error()
				m.nextCheck = now.Add(m.opts.RetryInterval)
			}
			m.mu.Unlock()
			return
		}
		m.client, m.clientKey, m.disabledReason = c, key, ""
		client = c
		m.mu.Unlock()
	}

	upd, err := client.Check(ctx)
	now := m.opts.Now().Round(0)
	cfg = m.opts.Config()

	var announce, announceKey string
	defer func() {
		// Runs after the unlock below.
		if announce == "" || m.opts.OnAvailable == nil {
			return
		}
		if err := m.opts.OnAvailable(announce); err != nil {
			m.log.Warn("updater: update announcement failed; retrying at the next check", "version", announce, "err", err)
			return
		}
		m.mu.Lock()
		if m.announced == nil {
			m.announced = make(map[string]struct{})
		}
		m.announced[announceKey] = struct{}{}
		m.mu.Unlock()
	}()
	m.mu.Lock()
	release := false
	defer func() {
		m.mu.Unlock()
		if release {
			m.stopDrain(ctx)
		}
	}()
	if !m.reconcileSourceLocked(cfg) {
		release = true
		return
	}
	m.lastCheck = now
	if err != nil {
		if ctx.Err() == nil {
			m.lastErr = "check: " + err.Error()
			m.log.Warn("updater: check failed", "err", err)
		}
		m.nextCheck = now.Add(m.opts.RetryInterval)
		return
	}
	m.nextCheck = now.Add(m.pollDelay())
	m.lastOK = now
	m.lastErr = ""

	if upd != nil && m.failed != nil && sameVersion(upd.Version(), m.failed.Version) {

		m.log.Info("updater: skipping previously rolled-back version", "version", upd.Version())
		upd = nil
	}
	if upd == nil {
		release = true
		m.state = StateIdle
		m.resetAvailableLocked()
		m.requested, m.force = false, false
		return
	}
	if !sameOffer(m.available, upd) {
		if m.available != nil {
			m.requested, m.force = false, false
			m.state = StateIdle
			release = true
		}
		m.resetAvailableLocked()
		m.log.Info("updater: update available", "current", m.opts.CurrentVersion, "available", upd.Version(), "kind", upd.Artifact.Kind)
	}
	announceKey = ReleaseVersionKey(upd.Version())
	if _, delivered := m.announced[announceKey]; !delivered {
		announce = upd.Version()
	}
	m.available = upd
	if ok, _ := m.selfApplicableLocked(upd); !ok {
		m.requested, m.force = false, false
	}
}

// A staged file belongs to one artifact. Release notes and rollout metadata
// can change without invalidating the binary.
func sameOffer(a, b *Update) bool {
	return a != nil && b != nil && a.Version() == b.Version() && *a.Artifact == *b.Artifact
}

// pollDelay is the poll interval with random jitter, never shorter than
// half the interval.
func (m *Manager) pollDelay() time.Duration {
	d := m.opts.PollInterval
	if j := m.opts.PollJitter; j > 0 {
		d += time.Duration((m.opts.Rand()*2 - 1) * float64(j))
	}
	return max(d, m.opts.PollInterval/2)
}

// resetAvailableLocked forgets the offered release. A download staged for
// it is deleted: the feed no longer offers it (pulled, or superseded), so
// it must never be installed.
func (m *Manager) resetAvailableLocked() {
	if m.staged != "" {
		_ = os.Remove(m.staged)
	}
	m.available = nil
	m.staged = ""
	m.downloadAfter, m.applyAfter = time.Time{}, time.Time{}
}

// selfApplicableLocked reports whether upd can be installed by this process.
func (m *Manager) selfApplicableLocked(upd *Update) (bool, string) {
	if !m.opts.SelfApply {
		return false, m.opts.NotifyReason
	}
	if upd != nil && upd.Artifact.Kind != KindBinary {
		return false, "this release is distributed as an installer for this platform"
	}
	return true, ""
}

func (m *Manager) advance(ctx context.Context) {
	now := m.opts.Now().Round(0)
	cfg := m.opts.Config()
	m.mu.Lock()
	m.reconcileSourceLocked(cfg)
	upd := m.available
	if state := m.offerStateLocked(now, cfg, upd); state != "" {
		m.state = state
		m.mu.Unlock()
		m.stopDrain(ctx)
		return
	}
	staged, client := m.staged, m.client
	if staged == "" {
		if now.Before(m.downloadAfter) {
			m.state = StateIdle
			m.mu.Unlock()
			m.stopDrain(ctx)
			return
		}
		m.state = StateDownloading
		m.mu.Unlock()
		m.stopDrain(ctx)
		path, err := client.Download(ctx, upd, m.opts.Dir, nil)
		now = m.opts.Now().Round(0)
		cfg = m.opts.Config()
		m.mu.Lock()
		if !m.reconcileSourceLocked(cfg) || m.available != upd {
			m.mu.Unlock()
			if err == nil {
				_ = os.Remove(path)
			}
			return
		}
		if err != nil {
			if ctx.Err() == nil {
				m.lastErr = "download: " + err.Error()
				m.log.Warn("updater: download failed", "version", upd.Version(), "err", err)
			}
			m.downloadAfter = now.Add(m.opts.RetryInterval)
			m.state = StateIdle
			m.mu.Unlock()
			return
		}
		m.staged, staged = path, path
		m.lastErr = ""
		m.state = StateStaged
		m.mu.Unlock()
		m.cleanDownloads(path)
		m.log.Info("updater: update downloaded and verified; waiting for a safe moment", "version", upd.Version())
	} else {
		m.mu.Unlock()
	}

	if state := m.evaluateRestart(ctx, upd, staged); state != StateApplying && state != StateDraining {
		return
	}
	if m.opts.Coordinator != nil && !m.acquireDrain(ctx, upd) {
		return
	}
	if m.opts.Coordinator == nil || m.evaluateRestart(ctx, upd, staged) == StateApplying {
		m.apply(ctx, upd, staged)
	}
}

// offerStateLocked returns a waiting state if the selected offer cannot
// proceed. An empty state permits staging and restart planning.
func (m *Manager) offerStateLocked(now time.Time, cfg config.Updates, upd *Update) string {
	auto := cfg.AutoUpdate && m.automatic.Hold == nil && m.automaticStateErr == nil
	if upd == nil || m.available != upd || !(auto || m.requested) {
		return StateIdle
	}
	if ok, _ := m.selfApplicableLocked(upd); !ok {
		return StateIdle
	}
	if !m.requested && now.Before(m.installAfter(upd)) {
		return StateWaitingRollout
	}
	return ""
}

// evaluateRestart refreshes the inputs shared by standalone and rolling
// installs. The rolling path evaluates again after admission closes.
func (m *Manager) evaluateRestart(ctx context.Context, upd *Update, staged string) string {
	now, active := m.samplePlayback()
	cfg := m.opts.Config()
	m.mu.Lock()
	m.observePlaybackLocked(now, active)
	m.reconcileSourceLocked(cfg)
	state := m.restartStateLocked(now, cfg, upd, staged)
	if state != StateApplying {
		m.state = state
	}
	m.mu.Unlock()
	if state != StateApplying && state != StateDraining {
		m.stopDrain(ctx)
	}
	return state
}

func (m *Manager) restartStateLocked(now time.Time, cfg config.Updates, upd *Update, staged string) string {
	if state := m.offerStateLocked(now, cfg, upd); state != "" {
		return state
	}
	if m.staged == "" || m.staged != staged {
		return StateIdle
	}
	beta := cfg.Channel == ChannelBeta
	open := m.requested || (!beta && inWindow(now.In(m.opts.Location), cfg))
	early := !open && (beta || upd.Manifest.Critical)
	force := m.requested && m.force
	quiet := m.lastActive == 0 && !m.idleSince.IsZero() && now.Sub(m.idleSince) >= m.opts.QuietPeriod
	switch {
	case !open && !early:
		return StateWaitingWindow
	case !m.confirmed:
		return StateWaitingIdle
	case m.releasePending || m.reportFailed != "":
		return StateStaged
	case !force && (m.opts.Coordinator == nil || early) && !quiet:
		return StateWaitingIdle
	case now.Before(m.applyAfter):
		return StateStaged
	case m.draining && m.lastActive > 0 && !force && now.Sub(m.drainStart) < maxDrain(cfg):
		return StateDraining
	case m.draining && !force && m.opts.DrainPropagationGrace > 0 && now.Sub(m.drainStart) < m.opts.DrainPropagationGrace:
		return StateDraining
	case m.needsRecheckLocked(now):
		if m.draining {
			return StateDraining
		}
		return StateStaged
	default:
		return StateApplying
	}
}

// needsRecheckLocked holds an automatic install until the feed has been
// read within RecheckBefore, so a release pulled since the last check is
// never installed. It schedules that check at most once per RecheckBefore,
// so an unreachable feed is not hammered.
func (m *Manager) needsRecheckLocked(now time.Time) bool {
	if m.requested || (!m.lastOK.IsZero() && now.Sub(m.lastOK) <= m.opts.RecheckBefore) {
		return false
	}
	if now.Sub(m.lastCheck) > m.opts.RecheckBefore && m.nextCheck.After(now) {
		m.nextCheck = now
		m.wake()
	}
	return true
}

// installAfter is when the staged rollout lets this server install upd on
// its own: PublishedAt plus its bucket's share of RolloutHours. Zero when
// the release is critical or not staged.
func (m *Manager) installAfter(upd *Update) time.Time {
	mf := upd.Manifest
	if mf.Critical || mf.RolloutHours <= 0 || mf.PublishedAt.IsZero() {
		return time.Time{}
	}
	span := time.Duration(min(mf.RolloutHours, MaxRolloutHours)) * time.Hour
	return mf.PublishedAt.Add(time.Duration(m.bucket * float64(span)))
}

// RolloutBucket maps an install identity to a stable position in [0,1)
// for staged rollouts. Only a local hash is used; nothing leaves the server.
func RolloutBucket(id string) float64 {
	if id == "" {
		return 0
	}
	sum := sha256.Sum256([]byte("ether-update-rollout:" + id))
	return float64(binary.BigEndian.Uint64(sum[:8])>>11) / (1 << 53)
}

func (m *Manager) apply(ctx context.Context, upd *Update, staged string) {
	fail := func(msg string, err error, redownload bool) {
		m.log.Error("updater: "+msg, "version", upd.Version(), "err", err)
		m.mu.Lock()
		m.lastErr = msg + ": " + err.Error()
		m.applyAfter = m.opts.Now().Round(0).Add(m.opts.RetryInterval)
		if redownload {
			m.staged = ""
		}
		m.state = StateStaged
		m.mu.Unlock()
		m.stopDrain(ctx)
	}
	// The download sat on disk while we waited; verify it again.
	if err := VerifyFile(staged, upd.Artifact); err != nil {
		_ = os.Remove(staged)
		fail("staged update failed verification", err, true)
		return
	}
	if m.evaluateRestart(ctx, upd, staged) != StateApplying {
		return
	}
	m.mu.Lock()
	m.state = StateApplying
	active := m.lastActive
	m.mu.Unlock()
	if m.opts.Coordinator != nil && active > 0 {
		m.log.Warn("updater: installing with sessions still active", "activeSessions", active)
	}
	now := m.opts.Now().Round(0)
	target := m.opts.Target
	p := Pending{From: m.opts.CurrentVersion, To: upd.Version(), Target: target, AppliedAt: now}
	if err := writeJSONAtomic(PendingPath(m.opts.Dir), &p); err != nil {
		fail("write update marker", err, false)
		return
	}
	if err := m.opts.ApplyBinary(staged, target); err != nil {
		_ = removeIfExists(PendingPath(m.opts.Dir))
		fail("install update", err, false)
		return
	}
	m.log.Info("updater: update installed; restarting", "from", p.From, "to", p.To, "target", target)
	m.mu.Lock()
	m.restarting = true
	m.mu.Unlock()
	if m.opts.RequestRestart != nil {
		m.opts.RequestRestart(fmt.Sprintf("updated %s → %s", p.From, p.To))
	}
}

// coordinate does the lease bookkeeping that does not depend on an
// available update: renew the lease while confirming a just-installed
// version, release it once confirmed (or when left over), and report a
// rollback.
func (m *Manager) coordinate(ctx context.Context) {
	c := m.opts.Coordinator
	if c == nil {
		return
	}
	m.mu.Lock()
	confirming := !m.confirmed && m.opts.Boot.Confirming != nil
	release, failed := m.releasePending, m.reportFailed
	m.mu.Unlock()
	if failed != "" {
		if err := c.ReportFailed(ctx, failed); err != nil {
			// Keep any lease until the cluster knows: releasing it first
			// would hand the bad release to the next node.
			m.log.Debug("updater: report rolled-back release to the cluster", "err", err)
			return
		}
		m.log.Warn("updater: told the other cluster nodes to skip the rolled-back release", "version", failed)
		m.mu.Lock()
		m.reportFailed = ""
		if m.failed != nil && sameVersion(m.failed.Version, failed) {
			m.failed.ReportPending = false
		}
		m.mu.Unlock()
		m.markFailedReported(failed)
	}
	switch {
	case confirming:
		// Keep the lease for the original release tag while the new version
		// proves itself. The running build can omit the tag's v prefix.
		ok, holder, err := c.AcquireUpdate(ctx, m.opts.Boot.Confirming.To)
		if err != nil {
			m.log.Debug("updater: renew cluster update lease while confirming", "err", err)
		} else if !ok {
			m.log.Warn("updater: cluster update lease held by another node while confirming", "holder", holder, "version", m.opts.CurrentVersion)
			m.mu.Lock()
			m.leaseHeld = false
			m.holder = holder
			m.mu.Unlock()
		} else {
			m.mu.Lock()
			m.holder = m.opts.NodeName
			m.mu.Unlock()
		}
	case release:
		if err := c.ReleaseUpdate(ctx); err != nil {
			m.log.Debug("updater: release cluster update lease", "err", err)
			return
		}
		m.mu.Lock()
		m.releasePending = false
		if m.holder == m.opts.NodeName {
			m.holder = ""
		}
		m.mu.Unlock()
	}
}

// markFailedReported clears ReportPending in the failed-version record so
// later starts do not report it again.
func (m *Manager) markFailedReported(version string) {
	var f FailedUpdate
	if ok, err := readJSON(FailedPath(m.opts.Dir), &f); !ok || err != nil || !f.ReportPending || !sameVersion(f.Version, version) {
		return
	}
	f.ReportPending = false
	if err := writeJSONAtomic(FailedPath(m.opts.Dir), &f); err != nil {
		m.log.Warn("updater: record that the rolled-back release was reported", "err", err)
	}
}

// maxDrain is the configured drain bound.
func maxDrain(cfg config.Updates) time.Duration {
	if d := time.Duration(cfg.MaxDrain); d > 0 {
		return d
	}
	return DefaultMaxDrain
}

// acquireDrain takes or renews the lease and closes playback admission.
func (m *Manager) acquireDrain(ctx context.Context, upd *Update) bool {
	c := m.opts.Coordinator
	ok, holder, err := c.AcquireUpdate(ctx, upd.Version())
	now := m.opts.Now().Round(0)
	switch {
	case errors.Is(err, ErrClusterRolledBack):
		m.stopDrain(ctx)
		m.mu.Lock()
		m.log.Warn("updater: skipping a release that rolled back on another cluster node", "version", upd.Version())
		m.failed = &FailedUpdate{Version: upd.Version(), From: m.opts.CurrentVersion, At: now,
			Reason: "rolled back on another cluster node"}

		m.resetAvailableLocked()
		m.requested, m.force = false, false
		m.state = StateIdle
		m.mu.Unlock()
		return false
	case err != nil:
		// Never install without the lease; keep any drain in place and
		// try again next tick.
		m.mu.Lock()
		m.lastErr = "cluster update lease: " + err.Error()
		if !m.draining {
			m.state = StateWaitingTurn
		}
		m.mu.Unlock()
		return false
	case !ok:
		m.stopDrain(ctx) // lost a lease we had (it expired and was taken)
		m.mu.Lock()
		m.holder, m.state = holder, StateWaitingTurn
		m.mu.Unlock()
		return false
	}
	m.mu.Lock()
	m.leaseHeld, m.holder = true, m.opts.NodeName
	if m.lastErr != "" && strings.HasPrefix(m.lastErr, "cluster update lease: ") {
		m.lastErr = ""
	}
	start := !m.draining
	if start {
		m.draining, m.drainStart = true, now
	}
	m.mu.Unlock()
	if start {
		m.log.Info("updater: holding the cluster update lease; draining this node before installing", "version", upd.Version())
		c.SetDraining(true)
		if prop, ok := c.(DrainPropagator); ok {
			pctx, cancel := context.WithTimeout(ctx, drainPropagateTimeout)
			if err := prop.PropagateDrain(pctx); err != nil {
				m.log.Warn("updater: propagate draining state to cluster", "err", err)
			}
			cancel()
		}
	}
	return true
}

// stopDrain ends a drain and gives back a lease taken for an install that
// is not going ahead.
func (m *Manager) stopDrain(ctx context.Context) {
	c := m.opts.Coordinator
	if c == nil {
		return
	}
	m.mu.Lock()
	if m.restarting {
		m.mu.Unlock()
		return
	}
	draining, held := m.draining, m.leaseHeld
	if held {
		m.holder = ""
	}
	m.draining, m.drainStart, m.leaseHeld = false, time.Time{}, false
	m.mu.Unlock()
	if draining {
		m.log.Info("updater: install postponed; this node is back in rotation")
		c.SetDraining(false)
	}
	if held {
		if err := c.ReleaseUpdate(ctx); err != nil {
			m.log.Debug("updater: release cluster update lease", "err", err)
			m.mu.Lock()
			m.releasePending = true
			m.mu.Unlock()
		}
	}
}

// cleanDownloads removes old downloaded artifacts, keeping keep and the
// marker files, so years of releases never pile up in the data dir.
func (m *Manager) cleanDownloads(keep string) {
	entries, err := os.ReadDir(m.opts.Dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || name == pendingFile || name == failedFile || name == installedFile || strings.HasSuffix(name, ".json.tmp") {
			continue
		}
		p := filepath.Join(m.opts.Dir, name)
		if keep != "" && filepath.Clean(p) == filepath.Clean(keep) {
			continue
		}
		_ = os.Remove(p)
	}
}

// UpdateNow asks for the available update (checking the feed first if none
// is known) to be installed as soon as the server is idle, ignoring the
// maintenance window. force also skips the idle wait.
func (m *Manager) UpdateNow(force bool) error {
	prev := m.statusSig()
	defer func() { m.notifyStatusChanged(prev) }()
	cfg := m.opts.Config()
	m.mu.Lock()
	defer m.mu.Unlock()
	if !cfg.Enabled {
		return fmt.Errorf("%w: %s", ErrUpdatesDisabled, disabledBySettingsReason)
	}
	if m.client == nil || m.clientKey != clientKey(cfg) {
		if m.disabledReason != "" {
			return fmt.Errorf("%w: %s", ErrUpdatesDisabled, m.disabledReason)
		}
		return ErrUpdatesDisabled
	}
	if ok, why := m.selfApplicableLocked(m.available); !ok {
		return fmt.Errorf("%w: %s", ErrNotSelfApplicable, why)
	}
	if m.restarting {
		return nil
	}
	m.requested = true
	m.force = m.force || force
	m.lastErr = ""
	m.downloadAfter, m.applyAfter = time.Time{}, time.Time{}
	if m.available == nil {
		m.nextCheck = time.Time{}
	}
	m.wake()
	return nil
}

// Window is the maintenance window as reported by Status.
type Window struct {
	Start string `json:"start"`
	End   string `json:"end"`
	Open  bool   `json:"open"`
}

// AvailableUpdate describes the newest release on the feed.
type AvailableUpdate struct {
	Version     string     `json:"version"`
	Kind        string     `json:"kind"`
	NotesURL    string     `json:"notesUrl,omitempty"`
	Notes       string     `json:"notes,omitempty"`
	PublishedAt *time.Time `json:"publishedAt,omitempty"`
	Staged      bool       `json:"staged"`
	// Critical: a security fix that installs at the next quiet moment.
	Critical bool `json:"critical,omitempty"`
	// InstallAfter is when the staged rollout lets this server install it
	// on its own (set while that is still ahead).
	InstallAfter *time.Time `json:"installAfter,omitempty"`
	// DownloadURL / DownloadName: what a notify-only install downloads (the
	// macOS DMG, the .deb/.rpm package, the platform installer).
	DownloadURL  string `json:"downloadUrl,omitempty"`
	DownloadName string `json:"downloadName,omitempty"`
}

// ManagerStatus is the admin-facing snapshot.
type ManagerStatus struct {
	Enabled            bool             `json:"enabled"`
	Checking           bool             `json:"checking"`
	DisabledReason     string           `json:"disabledReason,omitempty"`
	Current            string           `json:"current"`
	Available          *AvailableUpdate `json:"available,omitempty"`
	Capability         string           `json:"capability"`
	CapabilityReason   string           `json:"capabilityReason,omitempty"`
	State              string           `json:"state"`
	AutoUpdate         bool             `json:"autoUpdate"`
	Requested          bool             `json:"requested"`
	Force              bool             `json:"force"`
	LastCheck          *time.Time       `json:"lastCheck,omitempty"`
	NextCheck          *time.Time       `json:"nextCheck,omitempty"`
	LastError          string           `json:"lastError,omitempty"`
	Window             Window           `json:"window"`
	ActiveSessions     int              `json:"activeSessions"`
	IdleSince          *time.Time       `json:"idleSince,omitempty"`
	QuietPeriodSeconds int              `json:"quietPeriodSeconds"`
	Confirming         bool             `json:"confirming"`
	FailedVersion      string           `json:"failedVersion,omitempty"`
	FailedReason       string           `json:"failedReason,omitempty"`
	Note               string           `json:"note,omitempty"`
	Channel            string           `json:"channel"`

	AutomaticUpdateHold             *AutomaticUpdateHold `json:"automaticUpdateHold,omitempty"`
	AutomaticUpdateStateUnavailable bool                 `json:"automaticUpdateStateUnavailable,omitempty"`
	// NotifyKind says how a notify-only install is updated (NotifyKind*
	// constants), so the console can show the exact steps.
	NotifyKind string `json:"notifyKind,omitempty"`
	Arch       string `json:"arch"`
	// Installed is the last update that installed and confirmed healthy,
	// until the owner dismisses it (or a week passes).
	Installed *InstalledUpdate `json:"installed,omitempty"`
	// Cluster is the rolling-update state of a clustered node.
	Cluster *ClusterUpdateStatus `json:"cluster,omitempty"`
}

// ClusterUpdateStatus is a clustered node's part in a rolling update.
type ClusterUpdateStatus struct {
	// LeaseHeld is true while this node holds the cluster update lease
	// for an install.
	LeaseHeld bool `json:"leaseHeld"`
	// LeaseHolder is the node last seen holding the lease (this node's
	// name when LeaseHeld).
	LeaseHolder     string     `json:"leaseHolder,omitempty"`
	Draining        bool       `json:"draining"`
	DrainStarted    *time.Time `json:"drainStarted,omitempty"`
	MaxDrainSeconds int        `json:"maxDrainSeconds"`
}

// Status snapshots the manager.
func (m *Manager) Status() ManagerStatus {
	cfg := m.opts.Config()
	now := m.opts.Now().Round(0)
	start, end := windowBounds(cfg)
	m.mu.Lock()
	defer m.mu.Unlock()
	enabled := cfg.Enabled && m.client != nil && m.clientKey == clientKey(cfg)
	disabledReason := m.disabledReason
	if !cfg.Enabled {
		disabledReason = disabledBySettingsReason
	}
	st := ManagerStatus{
		Enabled:            enabled,
		Checking:           m.checking || m.checkPending,
		DisabledReason:     disabledReason,
		Current:            m.opts.CurrentVersion,
		State:              m.state,
		AutoUpdate:         cfg.AutoUpdate,
		Requested:          m.requested,
		Force:              m.force,
		LastError:          m.lastErr,
		Window:             Window{Start: start, End: end, Open: inWindow(now.In(m.opts.Location), cfg)},
		ActiveSessions:     m.lastActive,
		QuietPeriodSeconds: int(m.opts.QuietPeriod / time.Second),
		Confirming:         !m.confirmed,
		Note:               m.opts.Boot.Note,
		Channel:            cfg.Channel,
		Arch:               m.opts.GOARCH,

		AutomaticUpdateHold:             m.automatic.Hold,
		AutomaticUpdateStateUnavailable: m.automaticStateErr != nil,
	}
	if st.Channel == "" {
		st.Channel = ChannelStable
	}
	if m.installed != nil && now.Sub(m.installed.At) < installedNoticeFor {
		cp := *m.installed
		st.Installed = &cp
	}
	tp := func(t time.Time) *time.Time {
		if t.IsZero() {
			return nil
		}
		return &t
	}
	st.LastCheck = tp(m.lastCheck)
	if cfg.Enabled && (st.Enabled || m.attemptedKey == clientKey(cfg)) {
		st.NextCheck = tp(m.nextCheck)
	}
	st.IdleSince = tp(m.idleSince)
	if m.opts.Coordinator != nil {
		st.Cluster = &ClusterUpdateStatus{LeaseHeld: m.leaseHeld, LeaseHolder: m.holder, Draining: m.draining,
			DrainStarted: tp(m.drainStart), MaxDrainSeconds: int(maxDrain(cfg) / time.Second)}
	}
	if enabled && m.available != nil {
		mf := m.available.Manifest
		st.Available = &AvailableUpdate{
			Version:  mf.Version,
			Kind:     m.available.Artifact.Kind,
			NotesURL: mf.NotesURL,
			Notes:    mf.Notes,
			Staged:   m.staged != "",
		}
		if !mf.PublishedAt.IsZero() {
			pub := mf.PublishedAt
			st.Available.PublishedAt = &pub
		}
		st.Available.Critical = mf.Critical
		if at := m.installAfter(m.available); now.Before(at) {
			st.Available.InstallAfter = &at
		}
	}
	switch ok, why := m.selfApplicableLocked(m.available); {
	case !enabled:
		st.Capability = CapabilityDisabled
	case ok:
		st.Capability = CapabilitySelfApply
	default:
		st.Capability, st.CapabilityReason = CapabilityNotifyOnly, why
		st.NotifyKind = m.opts.NotifyKind
		if m.opts.SelfApply { // the release ships only an installer here
			st.NotifyKind = NotifyKindInstaller
		}
		if st.Available != nil {
			st.Available.DownloadURL, st.Available.DownloadName = m.manualDownload(st.NotifyKind)
		}
	}
	if m.failed != nil {
		st.FailedVersion, st.FailedReason = m.failed.Version, m.failed.Reason
		if st.State == StateIdle && m.available == nil {
			st.State = StateRolledBack
		}
	}
	return st
}

// manualDownload picks the file a notify-only install downloads by hand.
func (m *Manager) manualDownload(kind string) (url, name string) {
	upd := m.available
	if upd == nil {
		return "", ""
	}
	mf := upd.Manifest
	switch kind {
	case NotifyKindMacOS, NotifyKindInstaller, NotifyKindUnsupervised, NotifyKindUnwritable:
		if a, err := mf.ArtifactFor(m.opts.GOOS, m.opts.GOARCH, KindInstaller); err == nil {
			return a.URL, artifactName(a)
		}
	case NotifyKindDeb, NotifyKindRPM:
		// Packages sit beside the bare binaries on the release; the
		// manifest lists only the binaries.
		a, err := mf.ArtifactFor(m.opts.GOOS, m.opts.GOARCH, KindBinary)
		if err != nil {
			return "", ""
		}
		i := strings.LastIndex(a.URL, "/")
		if i < 0 {
			return "", ""
		}
		name := fmt.Sprintf("ether_%s_%s_%s.%s", strings.TrimPrefix(mf.Version, "v"), m.opts.GOOS, m.opts.GOARCH, kind)
		return a.URL[:i+1] + name, name
	}
	return "", ""
}

func artifactName(a *Artifact) string {
	if a.Filename != "" {
		return a.Filename
	}
	return filepath.Base(strings.Split(a.URL, "?")[0])
}

// parseClock parses "HH:MM" into minutes past midnight.
func parseClock(s string) (int, bool) {
	s = strings.TrimSpace(s)
	t, err := time.Parse("15:04", s)
	if err != nil || len(s) != 5 {
		return 0, false
	}
	return t.Hour()*60 + t.Minute(), true
}

// windowBounds returns the effective window (defaults for empty/invalid).
func windowBounds(cfg config.Updates) (start, end string) {
	start, end = cfg.MaintenanceStart, cfg.MaintenanceEnd
	if _, ok := parseClock(start); !ok {
		start = DefaultWindowStart
	}
	if _, ok := parseClock(end); !ok {
		end = DefaultWindowEnd
	}
	return start, end
}

// inWindow reports whether local time t falls inside [start, end). The
// window wraps midnight when end <= start; start == end means always open.
func inWindow(t time.Time, cfg config.Updates) bool {
	return InMaintenanceWindow(t, cfg)
}

// Environment describes the install for SelfApplyCapability.
type Environment struct {
	GOOS        string
	Target      string // running executable
	Dev         bool   // IsDev()
	InContainer bool
	// Supervised: a service manager restarts the process after it exits.
	Supervised bool
	// DirWritable probes the executable's directory (default: DirWritable).
	DirWritable func(dir string) bool
	// Exists reports whether a path exists (default: os.Stat); it tells a
	// Debian-family package install from an RPM one.
	Exists func(path string) bool
}

// Notify-only install kinds (SelfApplyMode, ManagerStatus.NotifyKind).
const (
	NotifyKindDev          = "dev"
	NotifyKindMacOS        = "macos"
	NotifyKindContainer    = "container"
	NotifyKindDeb          = "deb"
	NotifyKindRPM          = "rpm"
	NotifyKindPackage      = "package" // another package manager (snap, ...)
	NotifyKindUnsupervised = "unsupervised"
	NotifyKindUnwritable   = "unwritable"
	NotifyKindUnknown      = "unknown"
	// NotifyKindInstaller: the release ships only an installer for this
	// platform.
	NotifyKindInstaller = "installer"
)

// SelfApplyCapability decides whether this install may replace its own
// binary. Anything owned by something else — a package manager, a
// container image, a signed macOS app bundle — is notify-only.
func SelfApplyCapability(env Environment) (bool, string) {
	ok, _, why := SelfApplyMode(env)
	return ok, why
}

// SelfApplyMode is SelfApplyCapability plus the NotifyKind of a
// notify-only install.
func SelfApplyMode(env Environment) (ok bool, kind, reason string) {
	if env.DirWritable == nil {
		env.DirWritable = DirWritable
	}
	if env.Exists == nil {
		env.Exists = func(p string) bool { _, err := os.Stat(p); return err == nil }
	}
	switch {
	case env.Dev:
		return false, NotifyKindDev, "development build"
	case env.GOOS == "darwin":
		return false, NotifyKindMacOS, "the macOS app is updated with its installer"
	case env.InContainer:
		return false, NotifyKindContainer, "running in a container; pull the new image instead"
	case env.Target == "":
		return false, NotifyKindUnknown, "cannot locate the running executable"
	case env.GOOS == "linux" && packageManaged(env.Target):
		kind := NotifyKindPackage
		switch {
		case strings.HasPrefix(env.Target, "/snap/"):
		case env.Exists("/var/lib/dpkg/info/ether.list"):
			kind = NotifyKindDeb
		case env.Exists("/usr/bin/rpm"):
			kind = NotifyKindRPM
		case env.Exists("/usr/bin/dpkg"):
			kind = NotifyKindDeb
		}
		return false, kind, "installed by the system package manager; update with it"
	case !env.Supervised:
		return false, NotifyKindUnsupervised, "not running as a service, so nothing would restart Ether after an update"
	case !env.DirWritable(filepath.Dir(env.Target)):
		return false, NotifyKindUnwritable, "the install directory is not writable by the Ether service"
	}
	return true, "", ""
}

func packageManaged(target string) bool {
	for _, p := range []string{"/usr/bin/", "/usr/sbin/", "/usr/lib/", "/usr/libexec/", "/usr/share/", "/snap/"} {
		if strings.HasPrefix(target, p) {
			return true
		}
	}
	return false
}

// DirWritable reports whether this process can create files in dir.
func DirWritable(dir string) bool {
	f, err := os.CreateTemp(dir, ".ether-write-test-*")
	if err != nil {
		return false
	}
	name := f.Name()
	f.Close()
	_ = os.Remove(name)
	return true
}
