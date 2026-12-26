// Package availability discovers releases incrementally and spends a bounded
// background allowance validating useful candidates. Recent releases require
// sticky, profile-aware evidence for discovery; older catalogue entries need no
// background search.
package availability

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/schedule"
	"github.com/braedonsaunders/ether/internal/store"
)

type Feeds interface {
	FeedSources() []core.ReleaseFeed
	Recent(context.Context, string, int, int) ([]core.Release, error)
}
type Catalog interface {
	ReleaseMatches(context.Context, []core.Release) ([][]core.Title, error)
	CachedTitle(context.Context, core.RatingKey) (*core.Title, error)
	CachedTitles(context.Context, []core.RatingKey) ([]core.Title, error)
}
type Validator interface {
	FeedCandidate(context.Context, *core.Title, core.Release) (core.Release, string, error)
	VerifyFeedCandidate(context.Context, *core.Title, core.Release) error
}
type FeedUpgradeState uint8

const (
	FeedUpgradeComplete FeedUpgradeState = iota
	FeedUpgradePolicyPending
	FeedUpgradeWaitingForPeers
	FeedUpgradeWaitingForFirstResultPeers
)

func (s FeedUpgradeState) WaitingForPeers() bool {
	return s == FeedUpgradeWaitingForPeers || s == FeedUpgradeWaitingForFirstResultPeers
}

type Deps struct {
	// Settled, when set, is closed once the first pages after a start are built.
	Settled          <-chan struct{}
	FeedUpgradeState func() FeedUpgradeState
	DB               *sql.DB
	Config           func() config.Config
	Feeds            Feeds
	Catalog          Catalog
	Validator        Validator
	Seal             func(string) (string, error)
	Open             func(string) (string, error)
	CacheCheck       func(context.Context, []string) (map[string]bool, bool)
	CacheCheckFiles  func(context.Context, []string) (map[string]bool, map[string][][]debrid.File, bool)
	// CachedRelease reports a provider-confirmed cached file without a request.
	CachedRelease func(core.Release) bool
	PackFiles     func(context.Context, core.Release) (func(*core.ReleaseTarget) bool, bool)
	// Search reads cached releases for season detail evidence.
	Search           func(context.Context, core.SearchRequest) ([]core.Release, error)
	Active           func() bool
	VerifyContext    func(context.Context) (context.Context, func())
	Now              func() time.Time
	Logger           *slog.Logger
	ConfigGeneration func() uint64
	// ReportDiscoveryDemand forwards coalesced viewer demand to the leader.
	ReportDiscoveryDemand func(context.Context)
	// ReportSeasonRevisit tells the leader that a followed season's next
	// look was scheduled on this node (WakeSeasonRevisits there).
	ReportSeasonRevisit func(context.Context)
	// Pace is the least time between two background requests to one
	// indexer (zero: no spacing), keeping feed and verification traffic paced.
	Pace time.Duration
	// Async enables resumable admission of retained evidence for a new gate policy.
	Async     bool
	Clustered bool
}

type Service struct {
	episodeGateCutoff    time.Time
	verdictMu            sync.Mutex
	verdictQueue         verdictQueue // guarded by verdictMu
	verdictCtx           context.Context
	verdictStop          context.CancelFunc
	visibilityMu         sync.Mutex
	visibilityRevision   uint64
	discoveryPending     map[core.RatingKey]core.Title // guarded by visibilityMu
	discoveryPublishing  bool                          // guarded by visibilityMu
	bgCtx                context.Context
	bgStop               context.CancelFunc
	bg                   sync.WaitGroup
	closed               bool // guarded by visibilityMu
	db                   *sql.DB
	cfg                  func() config.Config
	d                    Deps
	now                  func() time.Time
	log                  *slog.Logger
	runMu                sync.Mutex
	wake                 chan struct{}
	cacheSeeded          bool
	discoveryDemand      atomic.Bool
	discoveryReport      atomic.Int64
	hasGateTable         bool
	hasCatalogTitles     bool
	hasSeasonRevealTable bool
	revealMu             sync.Mutex
	revealInFlight       map[core.RatingKey]bool
	revealChecked        map[core.RatingKey]time.Time
	revealRuns           []time.Time
	revisitWake          chan struct{}
	revisitReady         atomic.Bool
	revisitWritten       map[core.RatingKey]revisitWrite // guarded by revealMu
	gateRev              atomic.Uint64
	gateSeedWork         lifecycle.Activity
	seasonRevealWork     lifecycle.Activity
	gateSeeds            map[string]gateSeedState // guarded by visibilityMu
	lastVerifyPolicy     string
	carryReview          gateCarryReview // guarded by runMu
	snapMu               sync.RWMutex
	snap                 discoverySnap
	paceMu               sync.Mutex
	paced                map[string]time.Time // indexer -> next free slot (wall clock)
}

// discoverySnap is the policy hash and availability settings for one config
// generation. Browse checks reuse it instead of cloning the whole config.
type discoverySnap struct {
	gen             uint64
	policy          string
	avail           config.Availability
	usenet, torrent bool
	ready           bool
	legacyPolicy    bool
}

func New(d Deps) (*Service, error) {
	if d.DB == nil || d.Config == nil || d.Feeds == nil || d.Catalog == nil || d.Validator == nil {
		return nil, errors.New("availability: missing dependencies")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	s := &Service{
		db:           d.DB,
		cfg:          d.Config,
		d:            d,
		now:          d.Now,
		log:          d.Logger,
		verdictQueue: verdictQueue{behind: true},
		wake:         make(chan struct{}, 1),
		revisitWake:  make(chan struct{}, 1),
	}
	// Grandfather the existing catalogue once. The boundary stays fixed so
	// an episode covered by this policy never becomes visible by ageing out.
	cutoff := initialEpisodeGateCutoff(s.now()).Unix()
	if err := d.DB.QueryRow(`SELECT cutoff_ts FROM availability_episode_gate WHERE id=1`).Scan(&cutoff); errors.Is(err, sql.ErrNoRows) {
		_, _ = d.DB.Exec(`INSERT INTO availability_episode_gate(id,cutoff_ts) VALUES(1,?) ON CONFLICT(id) DO NOTHING`, cutoff)
		_ = d.DB.QueryRow(`SELECT cutoff_ts FROM availability_episode_gate WHERE id=1`).Scan(&cutoff)
	}
	s.episodeGateCutoff = time.Unix(cutoff, 0)
	s.bgCtx, s.bgStop = context.WithCancel(context.Background())
	s.verdictCtx, s.verdictStop = context.WithCancel(context.Background())
	if rows, err := d.DB.Query(`SELECT 1 FROM catalog_titles LIMIT 0`); err == nil {
		rows.Close()
		s.hasCatalogTitles = true
	}
	if rows, err := d.DB.Query(`SELECT 1 FROM availability_gate LIMIT 0`); err == nil {
		rows.Close()
		s.hasGateTable = true
	}
	if rows, err := d.DB.Query(`SELECT 1 FROM availability_season_reveal LIMIT 0`); err == nil {
		rows.Close()
		s.hasSeasonRevealTable = true
	}
	if c, ok := d.Catalog.(interface{ SetConsoleAvailabilityPolicy(func() string) }); ok {
		c.SetConsoleAvailabilityPolicy(s.policy)
	}
	if s.hasGateTable {
		if c, ok := d.Catalog.(interface{ SetConsoleGateFilter(func() core.Filter) }); ok {
			c.SetConsoleGateFilter(func() core.Filter {
				f, _ := s.PagingFilter(context.Background(), core.Filter{})
				return f
			})
		}
	}
	if c, ok := d.Catalog.(interface{ SetConsoleGatePolicies(func() (string, string)) }); ok {
		c.SetConsoleGatePolicies(func() (string, string) {
			snap := s.discoverySnapshot()
			return hiddenPolicy(hiddenMovies, snap), hiddenPolicy(hiddenShows, snap)
		})
	}
	if c, ok := d.Catalog.(interface {
		SetReleaseGate(func(context.Context, core.Title) bool)
	}); ok {
		c.SetReleaseGate(func(ctx context.Context, t core.Title) bool {
			return len(s.FilterDiscovery(ctx, []core.Title{t})) == 1
		})
	}
	return s, nil
}

// Close stops background gate seeding and verdict writers.
func (s *Service) Close() {
	s.visibilityMu.Lock()
	s.closed = true
	s.visibilityMu.Unlock()
	s.bgStop()
	timer := time.AfterFunc(5*time.Second, s.verdictStop)
	s.bg.Wait()
	timer.Stop()
	s.verdictStop()
}

func (s *Service) encode(r core.Release) (string, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	if s.d.Seal != nil {
		return s.d.Seal(string(b))
	}
	return string(b), nil
}
func (s *Service) decode(raw string) (core.Release, error) {
	var r core.Release
	var err error
	if s.d.Open != nil {
		raw, err = s.d.Open(raw)
		if err != nil {
			return r, err
		}
	}
	err = json.Unmarshal([]byte(raw), &r)
	if err == nil && r.Info.Title == "" && r.Name != "" {
		r.Info = releaseparse.Parse(r.Name)
	}
	return r, err
}

func (s *Service) policy() string {
	mode := s.feedUpgradeState()
	settings, cfg, usenet, torrent := s.discoverySnapFull(mode)
	if mode != FeedUpgradeComplete {
		return settings
	}
	return computeGatePolicy(settings, usenet, torrent, s.feedsForUpgradeState(mode), cfg.IndexerIDs)
}

func (s *Service) policyForConfig(c config.Config, mode FeedUpgradeState) string {
	if s.d.ConfigGeneration == nil {
		return settingsPolicyForUpgrade(c, mode)
	}
	gen := s.d.ConfigGeneration()
	s.snapMu.RLock()
	if s.snap.ready && s.snap.gen == gen && s.snap.legacyPolicy == (mode != FeedUpgradeComplete) {
		stamp := s.snap.policy
		s.snapMu.RUnlock()
		return stamp
	}
	s.snapMu.RUnlock()
	stamp := settingsPolicyForUpgrade(c, mode)
	if s.d.ConfigGeneration() == gen {
		s.snapMu.Lock()
		if !(s.snap.ready && s.snap.gen == gen && s.snap.legacyPolicy == (mode != FeedUpgradeComplete)) {
			s.snap = discoverySnap{gen: gen, policy: stamp, avail: c.Availability, usenet: settingsUsable(c, ""), torrent: settingsUsable(c, core.ProtocolTorrent), ready: true, legacyPolicy: mode != FeedUpgradeComplete}
		} else {
			stamp = s.snap.policy
		}
		s.snapMu.Unlock()
	}
	return stamp
}

// discoverySnap reads the config once per generation. A browse of many rows
// used to clone it on every visibility check.
func (s *Service) discoverySnapFull(mode FeedUpgradeState) (string, config.Availability, bool, bool) {
	if s.d.ConfigGeneration == nil {
		c := s.cfg()
		return settingsPolicyForUpgrade(c, mode), c.Availability, settingsUsable(c, ""), settingsUsable(c, core.ProtocolTorrent)
	}
	gen := s.d.ConfigGeneration()
	s.snapMu.RLock()
	if s.snap.ready && s.snap.gen == gen && s.snap.legacyPolicy == (mode != FeedUpgradeComplete) {
		stamp, avail, u, t := s.snap.policy, s.snap.avail, s.snap.usenet, s.snap.torrent
		s.snapMu.RUnlock()
		return stamp, avail, u, t
	}
	s.snapMu.RUnlock()
	c := s.cfg()
	u, t := settingsUsable(c, ""), settingsUsable(c, core.ProtocolTorrent)
	if s.d.ConfigGeneration() != gen {
		return settingsPolicyForUpgrade(c, mode), c.Availability, u, t
	}
	stamp := settingsPolicyForUpgrade(c, mode)
	s.snapMu.Lock()
	if !(s.snap.ready && s.snap.gen == gen && s.snap.legacyPolicy == (mode != FeedUpgradeComplete)) {
		s.snap = discoverySnap{gen: gen, policy: stamp, avail: c.Availability, usenet: u, torrent: t, ready: true, legacyPolicy: mode != FeedUpgradeComplete}
	} else {
		stamp = s.snap.policy
		c.Availability = s.snap.avail
		u, t = s.snap.usenet, s.snap.torrent
	}
	s.snapMu.Unlock()
	return stamp, c.Availability, u, t
}

func (s *Service) discoverySnap() (string, config.Availability) {
	stamp, avail, _, _ := s.discoverySnapFull(s.feedUpgradeState())
	return stamp, avail
}

func settingsPolicyForUpgrade(c config.Config, mode FeedUpgradeState) string {
	if mode != FeedUpgradeComplete {
		return legacySettingsPolicy(c)
	}
	return settingsPolicy(c)
}

func legacySettingsPolicy(c config.Config) string {
	return hashSettings("source-suitability-v2", c.Quality, c.Resolver, c.Usenet.WithoutStreamParallelism(), c.Debrid, c.Indexers)
}

func settingsPolicy(c config.Config) string {
	q := c.Quality
	q.Profiles = slices.Clone(q.Profiles)
	for i := range q.Profiles {
		q.Profiles[i].Import = nil
	}
	q.Rules = slices.Clone(q.Rules)
	for i := range q.Rules {
		q.Rules[i].From = nil
		q.Rules[i].Name = ""
		q.Rules[i].Devices = slices.Clone(q.Rules[i].Devices)
		for j := range q.Rules[i].Devices {
			q.Rules[i].Devices[j].Label = ""
		}
	}
	r, u, d := c.Resolver, c.Usenet, c.Debrid
	formats := slices.Clone(r.CustomFormats)
	for i := range formats {
		// A manually defined format can use its name as its ID.
		formats[i].ID = cmp.Or(formats[i].ID, formats[i].Name)
		formats[i].Name, formats[i].ManagedBy = "", ""
	}
	health := u.ReleaseHealth
	health.Report, health.PlayEvents = nil, nil
	var usenet []config.UsenetProvider
	for _, p := range u.Providers {
		if p.Enabled && p.Host != "" {
			p.Name, p.Username, p.Password = "", "", ""
			p.MinIdle, p.Connections, p.Priority, p.Port = 0, 0, 0, 0
			p.TLS = false
			usenet = append(usenet, p)
		}
	}
	var debrid []config.DebridProvider
	if c.Availability.Debrid {
		for _, p := range d.Providers {
			if p.Enabled && p.APIKey != "" {
				p.Name, p.APIKey = "", ""
				p.ThroughputMbps, p.Priority = 0, 0
				debrid = append(debrid, p)
			}
		}
	}
	inputs := []any{"source-suitability-v3", q.Profiles, q.Rules, q.Default, q.DefaultAway, q.DefaultLimits, q.DefaultAwayLimits,
		c.Catalog.Language, r.HardSubtitles, r.BlockedGroups, r.BlockedTerms, formats, r.HealthSamples,
		health, u.Repair, usenet, debrid, d.CachedOnly, d.RealDebridSkipAddNames}
	// Empty and in-order select the same routing. Preserve their existing
	// stamp while distinguishing the shared balanced routing policy.
	if u.Balanced() {
		inputs = append(inputs, config.UsenetLoadBalanced)
	}
	return hashSettings(inputs...)
}

func hashSettings(inputs ...any) string {
	b, _ := json.Marshal(inputs)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (s *Service) budgets() config.Availability {
	_, raw := s.discoverySnap()
	var caps []config.IndexerCap
	if s.d.Feeds != nil {
		for _, f := range s.feedSources() {
			if !selected(raw.IndexerIDs, f.ID) {
				continue
			}
			caps = append(caps, config.IndexerCap{ID: f.ID, DailyLimit: f.DailyLimit, Unlimited: f.UnlimitedDailyLimit, PageMax: f.PageMax})
		}
	}
	return raw.Resolved(caps)
}

func selected(ids []string, id string) bool {
	if len(ids) == 0 {
		return true
	}
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}
func (s *Service) usable(protocol string) bool {
	return settingsUsable(s.cfg(), protocol)
}

func settingsUsable(c config.Config, protocol string) bool {
	switch protocol {
	case core.ProtocolTorrent:
		if !c.Availability.Debrid {
			return false
		}
		for _, p := range c.Debrid.Providers {
			if p.Enabled && p.APIKey != "" {
				return true
			}
		}
	case core.ProtocolHTTP, "direct":
		return true
	case "", "usenet":
		for _, p := range c.Usenet.Providers {
			if p.Enabled && p.Host != "" {
				return true
			}
		}
	}
	return false
}

func (s *Service) playableGateActive(cfg config.Availability) bool {
	moviePlayable := cfg.ModeFor(hiddenMovies) == config.ModePlayable && !cfg.DisableMovieEvidenceGate
	showPlayable := cfg.ModeFor(hiddenShows) == config.ModePlayable
	return moviePlayable || showPlayable
}

func (s *Service) checksEnabled(cfg config.Availability) bool {
	return cfg.Verify || (cfg.Monitor && s.playableGateActive(cfg))
}

func (s *Service) needsPlayableGate(t core.Title, now time.Time, cfg config.Availability) bool {
	if t.ManualType != "" || t.Key.Kind() == core.KindLocal {
		return false
	}
	switch t.Type {
	case core.TypeMovie:
		if cfg.ModeFor(hiddenMovies) != config.ModePlayable || cfg.DisableMovieEvidenceGate {
			return false
		}
		if cfg.DigitalDateEvidence && !t.HomeReleased.IsZero() && !catalog.HomeReleaseAdmission(t.HomeReleased, cfg.HomeReleaseOffsetDays).After(now) {
			return false
		}
		return evidenceWindow(t, now, cfg)
	case core.TypeEpisode:
		return cfg.ModeFor(hiddenShows) == config.ModePlayable && (!t.IsReleased(now) || t.Released.After(s.episodeGateCutoff))
	default:
		return false
	}
}

func (s *Service) verifyTitle(ctx context.Context, key core.RatingKey, now time.Time) (*core.Title, error) {
	t, err := s.d.Catalog.CachedTitle(ctx, key)
	if err == nil && t != nil {
		return t, nil
	}
	if !errors.Is(err, core.ErrNotFound) || key.Kind() != core.KindEpisode || key.Allocated() || key.Season() != 1 || key.Episode() != 1 || key.TMDB() <= 0 || key.TMDB() >= 100_000_000 {
		return t, err
	}
	showKey := core.ShowKey(key.TMDB())
	show, serr := s.d.Catalog.CachedTitle(ctx, showKey)
	if serr != nil || show == nil || show.Type != core.TypeShow || show.Key.Kind() != core.KindShow || show.Key.Allocated() ||
		show.Adult || !show.IsReleased(now) || (show.IDs.TMDB != 0 && show.IDs.TMDB != key.TMDB()) ||
		(show.EpisodeOrder.Source != "" && (show.EpisodeOrder.Source != core.MetadataTMDB || show.EpisodeOrder.Kind != core.OrderAired)) {
		return nil, err
	}
	if c, ok := s.d.Catalog.(interface {
		CachedDiscoveryEpisodes(context.Context, []core.RatingKey) (map[core.RatingKey][]core.Title, error)
	}); ok {
		children, cerr := c.CachedDiscoveryEpisodes(ctx, []core.RatingKey{showKey})
		if cerr != nil {
			return nil, cerr
		}
		if len(children[showKey]) > 0 {
			return nil, err
		}
	}
	ep := core.Title{
		Key: key, Type: core.TypeEpisode, EpisodeOrder: show.EpisodeOrder,
		ShowKey: show.Key, ShowIDs: show.IDs, ShowTitle: show.Title,
		ShowOriginalTitle: show.OriginalTitle, ShowEnglishTitle: show.EnglishTitle, ShowYear: show.Year,
		ShowEpisodeCount: show.LeafCount, Season: 1, Episode: 1, Released: show.Released, Language: show.Language,
	}
	return &ep, nil
}

// withReleaseDates reads the release dates of a recent film that has copies but
// was never asked about. Without an answer its copies are judged as usual.
func (s *Service) withReleaseDates(ctx context.Context, t *core.Title, now time.Time) *core.Title {
	c, ok := s.d.Catalog.(interface {
		ReadReleaseDates(context.Context, core.RatingKey) (*core.Title, error)
	})
	if !ok || !releasepolicy.MoviePublicationFor(t, now).DatesUnknown {
		return t
	}
	if dated, err := c.ReadReleaseDates(ctx, t.Key); err == nil && dated != nil {
		return dated
	}
	return t
}

// RequestDiscoverySeed records demand for discovery seeding on the next
// background cycle. Cluster bus handlers can call it without doing any I/O.
func (s *Service) RequestDiscoverySeed() { s.discoveryDemand.Store(true) }

func (s *Service) noteDiscoveryDemand() {
	s.RequestDiscoverySeed()
	if s.d.ReportDiscoveryDemand == nil {
		return
	}
	previous := s.discoveryReport.Load()
	now := time.Now().Unix()
	if now-previous < int64(time.Minute/time.Second) || !s.discoveryReport.CompareAndSwap(previous, now) {
		return
	}
	s.visibilityMu.Lock()
	defer s.visibilityMu.Unlock()
	if s.closed {
		return
	}
	s.bg.Go(func() {
		ctx, cancel := context.WithTimeout(s.bgCtx, 5*time.Second)
		defer cancel()
		s.d.ReportDiscoveryDemand(ctx)
	})
}

func (s *Service) Run(ctx context.Context) {
	if done := s.startSeasonRevisits(ctx); done != nil {
		defer func() { <-done }()
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-s.wake:
		}
		if err := s.cycle(ctx, false); err != nil && !benign(err) {
			s.log.Warn("availability cycle failed", "error", err)
		}
		timer.Reset(time.Minute)
	}
}

// Cycle explicitly runs release maintenance, including discovery seeding.
func (s *Service) Cycle(ctx context.Context) error { return s.cycle(ctx, true) }

func (s *Service) settled() bool {
	if s.d.Settled == nil {
		return true
	}
	select {
	case <-s.d.Settled:
		return true
	default:
		return false
	}
}

func (s *Service) cycle(ctx context.Context, seedDiscovery bool) error {
	if !s.runMu.TryLock() {
		return nil
	}
	defer s.runMu.Unlock()
	// The check of saved releases reads all that are due. Behind the server it
	// waits for the first pages after a start; the next cycle does it.
	verify := seedDiscovery || s.settled()
	seedDiscovery = s.discoveryDemand.Swap(false) || seedDiscovery
	_, cfg := s.discoverySnap()
	if seedDiscovery && !s.cacheSeeded {
		s.backfillConsoleEvidence(ctx)
		if err := s.seedCached(ctx); err != nil {
			return err
		}
		s.cacheSeeded = true
	}
	if cfg.Monitor {
		live := s.budgets()
		feeds := s.feedSources()
		type due struct {
			f         core.ReleaseFeed
			at        int64
			scheduled bool
		}
		var work []due
		for _, f := range feeds {
			if !f.Supported || !selected(cfg.IndexerIDs, f.ID) {
				continue
			}
			st, err := s.feedState(ctx, f)
			if err != nil {
				return err
			}
			// Head polls run on the feed's interval. An open gap (or
			// catch-up) continues every minute in between, within the
			// allowance left after today's head polls.
			scheduled := st.polled == 0 || schedule.Due(s.now(), time.Unix(st.polled, 0), headPollInterval(f, live, st, s.now()))
			resume := !scheduled && st.gap && !f.SinglePage && schedule.Due(s.now(), time.Unix(st.checked, 0), time.Minute)
			if resume {
				if resume, err = s.pageRoom(ctx, f, live); err != nil {
					return err
				}
			}
			if scheduled || resume {
				work = append(work, due{f, st.checked, scheduled})
			}
		}
		sort.SliceStable(work, func(i, j int) bool { return work[i].at < work[j].at })
		for _, w := range work {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if _, cur := s.discoverySnap(); !cur.Monitor {
				break
			}
			err := s.syncFeed(ctx, w.f, w.scheduled)
			if w.scheduled {
				if e := s.markPolled(ctx, w.f); e != nil {
					return e
				}
			}
			if err != nil {
				if benign(err) {
					continue // A paused indexer must not starve other feeds.
				}
				s.log.Warn("release feed sync failed", "source", w.f.Name, "error", err)
			}
		}
	}
	if s.hasGateTable && s.checksEnabled(cfg) {
		_, err := s.reviewCarriedGates(ctx)
		if err != nil && !benign(err) {
			s.log.Warn("availability gate review failed", "error", err)
		}
	}
	if verify && s.checksEnabled(cfg) {
		if err := s.verify(ctx); err != nil && !benign(err) {
			return err
		}
	}
	return nil
}

type queued struct {
	id                              string
	key                             core.RatingKey
	source, generation, raw, policy string
	attempts                        int
	revision                        int64
	checkAt                         int64
	checkResult, checkScope         string
	invalidated                     bool
	recovery                        bool
}

const (
	maxVerifyPasses  = 4
	verifyScanLimit  = 256
	verifyBatchLimit = 24
)

func (s *Service) verify(parent context.Context) error {
	if s.d.VerifyContext != nil {
		ctx, release := s.d.VerifyContext(parent)
		defer release()
		parent = ctx
	}
	freeOnly := false
	for range maxVerifyPasses {
		if parent.Err() != nil {
			return parent.Err()
		}
		if _, cfg := s.discoverySnap(); !s.checksEnabled(cfg) {
			return nil
		}
		more, err := s.verifyPass(parent, freeOnly)
		if errors.Is(err, core.ErrBudgetExhausted) && !freeOnly {
			freeOnly = true
			continue
		}
		if err != nil || !more {
			return err
		}
	}
	return nil
}

func unverifiableHTTPStream(r core.Release, protocol string) bool {
	return protocol == core.ProtocolHTTP && (r.StreamOnDemand || r.StreamURL == "")
}

func (s *Service) verifyPass(parent context.Context, freeOnly bool) (bool, error) {
	input := s.discoverySnapshot()
	policy, cfg := input.policy, input.availability
	nowTime := input.now
	now := nowTime.Unix()
	gp := input.gatePolicy
	gateExclude := ""
	if s.hasGateTable && gp != "" {
		gateExclude = " AND NOT " + store.AvailabilityGateVisibleSQL("release.rating_key")
		if cfg.Verify {
			gateExclude = " AND NOT (EXISTS (SELECT 1 FROM availability_gate ago WHERE ago.rating_key=release.rating_key AND ago.closed=0 AND ago.source_id<>'" +
				searchEvidenceSource + "' LIMIT 1 OFFSET 0) AND " + store.AvailabilityGateNotClosedSQL("release.rating_key") + ")"
		}
	}
	sources := map[string]core.ReleaseFeed{}
	var generations []string
	var args []any
	addSource := func(f core.ReleaseFeed) {
		sources[f.ID] = f
		generations = append(generations, "(source_id=? AND generation=?)")
		args = append(args, f.ID, f.Generation)
	}
	for _, f := range input.sources.all {
		if selected(cfg.IndexerIDs, f.ID) {
			addSource(f)
		}
	}
	if len(cfg.IndexerIDs) == 0 {
		addSource(core.ReleaseFeed{ID: "probe", Name: "probe", Generation: "probe", Supported: true})
	}
	current := "FALSE"
	if len(generations) > 0 {
		current = "(" + strings.Join(generations, " OR ") + ")"
	}

	var used int64
	err := s.db.QueryRowContext(parent, `SELECT used FROM availability_budget WHERE day=? AND resource='checks'`, nowTime.UTC().Format("2006-01-02")).Scan(&used)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	budgetFull := freeOnly || used >= int64(cfg.Checks)
	normal := "current_generation"
	if budgetFull && len(sources) != 0 {
		// Preserve room in each batch for checks that can still run.
		// Torrent policy judgment is local even without a cache checker.
		const freeCheck = "(source_id=? AND COALESCE(NULLIF(protocol,''),?) IN (?,?))"
		normal += " AND (" + strings.Repeat(freeCheck+" OR ", len(sources)-1) + freeCheck + ")"
	}
	where := "next_check<=?"
	args = append(args, invalidatedSourceReason, now, now)
	if s.lastVerifyPolicy != policy {
		// Reuse still-fresh checks on a policy change. Recovery of older
		// descriptors and retired sources only considers rows already due.
		where = "(next_check<=? OR policy<>?)"
		args = append(args, policy)
	}
	args = append(args, now-int64(positiveCheckAge.Seconds()))
	if budgetFull {
		for _, f := range sources {
			args = append(args, f.ID, f.Protocol, core.ProtocolHTTP, core.ProtocolTorrent)
		}
	}
	if gateExclude != "" {
		args = append(args, gp)
	}
	queuePriority := "priority"
	if s.hasCatalogTitles {
		// Use keyed lookups on the due queue so existing observations pick up
		// the show's popularity and new air dates without a catalogue backfill.
		queuePriority = `COALESCE((
 SELECT COALESCE(show.popularity,episode.popularity) +
 CASE WHEN episode.released_ts>? AND episode.released_ts<=? THEN 15 ELSE 0 END
 FROM catalog_titles AS episode LEFT JOIN catalog_titles AS show ON show.key=episode.show_key
 WHERE episode.key=candidate.rating_key AND episode.type='episode'
 ),priority)`
		args = append(args, input.episodeGateCutoff.Unix(), now)
	}
	args = append(args, verifyScanLimit, verifyScanLimit)
	// Rank and cap recovery separately so retired or outdated rows cannot
	// hide a current candidate for the same title or fill its scan batch.
	// Rotate equally ranked titles and load payloads only for the capped batches.
	rows, err := s.db.QueryContext(parent, `WITH due AS (
 SELECT id,rating_key,source_id,generation,policy,attempts,revision,check_at,check_result,check_scope,
        protocol,priority,first_seen,last_seen,verified_at,`+current+` AS current_generation, (reason=?) AS invalidated, (next_check<=?) AS due_now
 FROM availability_releases AS release WHERE `+where+`
 ), classified AS (
 SELECT due.*, (due_now AND (NOT current_generation OR invalidated)) AS recovery FROM due
 ), candidates AS (
 SELECT id,rating_key,source_id,generation,policy,attempts,revision,check_at,check_result,check_scope,invalidated,recovery,priority,first_seen,
 ROW_NUMBER() OVER (PARTITION BY recovery,rating_key ORDER BY
 CASE WHEN recovery THEN 0 WHEN check_result='verified' AND check_at>? THEN 1 WHEN verified_at=0 THEN 2 ELSE 3 END,last_seen DESC,id) AS position
 FROM classified AS release WHERE recovery OR (`+normal+gateExclude+`)
 ), ranked AS (
 SELECT candidate.*, `+queuePriority+` AS queue_priority,
 COALESCE((SELECT MAX(CASE WHEN last_attempt_at>0 THEN last_attempt_at
                           WHEN check_at>0 THEN check_at ELSE first_seen END)
 FROM availability_releases AS tried WHERE tried.rating_key=candidate.rating_key
 AND (last_attempt_at>0 OR attempts>0 OR check_at>0)),0) AS last_title_attempt
 FROM candidates AS candidate WHERE position=1
 ), current_batch AS (
 SELECT * FROM ranked WHERE NOT recovery ORDER BY queue_priority DESC,last_title_attempt,first_seen DESC,rating_key LIMIT ?
 ), recovery_batch AS (
 SELECT * FROM ranked WHERE recovery ORDER BY queue_priority DESC,last_title_attempt,first_seen DESC,rating_key LIMIT ?
 )
 SELECT work.id,work.rating_key,work.source_id,work.generation,release.payload,work.policy,work.attempts,
        work.revision,work.check_at,work.check_result,work.check_scope,work.invalidated,work.recovery
 FROM (SELECT * FROM current_batch UNION ALL SELECT * FROM recovery_batch) AS work
 JOIN availability_releases AS release ON release.id=work.id AND release.rating_key=work.rating_key AND release.source_id=work.source_id
 ORDER BY work.recovery,work.queue_priority DESC,work.last_title_attempt,work.first_seen DESC,work.rating_key`, args...)
	if err != nil {
		return false, err
	}
	var work []queued
	var currentScanned, recoveryScanned int
	for rows.Next() {
		var q queued
		if err = rows.Scan(&q.id, &q.key, &q.source, &q.generation, &q.raw, &q.policy, &q.attempts, &q.revision, &q.checkAt, &q.checkResult, &q.checkScope, &q.invalidated, &q.recovery); err != nil {
			rows.Close()
			return false, err
		}
		work = append(work, q)
		if q.recovery {
			recoveryScanned++
		} else {
			currentScanned++
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	if len(work) == 0 {
		if !budgetFull {
			s.lastVerifyPolicy = policy
		}
		return false, nil
	}
	defer s.clearVisibility()
	budgetBlocked := false
	// Preflight locally before spending any provider calls. Deferred rows move
	// out of the queue so disabled sources cannot starve useful candidates.
	retryWithoutGate := false
	var eligible []queued
	checkingTitle := make(map[core.RatingKey]bool)
	var cacheWork []queued
	cacheTargets := make(map[queued]spendingTarget)
	fileTargets := make(map[queued]*core.ReleaseTarget)
	fresh := map[core.RatingKey]bool{}
	for _, k := range s.verifiedKeys(parent) {
		fresh[k] = true
	}
	for _, q := range work {
		// Current candidates get first use of the provider batch. Keep
		// processing recovery rows for local policy decisions when it fills.
		checkSlot := len(eligible) < verifyBatchLimit && !checkingTitle[q.key]
		if !q.recovery && !checkSlot {
			continue
		}
		f, ok := sources[q.source]
		if !ok {
			if err := s.dropDueObservation(parent, q, policy, now); err != nil {
				return false, err
			}
			retryWithoutGate = true
			continue
		}
		gateOpen := s.isGateOpenFor(parent, gp, q.key, cfg.Verify)
		titleChecked := gateOpen || (fresh[q.key] && !s.hasGateTable)
		olderGeneration := f.Generation != q.generation
		if titleChecked && !olderGeneration && !q.invalidated {
			if err := s.deferObservation(parent, q, policy, now+int64(positiveCheckAge.Seconds())); err != nil {
				return false, err
			}
			continue
		}
		r, e := s.decode(q.raw)
		if e != nil {
			if err := s.deferObservation(parent, q, policy, now+3600); err != nil {
				return false, err
			}
			continue
		}
		protocol := cmp.Or(r.Protocol, f.Protocol)
		if protocol == core.ProtocolHTTP || protocol == core.ProtocolTorrent {
			r.Protocol = protocol
		}
		t, e := s.verifyTitle(parent, q.key, nowTime)
		if e != nil || t == nil || t.Adult {
			if err := s.deferObservation(parent, q, policy, now+3600); err != nil {
				return false, err
			}
			continue
		}
		t = s.withReleaseDates(parent, t, nowTime)
		// Only content-addressed torrents can be checked across generations.
		// An old grab or stream link still needs a current descriptor.
		canCheck := !titleChecked && (cfg.Verify || s.needsPlayableGate(*t, nowTime, cfg)) &&
			(t.IsReleased(nowTime) || t.Type == core.TypeEpisode && (!r.Info.FullSeason || protocol != core.ProtocolTorrent)) &&
			s.usable(protocol) && !unverifiableHTTPStream(r, protocol) &&
			(protocol != core.ProtocolTorrent || r.InfoHash != "" && s.hasTorrentCacheCheck()) &&
			(!olderGeneration || protocol == core.ProtocolTorrent)
		metered := protocol != core.ProtocolHTTP && protocol != core.ProtocolTorrent
		judgeCtx := parent
		if olderGeneration || !canCheck || !checkSlot || budgetFull && metered {
			// Recovery has no allowance for new title metadata lookups.
			judgeCtx = core.WithLocalResponse(parent)
		}
		accepted, reason, e := s.d.Validator.FeedCandidate(judgeCtx, t, r)
		if e != nil {
			return false, e
		}
		if reason != "" {
			_, e = s.completeObservation(parent, q, "policy", reason, "", policy, 0, now+86400, 0)
			if e != nil {
				return false, e
			}
			retryWithoutGate = true
			continue
		}
		if !canCheck {
			if err := s.deferObservation(parent, q, policy, now+3600); err != nil {
				return false, err
			}
			continue
		}
		if !olderGeneration && q.policy != policy && q.checkScope == input.checkScopes.forProtocol(protocol) {
			reused, err := s.reuseCheck(parent, q, r, input)
			if err != nil {
				return false, err
			}
			if reused {
				if q.checkResult == "unavailable" {
					retryWithoutGate = true
				}
				continue
			}
		}
		if budgetFull && metered {
			if err := s.deferObservation(parent, q, policy, now+3600); err != nil {
				return false, err
			}
			continue
		}
		if !checkSlot {
			continue
		}
		eligible = append(eligible, q)
		checkingTitle[q.key] = true
		if protocol == core.ProtocolTorrent && r.InfoHash != "" {
			cacheWork = append(cacheWork, q)
			cacheTargets[q] = spendingTarget{title: *t, releaseName: r.Name}
			fileTargets[q] = accepted.Target
		}
	}
	work = eligible
	if len(work) == 0 {
		return true, nil
	}
	if len(cacheWork) > 0 && s.hasTorrentCacheCheck() {
		type cacheResult struct {
			cached, definitive bool
			files              [][]debrid.File
		}
		results := make(map[queued]cacheResult, len(cacheWork))
		for len(cacheWork) > 0 {
			if parent.Err() != nil {
				return false, parent.Err()
			}
			if _, c := s.discoverySnap(); !s.checksEnabled(c) {
				return false, nil
			}
			batchSize := len(cacheWork)
			if s.d.Active != nil && s.d.Active() {
				batchSize = 1
			}
			batch := cacheWork[:batchSize]
			cacheWork = cacheWork[batchSize:]
			hashes := make([]string, 0, batchSize)
			for _, q := range batch {
				r, _ := s.decode(q.raw)
				hashes = append(hashes, r.InfoHash)
			}
			opCtx, op := s.startSpending(parent, "cache", "")
			bctx, cancel := context.WithTimeout(s.budgetContext(opCtx, verifyCheck), 15*time.Second)
			cached, files, definitive := func() (map[string]bool, map[string][][]debrid.File, bool) {
				defer cancel()
				return s.checkTorrentCache(bctx, hashes)
			}()
			answers := make([]spendingAnswer, 0, batchSize)
			for i, q := range batch {
				hash := strings.ToLower(hashes[i])
				isCached := cached[hashes[i]] || cached[hash]
				results[q] = cacheResult{isCached, definitive, files[hash]}
				answers = append(answers, spendingAnswer{target: cacheTargets[q], result: cacheSpendingResult(isCached, definitive)})
			}
			s.finishSpending(parent, op, answers)
		}
		if parent.Err() != nil {
			return false, parent.Err()
		}
		paused := false
		kept := work[:0]
		for _, q := range work {
			r, _ := s.decode(q.raw)
			f := sources[q.source]
			protocol := cmp.Or(r.Protocol, f.Protocol)
			if protocol != core.ProtocolTorrent {
				kept = append(kept, q)
				continue
			}
			result := results[q]
			var cacheRejection string
			if result.cached {
				cacheRejection = cachedTorrentRejection(cacheTargets[q].title, fileTargets[q], result.files, nowTime)
			}
			switch {
			case result.cached && cacheRejection == "":
				verifiedTS := s.now().Unix()
				retry := s.now().Add(6 * time.Hour).Unix()
				applied, e := s.completeObservation(parent, q, "verified", "Cached by a configured debrid provider", r.ID, policy, verifiedTS, retry, 1, savedSourceCheck{verifiedTS, "verified", input.checkScopes.torrent})
				if e != nil {
					return false, e
				}
				if applied {
					_ = s.openGate(parent, gp, q.key, q.source, verifiedTS)
					r.ID = q.id
					s.publishConsoleEvidence(parent, q.key, r, q.source, policy, 1)
				}
			case cacheRejection != "" || result.definitive:
				reason := cmp.Or(cacheRejection, "Not cached by the configured debrid providers")
				applied, e := s.completeObservation(parent, q, "unavailable", reason, r.ID, policy, 0, now+3600, 1, savedSourceCheck{now, "unavailable", input.checkScopes.torrent})
				if e != nil {
					return false, e
				}
				if applied {
					r.ID = q.id
					s.publishConsoleEvidence(parent, q.key, r, q.source, policy, 0)
				}
				retryWithoutGate = true
			default:
				if _, c := s.discoverySnap(); !s.checksEnabled(c) {
					paused = true
					continue
				}
				_, e := s.execPolicyWrite(parent, policy, `UPDATE availability_releases SET next_check=?,policy=?,last_attempt_at=? WHERE id=? AND rating_key=? AND source_id=? AND generation=? AND revision=?`,
					now+3600, policy, now, q.id, q.key, q.source, q.generation, q.revision)
				if e != nil {
					return false, e
				}
				retryWithoutGate = true
			}
		}
		if paused {
			return false, nil
		}
		work = kept
	}
	for _, q := range work {
		_, c := s.discoverySnap()
		if parent.Err() != nil {
			return false, parent.Err()
		}
		if !s.checksEnabled(c) {
			return false, nil
		}
		f, ok := sources[q.source]
		if !ok || f.Generation != q.generation || (q.source != "probe" && !selected(c.IndexerIDs, q.source)) {
			continue
		}
		r, e := s.decode(q.raw)
		if e != nil {
			return false, e
		}
		protocol := cmp.Or(r.Protocol, f.Protocol)
		if !s.usable(protocol) || protocol == core.ProtocolTorrent || unverifiableHTTPStream(r, protocol) {
			continue
		}
		t, e := s.verifyTitle(parent, q.key, s.now())
		if e != nil || t == nil || t.Adult || (!t.IsReleased(s.now()) && t.Type != core.TypeEpisode) || (!c.Verify && !s.needsPlayableGate(*t, s.now(), c)) {
			_ = s.deferObservation(parent, q, policy, now+3600)
			continue
		}
		if protocol == core.ProtocolHTTP {
			r.Protocol = protocol
		}
		r, reason, e := s.d.Validator.FeedCandidate(parent, t, r)
		var state string
		attempts := 1
		verified := int64(0)
		checkAt, checkResult, checkScope := q.checkAt, q.checkResult, q.checkScope
		retry := s.now().Add(6 * time.Hour).Unix()
		if e != nil {
			return false, e
		}
		if reason != "" {
			state = "policy"
			retry = s.now().Add(24 * time.Hour).Unix()
			retryWithoutGate = true
		} else {
			metered := protocol != core.ProtocolHTTP
			var checkDay string
			if metered {
				if budgetFull {
					budgetBlocked = true
					continue
				}
				if checkDay, e = s.spendPaced(parent, "checks", 1, int64(c.Checks)); e != nil {
					if !errors.Is(e, core.ErrBudgetExhausted) {
						return false, e
					}
					budgetFull, budgetBlocked = true, true
					continue
				}
			}
			opCtx, op := s.startSpending(parent, "check", f.Name)
			ctx, stop := context.WithTimeout(s.budgetContext(opCtx, verifyCheck), 20*time.Second)
			e = func() error {
				defer stop()
				keepCheck := false
				defer func() {
					if metered {
						if keepCheck {
							op.add("check", "", 1)
						} else {
							s.refundDay(parent, checkDay, "checks", 1)
						}
					}
				}()
				if err := parent.Err(); err != nil {
					return err
				}
				err := s.d.Validator.VerifyFeedCandidate(ctx, t, r)
				keepCheck = parent.Err() == nil && !errors.Is(err, core.ErrBudgetExhausted)
				return err
			}()
			s.finishSpending(parent, op, []spendingAnswer{{target: spendingTarget{title: *t, releaseName: r.Name}, result: spendingResult(e)}})
			if parent.Err() != nil {
				return false, parent.Err()
			}
			switch {
			case e == nil:
				state = "verified"
				verified = s.now().Unix()
				checkAt, checkResult, checkScope = verified, "verified", input.checkScopes.forProtocol(protocol)
				reason = "Source health checked for this title and quality policy"
			case errors.Is(e, core.ErrBudgetExhausted):
				attempts = 0
				state, reason = "unknown", safeReason(e)
				retry = s.now().Add(time.Hour).Unix()
				retryWithoutGate = true
			default:
				state = "unknown"
				reason = safeReason(e)
				if errors.Is(e, core.ErrArticleMissing) || errors.Is(e, core.ErrReleaseRejected) || errors.Is(e, core.ErrNotCached) {
					state = "unavailable"
					// A target/policy rejection is not physical evidence about a source.
					if errors.Is(e, core.ErrArticleMissing) || errors.Is(e, core.ErrNotCached) {
						checkAt, checkResult, checkScope = s.now().Unix(), state, input.checkScopes.forProtocol(protocol)
					}
				}
				// Recheck only discovered candidates, backing off repeated outcomes.
				retry = s.now().Add(time.Duration(min(360, 5*(1<<min(q.attempts, 6)))) * time.Minute).Unix()
				retryWithoutGate = true
			}
		}
		applied, err := s.completeObservation(parent, q, state, reason, r.ID, policy, verified, retry, attempts, savedSourceCheck{checkAt, checkResult, checkScope})
		if err != nil {
			return false, err
		}
		if !applied {
			continue
		}
		if state == "verified" {
			_ = s.openGate(parent, gp, q.key, q.source, verified)
		}
		r.ID = q.id
		s.publishConsoleEvidence(parent, q.key, r, q.source, policy, -1)
	}
	if budgetBlocked {
		return false, core.ErrBudgetExhausted
	}
	if currentScanned < verifyScanLimit && recoveryScanned < verifyScanLimit && len(eligible) < verifyBatchLimit && !retryWithoutGate {
		if !budgetFull {
			s.lastVerifyPolicy = policy
		}
		return false, nil
	}
	return true, nil
}

// Observe reuses an actual successful resolver health check. Optimistic starts
// and prepared sessions without health evidence do not call this method.
func (s *Service) Observe(ctx context.Context, t *core.Title, r core.Release) {
	if complete := s.BeginObservation(ctx, t, r); complete != nil {
		complete(ctx, r)
	}
}

// BeginObservation captures the descriptor revision before playback checks it.
func (s *Service) BeginObservation(ctx context.Context, t *core.Title, r core.Release) func(context.Context, core.Release) error {
	if t == nil || t.Adult || (!t.IsReleased(s.now()) && t.Type != core.TypeEpisode) {
		return nil
	}
	if r.Info.Title == "" && r.Name != "" {
		r.Info = releaseparse.Parse(r.Name)
	}
	input := s.discoverySnapshot()
	f := input.sources.origin(r)
	attributable := f.ID != "" || input.sources.canUseProbeOrigin(r)
	if f.ID == "" && attributable {
		f = core.ReleaseFeed{ID: "probe", Name: cmp.Or(r.Indexer, "playback"), Generation: "probe", Protocol: r.Protocol, Supported: true}
	}
	policy, gp := input.policy, input.gatePolicy
	guard, args, captureErr := s.captureObservation(ctx, f, t.Key, r.ID)
	var revision int64
	var descriptorSaved bool
	return func(ctx context.Context, checked core.Release) error {
		if captureErr != nil || !attributable {
			return captureErr
		}
		if checked.Info.Title == "" && checked.Name != "" {
			checked.Info = releaseparse.Parse(checked.Name)
		}
		if !descriptorSaved {
			if season := releaseSeasonKey(t); season != 0 {
				s.RevealSeason(ctx, season)
			}
			_, reason, err := s.d.Validator.FeedCandidate(ctx, t, checked)
			if err != nil || reason != "" {
				return err
			}
			if r.ID == "" {
				err := s.openGate(ctx, gp, t.Key, cmp.Or(r.Indexer, "playback"), s.now().Unix())
				if errors.Is(err, store.ErrAvailabilityPolicyChanged) {
					return nil
				}
				return err
			}
			// Keep the descriptor identity from before the health check. Once
			// the descriptor lands, retry its downstream writes on that revision.
			digest := observationDigest(r)[:65] + releasePolicyDigest(checked)
			revision, err = s.writeObservation(ctx, f, *t, checked, policy, digest, guard, args...)
			if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errFeedGenerationMigrated) || errors.Is(err, store.ErrAvailabilityPolicyChanged) {
				return nil // A newer descriptor or migrated generation superseded the checked one.
			}
			if err != nil {
				return err
			}
			descriptorSaved = true
		}
		defer s.clearVisibility()
		_, err := s.saveVerifiedRelease(ctx, f, *t, checked, revision, policy, playbackEvidenceReason, -1, gp, releaseCheckScopes(s.cfg()).forProtocol(cmp.Or(checked.Protocol, f.Protocol)))
		if errors.Is(err, store.ErrAvailabilityPolicyChanged) {
			return nil
		}
		return err
	}
}

// Candidates serves remembered descriptors locally; playback still applies its
// exact viewer/device policy and validates the selected source.
func (s *Service) Candidates(ctx context.Context, t *core.Title) []core.Release {
	return s.candidates(ctx, t.Key, "", 24, false)
}

// VersionCandidates uses the same saved descriptors as playback warming, but
// excludes mere observations. A positive cache verdict can also qualify a
// torrent; actual playback readiness is checked separately by the resolver.
func (s *Service) VersionCandidates(ctx context.Context, t *core.Title) []core.Release {
	if out, ok := s.versionCandidatesFromPage(ctx, t.Key); ok {
		return out
	}
	return s.candidates(ctx, t.Key, "", versionCandidateLimit, true)
}

// Candidate finds a persisted copy for a replayed explicit release selection.
func (s *Service) Candidate(ctx context.Context, key core.RatingKey, id string) (core.Release, bool) {
	if id != "" {
		for _, release := range s.candidates(ctx, key, id, 24, false) {
			if release.ID == id {
				return release, true
			}
		}
	}
	return core.Release{}, false
}

func (s *Service) candidates(ctx context.Context, key core.RatingKey, id string, limit int, versions bool) []core.Release {
	args := []any{key}
	filter := "a.rating_key=?"
	if id != "" {
		filter += " AND a.id=?"
		args = append(args, id)
	}
	if versions {
		policy := s.policy()
		filter += ` AND ((` + versionCandidateVerified + `) OR
			(a.protocol='torrent' AND EXISTS (
				SELECT 1 FROM catalog_release_evidence ev
				WHERE ` + versionCandidateEvidence + `
			)))`
		args = append(args, policy, policy, s.now().Unix())
	}
	allowed, args := candidateSourceFilter("", s.candidateSources(), args)
	args = append(args, limit)
	order := `a.verified_at DESC,a.last_seen DESC`
	if versions {
		// The bounded set must not rotate when a recheck refreshes
		// verified_at or a search refreshes last_seen: the oldest saved
		// copies stay in it, and the id breaks every tie.
		order = versionCandidateOrder
	}
	rows, err := s.db.QueryContext(ctx, `SELECT a.payload FROM availability_releases a WHERE `+filter+` AND `+allowed+` ORDER BY `+order+` LIMIT ?`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []core.Release
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) != nil {
			continue
		}
		if r, e := s.decode(raw); e == nil {
			out = append(out, r)
		}
	}
	if err := rows.Err(); err != nil {
		s.log.Warn("availability candidates not fully loaded", "err", err)
	}
	return out
}

// Invalidate retracts positive evidence on that release when playback or the
// owner invalidates a source so ranking/search move on to alternatives. It
// never closes availability_gate once a title's gate has opened.
func (s *Service) Invalidate(ctx context.Context, id string) {
	s.invalidateConsoleEvidence(ctx, id)
	changed, err := s.invalidateReleaseRows(ctx, id)
	if err != nil {
		s.log.Debug("availability invalidation failed", "error", err)
	} else if changed {
		s.clearVisibility()
	}
}

const invalidatedSourceReason = "Source health invalidated; awaiting a fresh check"

const invalidateReleaseSQL = `UPDATE availability_releases
SET revision=revision+1,verified_at=0,check_at=0,check_result='',check_scope='',state='unknown',reason='` + invalidatedSourceReason + `',next_check=0
WHERE `

func (s *Service) invalidateReleaseRows(ctx context.Context, id string) (bool, error) {
	// Use both indexes and revise each matching row once in the same transaction.
	tx, finish, err := store.BeginJoinedTx(ctx, s.db)
	if err != nil {
		return false, err
	}
	defer finish()
	direct, err := tx.ExecContext(ctx, invalidateReleaseSQL+`id=?`, id)
	if err != nil {
		return false, err
	}
	checked, err := tx.ExecContext(ctx, invalidateReleaseSQL+`checked_id=? AND id<>?`, id, id)
	if err != nil {
		return false, err
	}
	nDirect, err := direct.RowsAffected()
	if err != nil {
		return false, err
	}
	nChecked, err := checked.RowsAffected()
	if err != nil {
		return false, err
	}
	return nDirect+nChecked > 0, tx.Commit()
}

// Empty digests on upgraded observations are unknown, never trusted as a
// match. Their first ordinary write computes the canonical digest while policy
// triggers continue fencing their payload changes throughout the upgrade.
func releasePolicyDigest(r core.Release) string {
	b, _ := json.Marshal(r)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
