package plextv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/remote"
	"github.com/braedonsaunders/ether/internal/store"
)

// ConfigStore is the part of *config.Store the registrar uses.
type ConfigStore interface {
	Read() config.Config
	Update(fn func(*config.Config) error) error
}

// UserSync receives the owner and the friend list (implemented by
// internal/auth).
type UserSync interface {
	SetOwner(ctx context.Context, owner Account, serverToken string) error
	SyncFriends(ctx context.Context, friends []Friend) error
}

// WANDetector finds the public IP (remote.WANDetector).
type WANDetector interface {
	Detect(ctx context.Context) (net.IP, error)
}

// PortMapper keeps the remote-access port forwarded (remote.PortMapper).
type PortMapper interface {
	Ensure(ctx context.Context, internal, external int) (remote.MappingStatus, error)
	Status() remote.MappingStatus
	Close(ctx context.Context)
}

// Status is the plex.tv / remote-access state for the admin dashboard.
type Status struct {
	Claimed           bool   `json:"claimed"`
	OwnerUsername     string `json:"ownerUsername,omitempty"`
	MachineIdentifier string `json:"machineIdentifier"`

	LANAddresses []string `json:"lanAddresses"`
	// ContainerOnly is true while Ether knows no address but its container's.
	ContainerOnly bool                `json:"containerOnly,omitempty"`
	PublicIP      string              `json:"publicIp,omitempty"`
	PublicIPErr   string              `json:"publicIpError,omitempty"`
	Connections   []remote.Connection `json:"connections"`

	PublishedURIs    []string  `json:"publishedUris"`
	LastPublish      time.Time `json:"lastPublish,omitempty"`
	LastPublishError string    `json:"lastPublishError,omitempty"`
	RegisterError    string    `json:"registerError,omitempty"` // servers.xml (non-fatal)

	// Listed reports whether plex.tv's resources list contains this server;
	// ResourceConnections is what clients will be offered.
	Listed              bool                 `json:"listed"`
	ResourceConnections []ResourceConnection `json:"resourceConnections,omitempty"`
	PublicAddress       string               `json:"publicAddress,omitempty"` // as plex.tv sees us
	PlexPass            bool                 `json:"plexPass"`                // owner subscription active
	OwnerFeatures       []string             `json:"ownerFeatures"`           // granted by plex.tv

	ClusterStatus string               `json:"clusterStatus,omitempty"`
	NodeWAN       *WANCheck            `json:"nodeWan,omitempty"`
	HealthWAN     *WANCheck            `json:"healthWan,omitempty"`
	RemoteAccess  bool                 `json:"remoteAccess"`
	Reachability  *remote.Reachability `json:"reachability,omitempty"`
	UPnP          remote.MappingStatus `json:"upnp"`

	Cert                    CertInfo `json:"cert"`
	CertError               string   `json:"certError,omitempty"`
	PlexDirectCertNotNeeded bool     `json:"plexDirectCertNotNeeded,omitempty"`

	// Presence is the plex.tv pubsub stream that marks the server online.
	Presence PresenceStatus `json:"presence"`
	// PlexReachable is plex.tv's last notifyConnectivity verdict for our
	// published address (nil until one arrives).
	PlexReachable          *bool     `json:"plexReachable,omitempty"`
	PlexReachableCheckedAt time.Time `json:"plexReachableCheckedAt,omitzero"`
	// Recent authenticated inbound traffic is external evidence even when
	// plex.tv's independent connectivity check fails. Never persist client IPs.
	RemoteClientLastSeen  time.Time         `json:"remoteClientLastSeen,omitzero"`
	RemoteClientReachable bool              `json:"remoteClientReachable"`
	Friends               int               `json:"friends"`
	LastFriendSync        time.Time         `json:"lastFriendSync,omitempty"`
	FriendSyncError       string            `json:"friendSyncError,omitempty"`
	TokenDiagnostics      *TokenDiagnostics `json:"tokenDiagnostics,omitempty"`
	ServerTokenRequired   bool              `json:"serverTokenRequired,omitempty"`
	// TokenRejected reports that plex.tv answered the server token with
	// 401/403 (publishing or friend sync): typically the device record
	// still belongs to an account the server was claimed by before.
	TokenRejected bool `json:"tokenRejected,omitempty"`
}

// RegistrarOptions configures a Registrar. Only Config is required; nil
// collaborators get production defaults or are disabled.
type RegistrarOptions struct {
	Config ConfigStore
	// OwnerCache keeps the owner's last verified Plex Pass state and
	// features across restarts, so a server answers with them before its
	// first plex.tv refresh after listening. Nil keeps nothing.
	OwnerCache OwnerCache
	// Client carries the server identity; built from Config when nil.
	Client  *Client
	BaseURL string // for the default client (tests)
	Version string // PMS version reported to plex.tv
	Users   UserSync
	WAN     WANDetector
	LAN     func() ([]net.IP, error)
	Mapper  PortMapper // nil creates a remote.PortMapper
	Reach   *remote.ReachabilityChecker
	Certs   *CertManager // nil disables certificate management

	// Intervals (defaults in parentheses).
	Tick                       time.Duration // loop granularity (15s)
	AddressInterval            time.Duration // LAN/WAN re-check (30s)
	PublishInterval            time.Duration // unconditional re-publish (1h)
	FriendSyncInterval         time.Duration // access token sync (30m; pubsub events trigger immediate sync)
	UnknownTokenSyncMinSpacing time.Duration // minimum spacing between unknown-token friend re-reads (15s)
	MappingInterval            time.Duration // UPnP/NAT-PMP renew check (5m)
	CertInterval               time.Duration // certificate expiry check (1w, observed when not near expiry)
	ReachabilityInterval       time.Duration // remote self-test (1h, observed)
	OwnerInterval              time.Duration // owner account / Plex Pass re-check (6h)

	// PeerURIs, when set (clustered servers), returns the other live
	// nodes' connection URIs in publication order. PublishNow appends them,
	// de-duplicated, after this node's own URIs so plex.tv lists the union.
	// It is called on every publish and must not block on the network.
	PeerURIs func() []string

	// NodeMapping moves port mapping out of the publishing loop: the owner
	// runs RunPortMapping on every node (each cluster node is reached
	// through its own port forward, plex.publicPort being node-local), and
	// Stop leaves the mapping in place. Off, the loop maps the port and
	// Stop removes the mapping (a standalone server).
	NodeMapping bool

	// PublishPlexDirect also publishes the https plex.direct URIs. Off by
	// default: PMS publishes plain http URIs and plex.tv synthesises the
	// plex.direct https variants for clients asking with includeHttps=1.
	PublishPlexDirect bool

	Logger   *slog.Logger
	Now      func() time.Time
	OnChange func()
}

// Registrar runs Ether's plex.tv presence: claim, connection publishing,
// friend sync, certificate renewal, port mapping and reachability.
type Registrar struct {
	claimMu         sync.Mutex // serializes claim and device release
	nextTokenRepair time.Time  // guarded by claimMu
	exchangedToken  string     // guarded by claimMu

	o      RegistrarOptions
	client *Client
	log    *slog.Logger

	wake               chan struct{}
	mapWake            chan struct{} // RunPortMapping
	trustRunMu         sync.Mutex    // one certificate trust check at a time (registrar loop or RunCertTrust)
	presenceWake       chan struct{}
	publicationMu      sync.Mutex
	publicationRunMu   sync.Mutex
	reachMu            sync.Mutex
	publicationCancel  context.CancelFunc
	publicationEnabled bool

	runMu  sync.Mutex
	cancel context.CancelFunc
	runCtx context.Context
	done   chan struct{}

	addrMu            sync.Mutex // serialises address refreshes
	addrRefresh       time.Time  // last completed refresh
	addrRunning       bool
	addrRevision      uint64
	lastWANConfigured bool

	mu                   sync.Mutex
	st                   Status
	lastLAN              []string
	lastWAN              string
	next                 map[string]time.Time
	lastUnknownTokenSync time.Time
	pubFail              int
	friendFail           int    // consecutive non-unauthorized friend sync failures
	friendContention     int    // consecutive SQLite write-contention failures in SyncFriendsNow
	pubGeneration        uint64 // advances whenever fresh connections must be published
	forcePub             bool
	mappingOn            bool
	trustAt              time.Time
	trustFP              string
	trustIdentity        string
	trustGeneration      uint64
	asyncID              string // outstanding connectivity request
	asyncTarget          string
	plexCheckedTarget    string
	connectivityDone     chan struct{}
	libraries            []LibrarySection

	presence *Presence

	// claimedToken is the server token while claimed; a switch to
	// unclaimed releases it (releaseClaim).
	claimedToken         string
	publishTokenRejected bool
	friendTokenRejected  bool
	// Account credential retained only until the first post-claim sync (at most
	// one minute of eligibility), so a 1080 can compare both resource views.
	diagnosticOwnerToken string
	diagnosticOwnerUntil time.Time

	// reachTargets is the URI set the last self-check probed.
	reachTargets []string
	// Health keeps the last decisive result per route when a probe times out.
	healthChecks      map[string]WANCheck
	healthIdentity    string
	healthRoutesSince time.Time
}

// rejectedRetry spaces out friend syncs while plex.tv rejects the token.
const rejectedRetry = 15 * time.Minute

// friendContentionRetry retries a friend sync promptly when another writer
// held SQLite across the write gate (e.g. post-upgrade index builds or WAL
// maintenance) instead of waiting the full 30-minute sync interval.
const friendContentionRetry = 15 * time.Second

// friendContentionWarnThreshold is how many consecutive write-contention
// attempts must fail before FriendSyncError surfaces a dashboard warning.
const friendContentionWarnThreshold = 3

const (
	taskAddress = "address"
	taskPublish = "publish"
	taskFriends = "friends"
	taskMapping = "mapping"
	taskCert    = "cert"
	taskReach   = "reach"
	taskOwner   = "owner"
)

// NewRegistrar validates options and returns a registrar; call Start.
func NewRegistrar(o RegistrarOptions) (*Registrar, error) {
	if o.Config == nil {
		return nil, errors.New("plextv: registrar needs Config")
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&o.Tick, 15*time.Second)
	def(&o.AddressInterval, 30*time.Second)
	def(&o.PublishInterval, time.Hour)
	def(&o.FriendSyncInterval, 30*time.Minute)
	def(&o.UnknownTokenSyncMinSpacing, 15*time.Second)
	def(&o.MappingInterval, 5*time.Minute)
	def(&o.CertInterval, 7*24*time.Hour)
	def(&o.ReachabilityInterval, time.Hour)
	def(&o.OwnerInterval, 6*time.Hour)
	if o.Version == "" {
		o.Version = DefaultServerVersion
	}
	client := o.Client
	if client == nil {
		var err error
		client, err = New(Options{BaseURL: o.BaseURL, Identity: ServerIdentity(o.Config.Read(), o.Version), Logger: o.Logger})
		if err != nil {
			return nil, err
		}
	}
	if o.WAN == nil {
		o.WAN = remote.NewWANDetector(nil, o.Logger)
	}
	if o.LAN == nil {
		o.LAN = func() ([]net.IP, error) { return remote.LANIPs(remote.LANOptions{}) }
	}
	if o.Mapper == nil {
		o.Mapper = remote.NewPortMapper(remote.PortMapperOptions{Description: "Ether", Logger: o.Logger})
	}
	if o.Reach == nil {
		o.Reach = remote.NewReachabilityChecker(nil)
	}
	r := &Registrar{
		o:                  o,
		client:             client,
		log:                o.Logger.With("component", "registrar"),
		wake:               make(chan struct{}, 1),
		mapWake:            make(chan struct{}, 1),
		presenceWake:       make(chan struct{}, 1),
		publicationEnabled: plexAppsEnabled(o.Config.Read()),
		next:               map[string]time.Time{},
	}
	if c := o.Config.Read(); c.Plex.Claimed {
		r.claimedToken = c.Plex.Token
	}
	if sub, ok := o.Config.(interface{ Subscribe(func(config.Config)) }); ok {
		sub.Subscribe(r.onConfig)
	}
	r.presence = NewPresence(PresenceOptions{
		Client: client,
		Credentials: func() (int64, string, string, bool) {
			c := r.o.Config.Read()
			return c.Plex.OwnerPlexID, c.Server.MachineIdentifier, c.Plex.Token,
				c.Plex.Token != "" && c.Plex.OwnerPlexID != 0 && c.Server.MachineIdentifier != ""
		},
		OnMessage: r.onPubsub,
		OnChange:  r.notifyChange,
	})
	r.refreshConfigStatus(o.Config.Read())
	r.restoreOwner()
	return r, nil
}

// OwnerSnapshot is the owner's Plex Pass state and features as plex.tv last
// confirmed them, for the account the token names.
type OwnerSnapshot struct {
	Account       string   `json:"account"`
	PlexPass      bool     `json:"plexPass"`
	OwnerFeatures []string `json:"ownerFeatures"`
}

// OwnerCache stores the last OwnerSnapshot.
type OwnerCache interface {
	Load() (OwnerSnapshot, bool)
	Save(OwnerSnapshot) error
}

// ownerAccount identifies a sign-in in an OwnerSnapshot without keeping
// its token.
func ownerAccount(token string) string {
	sum := sha256.Sum256([]byte("plextv-owner\x00" + token))
	return hex.EncodeToString(sum[:16])
}

// restoreOwner serves the last verified owner state until RefreshOwner
// replaces it. A snapshot of another sign-in is ignored.
func (r *Registrar) restoreOwner() {
	if r.o.OwnerCache == nil || r.claimedToken == "" {
		return
	}
	snap, ok := r.o.OwnerCache.Load()
	if !ok || snap.Account != ownerAccount(r.claimedToken) {
		return
	}
	r.mu.Lock()
	r.st.PlexPass = snap.PlexPass
	r.st.OwnerFeatures = slices.Clone(snap.OwnerFeatures)
	r.mu.Unlock()
}

func (r *Registrar) saveOwner(token string, pass bool, features []string) {
	if r.o.OwnerCache == nil {
		return
	}
	if err := r.o.OwnerCache.Save(OwnerSnapshot{Account: ownerAccount(token), PlexPass: pass, OwnerFeatures: slices.Clone(features)}); err != nil {
		r.log.Warn("Could not keep the Plex Pass state for the next start", "err", err)
	}
}

// Client returns the server-identity plex.tv client.
func (r *Registrar) Client() *Client { return r.client }

// SignInClient returns a client with the setup wizard's identity for PIN
// sign-in (CreatePIN, AuthURL, WaitPIN).
func (r *Registrar) SignInClient() *Client {
	return r.client.WithIdentity(AppIdentity(r.o.Config.Read(), ""))
}

// Start runs the background loop until ctx ends or Stop is called.
func (r *Registrar) Start(ctx context.Context) error {
	r.runMu.Lock()
	defer r.runMu.Unlock()
	if r.cancel != nil {
		return errors.New("plextv: registrar already started")
	}
	ctx, cancel := context.WithCancel(ctx)
	r.cancel = cancel
	r.runCtx = ctx
	done := make(chan struct{})
	r.done = done
	loopDone := make(chan struct{})
	go r.loop(perftrace.WithOrigin(ctx, "plex.tv registrar"), loopDone)
	presenceDone := make(chan struct{})
	go func() { defer close(presenceDone); r.runPresence(perftrace.WithOrigin(ctx, "plex.tv presence")) }()
	go func() { <-loopDone; <-presenceDone; close(done) }()
	return nil
}

func plexAppsEnabled(c config.Config) bool {
	return c.Frontends == nil || c.Frontends["plex"].Enabled
}

// Presence is publication, not account or membership synchronisation.
func (r *Registrar) runPresence(ctx context.Context) {
	var cancel context.CancelFunc
	var done chan struct{}
	stop := func() {
		if cancel != nil {
			cancel()
			<-done
			cancel = nil
		}
	}
	defer stop()
	for {
		if plexAppsEnabled(r.o.Config.Read()) && cancel == nil {
			child, c := context.WithCancel(ctx)
			cancel = c
			done = make(chan struct{})
			go func() { defer close(done); r.presence.Run(child) }()
		} else if !plexAppsEnabled(r.o.Config.Read()) {
			stop()
		}
		select {
		case <-ctx.Done():
			return
		case <-r.presenceWake:
		}
	}
}

// Stop ends the loop and removes any port mapping.
func (r *Registrar) Stop() {
	r.runMu.Lock()
	cancel, done := r.cancel, r.done
	r.cancel, r.done, r.runCtx = nil, nil, nil
	r.runMu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
	if !r.o.NodeMapping {
		r.closeMapping()
	}
}

func (r *Registrar) closeMapping() {
	ctx, c := context.WithTimeout(context.Background(), 5*time.Second)
	defer c()
	r.o.Mapper.Close(ctx)
	r.mu.Lock()
	r.st.UPnP = r.o.Mapper.Status()
	r.mappingOn = false
	r.mu.Unlock()
}

// RunPortMapping keeps this node's port mapping (UPnP IGD or NAT-PMP)
// alive until ctx ends, then removes it. Used with NodeMapping, on every
// cluster node whether or not it leads.
func (r *Registrar) RunPortMapping(ctx context.Context) {
	t := time.NewTicker(r.o.Tick)
	defer t.Stop()
	for {
		if r.due(taskMapping, r.o.MappingInterval) {
			prev := r.o.Mapper.Status()
			r.ensureMapping(ctx, r.o.Config.Read())
			if cur := r.o.Mapper.Status(); cur.Active != prev.Active || cur.ExternalPort != prev.ExternalPort || cur.ExternalIP != prev.ExternalIP {
				// The WAN URI this node heartbeats may have changed:
				// refresh addresses on the next NodeURIs.
				r.addrMu.Lock()
				r.addrRefresh = time.Time{}
				r.addrRevision++
				r.addrMu.Unlock()
			}
		}
		select {
		case <-ctx.Done():
			r.closeMapping()
			return
		case <-t.C:
		case <-r.mapWake:
		}
	}
}

// RunCertTrust keeps this node's certificate trust result current until ctx
// ends. The registrar loop only runs on a cluster leader, but every node
// serves the shared plex.direct certificate on its own listener, so every
// node checks its own: without this a follower's console never gets past
// "Checking certificate". refreshCertTrust's freshness rules decide when a
// tick actually dials.
func (r *Registrar) RunCertTrust(ctx context.Context) {
	t := time.NewTicker(r.o.Tick)
	defer t.Stop()
	for ctx.Err() == nil {
		r.refreshCertTrust(ctx)
		// The retry interval starts when the check returns.
		t.Reset(r.o.Tick)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Trigger asks the loop to re-check addresses and re-publish now (e.g. after
// a config change).
func (r *Registrar) Trigger() {
	r.mu.Lock()
	r.requestPublishLocked()
	r.next[taskAddress] = time.Time{}
	r.next[taskMapping] = time.Time{}
	if r.st.FriendSyncError != "" && !r.st.TokenRejected {
		r.next[taskFriends] = time.Time{}
	}
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
	select {
	case r.mapWake <- struct{}{}:
	default:
	}
}

// ListenerReady wakes the loop once this server serves TLS. A trust check
// that ran before the listener existed (every restart) is then confirmed or
// cleared at once instead of at the next tick.
func (r *Registrar) ListenerReady() {
	// Any certificate handshake checked before the listener served was
	// bound to fail: forget its misses and freshness so the trust check
	// runs again on the next tick against the live listener, instead of
	// keeping a pre-listen verdict until the next scheduled check (#407).
	if r.o.Certs != nil {
		r.o.Certs.forgetHandshakeMisses()
	}
	r.mu.Lock()
	r.trustAt, r.trustFP = time.Time{}, ""
	if r.next == nil {
		r.next = map[string]time.Time{}
	}
	r.next[taskCert] = time.Time{}
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// RequestPublish asks the running loop to publish connections now without
// re-checking addresses (e.g. after cluster membership changed).
func (r *Registrar) RequestPublish() {
	r.mu.Lock()
	r.requestPublishLocked()
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// SetLibrarySections connects account publishing to the actual PMS library
// identities. Call during front-end construction and whenever sections change.
func (r *Registrar) SetLibrarySections(sections []LibrarySection) {
	r.mu.Lock()
	r.libraries = slices.Clone(sections)
	r.requestPublishLocked()
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// requestPublishLocked marks a new publication request. The generation prevents
// an older in-flight publication from consuming an update it never observed.
func (r *Registrar) requestPublishLocked() {
	r.pubGeneration++
	r.forcePub = true
}

func (r *Registrar) notifyChange() {
	if r != nil && r.o.OnChange != nil {
		r.o.OnChange()
	}
}

// Status returns a snapshot for the admin dashboard.
func (r *Registrar) Status() Status {
	r.mu.Lock()
	st := r.st
	r.mu.Unlock()
	if r.o.Config != nil {
		// Status runs on hot request paths (per-title section lookups), so
		// read the four fields it needs without cloning the whole config.
		var cfg config.Config
		if live, ok := r.o.Config.(interface{ Read() config.Config }); ok {
			cfg = live.Read()
		} else {
			cfg = r.o.Config.Read()
		}
		st.Claimed = cfg.Plex.Claimed && cfg.Plex.Token != ""
		st.OwnerUsername = cfg.Plex.OwnerUsername
		st.MachineIdentifier = cfg.Server.MachineIdentifier
		st.RemoteAccess = cfg.Plex.EffectiveRemoteAccess()
		st.PlexDirectCertNotNeeded = cfg.Plex.SkipPlexDirectCert()
	}
	age := r.o.Now().Sub(st.RemoteClientLastSeen)
	st.RemoteClientReachable = !st.RemoteClientLastSeen.IsZero() && age >= 0 && age < 5*time.Minute
	st.LANAddresses = slices.Clone(st.LANAddresses)
	st.Connections = slices.Clone(st.Connections)
	st.PublishedURIs = slices.Clone(st.PublishedURIs)
	st.ResourceConnections = slices.Clone(st.ResourceConnections)
	st.OwnerFeatures = slices.Clone(st.OwnerFeatures)
	st.UPnP = r.o.Mapper.Status()
	if st.PlexDirectCertNotNeeded {
		st.Cert = CertInfo{}
		st.CertError = ""
	} else if r.o.Certs != nil {
		st.Cert = r.o.Certs.Info()
	}
	st.Presence = r.presence.Status()
	return st
}

// WANCheck is the away-from-home verdict the console shows. Reason names
// the evidence: "outside_client" (an authenticated client connected from
// outside within five minutes), "plex_tv" (plex.tv's connectivity check),
// "self_check" (this server fetched its own /identity through the published
// address), "self_check_failed", "wrong_identity" (the address answers as
// another server) or "not_checked". Address is the published route the
// verdict is about, when it is a specific one.
type WANCheck struct {
	State     string    `json:"state"`
	Reason    string    `json:"reason,omitempty"`
	Address   string    `json:"address,omitempty"`
	CheckedAt time.Time `json:"checkedAt,omitzero"`
}

// WANState is WANCheck().State.
func (st Status) WANState() string { return st.WANCheck().State }

// WANCheck never resurrects an older failed check after newer client
// evidence expires, and never calls a route reachable without a positive
// observation. The self-check is a real request through the published
// address, but it starts inside the network (NAT loopback, split DNS): its
// failure is "unknown", not "unreachable", unless another server answered.
func (st Status) WANCheck() WANCheck {
	if st.NodeWAN != nil {
		return *st.NodeWAN
	}
	if st.RemoteClientReachable {
		return WANCheck{State: "reachable", Reason: "outside_client", CheckedAt: st.RemoteClientLastSeen}
	}
	if st.PlexReachable != nil && *st.PlexReachable {
		return WANCheck{State: "reachable", Reason: "plex_tv", CheckedAt: st.PlexReachableCheckedAt}
	}
	// A plex.tv verdict does not identify which published route it tested.
	// A reverse proxy can work while the direct public port is closed, so a
	// published outside custom route is judged by its own self-check.
	var custom []string
	for _, c := range st.Connections {
		if c.Custom && !c.Local && c.URI != "" && slices.Contains(st.PublishedURIs, c.URI) && !slices.Contains(custom, c.URI) {
			custom = append(custom, c.URI)
		}
	}
	if len(custom) > 0 {
		if check, ok := st.selfCheck(custom); ok {
			return check
		}
		return WANCheck{State: "unknown", Reason: "not_checked", Address: custom[0]}
	}
	if st.PlexReachable != nil && (st.RemoteClientLastSeen.IsZero() || !st.PlexReachableCheckedAt.Before(st.RemoteClientLastSeen)) {
		return WANCheck{State: "unreachable", Reason: "plex_tv", CheckedAt: st.PlexReachableCheckedAt}
	}
	// No custom route: every self-probe target is the direct public route.
	if st.Reachability != nil {
		var uris []string
		for _, pr := range st.Reachability.Results {
			uris = append(uris, pr.URI)
		}
		if check, ok := st.selfCheck(uris); ok {
			return check
		}
	}
	if st.Reachability != nil {
		return WANCheck{State: "unknown", CheckedAt: st.Reachability.Checked}
	}
	return WANCheck{State: "unknown"}
}

// selfCheck is the latest self-probe verdict among uris: a success first,
// then another server answering, then a plain failure.
func (st Status) selfCheck(uris []string) (WANCheck, bool) {
	if st.Reachability == nil {
		return WANCheck{}, false
	}
	var wrong, failed string
	for _, pr := range st.Reachability.Results {
		if pr.URI == "" || !slices.Contains(uris, pr.URI) {
			continue
		}
		switch {
		case pr.OK:
			return WANCheck{State: "reachable", Reason: "self_check", Address: pr.URI, CheckedAt: st.Reachability.Checked}, true
		case strings.Contains(pr.Error, "different server"):
			if wrong == "" {
				wrong = pr.URI
			}
		case failed == "":
			failed = pr.URI
		}
	}
	if wrong != "" {
		return WANCheck{State: "unreachable", Reason: "wrong_identity", Address: wrong, CheckedAt: st.Reachability.Checked}, true
	}
	if failed != "" {
		return WANCheck{State: "unknown", Reason: "self_check_failed", Address: failed, CheckedAt: st.Reachability.Checked}, true
	}
	return WANCheck{}, false
}

// NodeStatus keeps address evidence scoped to this listener. The leader's
// Plex verdict only applies to the direct endpoint it registered.
func (r *Registrar) NodeStatus(leader bool) Status {
	st := r.Status()
	cfg := r.o.Config.Read()
	st.Connections = r.connections(cfg)
	targets := r.reachURIs(cfg)
	check := WANCheck{State: "unknown"}
	if len(targets) > 0 {
		check.Address = targets[0]
		check.Reason = "not_checked"
	}
	r.mu.Lock()
	checkedTarget := r.plexCheckedTarget
	checkedURIs := r.reachTargets
	st.Reachability = r.st.Reachability
	r.mu.Unlock()
	if !slices.Equal(targets, checkedURIs) {
		st.Reachability = nil
	}
	if probe, ok := st.selfCheck(targets); ok {
		check = probe
	} else if st.Reachability != nil {
		check.CheckedAt = st.Reachability.Checked
	}
	direct := r.directCheckAddress(cfg)
	switch {
	case st.RemoteClientReachable:
		check = WANCheck{State: "reachable", Reason: "outside_client", Address: check.Address, CheckedAt: st.RemoteClientLastSeen}
	case leader && direct != "" && checkedTarget == direct && st.PlexReachable != nil &&
		!st.PlexReachableCheckedAt.Before(st.RemoteClientLastSeen) &&
		(*st.PlexReachable || check.State != "reachable" || check.Address == direct):
		state := "unreachable"
		if *st.PlexReachable {
			state = "reachable"
		}
		check = WANCheck{State: state, Reason: "plex_tv", Address: direct, CheckedAt: st.PlexReachableCheckedAt}
	}
	st.NodeWAN = &check
	return st
}

func (r *Registrar) directCheckAddress(cfg config.Config) string {
	if config.EnvPublicURLSet() || !cfg.Plex.EffectiveRemoteAccess() {
		return ""
	}
	r.mu.Lock()
	wan := r.lastWAN
	r.mu.Unlock()
	return directCheckURI(wan, r.wanPort(cfg), false)
}

func directCheckURI(host string, port int, proxyOnly bool) string {
	if host == "" || proxyOnly {
		return ""
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(port))
}

// ResetLeadership clears results owned by the previous registrar term.
func (r *Registrar) ResetLeadership() {
	r.mu.Lock()
	r.st.Listed = false
	r.st.PublishedURIs = nil
	r.st.ResourceConnections = nil
	r.st.PublicAddress = ""
	r.st.LastPublish = time.Time{}
	r.st.LastPublishError = ""
	r.st.RegisterError = ""
	r.st.LastFriendSync = time.Time{}
	r.st.FriendSyncError = ""
	r.st.Friends = 0
	r.st.TokenRejected = false
	r.st.ServerTokenRequired = false
	r.st.TokenDiagnostics = nil
	r.st.PlexReachable = nil
	r.st.PlexReachableCheckedAt = time.Time{}
	r.asyncID, r.asyncTarget, r.plexCheckedTarget = "", "", ""
	r.connectivityDone = nil
	r.publishTokenRejected, r.friendTokenRejected = false, false
	r.next[taskFriends] = time.Time{}
	r.mu.Unlock()
	r.presence.set(func(st *PresenceStatus) { *st = PresenceStatus{} })
}

// ObserveRemoteClient is called only after Plex authentication. It performs
// no database or network work. Exclude local/VPN peers and the server's own
// public address, which may be a NAT loopback rather than an outside client.
func (r *Registrar) ObserveRemoteClient(address string) {
	ip := net.ParseIP(address)
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || remote.IsCGNAT(ip) {
		return
	}
	now := r.o.Now()
	r.mu.Lock()
	if own := net.ParseIP(r.st.PublicIP); own != nil && own.Equal(ip) {
		r.mu.Unlock()
		return
	}
	age := now.Sub(r.st.RemoteClientLastSeen)
	wasReachable := !r.st.RemoteClientLastSeen.IsZero() && age >= 0 && age < 5*time.Minute
	r.st.RemoteClientLastSeen = now
	r.mu.Unlock()
	if !wasReachable {
		r.notifyChange()
	}
}

func (r *Registrar) refreshConfigStatus(cfg config.Config) {
	r.mu.Lock()
	r.st.Claimed = cfg.Plex.Claimed && cfg.Plex.Token != ""
	r.st.OwnerUsername = cfg.Plex.OwnerUsername
	r.st.MachineIdentifier = cfg.Server.MachineIdentifier
	r.st.RemoteAccess = cfg.Plex.EffectiveRemoteAccess()
	r.mu.Unlock()
}

func (r *Registrar) loop(ctx context.Context, done chan struct{}) {
	defer close(done)
	t := time.NewTicker(r.o.Tick)
	defer t.Stop()
	for {
		r.runDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-r.wake:
		}
	}
}

// due reports whether task should run now, and schedules its next run.
func (r *Registrar) due(task string, every time.Duration) bool {
	now := r.o.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	// Compare wall time: publishing and friend refresh must account for
	// time spent asleep, just like stored expiry dates.
	if now.Round(0).Before(r.next[task].Round(0)) {
		return false
	}
	r.next[task] = now.Add(every)
	return true
}

func (r *Registrar) schedule(task string, at time.Time) {
	r.mu.Lock()
	r.next[task] = at
	r.mu.Unlock()
}

func (r *Registrar) runDue(ctx context.Context) {
	cfg := r.o.Config.Read()
	r.refreshConfigStatus(cfg)
	if !r.o.NodeMapping && r.due(taskMapping, r.o.MappingInterval) {
		r.ensureMapping(ctx, cfg)
	}
	if r.due(taskAddress, r.o.AddressInterval) {
		r.refreshAddresses(ctx, cfg)
	}
	if ctx.Err() != nil {
		return
	}
	// An https ETHER_PUBLIC_URL is TLS-terminated by the proxy in front:
	// no plex.direct certificate is ever requested for it.
	if r.o.Certs != nil && !cfg.Plex.SkipPlexDirectCert() {
		if r.due(taskCert, r.o.CertInterval) {
			_ = r.RenewCertificate(ctx, false)
			r.scheduleCertCheck()
		}
		r.refreshCertTrust(ctx)
	}
	claimed := cfg.Plex.Claimed && cfg.Plex.Token != ""
	if !claimed || !plexAppsEnabled(cfg) {
		return
	}
	r.mu.Lock()
	force := r.forcePub
	generation := r.pubGeneration
	r.mu.Unlock()
	if force || r.due(taskPublish, r.o.PublishInterval) {
		if err := r.PublishNow(ctx); err != nil && ctx.Err() == nil && plexAppsEnabled(r.o.Config.Read()) {
			r.mu.Lock()
			r.pubFail++
			backoff := time.Minute << min(r.pubFail-1, 5) // 1m .. 32m
			if r.pubGeneration == generation {
				r.forcePub = false // retry this request on the back-off schedule
			}
			r.next[taskPublish] = r.o.Now().Add(backoff)
			r.mu.Unlock()
		}
	}
	if r.due(taskFriends, r.o.FriendSyncInterval) {
		_ = r.SyncFriendsNow(ctx)
	}
	// Plex Pass bought, renewed or lapsed while running: Live TV and the
	// owner features clients see follow without a restart.
	if r.due(taskOwner, r.o.OwnerInterval) {
		if err := r.RefreshOwner(ctx); err != nil && ctx.Err() == nil {
			r.log.Debug("plex.tv owner refresh failed", "err", err)
			retry := 10 * time.Minute
			if store.IsWriteContention(err) {
				retry = min(friendContentionRetry, r.o.OwnerInterval)
			}
			r.schedule(taskOwner, r.o.Now().Add(retry))
		}
	}
	// Custom URLs are published with remote access off too; check them, and
	// re-check at once when the public routes change (a new public host).
	if !r.o.NodeMapping && (cfg.Plex.EffectiveRemoteAccess() || len(cfg.Plex.EffectiveCustomURLs()) > 0) {
		uris := r.reachURIs(cfg)
		r.mu.Lock()
		if !slices.Equal(uris, r.reachTargets) {
			r.next[taskReach] = time.Time{}
		}
		r.mu.Unlock()
		if r.due(taskReach, r.o.ReachabilityInterval) {
			r.CheckReachability(ctx)
		}
	}
}

func (r *Registrar) ensureMapping(ctx context.Context, cfg config.Config) {
	want := plexAppsEnabled(cfg) && cfg.Plex.EffectiveRemoteAccess() && cfg.Plex.EffectiveUseUPnP()
	r.mu.Lock()
	on := r.mappingOn
	r.mu.Unlock()
	if !want {
		if on {
			r.o.Mapper.Close(ctx)
			r.mu.Lock()
			r.mappingOn = false
			r.requestPublishLocked()
			r.mu.Unlock()
			r.notifyChange()
		}
		return
	}
	prev := r.o.Mapper.Status()
	st, err := r.o.Mapper.Ensure(ctx, serverPort(cfg), publicPort(cfg))
	mapChanged := st.Active != prev.Active || st.ExternalPort != prev.ExternalPort || st.ExternalIP != prev.ExternalIP || st.LastError != prev.LastError
	r.mu.Lock()
	r.mappingOn = true
	if st.Active && (st.ExternalPort != prev.ExternalPort || !prev.Active) {
		r.requestPublishLocked()
	}
	// A gateway may grant (or an adopted entry may have) a lease shorter
	// than MappingInterval: check again when the mapper wants to renew,
	// or the mapping lapses between checks.
	if st.Active && !st.RenewAt.IsZero() && st.RenewAt.Before(r.next[taskMapping]) {
		r.next[taskMapping] = st.RenewAt
	}
	r.mu.Unlock()
	if err != nil && ctx.Err() == nil {
		r.log.Debug("port mapping failed", "err", err)
	}
	if mapChanged {
		r.notifyChange()
	}
}

func serverPort(cfg config.Config) int {
	if cfg.Server.Port > 0 {
		return cfg.Server.Port
	}
	return 32400
}

// publicPort is the WAN port: the manual forward, else the server port.
func publicPort(cfg config.Config) int {
	if cfg.Plex.PublicPort > 0 {
		return cfg.Plex.PublicPort
	}
	return serverPort(cfg)
}

// wanPort is the port remote clients reach this server on. While the
// gateway holds a mapping it is the external port actually mapped: a
// NAT-PMP gateway may grant a different port than the one requested
// (RFC 6886 3.3, e.g. when another host already holds it), and publishing
// the requested port would then advertise a dead address. Otherwise it is
// publicPort.
func (r *Registrar) wanPort(cfg config.Config) int {
	if config.EnvPublicURLSet() {
		return cfg.Plex.EffectivePublicPort()
	}
	if cfg.Plex.RemoteAccess && cfg.Plex.UseUPnP {
		if m := r.o.Mapper.Status(); m.Active && m.ExternalPort > 0 {
			return m.ExternalPort
		}
	}
	return publicPort(cfg)
}

func (r *Registrar) refreshAddresses(ctx context.Context, cfg config.Config) {
	r.addrMu.Lock()
	if r.addrRunning {
		r.addrMu.Unlock()
		return
	}
	r.addrRunning = true
	revision := r.addrRevision
	r.addrMu.Unlock()
	// With ETHER_PUBLIC_URL the proxy address is the only published
	// route: collect no LAN/pod addresses and probe no WAN address.
	envPublic := config.EnvPublicURLSet()
	var lan []string
	lanFailed := false
	if !envPublic {
		if ips, err := r.o.LAN(); err == nil {
			for _, ip := range ips {
				lan = append(lan, ip.String())
			}
		} else {
			lanFailed = true
			r.log.Warn("lan address enumeration failed", "err", err)
		}
	}
	wan, wanErr := "", ""
	if !envPublic && plexAppsEnabled(cfg) && cfg.Plex.EffectiveRemoteAccess() {
		switch {
		case strings.TrimSpace(cfg.Plex.PublicHost) != "":
			wan = strings.TrimSpace(cfg.Plex.PublicHost)
		default:
			if m := r.o.Mapper.Status(); m.Active && m.ExternalIP != "" && remote.IsPublicIP(net.ParseIP(m.ExternalIP)) {
				wan = m.ExternalIP
			} else if ip, err := r.o.WAN.Detect(ctx); err == nil {
				wan = ip.String()
			} else {
				wanErr = err.Error()
			}
		}
	}
	r.addrMu.Lock()
	r.addrRunning = false
	if r.addrRevision != revision {
		r.addrMu.Unlock()
		return
	}
	r.addrRefresh = r.o.Now()
	r.mu.Lock()
	if lanFailed {
		lan = r.lastLAN
	}
	if wanErr != "" && !r.lastWANConfigured {
		wan = r.lastWAN
	}
	r.lastWANConfigured = strings.TrimSpace(cfg.Plex.PublicHost) != ""
	addrChanged := !slices.Equal(lan, r.lastLAN) || wan != r.lastWAN || wanErr != r.st.PublicIPErr
	if !slices.Equal(lan, r.lastLAN) || wan != r.lastWAN {
		r.st.RemoteClientLastSeen = time.Time{}
		if r.lastLAN != nil || r.lastWAN != "" {
			r.log.Info("network addresses changed", "lan", lan, "wan", wan)
		}
		r.requestPublishLocked()
	}
	r.lastLAN, r.lastWAN = lan, wan
	r.st.LANAddresses = lan
	r.st.PublicIP = wan
	r.st.PublicIPErr = wanErr
	r.mu.Unlock()
	r.addrMu.Unlock()
	if addrChanged {
		r.notifyChange()
	}
}

// connections builds the connection list from the latest addresses.
func (r *Registrar) connections(cfg config.Config) []remote.Connection {
	if config.EnvPublicURLSet() {
		// Only the proxy address: no LAN/WAN entries and no plex.direct
		// variants of it. The saved secure-connections mode must not
		// filter the operator's URL out of its own publish set.
		secure := cfg.Plex.SecureConnections
		if cfg.Plex.SkipPlexDirectCert() && secure == remote.SecureDisabled {
			secure = remote.SecurePreferred
		}
		return remote.BuildConnections(remote.BuildOptions{
			LocalPort: serverPort(cfg), PublicPort: r.wanPort(cfg),
			Secure: secure, CustomURLs: cfg.Plex.EffectiveCustomURLs(),
		})
	}
	r.mu.Lock()
	lanS, wanS := slices.Clone(r.lastLAN), r.lastWAN
	r.mu.Unlock()
	var lan []net.IP
	for _, s := range lanS {
		if ip := net.ParseIP(s); ip != nil {
			lan = append(lan, ip)
		}
	}
	var wan net.IP
	extraURLs := slices.Clone(cfg.Plex.CustomURLs)
	if wanS != "" {
		if ip := net.ParseIP(wanS); ip != nil {
			wan = ip
		} else {
			customCert := false
			if r.o.Certs != nil {
				info := r.o.Certs.Info()
				customCert = info.Present && info.Custom && !info.SelfSigned
			}
			extraURLs = append(extraURLs, publicHostURLs(wanS, r.wanPort(cfg), cfg.Plex.SecureConnections, customCert)...)
		}
	}
	hash := cfg.Plex.CertHash
	if r.o.Certs != nil {
		if info := r.o.Certs.Info(); info.Present && !info.SelfSigned && info.Hash != "" {
			hash = info.Hash
		} else {
			hash = ""
		}
	}
	return remote.BuildConnections(remote.BuildOptions{
		LAN: lan, WAN: wan, LocalPort: serverPort(cfg), PublicPort: r.wanPort(cfg),
		CertHash: hash, Secure: cfg.Plex.SecureConnections, CustomURLs: extraURLs,
	})
}

// publicHostURLs turns the owner's public host name into connection URLs.
// A typed scheme is honoured exactly (case-insensitively, surrounding space
// ignored), so https://plex.example.com is never downgraded. A bare DNS name
// (optionally host:port) reaches Ether's own listener, whose certificate
// only names plex.direct hosts: https is used when a custom certificate is
// installed, the port is 443, or secure connections are required; plain
// http is added unless secure connections are required or the port is 443.
func publicHostURLs(host string, port int, secure string, customCert bool) []string {
	host = strings.TrimSpace(host)
	if scheme, rest, ok := strings.Cut(host, "://"); ok {
		scheme = strings.ToLower(scheme)
		if scheme != "http" && scheme != "https" {
			return nil
		}
		return []string{scheme + "://" + strings.TrimSuffix(rest, "/")}
	}
	if h, p, err := net.SplitHostPort(host); err == nil {
		if n, err := strconv.Atoi(p); err == nil && n > 0 && n <= 65535 {
			host, port = h, n
		}
	}
	host = strings.TrimSuffix(host, "/")
	var out []string
	hostPort := net.JoinHostPort(host, strconv.Itoa(port))
	if secure != remote.SecureDisabled && (customCert || port == 443 || secure == remote.SecureRequired) {
		if port == 443 {
			out = append(out, "https://"+host)
		} else {
			out = append(out, "https://"+hostPort)
		}
	}
	if secure != remote.SecureRequired && port != 443 {
		out = append(out, "http://"+hostPort)
	}
	return out
}

// publishable is the URI list sent to plex.tv. Like PMS, every address goes
// out as plain http://<ip>:<port>, whatever the secure-connections mode:
// plex.tv matches those IPs against localAddresses to mark LAN connections
// local, and synthesises the https plex.direct variants (https only when
// httpsRequired is set). A published plex.direct hostname is stored as a
// non-local address, so clients would list a LAN server as Remote.
// CGNAT (100.64.0.0/10, including Tailscale) addresses are never published to
// plex.tv because plex.tv rejects the whole device update when one is present.
func publishable(cs []remote.Connection, includePlexDirect bool) []string {
	var out []string
	add := func(uri string) {
		if !remote.IsPublishableURI(uri) {
			return
		}
		if !slices.Contains(out, uri) {
			out = append(out, uri)
		}
	}
	for _, c := range cs {
		if ip := net.ParseIP(c.Address); ip != nil && remote.IsCGNAT(ip) {
			continue
		}
		if c.Protocol == "https" && !c.Custom {
			if c.Address != "" && c.Port > 0 {
				add("http://" + net.JoinHostPort(c.Address, strconv.Itoa(c.Port)))
			}
			if !includePlexDirect {
				continue
			}
		}
		add(c.URI)
	}
	return out
}

// publishSet is this node's connections and the URIs it publishes from
// them.
func (r *Registrar) publishSet(cfg config.Config) ([]remote.Connection, []string) {
	conns := r.connections(cfg)
	published := conns
	if !cfg.Plex.EffectiveRemoteAccess() {
		// Only LAN and custom URLs when remote access is off.
		published = nil
		for _, c := range conns {
			if c.Local || c.Custom {
				published = append(published, c)
			}
		}
	}
	return conns, publishable(published, r.o.PublishPlexDirect)
}

// NodeURIs returns the URIs this node would publish for itself, refreshing
// its LAN/WAN addresses first when they are older than AddressInterval
// (the loop keeps them fresh while it runs). A clustered node heartbeats
// these so the leader can publish the union.
func (r *Registrar) NodeURIs(ctx context.Context) []string {
	cfg := r.o.Config.Read()
	r.addrMu.Lock()
	stale := r.addrRefresh.IsZero() || r.o.Now().Sub(r.addrRefresh) >= r.o.AddressInterval
	r.addrMu.Unlock()
	if stale {
		r.refreshAddresses(ctx, cfg)
	}
	_, uris := r.publishSet(cfg)
	return uris
}

// peerLANAddrs is the LAN IP addresses in the other cluster nodes' URIs
// (PeerURIs), for servers.xml's localAddresses: plex.tv then knows every
// node's LAN address, not only the leader's.
func (r *Registrar) peerLANAddrs() []string {
	if r.o.PeerURIs == nil {
		return nil
	}
	var out []string
	for _, raw := range r.o.PeerURIs() {
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		ip := net.ParseIP(u.Hostname())
		if ip == nil {
			ip, _, _ = remote.ParsePlexDirectHost(u.Hostname())
		}
		if ip == nil || !remote.UsableLANIP(ip) || remote.IsPublicIP(ip) {
			continue
		}
		if s := ip.String(); !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// mergeURIs appends extra to own, skipping duplicates.
func mergeURIs(own, extra []string) []string {
	out := slices.Clone(own)
	for _, u := range extra {
		if u != "" && !slices.Contains(out, u) {
			out = append(out, u)
		}
	}
	return out
}

// PublishNow publishes the current connections to plex.tv and verifies the
// server appears in the resources list.
func (r *Registrar) PublishNow(ctx context.Context) error {
	return r.publishNow(ctx, false)
}

// CheckPlexReachability refreshes the registration, then waits for the result
// of this request. The publication lock keeps the normal loop from replacing
// its async identifier while the caller is waiting.
func (r *Registrar) CheckPlexReachability(ctx context.Context) error {
	cfg := r.o.Config.Read()
	if !plexAppsEnabled(cfg) || !cfg.Plex.Claimed || cfg.Plex.Token == "" {
		return nil
	}
	r.refreshAddresses(ctx, cfg)
	return r.publishNow(ctx, true)
}

// RunContext is the lifetime of registration on this node, or nil when stopped.
func (r *Registrar) RunContext() context.Context {
	r.runMu.Lock()
	defer r.runMu.Unlock()
	return r.runCtx
}

func (r *Registrar) publishNow(ctx context.Context, waitConnectivity bool) error {
	r.publicationRunMu.Lock()
	defer r.publicationRunMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	r.publicationMu.Lock()
	if !r.publicationEnabled {
		r.publicationMu.Unlock()
		return errors.New("plextv: Plex apps are disabled")
	}
	ctx, cancel := context.WithCancel(ctx)
	r.publicationCancel = cancel
	r.publicationMu.Unlock()
	defer func() {
		cancel()
		r.publicationMu.Lock()
		r.publicationCancel = nil
		r.publicationMu.Unlock()
	}()
	r.mu.Lock()
	generation := r.pubGeneration
	libraries := slices.Clone(r.libraries)
	r.mu.Unlock()
	cfg := r.o.Config.Read()
	if cfg.Plex.Token == "" {
		return errors.New("plextv: not claimed")
	}
	r.mu.Lock()
	haveAddrs := r.lastLAN != nil || r.lastWAN != ""
	r.mu.Unlock()
	envPublic := config.EnvPublicURLSet()
	if !haveAddrs && !envPublic {
		r.refreshAddresses(ctx, cfg)
	}
	conns, uris := r.publishSet(cfg)
	if r.o.PeerURIs != nil && !envPublic {
		for _, peerURI := range r.o.PeerURIs() {
			if remote.IsPublishableURI(peerURI) {
				uris = mergeURIs(uris, []string{peerURI})
			}
		}
	}
	if len(uris) == 0 {
		err := errors.New("plextv: no connection addresses to publish")
		r.mu.Lock()
		r.st.Connections = conns
		r.st.LastPublish = r.o.Now()
		r.st.LastPublishError = err.Error()
		r.mu.Unlock()
		r.notifyChange()
		return err
	}
	now := r.o.Now()
	flags := &PublishFlags{HTTPSRequired: cfg.Plex.SecureConnections == "required"}
	if cfg.Plex.SecureConnections != "disabled" {
		if r.o.Certs != nil {
			ci := r.o.Certs.Info()
			flags.HTTPSEnabled = ci.Present && !ci.SelfSigned
		}
		if !flags.HTTPSEnabled {
			for _, u := range uris {
				if strings.HasPrefix(u, "https://") {
					flags.HTTPSEnabled = true
					break
				}
			}
		}
	}
	err := r.client.PublishConnectionsWith(ctx, cfg.Plex.Token, uris, flags)

	r.mu.Lock()
	r.st.Connections = conns
	r.st.LastPublish = now
	if err != nil {
		r.st.LastPublishError = err.Error()
		if errors.Is(err, core.ErrUnauthorized) {
			r.publishTokenRejected = true
			r.st.TokenRejected = true
		}
		r.mu.Unlock()
		r.log.Warn("publish connections failed", "err", err)
		r.notifyChange()
		return err
	}
	r.st.PublishedURIs = uris
	r.st.LastPublishError = ""
	r.publishTokenRejected = false
	r.st.TokenRejected = r.friendTokenRejected
	r.pubFail = 0
	if r.pubGeneration == generation {
		r.forcePub = false
	}
	r.next[taskPublish] = now.Add(r.o.PublishInterval)
	lan, wan := slices.Clone(r.lastLAN), r.lastWAN
	r.mu.Unlock()
	r.log.Info("published connections", "count", len(uris))

	remoteAccess := cfg.Plex.EffectiveRemoteAccess()
	mapping := "unknown"
	if remoteAccess {
		if m := r.o.Mapper.Status(); m.Active || cfg.Plex.PublicPort > 0 {
			mapping = "mapped"
		}
	} else {
		mapping = "unmapped"
	}
	var localAddrs []string
	for _, addr := range lan {
		if ip := net.ParseIP(addr); ip != nil && !remote.IsCGNAT(ip) {
			localAddrs = append(localAddrs, addr)
		}
	}
	peerLAN := r.peerLANAddrs()
	if envPublic {
		peerLAN = nil
	}
	reg := ServerRegistration{
		Name: cfg.Server.FriendlyName, Version: r.o.Version, LocalAddresses: mergeURIs(localAddrs, peerLAN), MappingState: mapping,
		Libraries: libraries,
	}
	hasPublicRoute := remoteAccess || cfg.Plex.PublicPort > 0 || envPublic || len(cfg.Plex.CustomURLs) > 0
	if hasPublicRoute {
		reg.Port = r.wanPort(cfg)
		if reg.Port == 0 {
			reg.Port = serverPort(cfg)
		}
	}
	if remoteAccess {
		if ip := net.ParseIP(wan); ip != nil && !remote.IsCGNAT(ip) {
			reg.Address = wan
		}
	} else if !hasPublicRoute {
		// A portless registration can get 422, losing the library list and
		// peer LAN metadata. Give plex.tv an explicit private endpoint
		// that matches localAddresses. Without a private address, omit
		// the port so plex.tv cannot pair it with the request's source IP.
		for _, addr := range localAddrs {
			if net.ParseIP(addr).IsPrivate() {
				reg.Address = addr
				reg.Port = serverPort(cfg)
				break
			}
		}
	}
	regErr := r.client.RegisterServer(ctx, cfg.Plex.Token, reg)
	var connectivity chan struct{}
	if regErr == nil && remoteAccess {
		connectivity = make(chan struct{})
		_, regErr = r.client.reportConnectivity(ctx, cfg.Plex.Token, func(id string) {
			r.mu.Lock()
			r.asyncID = id
			r.asyncTarget = directCheckURI(reg.Address, reg.Port, envPublic)
			r.connectivityDone = connectivity
			r.mu.Unlock()
		})
		if regErr != nil {
			r.mu.Lock()
			if r.connectivityDone == connectivity {
				r.asyncID = ""
				r.connectivityDone = nil
			}
			r.mu.Unlock()
		}
	}
	if regErr != nil && ctx.Err() == nil {
		r.log.Debug("servers.xml registration failed (non-fatal)", "err", regErr)
	}
	defer r.notifyChange()
	res, ferr := r.client.FindServer(ctx, cfg.Plex.Token, cfg.Server.MachineIdentifier)
	r.mu.Lock()
	r.st.RegisterError = ""
	if regErr != nil {
		r.st.RegisterError = regErr.Error()
	}
	if ferr == nil {
		r.st.Listed = true
		r.st.ResourceConnections = res.Connections
		r.st.PublicAddress = res.PublicAddress
	} else if ctx.Err() == nil {
		r.st.Listed = false
		r.st.ResourceConnections = nil
	}
	r.mu.Unlock()
	if waitConnectivity {
		if err := errors.Join(regErr, ferr); err != nil {
			return err
		}
		if connectivity != nil {
			timer := time.NewTimer(12 * time.Second)
			defer timer.Stop()
			select {
			case <-connectivity:
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return errors.New("plex.tv did not return a connectivity result")
			}
		}
	}
	return nil
}

// SyncFriendsNow refreshes friends and their access tokens.
func (r *Registrar) SyncFriendsNow(ctx context.Context) error {
	cfg := r.o.Config.Read()
	if cfg.Plex.Token == "" {
		return errors.New("plextv: not claimed")
	}
	r.mu.Lock()
	diagnosticOwner := r.diagnosticOwnerToken
	if r.o.Now().After(r.diagnosticOwnerUntil) {
		diagnosticOwner = ""
	}
	r.diagnosticOwnerToken = ""
	r.mu.Unlock()
	friends, err := r.client.Friends(ctx, cfg.Plex.Token)
	if serverTokenRequired(err) {
		r.diagnoseServerToken(ctx, cfg, diagnosticOwner)
		if r.repairServerToken(ctx, cfg) {
			cfg = r.o.Config.Read()
			friends, err = r.client.Friends(ctx, cfg.Plex.Token)
			if serverTokenRequired(err) {
				r.diagnoseServerToken(ctx, cfg, "")
				r.log.Warn("plex.tv rejected the replacement server token; automatic claim repair stopped")
			}
		}
	}
	authenticated := err == nil
	fromUsers := false
	if authenticated && r.o.Users != nil {
		for _, f := range friends {
			if f.Home && !f.Owned {
				if members, homeErr := r.client.HomeUsers(ctx, cfg.Plex.Token); homeErr == nil {
					protected := make(map[int64]bool, len(members))
					for _, member := range members {
						protected[member.ID] = member.Protected
					}
					for idx := range friends {
						if pin, found := protected[friends[idx].PlexID]; found {
							friends[idx].HomePINProtected = &pin
						}
					}
				}
				break
			}
		}
		fromUsers = true
		err = r.o.Users.SyncFriends(ctx, friends)
	}
	defer r.notifyChange()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.o.Config.Read().Plex.Token != cfg.Plex.Token {
		return errors.New("plextv: claim changed during friend sync")
	}
	if authenticated {
		r.friendTokenRejected = false
		r.st.TokenRejected = r.publishTokenRejected
	}
	r.st.LastFriendSync = r.o.Now()
	r.st.ServerTokenRequired = serverTokenRequired(err)
	if err != nil {
		switch {
		case serverTokenRequired(err):
			r.st.ServerTokenRequired = true
			r.st.FriendSyncError = err.Error()
			r.friendFail = 0
			r.friendContention = 0
			r.next[taskFriends] = r.o.Now().Add(rejectedRetry)
		case errors.Is(err, core.ErrUnauthorized):
			// A rejected token stays rejected until the owner re-claims:
			// retry rarely instead of every minute.
			r.friendFail = 0
			r.friendContention = 0
			r.st.FriendSyncError = err.Error()
			r.friendTokenRejected = true
			r.st.TokenRejected = true
			r.next[taskFriends] = r.o.Now().Add(rejectedRetry)
		case fromUsers && store.IsWriteContention(err):
			r.friendContention++
			if r.friendContention >= friendContentionWarnThreshold {
				r.st.FriendSyncError = err.Error()
			}
			if ctx.Err() == nil {
				r.next[taskFriends] = r.o.Now().Add(min(friendContentionRetry, r.o.FriendSyncInterval))
			}
		default:
			r.friendContention = 0
			r.friendFail++
			r.st.FriendSyncError = err.Error()
			if ctx.Err() == nil {
				backoff := min(time.Minute<<min(r.friendFail-1, 4), r.o.FriendSyncInterval) // 1m .. 16m
				r.next[taskFriends] = r.o.Now().Add(backoff)
			}
		}
		r.log.Warn("friend sync failed", "err", err)
		return err
	}
	n := 0
	for _, f := range friends {
		if !f.Owned {
			n++
		}
	}
	r.friendFail = 0
	r.friendContention = 0
	r.st.Friends = n
	r.st.FriendSyncError = ""
	r.st.ServerTokenRequired = false
	if ctx.Err() == nil {
		r.next[taskFriends] = r.o.Now().Add(r.o.FriendSyncInterval)
	}
	return nil
}

// SyncFriendsOnUnknownToken re-reads friends and access tokens when an
// unrecognised token arrives, rate-limited by UnknownTokenSyncMinSpacing.
func (r *Registrar) SyncFriendsOnUnknownToken(ctx context.Context) error {
	if !plexAppsEnabled(r.o.Config.Read()) {
		return nil
	}
	now := r.o.Now()
	r.mu.Lock()
	if !r.lastUnknownTokenSync.IsZero() && now.Round(0).Sub(r.lastUnknownTokenSync.Round(0)) < r.o.UnknownTokenSyncMinSpacing {
		r.mu.Unlock()
		return nil
	}
	r.lastUnknownTokenSync = now
	r.mu.Unlock()
	return r.SyncFriendsNow(ctx)
}

// CheckNodeReachability maintains a local verdict on every public cluster node.
func (r *Registrar) CheckNodeReachability(ctx context.Context, force bool) {
	cfg := r.o.Config.Read()
	if !force && (!plexAppsEnabled(cfg) || (!cfg.Plex.EffectiveRemoteAccess() && len(cfg.Plex.EffectiveCustomURLs()) == 0)) {
		return
	}
	if force {
		r.refreshAddresses(ctx, cfg)
	} else {
		r.NodeURIs(ctx)
	}
	uris := r.reachURIs(cfg)
	r.mu.Lock()
	changed := !slices.Equal(uris, r.reachTargets)
	r.mu.Unlock()
	if (force || (len(uris) > 0 && (changed || r.due(taskReach, r.o.ReachabilityInterval)))) && ctx.Err() == nil {
		r.CheckReachability(ctx)
		r.schedule(taskReach, r.o.Now().Add(r.o.ReachabilityInterval))
	}
}

// CheckReachability probes the WAN connections and records the result.
func (r *Registrar) CheckReachability(ctx context.Context) remote.Reachability {
	r.reachMu.Lock()
	defer r.reachMu.Unlock()
	cfg := r.o.Config.Read()
	uris := r.reachURIs(cfg)
	started := r.o.Now()
	res := r.o.Reach.Check(ctx, uris, cfg.Server.MachineIdentifier)
	r.mu.Lock()
	if ctx.Err() == nil {
		r.recordHealthChecks(cfg.Server.MachineIdentifier, uris, started, res.Results)
		r.st.Reachability = &res
		r.reachTargets = uris
	}
	r.mu.Unlock()
	r.notifyChange()
	return res
}

// RequestReachabilityCheck asks the loop to run the self-check now (the
// owner's "run checks again").
func (r *Registrar) RequestReachabilityCheck() {
	r.mu.Lock()
	r.next[taskReach] = time.Time{}
	if !r.st.TokenRejected {
		r.next[taskFriends] = time.Time{}
	}
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// reachURIs is what the self-check probes: the public plex.direct name and
// every outside custom route (the first direct WAN URI when neither exists).
func (r *Registrar) reachURIs(cfg config.Config) []string {
	var uris []string
	direct := cfg.Plex.EffectiveRemoteAccess()
	// PMS checks its own public plex.direct name on the mapped public port,
	// even when the local listener uses a different port.
	r.mu.Lock()
	wan := r.lastWAN
	r.mu.Unlock()
	if ip := net.ParseIP(wan); direct && ip != nil && cfg.Plex.CertHash != "" {
		hash := cfg.Plex.CertHash
		if r.o.Certs != nil {
			if ci := r.o.Certs.Info(); ci.Present && !ci.SelfSigned && ci.Hash != "" {
				hash = ci.Hash
			}
		}
		if hash != "" {
			uris = append(uris, "https://"+net.JoinHostPort(remote.PlexDirectHost(ip, hash), fmt.Sprint(r.wanPort(cfg))))
		}
	}
	for _, c := range r.connections(cfg) {
		if !c.Local && (c.Custom || (direct && len(uris) == 0)) && !slices.Contains(uris, c.URI) {
			uris = append(uris, c.URI)
		}
	}
	return uris
}

// RenewCertificate runs the certificate manager. The admin "retry now"
// action bypasses ordinary failure backoff and honors Plex rate limits.
func (r *Registrar) RenewCertificate(ctx context.Context, force bool) error {
	if r.o.Certs == nil {
		return errors.New("plextv: certificate management disabled")
	}
	cfg := r.o.Config.Read()
	if cfg.Plex.SkipPlexDirectCert() {
		// The proxy in front of the https public URL provides TLS, so
		// no plex.direct certificate is requested.
		return nil
	}
	r.mu.Lock()
	hosts := slices.Clone(r.lastLAN)
	r.mu.Unlock()
	before := r.o.Certs.Info()
	token := cfg.Plex.Token
	if !force && !plexAppsEnabled(cfg) {
		token = ""
	}
	info, err := r.o.Certs.Ensure(ctx, token, hosts, force)
	r.mu.Lock()
	r.st.CertError = ""
	if err != nil {
		r.st.CertError = err.Error()
	}
	r.mu.Unlock()
	hash := info.Hash
	if info.SelfSigned {
		hash = ""
	}
	if info.Present && (info.Fingerprint != before.Fingerprint || cfg.Plex.CertFile != info.CertFile || cfg.Plex.KeyFile != info.KeyFile || cfg.Plex.CertHash != hash) {
		uerr := r.o.Config.Update(func(c *config.Config) error {
			c.Plex.CertFile, c.Plex.KeyFile = info.CertFile, info.KeyFile
			c.Plex.CertHash = hash
			return nil
		})
		if uerr != nil {
			r.log.Warn("persist certificate paths", "err", uerr)
		}
		r.mu.Lock()
		r.requestPublishLocked()
		r.mu.Unlock()
	}
	r.refreshCertTrust(ctx)
	r.notifyChange()
	return err
}

// refreshCertTrust re-checks the installed plex.direct certificate on the
// certificate schedule, after a tick interval following a first failed
// handshake, a minute after a confirmed one, and again after a reissue.
// Status polls only read the stored result.
func (r *Registrar) refreshCertTrust(ctx context.Context) {
	if r.o.Certs == nil || ctx.Err() != nil {
		return
	}
	// On a cluster leader both the registrar loop and RunCertTrust call
	// this. Two overlapping handshakes would count one failure twice and
	// confirm a "handshake" warning early, so the second caller skips.
	if !r.trustRunMu.TryLock() {
		return
	}
	defer r.trustRunMu.Unlock()
	info := r.o.Certs.Info()
	if !info.Present || info.SelfSigned {
		return
	}
	cfg := r.o.Config.Read()
	if cfg.Plex.SkipPlexDirectCert() {
		return
	}
	identity := cfg.Plex.CertHash
	if identity == "" {
		identity = info.Hash
	}
	if r.certTrustFresh(info, identity) {
		return
	}
	addr := localPlexDirectDial(r.connections(cfg))
	host, port, _ := net.SplitHostPort(addr)
	// The listener can be checked even when no LAN HTTPS URI is advertised
	// (for example, LAN discovery failed or secure connections are disabled).
	// Use a name covered by the installed wildcard for SNI in that case.
	if host == "" && info.Hash != "" {
		host = "x." + info.Hash + ".plex.direct"
	}
	// Ether's own listener first (its bind address when it has one, else
	// loopback), then the LAN address the plex.direct name spells out, dialled
	// by IP. The name is only the TLS server name, so neither attempt needs
	// DNS: routers with rebinding protection and containers without hairpin
	// DNS cannot fail a working certificate (#251, #279). The name itself is
	// last, for setups where only it routes.
	selfHost := "127.0.0.1"
	if b := strings.TrimSpace(cfg.Server.BindAddress); b != "" {
		if ip := net.ParseIP(b); ip != nil && !ip.IsUnspecified() {
			selfHost = ip.String()
		}
	}
	dials := []string{net.JoinHostPort(selfHost, strconv.Itoa(serverPort(cfg)))}
	if ip, _, ok := remote.ParsePlexDirectHost(host); ok && ip != nil && port != "" {
		dials = append(dials, net.JoinHostPort(ip.String(), port))
	}
	dials = append(dials, addr)
	_, _ = r.o.Certs.VerifyTrust(ctx, identity, host, dials...)
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	r.trustAt = r.o.Now()
	r.trustFP = info.Fingerprint
	r.trustIdentity = identity
	r.trustGeneration = info.chainGeneration
}

func (r *Registrar) certTrustFresh(info CertInfo, identity string) bool {
	wait := r.o.CertInterval
	if wait <= 0 {
		wait = 7 * 24 * time.Hour
	}
	if r.o.Certs.trustPending(info.Fingerprint) {
		// Give the listener a full tick interval to recover before either
		// loop can count a second failure.
		wait = r.o.Tick
	} else if !info.Verified && info.VerifyReason == CertReasonHandshake {
		wait = time.Minute
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Followers can receive the new certificate and its expected identity
	// in either order, so a change to either invalidates the result.
	if info.Fingerprint == "" || info.Fingerprint != r.trustFP || info.chainGeneration != r.trustGeneration || identity != r.trustIdentity || r.trustAt.IsZero() {
		return false
	}
	return r.o.Now().Sub(r.trustAt) < wait
}

// scheduleCertCheck brings the next certificate check forward from
// CertInterval to when a failed plex.tv request may be retried, or to when
// the certificate enters its renewal window. Without it a request that
// failed once (a fresh install left on the self-signed fallback, or a
// renewal near expiry) waited a whole CertInterval instead of the
// manager's RetryAfter.
func (r *Registrar) scheduleCertCheck() {
	now := r.o.Now()
	next := now.Add(r.o.CertInterval)
	earlier := func(at time.Time) {
		if at.Before(next) {
			next = at
		}
	}
	info := r.o.Certs.Info()
	r.mu.Lock()
	certError := r.st.CertError
	r.mu.Unlock()
	if certError != "" && info.NextAttempt.IsZero() {
		earlier(now.Add(5 * time.Minute))
	}
	switch {
	case info.Custom:
	case !info.NextAttempt.IsZero():
		if info.NextAttempt.After(now) {
			earlier(info.NextAttempt)
		} else {
			earlier(now.Add(time.Minute))
		}
	case info.Present && !info.SelfSigned:
		at := info.NotAfter.Add(-r.o.Certs.renewBefore(info))
		if !at.After(now) {
			// Due but not requested by this node (e.g. a cluster
			// follower waiting for the leader): look again hourly.
			at = now.Add(time.Hour)
		}
		earlier(at)
	}
	r.schedule(taskCert, next)
}

// Claim claims the server for the account behind userToken (from PIN
// sign-in), persists the server token and owner, informs UserSync and
// triggers publishing.
func (r *Registrar) Claim(ctx context.Context, userToken string) (*ClaimResult, error) {
	r.claimMu.Lock()
	res, err := r.claim(ctx, userToken, true)
	r.claimMu.Unlock()
	if err == nil {
		r.refreshClaimFeatures(ctx, res)
	}
	return res, err
}

// ClaimWithCode exchanges a short-lived Plex claim code for the first owner.
func (r *Registrar) ClaimWithCode(ctx context.Context, code string, fromEnvironment bool) error {
	if !strings.HasPrefix(code, "claim-") || len(code) <= len("claim-") {
		return errors.New("enter a Plex claim code from plex.tv/claim")
	}
	r.claimMu.Lock()
	if !claimEligible(r.o.Config.Read().Plex) {
		r.claimMu.Unlock()
		return errors.New("a Plex owner is already configured")
	}
	res, err := r.completeClaim(ctx, true, "", fromEnvironment, func() (*ClaimResult, error) {
		token, err := r.client.ExchangeClaim(ctx, code)
		if err != nil {
			return nil, errors.New("Plex could not exchange the claim code")
		}
		owner, err := r.client.User(ctx, token)
		if err != nil || owner.ID == 0 {
			return nil, errors.New("Plex could not verify the claim owner")
		}
		return &ClaimResult{ServerToken: token, Owner: *owner}, nil
	})
	r.claimMu.Unlock()
	if err == nil {
		r.refreshClaimFeatures(ctx, res)
	}
	return err
}

func claimEligible(p config.Plex) bool {
	return !p.Claimed && p.OwnerPlexID == 0 && p.Token == ""
}

// Reserve one repair attempt, then verify the saved owner without blocking
// explicit claim or unclaim. The exchange itself changes the remote device.
func (r *Registrar) repairServerToken(ctx context.Context, cfg config.Config) bool {
	r.claimMu.Lock()
	current := r.o.Config.Read().Plex
	if current.Token != cfg.Plex.Token || !current.Claimed || current.Token == r.exchangedToken || r.o.Now().Before(r.nextTokenRepair) {
		r.claimMu.Unlock()
		return false
	}
	r.nextTokenRepair = r.o.Now().Add(rejectedRetry)
	r.claimMu.Unlock()

	acct, err := r.client.User(ctx, current.Token)
	if err == nil && acct.ID != current.OwnerPlexID {
		err = errors.New("plex.tv token does not belong to the saved server owner")
	}
	if err == nil {
		r.claimMu.Lock()
		latest := r.o.Config.Read().Plex
		if latest.Token != current.Token || latest.OwnerPlexID != current.OwnerPlexID || !latest.Claimed || latest.Token == r.exchangedToken {
			r.claimMu.Unlock()
			return false
		}
		var res *ClaimResult
		res, err = r.claim(ctx, current.Token, false)
		r.nextTokenRepair = r.o.Now().Add(rejectedRetry)
		r.claimMu.Unlock()
		if err == nil {
			r.refreshClaimFeatures(ctx, res)
		}
	}
	if err != nil {
		r.log.Warn("server token repair failed", "err", err)
	}
	return err == nil
}

// claim requires claimMu.
func (r *Registrar) claim(ctx context.Context, userToken string, explicit bool) (*ClaimResult, error) {
	return r.completeClaim(ctx, explicit, userToken, false, func() (*ClaimResult, error) {
		return r.client.Claim(ctx, userToken)
	})
}

func (r *Registrar) completeClaim(ctx context.Context, explicit bool, userToken string, fromEnvironment bool, exchange func() (*ClaimResult, error)) (*ClaimResult, error) {
	// Persist before the remote operation so a crash after claim cannot lose
	// the need to bind a managed certificate to the new device record.
	if r.o.Certs != nil {
		if err := r.o.Certs.RequireReissue(ctx); err != nil {
			return nil, fmt.Errorf("plextv: prepare certificate for claim: %w", err)
		}
	}
	res, err := exchange()
	if err != nil {
		return nil, err
	}
	if err := r.o.Config.Update(func(c *config.Config) error {
		if userToken == "" && !claimEligible(c.Plex) {
			return errors.New("a Plex owner is already configured")
		}
		c.Plex.Token = res.ServerToken
		c.Plex.OwnerPlexID = res.Owner.ID
		c.Plex.OwnerUsername = res.Owner.Username
		c.Plex.Claimed = true
		if explicit {
			c.Plex.ClaimedFromEnvironment = fromEnvironment
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("plextv: persist claim: %w", err)
	}
	r.exchangedToken = res.ServerToken
	if r.o.Users != nil {
		if err := r.o.Users.SetOwner(ctx, res.Owner, res.ServerToken); err != nil {
			r.log.Warn("Plex claim saved, owner attachment will retry", "err", err)
		}
	}
	r.mu.Lock()
	r.claimedToken = res.ServerToken
	r.diagnosticOwnerToken = ""
	if explicit && userToken != "" && userToken != res.ServerToken {
		r.diagnosticOwnerToken = userToken
		r.diagnosticOwnerUntil = r.o.Now().Add(time.Minute)
	}
	r.st.ServerTokenRequired = false
	r.publishTokenRejected, r.friendTokenRejected = false, false
	r.st.TokenRejected = false
	r.st.PlexPass = res.Owner.Subscription.Active
	r.st.OwnerFeatures = ownerFeatures(nil, res.Owner.Subscription.Features)
	r.next[taskFriends] = time.Time{}
	r.next[taskCert] = time.Time{}
	// The claim reads the account's subscription flag; the owner refresh
	// also consults the subscriptions list (lifetime passes), so run it on
	// the next tick.
	r.next[taskOwner] = time.Time{}
	r.mu.Unlock()
	r.refreshConfigStatus(r.o.Config.Read())
	r.log.Info("server claimed", "owner", res.Owner.Username, "automaticRepair", !explicit,
		"exchangeReturnedInputCredential", res.ServerToken == userToken)
	r.Trigger()
	r.notifyChange()
	return res, nil
}

// Owner feature discovery is read-only and can run alongside claim or release.
func (r *Registrar) refreshClaimFeatures(ctx context.Context, res *ClaimResult) {
	featureCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	features, featureErr := r.client.Features(featureCtx, res.ServerToken)
	cancel()
	if featureErr != nil {
		// Claim succeeded. Keep the legacy names and let the immediate owner
		// refresh retry this auxiliary request instead of undoing the claim.
		r.log.Warn("plex.tv owner features unavailable after claim", "err", featureErr)
	} else {
		r.mu.Lock()
		// The owner may have unclaimed or switched accounts during the fetch.
		if r.claimedToken == res.ServerToken {
			r.st.OwnerFeatures = ownerFeatures(features, res.Owner.Subscription.Features)
		}
		r.mu.Unlock()
	}
	r.notifyChange()
}

// Unclaim signs the server out of plex.tv: its device record is removed
// from the owner's account (best effort), so another account can claim it,
// and the server token is forgotten.
func (r *Registrar) Unclaim(ctx context.Context) error {
	r.claimMu.Lock()
	defer r.claimMu.Unlock()
	if r.o.Certs != nil {
		if err := r.o.Certs.RequireReissue(ctx); err != nil {
			return fmt.Errorf("plextv: prepare certificate for unclaim: %w", err)
		}
	}
	token := r.o.Config.Read().Plex.Token
	r.mu.Lock()
	r.claimedToken = "" // released here, not again by onConfig
	r.mu.Unlock()
	if err := r.o.Config.Update(func(c *config.Config) error {
		c.Plex.Claimed = false
		c.Plex.ClaimedFromEnvironment = false
		return nil
	}); err != nil {
		return err
	}
	r.releaseClaim(ctx, token)
	return nil
}

// onConfig notices the owner switching Claimed off (Settings) and releases
// the claim. Without the release the old account keeps the device record
// and a later claim by another account is refused by plex.tv with 401s.
func (r *Registrar) onConfig(c config.Config) {
	enabled := plexAppsEnabled(c)
	r.publicationMu.Lock()
	changed := r.publicationEnabled != enabled
	r.publicationEnabled = enabled
	if !enabled && r.publicationCancel != nil {
		r.publicationCancel()
	}
	r.publicationMu.Unlock()
	if changed {
		select {
		case r.presenceWake <- struct{}{}:
		default:
		}
		if enabled {
			r.mu.Lock()
			r.next[taskCert] = time.Time{}
			r.next[taskFriends] = time.Time{}
			r.next[taskOwner] = time.Time{}
			r.mu.Unlock()
		}
		r.Trigger()
	}
	r.mu.Lock()
	prev := r.claimedToken
	if c.Plex.Claimed {
		r.claimedToken = c.Plex.Token
		r.mu.Unlock()
		return
	}
	r.claimedToken = ""
	r.mu.Unlock()
	if prev != "" {
		go func() {
			r.claimMu.Lock()
			defer r.claimMu.Unlock()
			// A newer claim supersedes this queued release.
			if r.o.Config.Read().Plex.Claimed {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if r.o.Certs != nil {
				if err := r.o.Certs.RequireReissue(ctx); err != nil {
					r.log.Warn("prepare certificate for unclaim", "err", err)
					return
				}
			}
			r.releaseClaim(ctx, prev)
		}()
	}
}

// releaseClaim removes this server's device record from the account behind
// token, then forgets token if it is still the stored one (a sign-in that
// happened meanwhile keeps its new token) and clears the plex.tv status.
func (r *Registrar) releaseClaim(ctx context.Context, token string) {
	r.mu.Lock()
	r.claimedToken = ""
	r.mu.Unlock()
	if token != "" {
		switch removed, err := r.client.RemoveDevice(ctx, token); {
		case err != nil:
			r.log.Warn("could not remove this server from the previous Plex account; remove it under Authorized Devices on plex.tv before claiming with another account", "err", err)
		case removed:
			r.log.Info("server removed from the previous Plex account")
		}
	}
	if err := r.o.Config.Update(func(c *config.Config) error {
		if !c.Plex.Claimed && c.Plex.Token == token {
			c.Plex.Token = ""
		}
		return nil
	}); err != nil {
		r.log.Warn("forget server token", "err", err)
	}
	r.mu.Lock()
	r.st.Listed = false
	r.st.PlexPass = false
	r.st.OwnerFeatures = nil
	r.st.PublishedURIs = nil
	r.st.ResourceConnections = nil
	r.friendFail = 0
	r.friendContention = 0
	r.st.LastPublishError = ""
	r.st.FriendSyncError = ""
	r.st.ServerTokenRequired = false
	r.diagnosticOwnerToken = ""
	r.publishTokenRejected, r.friendTokenRejected = false, false
	r.st.TokenRejected = false
	r.mu.Unlock()
	r.refreshConfigStatus(r.o.Config.Read())
	r.notifyChange()
}

// RefreshOwner re-reads the owner's account (Plex Pass state) and passes it
// to UserSync; call at startup.
func (r *Registrar) RefreshOwner(ctx context.Context) error {
	cfg := r.o.Config.Read()
	if cfg.Plex.Token == "" {
		return errors.New("plextv: not claimed")
	}
	acct, err := r.client.User(ctx, cfg.Plex.Token)
	if err != nil {
		return err
	}
	if r.o.Users != nil {
		if r.o.Config.Read().Plex.Token != cfg.Plex.Token {
			return errors.New("plextv: owner changed during refresh")
		}
		if err := r.o.Users.SetOwner(ctx, *acct, cfg.Plex.Token); err != nil {
			return err
		}
	}
	features, err := r.client.Features(ctx, cfg.Plex.Token)
	if err != nil {
		// An incomplete refresh must not erase a previously verified UUID
		// snapshot. runDue retries in ten minutes instead of six hours.
		return err
	}
	pass := acct.Subscription.Active
	if subs, serr := r.client.UserSubscriptions(ctx, cfg.Plex.Token); serr == nil {
		for _, s := range subs {
			if s.PlexID == acct.ID {
				if s.PlexPassKnown {
					pass = s.PlexPass
				}
				break
			}
		}
	}
	r.mu.Lock()
	if r.claimedToken != cfg.Plex.Token {
		r.mu.Unlock()
		return errors.New("plextv: owner changed during refresh")
	}
	r.st.PlexPass = pass
	r.st.OwnerFeatures = ownerFeatures(features, acct.Subscription.Features)
	r.next[taskOwner] = r.o.Now().Add(r.o.OwnerInterval)
	saved := slices.Clone(r.st.OwnerFeatures)
	r.mu.Unlock()
	r.saveOwner(cfg.Plex.Token, pass, saved)
	r.notifyChange()
	return nil
}

// onPubsub handles events pushed over the presence stream.
func (r *Registrar) onPubsub(m PubsubMessage) {
	switch m.Command {
	case "notifyConnectivity":
		r.mu.Lock()
		// Like PMS, only trust the answer to our outstanding request.
		if r.asyncID == "" || m.AsyncIdentifier != r.asyncID {
			r.mu.Unlock()
			return
		}
		ok := m.Reachable()
		r.st.PlexReachable = &ok
		r.st.PlexReachableCheckedAt = r.o.Now()
		r.plexCheckedTarget = r.asyncTarget
		r.asyncID = ""
		if r.connectivityDone != nil {
			close(r.connectivityDone)
			r.connectivityDone = nil
		}
		r.mu.Unlock()
		r.notifyChange()
		attrs := []any{"reachable", ok, "direction", "inbound"}
		if m.Address != "" {
			attrs = append(attrs, "address", m.Address)
		}
		if m.Port != "" {
			attrs = append(attrs, "port", m.Port)
		}
		r.log.Info("plex.tv connectivity check", attrs...)
	case "refreshCertificate":
		r.schedule(taskCert, time.Time{})
		r.Trigger()
	case "notifyResetToken", "notifyAccountChange", "notifySharingChange", "notifyHomeChange":
		r.schedule(taskFriends, time.Time{})
		r.Trigger()
	default:
		r.log.Debug("pubsub event", "command", m.Command)
	}
}
