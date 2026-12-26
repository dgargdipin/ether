package cluster

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/faillog"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/jackc/pgx/v5"
)

// DefaultLockKey is the first half of the leader advisory lock
// ("EthC"); the second half is hashtext(current_schema()), so nodes sharing
// a schema contend for one lock while unrelated schemas (test runs) never
// collide.
const DefaultLockKey int32 = 0x45746843

// DefaultChannel is the LISTEN/NOTIFY channel for the public schema; other
// schemas get a channel derived from their name (NOTIFY is database-wide).
const DefaultChannel = "ether_cluster"

// Options configure the PostgreSQL runtime. Zero durations take the
// defaults in parentheses.
type Options struct {
	// DB is the node's pool on the shared database (store "ether-pgx").
	DB    *sql.DB
	Local Local
	// ConnConfig is used for the dedicated leader-lock and LISTEN
	// connections; nil copies the configuration of a pool connection, so
	// they reach the same server, database and search_path.
	ConnConfig      *pgx.ConnConfig
	Logger          *slog.Logger
	Now             func() time.Time
	ClockSample     func() (wall, mono time.Time) // one paired observation; defaults to a single time.Now
	ClockBoundKnown bool
	ClockSkew       time.Duration // configured pairwise bound; unknown refuses authority

	HeartbeatInterval time.Duration // heartbeat upsert (5s)
	LiveAfter         time.Duration // a node is live if seen within this (20s)
	PruneAfter        time.Duration // rows dead this long are deleted (24h)
	ElectionInterval  time.Duration // lock attempt / leader probe (2s)
	ProbeTimeout      time.Duration // bound on each probe query (3s)
	// StepDownHold keeps a node that just lost leadership out of the
	// election for a while so a healthy node takes over (5s).
	StepDownHold time.Duration
	// StepDownGrace bounds how long stepDown waits for active RunAsLeader
	// callbacks to finish after revoking local leadership, before clearing
	// cluster_leader and releasing the PostgreSQL advisory lock (5s).
	StepDownGrace time.Duration
	// IdleSessionTimeout is set as idle_session_timeout on the lock
	// connection: if this node freezes or is partitioned from the database,
	// the server ends the session and releases the lock after this long
	// rather than waiting for TCP keepalives (15s; must exceed
	// ElectionInterval).
	IdleSessionTimeout time.Duration
	ListenPing         time.Duration // ping an idle LISTEN connection (15s)
	MinBackoff         time.Duration // bus reconnect backoff (500ms)
	MaxBackoff         time.Duration // (30s)
	AddrTimeout        time.Duration // bound on Local.Addrs (30s)
	// IdentityPath names this node's node.json in duplicate-node errors.
	IdentityPath string

	LockKey int32  // DefaultLockKey
	Channel string // derived from the schema when empty

	// Availability, when set, receives every heartbeat's outcome: the
	// node's shared view of database reachability, which lets deferrable
	// writes queue at once during an outage and replay as soon as a
	// heartbeat succeeds again.
	Availability *store.Availability

	// OnFatal is called once, from a runtime goroutine, when this node
	// must stop serving as a cluster member: another live process
	// heartbeats under the same node ID (a cloned machine or copied data
	// directory). The runtime has already stopped heartbeating, released
	// leadership and left the bus when it is called. The error wraps
	// ErrDuplicateNode.
	OnFatal func(error)
}

// ErrDuplicateNode means another running process uses this node's ID: its
// node.json was copied from another node.
var ErrDuplicateNode = errors.New("cluster: another running node uses this node's identity")

// ErrNodeNotFound means no cluster_nodes row matched the requested node ID.
// ErrNodeStillLive means the target node is still online (or is this node)
// and cannot be removed as an offline member.
var (
	ErrNodeNotFound  = errors.New("cluster: node not found")
	ErrNodeStillLive = errors.New("cluster: node is still online")
)

// duplicateNodeError is the owner-facing explanation; path is this node's
// node.json.
func duplicateNodeError(nodeID, path string) error {
	return fmt.Errorf("%w (node ID %s). This happens when a machine is cloned or a data directory is copied: "+
		"stop this server, delete %s on the copy and start it again so it joins as a new node", ErrDuplicateNode, shortID(nodeID), path)
}

// Postgres is the clustered runtime.
//
// Heartbeats use the database clock for both last_seen writes and age reads.
// Process wall-clock corrections cannot change membership freshness. Local
// readiness uses a monotonic write receipt; independent clock-skew checks still
// fence new authority when the process clock is outside its configured bound.
//
// Leadership: a dedicated connection holds pg_try_advisory_lock; the holder
// probes it with SELECT 1 every ElectionInterval and steps down the moment
// a probe fails (subscribers and RunAsLeader contexts are cancelled
// immediately). Each acquisition increments cluster_leader.epoch: a leader
// that was frozen past IdleSessionTimeout may believe it leads for up to
// one ElectionInterval after waking, so singleton writes that must never
// overlap should be fenced on Epoch.
//
// Bus: a dedicated connection LISTENs on one channel; Publish delivers to
// local subscribers immediately and sends pg_notify through the pool. The
// sender's own echo is ignored. After the LISTEN connection is
// re-established TopicResync is delivered locally, because notifications
// sent while it was down are lost; it is also delivered after the first
// LISTEN, covering events sent before this node joined the bus.
type Postgres struct {
	busSchema string // selected before the listener starts

	o     Options
	db    *sql.DB
	local Local
	log   *slog.Logger
	inc   string // incarnation: distinguishes this process's own echoes
	bus   *localBus
	lead  *leadership
	// beatFail and busFail rate-limit outage warnings from the heartbeat
	// and LISTEN loops (first failure, a summary a minute, the recovery).
	beatFail *faillog.Tracker
	busFail  *faillog.Tracker

	runMu        sync.Mutex
	started      bool
	closed       bool
	cancel       context.CancelFunc
	beatLoopDone chan struct{}
	electionDone chan struct{}
	wg           sync.WaitGroup
	connCfg      *pgx.ConnConfig
	channel      atomic.Pointer[string]

	beatWake chan struct{}
	beatSync chan chan error // BeatSync: serialize immediate heartbeat writes through heartbeatLoop
	stepWake chan struct{}   // StepDown: run an election step now
	stepSync chan chan struct{}
	busReady chan struct{}
	busOnce  sync.Once

	workerMu      sync.Mutex
	activeWorkers int
	workersIdle   chan struct{} // closed (and cleared) when activeWorkers drops to 0

	mu              sync.Mutex
	self            Node
	addrs           []string
	beatAddrs       []string // addrs in the last successful heartbeat
	beatDraining    bool     // draining flag in the last successful heartbeat
	beatName        string   // name in the last successful heartbeat
	beatProtocol    uint32   // protocol in the last successful owned heartbeat
	resigned        bool     // StepDown: never lead again in this process
	joined          bool
	clampLogged     time.Time
	clampSuppressed uint64
	lastPrune       time.Time
	holdUntil       time.Time
	busUp           atomic.Bool
	clock           clockGuard
	lastBeatOK      time.Time
	beatReceipt     time.Time // process-local monotonic time of the last successful write
	fatal           error
}

var _ Cluster = (*Postgres)(nil)

// NewPostgres validates options; call Start to join the cluster.
func NewPostgres(o Options) (*Postgres, error) {
	if o.DB == nil {
		return nil, errors.New("cluster: postgres runtime needs DB")
	}
	if o.Local.Identity.NodeID == "" {
		return nil, errors.New("cluster: postgres runtime needs a node ID")
	}
	if err := o.Local.Roles.Validate(); err != nil {
		return nil, err
	}
	if err := config.ValidateInternalAddress(o.Local.InternalAddress); err != nil {
		return nil, err
	}
	o.Local.Roles = slices.Clone(o.Local.Roles)
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.ClockSample == nil {
		o.ClockSample = func() (time.Time, time.Time) {
			t := time.Now()
			return t.Round(0), t
		}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&o.HeartbeatInterval, 5*time.Second)
	def(&o.LiveAfter, 20*time.Second)
	def(&o.PruneAfter, 24*time.Hour)
	def(&o.ElectionInterval, 2*time.Second)
	def(&o.ProbeTimeout, 3*time.Second)
	def(&o.StepDownHold, 5*time.Second)
	def(&o.StepDownGrace, 5*time.Second)
	def(&o.IdleSessionTimeout, 15*time.Second)
	def(&o.ListenPing, 15*time.Second)
	def(&o.MinBackoff, 500*time.Millisecond)
	def(&o.MaxBackoff, 30*time.Second)
	def(&o.AddrTimeout, 30*time.Second)
	if o.IdleSessionTimeout <= o.ElectionInterval {
		o.IdleSessionTimeout = 3 * o.ElectionInterval
	}
	if o.LockKey == 0 {
		o.LockKey = DefaultLockKey
	}
	if o.IdentityPath == "" {
		o.IdentityPath = NodeFile
	}
	log := o.Logger.With("component", "cluster", "node", shortID(o.Local.Identity.NodeID))
	p := &Postgres{
		o: o, db: o.DB, local: o.Local, log: log, inc: newID(),
		bus: newLocalBus(log), lead: newLeadership(),
		beatWake: make(chan struct{}, 1), beatSync: make(chan chan error),
		stepWake: make(chan struct{}, 1), stepSync: make(chan chan struct{}),
		busReady: make(chan struct{}),
		beatFail: faillog.New(log, "cluster: heartbeat"),
		busFail:  faillog.New(log, "cluster: event bus connection"),
	}
	p.self = Node{
		ID: o.Local.Identity.NodeID, Name: o.Local.Identity.Name, Version: o.Local.Version,
		StartedAt: o.Now(), Live: true,
		Caps: p.local.caps(), InternalAddress: p.local.internalAddress(),
		ProtocolVersion: p.local.protocol(), Incarnation: p.inc,
	}
	p.clock.known = o.ClockBoundKnown
	p.clock.status.Bound = o.ClockSkew
	p.clock.maxAge = 3 * o.HeartbeatInterval
	return p, nil
}

func (p *Postgres) Mode() string { return ModePostgres }

// Self is this node as of its last heartbeat.
func (p *Postgres) Self() Node {
	p.mu.Lock()
	n := p.self
	n.Addrs = slices.Clone(n.Addrs)
	n.Caps.Roles = slices.Clone(n.Caps.Roles)
	p.mu.Unlock()
	n.InternalAddress = p.local.internalAddress()
	n.ProtocolVersion = p.local.protocol()
	n.Leader = p.IsLeader()
	return n
}

// SetName updates this node's display name and triggers an immediate heartbeat
// so other cluster members observe the rename promptly.
func (p *Postgres) SetName(name string) {
	p.mu.Lock()
	p.self.Name = name
	p.mu.Unlock()
	p.Beat()
}

func (p *Postgres) IsLeader() bool { return p.lead.isLeader() }
func (p *Postgres) Epoch() int64   { return p.lead.currentEpoch() }

func (p *Postgres) OnLeaderChange(fn func(bool)) func() { return p.lead.subscribe(fn) }

func (p *Postgres) RunAsLeader(ctx context.Context, name string, fn func(context.Context)) {
	runAsLeader(ctx, p.log, name, p.lead, func(jctx context.Context) {
		p.workerMu.Lock()
		if jctx.Err() != nil {
			p.workerMu.Unlock()
			return
		}
		p.activeWorkers++
		if p.workersIdle == nil {
			p.workersIdle = make(chan struct{})
		}
		p.workerMu.Unlock()
		defer p.workerDone()
		fn(jctx)
	})
}

func (p *Postgres) workerDone() {
	p.workerMu.Lock()
	p.activeWorkers--
	if p.activeWorkers == 0 && p.workersIdle != nil {
		close(p.workersIdle)
		p.workersIdle = nil
	}
	p.workerMu.Unlock()
}

func (p *Postgres) waitLeaderWorkers(ctx context.Context, grace time.Duration) {
	p.workerMu.Lock()
	if p.activeWorkers == 0 {
		p.workerMu.Unlock()
		return
	}
	idle := p.workersIdle
	p.workerMu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-idle:
	case <-timer.C:
		p.workerMu.Lock()
		remaining := p.activeWorkers
		p.workerMu.Unlock()
		if remaining > 0 {
			p.log.Warn("cluster: step-down grace elapsed with leader workers still running", "remaining", remaining, "grace", grace)
		}
	case <-ctx.Done():
		p.workerMu.Lock()
		remaining := p.activeWorkers
		p.workerMu.Unlock()
		if remaining > 0 {
			p.log.Warn("cluster: step-down interrupted with leader workers still running", "remaining", remaining, "err", ctx.Err())
		}
	}
}

func (p *Postgres) Subscribe(topic string, fn func([]byte)) func() { return p.bus.subscribe(topic, fn) }

// Channel is the NOTIFY channel (empty before Start).
func (p *Postgres) Channel() string {
	if c := p.channel.Load(); c != nil {
		return *c
	}
	return ""
}

// BusConnected reports whether the LISTEN connection is up.
func (p *Postgres) BusConnected() bool {
	return p.busUp.Load()
}

// Health is the runtime's own state for diagnostics.
type Health struct {
	Channel       string    `json:"channel"`
	BusConnected  bool      `json:"busConnected"`
	LastHeartbeat time.Time `json:"lastHeartbeat,omitempty"`
	// ClockSkew is this node's clock minus the database server's, measured
	// on every heartbeat.
	ClockSkew time.Duration `json:"clockSkewNs"`
	Clock     ClockStatus   `json:"clock"`
}

// Health reports bus, heartbeat and clock state.
func (p *Postgres) Health() Health {
	clock := p.ClockStatus()
	p.mu.Lock()
	defer p.mu.Unlock()
	return Health{Channel: p.Channel(), BusConnected: p.BusConnected(), LastHeartbeat: p.lastBeatOK, ClockSkew: clock.ClockSkew, Clock: clock}
}

// HeartbeatAge observes this process's successful heartbeat writes without a
// database round trip or a persisted wall clock. It is a readiness observation,
// never membership authority: consumers must still validate peers and fences.
func (p *Postgres) HeartbeatAge() (time.Duration, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.joined || p.fatal != nil || p.beatReceipt.IsZero() {
		return 0, false
	}
	return time.Since(p.beatReceipt), true
}

// PublishedProtocol reports a successful write for this exact incarnation, not
// the local desired capability. It gates endpoint startup, never peer authority.
func (p *Postgres) PublishedProtocol(version uint32) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.joined && p.fatal == nil && !p.beatReceipt.IsZero() && p.beatProtocol == version
}

// Publish delivers to local subscribers, then notifies the other nodes.
// Before Start the event is only delivered locally.
func (p *Postgres) Publish(ctx context.Context, topic string, payload []byte) error {
	msg, err := encodeEnvelope(topic, p.local.Identity.NodeID, p.inc, payload)
	if err != nil {
		return err
	}
	p.bus.deliver(topic, payload)
	ch := p.Channel()
	if ch == "" {
		return nil
	}
	if _, err := p.db.ExecContext(ctx, `SELECT pg_notify(?, ?)`, ch, msg); err != nil {
		return fmt.Errorf("cluster: publish %s: %w", topic, err)
	}
	return nil
}

// PublishTx queues an event for the other nodes on tx, which must be a
// transaction on this cluster's database: PostgreSQL sends it at commit.
// Before Start it does nothing.
func (p *Postgres) PublishTx(ctx context.Context, tx *sql.Tx, topic string, payload []byte) error {
	msg, err := encodeEnvelope(topic, p.local.Identity.NodeID, p.inc, payload)
	if err != nil {
		return err
	}
	ch := p.Channel()
	if ch == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_notify(?, ?)`, ch, msg); err != nil {
		return fmt.Errorf("cluster: publish %s: %w", topic, err)
	}
	return nil
}

// Start joins the cluster: first heartbeat, then the heartbeat, address,
// election and bus goroutines. It waits briefly for the bus to listen so
// events published right after Start are received.
func (p *Postgres) Start(ctx context.Context) error {
	p.runMu.Lock()
	defer p.runMu.Unlock()
	if p.started {
		return errors.New("cluster: already started")
	}
	if p.closed {
		return errors.New("cluster: closed")
	}
	// Bound the complete join, including connection/configuration and clock
	// checks, not just the final heartbeat write.
	joinCtx, stopJoin := context.WithTimeout(ctx, max(5*time.Second, 3*p.o.ProbeTimeout+3*p.o.HeartbeatInterval))
	defer stopJoin()
	cfg := p.o.ConnConfig
	if cfg == nil {
		var err error
		if cfg, err = connConfigOf(joinCtx, p.db); err != nil {
			return err
		}
	}
	p.connCfg = cfg
	if err := p.db.QueryRowContext(joinCtx, `SELECT current_schema()`).Scan(&p.busSchema); err != nil {
		return fmt.Errorf("cluster: read schema: %w", err)
	}
	ch := p.o.Channel
	if ch == "" {
		ch = channelFor(p.busSchema)
	}
	p.channel.Store(&ch)
	// Do not start listeners or background work until this incarnation owns
	// a durable, versioned heartbeat. Every retry rechecks duplicate ownership.
	backoff := p.o.MinBackoff
	for {
		claim, err := p.checkDuplicate(joinCtx)
		if err == nil {
			err = p.beatClaim(joinCtx, &claim)
		}
		if err == nil {
			if err = joinCtx.Err(); err == nil {
				break
			}
		}
		if errors.Is(err, ErrDuplicateNode) {
			return err
		}
		p.log.Warn("cluster: first heartbeat failed; retrying", "err", err)
		timer := time.NewTimer(backoff)
		select {
		case <-joinCtx.Done():
			timer.Stop()
			p.abandonStart()
			return fmt.Errorf("cluster: initial heartbeat unavailable: %w", joinCtx.Err())
		case <-timer.C:
		}
		backoff = min(backoff*2, p.o.MaxBackoff)
	}
	if err := ctx.Err(); err != nil {
		p.abandonStart()
		return err
	}
	rctx, cancel := context.WithCancel(context.Background())
	beatLoopDone := make(chan struct{})
	electionDone := make(chan struct{})
	p.cancel = cancel
	p.beatLoopDone = beatLoopDone
	p.electionDone = electionDone
	p.started = true
	p.wg.Add(4)
	go p.addrLoop(rctx)
	go p.heartbeatLoop(rctx, beatLoopDone)
	go p.electionLoop(rctx, electionDone)
	go p.listenLoop(rctx)
	select {
	case <-p.busReady:
	case <-time.After(5 * time.Second):
		p.log.Warn("cluster: event bus not listening yet; continuing")
	case <-ctx.Done():
	}
	// busReady and cancellation may become ready together; always honor
	// cancellation rather than leaving a started runtime behind.
	if err := ctx.Err(); err != nil {
		p.halt()
		p.abandonStart()
		p.started = false
		p.cancel = nil
		p.beatLoopDone = nil
		p.electionDone = nil
		p.busReady = make(chan struct{})
		p.busOnce = sync.Once{}
		return err
	}
	p.mu.Lock()
	name := p.self.Name
	p.mu.Unlock()
	p.log.Info("cluster: joined", "name", name, "channel", ch)
	return nil
}

// abandonStart relinquishes only this incarnation. A failed delete remains
// safely owned and may be retried by the same instance on a later Start.
func (p *Postgres) abandonStart() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = p.leave(ctx)
}

// leave retires local readiness even if the delete fails. A later Start
// can reclaim a row left by this same incarnation.
func (p *Postgres) leave(ctx context.Context) error {
	p.mu.Lock()
	p.joined = false
	p.beatReceipt = time.Time{}
	p.beatProtocol = 0
	p.self.Live = false
	p.mu.Unlock()
	_, err := p.db.ExecContext(ctx, `DELETE FROM cluster_nodes WHERE id=? AND incarnation=?`, p.local.Identity.NodeID, p.inc)
	return err
}

// Close leaves the cluster.
func (p *Postgres) Close() error {
	p.runMu.Lock()
	if p.closed {
		p.runMu.Unlock()
		return nil
	}
	p.closed = true
	started := p.started
	p.runMu.Unlock()
	if !started {
		return nil
	}
	p.halt()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := p.leave(ctx)
	if err == nil {
		_ = p.Publish(ctx, TopicMembers, []byte(p.local.Identity.NodeID))
	}
	p.log.Info("cluster: left")
	return err
}

// halt stops every goroutine (releasing leadership) without removing the
// heartbeat row — a crash, as far as other nodes can tell.
func (p *Postgres) halt() {
	if p.cancel != nil {
		p.cancel()
	}
	p.wg.Wait()
	p.lead.set(false, 0)
}

// ---- membership --------------------------------------------------------------

// Beat heartbeats now instead of at the next interval (after this node's
// draining state changed, so the leader republishes promptly).
func (p *Postgres) Beat() { p.wakeBeat() }

// BeatSync triggers an immediate heartbeat write through the heartbeat loop
// and waits until that heartbeat write completes, ctx expires, or the runtime
// stops. All heartbeat writes remain serialized through heartbeatLoop.
func (p *Postgres) BeatSync(ctx context.Context) error {
	p.runMu.Lock()
	started := p.started
	closed := p.closed
	loopDone := p.beatLoopDone
	p.runMu.Unlock()
	if closed {
		return errors.New("cluster: closed")
	}
	if !started || loopDone == nil {
		return errors.New("cluster: not started")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	reply := make(chan error, 1)
	select {
	case p.beatSync <- reply:
	case <-loopDone:
		return p.beatStoppedErr()
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-reply:
		return err
	case <-loopDone:
		select {
		case err := <-reply:
			return err
		default:
		}
		return p.beatStoppedErr()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Postgres) beatStoppedErr() error {
	if err := p.Err(); err != nil {
		return err
	}
	p.runMu.Lock()
	closed := p.closed
	p.runMu.Unlock()
	if closed {
		return errors.New("cluster: closed")
	}
	return context.Canceled
}

func (p *Postgres) wakeBeat() {
	select {
	case p.beatWake <- struct{}{}:
	default:
	}
}

func (p *Postgres) addrLoop(ctx context.Context) {
	defer p.wg.Done()
	if p.local.Addrs == nil || !p.local.serverEligible() {
		return
	}
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		actx, cancel := context.WithTimeout(ctx, p.o.AddrTimeout)
		addrs := p.local.Addrs(actx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		p.mu.Lock()
		changed := !slices.Equal(addrs, p.addrs)
		p.addrs = slices.Clone(addrs)
		p.mu.Unlock()
		if changed {
			p.wakeBeat()
		}
		t.Reset(p.o.HeartbeatInterval)
	}
}

func (p *Postgres) heartbeatLoop(ctx context.Context, done chan struct{}) {
	defer p.wg.Done()
	defer close(done)
	t := time.NewTicker(p.o.HeartbeatInterval)
	defer t.Stop()
	for {
		var waiters []chan error
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-p.beatWake:
		case ch := <-p.beatSync:
			waiters = append(waiters, ch)
		}
		for draining := true; draining; {
			select {
			case ch := <-p.beatSync:
				waiters = append(waiters, ch)
			default:
				draining = false
			}
		}
		if err := ctx.Err(); err != nil {
			for _, ch := range waiters {
				ch <- err
			}
			return
		}
		bctx, cancel := context.WithTimeout(ctx, p.o.HeartbeatInterval)
		err := p.beat(bctx)
		cancel()
		for _, ch := range waiters {
			ch <- err
		}
		switch {
		case ctx.Err() != nil:
		case err != nil:
			p.beatFail.Fail(err)
			p.o.Availability.Report(err)
		default:
			p.beatFail.OK()
			p.o.Availability.OK()
		}
	}
}

// beat upserts this node's row, announces membership changes and prunes
// long-dead rows.
func (p *Postgres) beat(ctx context.Context) error { return p.beatClaim(ctx, nil) }

func (p *Postgres) beatClaim(ctx context.Context, claim *nodeClaim) error {
	p.checkClock(ctx)
	now := p.o.Now()
	p.mu.Lock()
	addrs := slices.Clone(p.addrs)
	started := p.self.StartedAt
	name := p.self.Name
	p.mu.Unlock()
	if addrs == nil || !p.local.serverEligible() {
		addrs = []string{}
	}
	internalAddr := p.local.internalAddress()
	protocol := p.local.protocol()
	caps, load, draining := p.local.caps(), p.local.load(), p.local.draining()
	addrsJSON, _ := json.Marshal(addrs)
	capsJSON, _ := json.Marshal(caps)
	migJSON := ""
	if p.local.Migrations != nil {
		b, _ := json.Marshal(p.local.Migrations)
		migJSON = string(b)
	}
	drainFlag := 0
	if draining {
		drainFlag = 1
	}
	id := p.local.Identity.NodeID
	p.mu.Lock()
	joined, fatal := p.joined, p.fatal
	p.mu.Unlock()
	if fatal != nil {
		return fatal
	}
	var seenMS int64
	clockSQL := store.ClockMillisSQL(store.DialectOf(p.db))
	if joined {
		// Once joined, only this process may write the row: an update that
		// finds another incarnation's row means a second live process
		// shares our node ID.
		err := p.db.QueryRowContext(ctx, `UPDATE cluster_nodes SET name=?, version=?, addrs=?, caps=?, active_sessions=?, started_at=?, last_seen=`+clockSQL+`,
draining=?, migrations=?, internal_address=?, protocol_version=?
WHERE id=? AND incarnation=? RETURNING last_seen`,
			name, p.local.Version, string(addrsJSON), string(capsJSON), load,
			started.UnixMilli(), drainFlag, migJSON, internalAddr, protocol, id, p.inc).Scan(&seenMS)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if errors.Is(err, sql.ErrNoRows) {
			var other string
			err := p.db.QueryRowContext(ctx, `SELECT incarnation FROM cluster_nodes WHERE id=?`, id).Scan(&other)
			switch {
			case err == nil && other != p.inc:
				p.fail(duplicateNodeError(id, p.o.IdentityPath))
				return ErrDuplicateNode
			case err != nil && !errors.Is(err, sql.ErrNoRows):
				return err
			}
			// The row is gone (pruned while this node was stalled): re-insert
			// it below.
			joined = false
		}
	}
	if !joined {
		query := `INSERT INTO cluster_nodes(id,name,version,addrs,caps,active_sessions,started_at,last_seen,incarnation,draining,migrations,internal_address,protocol_version)
VALUES(?,?,?,?,?,?,?,` + clockSQL + `,?,?,?,?,?)
ON CONFLICT(id) DO NOTHING`
		args := []any{id, name, p.local.Version, string(addrsJSON), string(capsJSON), load, started.UnixMilli(), p.inc, drainFlag, migJSON, internalAddr, protocol}
		if claim != nil && claim.exists {
			query = `INSERT INTO cluster_nodes(id,name,version,addrs,caps,active_sessions,started_at,last_seen,incarnation,draining,migrations,internal_address,protocol_version)
VALUES(?,?,?,?,?,?,?,` + clockSQL + `,?,?,?,?,?)
ON CONFLICT(id) DO UPDATE SET name=excluded.name, version=excluded.version, addrs=excluded.addrs, caps=excluded.caps,
active_sessions=excluded.active_sessions, started_at=excluded.started_at, last_seen=excluded.last_seen, incarnation=excluded.incarnation,
draining=excluded.draining, migrations=excluded.migrations, internal_address=excluded.internal_address, protocol_version=excluded.protocol_version
WHERE cluster_nodes.incarnation=? AND cluster_nodes.last_seen=?`
			args = append(args, claim.incarnation, claim.lastSeen)
		}
		err := p.db.QueryRowContext(ctx, query+` RETURNING last_seen`, args...).Scan(&seenMS)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if errors.Is(err, sql.ErrNoRows) {
			err := duplicateNodeError(id, p.o.IdentityPath)
			if claim == nil {
				p.fail(err)
			}
			return err
		}
	}
	p.mu.Lock()
	p.self.Addrs, p.self.Caps, p.self.Load, p.self.LastSeen = addrs, caps, load, time.UnixMilli(seenMS)
	p.self.InternalAddress = internalAddr
	p.self.Draining, p.self.Migrations = draining, p.local.Migrations
	announce := !joined || !slices.Equal(addrs, p.beatAddrs) || draining != p.beatDraining || name != p.beatName
	p.joined, p.beatAddrs, p.lastBeatOK, p.beatDraining, p.beatName = true, addrs, now, draining, name
	p.self.Live = true
	p.beatReceipt = time.Now()
	p.beatProtocol = protocol
	p.self.seenAge, p.self.seenSample = 0, p.beatReceipt
	prune := now.Sub(p.lastPrune) > time.Hour
	if prune {
		p.lastPrune = now
	}
	p.mu.Unlock()
	if announce {
		if err := p.Publish(ctx, TopicMembers, []byte(id)); err != nil {
			p.log.Debug("cluster: announce membership", "err", err)
		}
	}
	if prune {
		if res, err := p.db.ExecContext(ctx, `DELETE FROM cluster_nodes WHERE last_seen < (`+clockSQL+` - ?)`, p.o.PruneAfter.Milliseconds()); err != nil {
			p.log.Debug("cluster: prune dead nodes", "err", err)
		} else if n, _ := res.RowsAffected(); n > 0 {
			p.log.Info("cluster: pruned dead nodes", "rows", n)
		}
	}
	return nil
}

// checkDuplicate refuses to join while another live process heartbeats
// under this node ID. A row left by this node's own previous process (a
// crash or kill) also looks live for up to LiveAfter, so a recent row with
// another incarnation is watched for two heartbeat intervals: a live
// process advances its last_seen, a dead one does not.
type nodeClaim struct {
	incarnation string
	lastSeen    int64
	exists      bool
}

func (p *Postgres) checkDuplicate(ctx context.Context) (nodeClaim, error) {
	id := p.local.Identity.NodeID
	var ageMS int64
	read := func() (inc string, seen int64, ok bool, err error) {
		err = p.db.QueryRowContext(ctx, `SELECT incarnation, last_seen, (`+store.ClockMillisSQL(store.DialectOf(p.db))+` - last_seen) FROM cluster_nodes WHERE id=?`, id).Scan(&inc, &seen, &ageMS)
		if errors.Is(err, sql.ErrNoRows) {
			return "", 0, false, nil
		}
		return inc, seen, err == nil, err
	}
	inc, seen, ok, err := read()
	if err != nil {
		return nodeClaim{}, err
	}
	if !ok {
		return nodeClaim{}, nil
	}
	claim := nodeClaim{incarnation: inc, lastSeen: seen, exists: true}
	if inc == p.inc {
		return claim, nil
	}
	if time.Duration(ageMS)*time.Millisecond > p.o.LiveAfter {
		return claim, nil // long dead: claim only if this exact row is unchanged
	}
	p.log.Info("cluster: this node's heartbeat row is recent; checking that no other process uses this node ID", "wait", 2*p.o.HeartbeatInterval)
	deadline := time.Now().Add(2*p.o.HeartbeatInterval + p.o.HeartbeatInterval/2)
	step := max(p.o.HeartbeatInterval/4, 10*time.Millisecond)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nodeClaim{}, ctx.Err()
		case <-time.After(step):
		}
		inc2, seen2, ok2, err := read()
		if err != nil {
			return nodeClaim{}, err
		}
		if !ok2 {
			return nodeClaim{}, nil
		}
		if inc2 != inc || seen2 != seen {
			return nodeClaim{}, duplicateNodeError(id, p.o.IdentityPath)
		}
	}
	return claim, nil
}

// fail stops this node's cluster membership after a fatal conflict and
// reports it once through OnFatal.
func (p *Postgres) fail(err error) {
	p.mu.Lock()
	if p.fatal != nil {
		p.mu.Unlock()
		return
	}
	p.fatal = err
	p.mu.Unlock()
	p.log.Error("cluster: leaving the cluster", "err", err)
	if p.cancel != nil {
		p.cancel() // stops heartbeats, election (releasing the lock) and the bus
	}
	p.lead.set(false, 0)
	if p.o.OnFatal != nil {
		go p.o.OnFatal(err)
	}
}

// Err is the fatal error that ended this node's membership, if any.
func (p *Postgres) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fatal
}

// Nodes lists live members.
func (p *Postgres) Nodes(ctx context.Context) ([]Node, error) {
	all, err := p.AllNodes(ctx)
	if err != nil {
		return nil, err
	}
	live := all[:0]
	for _, n := range all {
		if n.Live {
			live = append(live, n)
		}
	}
	return live, nil
}

// AllNodes lists every recorded member with its liveness.
func (p *Postgres) AllNodes(ctx context.Context) ([]Node, error) {
	sampled := time.Now()
	rows, err := p.db.QueryContext(ctx, `SELECT id,name,version,addrs,caps,active_sessions,started_at,last_seen,draining,migrations,internal_address,protocol_version,incarnation, (`+store.ClockMillisSQL(store.DialectOf(p.db))+` - last_seen),
COALESCE((SELECT node_id FROM cluster_leader WHERE id=1), '') FROM cluster_nodes ORDER BY name, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := p.o.Now()
	selfLeads := p.IsLeader()
	var out []Node
	for rows.Next() {
		var (
			n                           Node
			addrs, caps, migs, leaderID string
			startedMS, seenMS, ageMS    int64
			draining                    int
		)
		if err := rows.Scan(&n.ID, &n.Name, &n.Version, &addrs, &caps, &n.Load, &startedMS, &seenMS, &draining, &migs, &n.InternalAddress, &n.ProtocolVersion, &n.Incarnation, &ageMS, &leaderID); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(addrs), &n.Addrs)
		_ = json.Unmarshal([]byte(caps), &n.Caps)
		if migs != "" {
			_ = json.Unmarshal([]byte(migs), &n.Migrations)
		}
		n.Draining = draining != 0
		n.StartedAt, n.LastSeen = time.UnixMilli(startedMS), time.UnixMilli(seenMS)
		n.seenAge, n.seenSample = p.membershipAge(time.Duration(ageMS)*time.Millisecond), sampled
		age := n.LastSeenAge(now)
		n.Live = age >= 0 && age < p.o.LiveAfter
		if n.ID == p.local.Identity.NodeID {
			n.Leader = selfLeads
		} else {
			n.Leader = !selfLeads && n.Live && n.ID == leaderID && n.ServerEligible()
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// RemoveOfflineNode atomically deletes a cluster_nodes row when its last
// heartbeat is older than LiveAfter. Live nodes and this node itself are never
// removed.
func (p *Postgres) RemoveOfflineNode(ctx context.Context, id string) error {
	if id == "" || id == p.local.Identity.NodeID {
		return ErrNodeStillLive
	}
	res, err := p.db.ExecContext(ctx,
		`DELETE FROM cluster_nodes WHERE id = ? AND last_seen < (`+store.ClockMillisSQL(store.Postgres)+` - ?)`,
		id, p.o.LiveAfter.Milliseconds())
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		_ = p.Publish(ctx, TopicMembers, []byte(id))
		return nil
	}
	var exists bool
	if err := p.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM cluster_nodes WHERE id = ?)`, id).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return ErrNodeStillLive
	}
	return ErrNodeNotFound
}

// checkClock refreshes the bound before publishing this heartbeat. The query is
// bounded separately so a clock probe failure can still publish diagnostics.
func (p *Postgres) checkClock(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, p.o.ProbeTimeout)
	defer cancel()
	// Pool waits and local guard contention are outside the database round trip.
	conn, err := p.db.Conn(ctx)
	var dbUS int64
	before, monoBefore := p.o.ClockSample()
	if err == nil {
		defer conn.Close()
		err = conn.QueryRowContext(ctx, `SELECT CAST(EXTRACT(EPOCH FROM clock_timestamp()) * 1000000 AS BIGINT)`).Scan(&dbUS)
	}
	_, received := p.o.ClockSample()

	// Observe the current wall clock under the lock. A wall step through
	// this point changes the offset, while time spent waiting does not.
	p.clock.mu.Lock()
	after, monoAfter := p.o.ClockSample()
	previous := p.clock.status.Ready
	status, step := p.clock.sampleLocked(before, after, monoBefore, monoAfter, time.UnixMicro(dbUS), received, err == nil)
	p.clock.mu.Unlock()
	p.logClockStep(step)
	if previous != status.Ready {
		p.log.Warn("cluster: clock admission changed", "ready", status.Ready, "reason", status.AdmissionIssue(), "skew", status.ClockSkew, "uncertainty", status.Uncertainty, "bound", status.Bound)
	}
}

// SetClockBound updates the pairwise clock bound at runtime when an auto-managed
// full server enters or leaves remote transcode offload. When enabling a known
// bound, it runs up to two immediate clock samples against PostgreSQL so
// ClockReady can become true without waiting for two heartbeat intervals.
func (p *Postgres) SetClockBound(ctx context.Context, bound time.Duration, known bool) {
	if !p.clock.setBound(bound, known) {
		return
	}
	if known && bound > 0 {
		for i := 0; i < 2; i++ {
			if ctx.Err() != nil {
				return
			}
			p.checkClock(ctx)
			if p.ClockReady() {
				return
			}
		}
	}
}

// ---- leadership --------------------------------------------------------------

func (p *Postgres) electionLoop(ctx context.Context, done chan struct{}) {
	defer p.wg.Done()
	defer close(done)
	var conn *pgx.Conn
	defer func() { p.stepDown(context.Background(), conn, "stopping the election", nil) }()
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		var stepWaiters []chan struct{}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-p.stepWake:
			if !t.Stop() {
				select {
				case <-t.C:
				default:
				}
			}
		case ch := <-p.stepSync:
			stepWaiters = append(stepWaiters, ch)
			if !t.Stop() {
				select {
				case <-t.C:
				default:
				}
			}
		}
		for draining := true; draining; {
			select {
			case ch := <-p.stepSync:
				stepWaiters = append(stepWaiters, ch)
			default:
				draining = false
			}
		}
		if ctx.Err() != nil {
			// Let the deferred stepDown release leadership and the lock before
			// close(done) wakes any StepDown callers waiting on electionDone.
			return
		}
		conn = p.electionStep(ctx, conn)
		for _, ch := range stepWaiters {
			close(ch)
		}
		t.Reset(p.o.ElectionInterval)
	}
}

func (p *Postgres) stepDown(ctx context.Context, conn *pgx.Conn, reason string, err error) {
	epoch := p.lead.currentEpoch()
	// 1. Revoke local leadership first so every RunAsLeader worker's context is
	// cancelled and no new worker can start in this term.
	p.lead.set(false, 0)
	if epoch != 0 {
		p.log.Warn("cluster: leadership lost", "reason", reason, "err", err)
	}
	// 2. Wait up to StepDownGrace (or ctx.Done()) for active RunAsLeader
	// callbacks to finish before releasing cluster_leader and the advisory lock.
	p.waitLeaderWorkers(ctx, p.o.StepDownGrace)
	// 3. Only after workers exit (or grace expires), clear cluster_leader and
	// close the lock connection so another node can safely take over.
	if epoch != 0 {
		// Clear only this term. The epoch stays available for fencing and
		// the next winner increments it even if there was no current holder.
		dctx, cancel := context.WithTimeout(context.Background(), time.Second)
		if _, releaseErr := p.db.ExecContext(dctx, `UPDATE cluster_leader SET node_id='' WHERE id=1 AND epoch=? AND node_id=?`,
			epoch, p.local.Identity.NodeID); releaseErr != nil {
			p.log.Warn("cluster: could not clear leader membership", "err", releaseErr)
		}
		cancel()
	}
	if conn != nil {
		cctx, cancel := context.WithTimeout(context.Background(), time.Second)
		conn.Close(cctx)
		cancel()
	}
	if epoch != 0 {
		p.mu.Lock()
		p.holdUntil = p.o.Now().Add(p.o.StepDownHold)
		p.mu.Unlock()
	}
}

// electionStep probes the held lock or tries to take it; it returns the
// lock connection to keep (nil after a failure).
func (p *Postgres) electionStep(ctx context.Context, conn *pgx.Conn) *pgx.Conn {
	leading := p.lead.isLeader()
	p.mu.Lock()
	resigned := p.resigned
	p.mu.Unlock()
	if resigned || !p.local.serverEligible() {
		if conn != nil || leading {
			p.stepDown(ctx, conn, "stepping down for shutdown", nil)
		}
		return nil
	}
	if p.local.draining() && p.othersCanLead(ctx) {
		// About to restart for an update: let a node that stays up lead
		// (and publish connections without this node's addresses).
		if leading {
			p.stepDown(ctx, conn, "draining for an update; handing leadership over", nil)
			return nil
		}
		return conn
	}
	if !leading {
		p.mu.Lock()
		hold := p.o.Now().Before(p.holdUntil)
		p.mu.Unlock()
		if hold {
			return conn
		}
	}
	if conn == nil {
		c, err := p.connect(ctx, "leader", map[string]string{
			"idle_session_timeout": strconv.FormatInt(p.o.IdleSessionTimeout.Milliseconds(), 10),
		})
		if err != nil {
			if ctx.Err() == nil {
				p.log.Debug("cluster: leader connection failed", "err", err)
			}
			return nil
		}
		conn = c
	}
	qctx, cancel := context.WithTimeout(ctx, p.o.ProbeTimeout)
	defer cancel()
	if leading {
		if _, err := conn.Exec(qctx, `SELECT 1`); err != nil {
			if ctx.Err() != nil {
				return conn // shutting down; the deferred close releases the lock
			}
			p.stepDown(ctx, conn, "database session lost", err)
			return nil
		}
		return conn
	}
	var got bool
	if err := conn.QueryRow(qctx, `SELECT pg_try_advisory_lock($1, hashtext(current_schema()))`, p.o.LockKey).Scan(&got); err != nil {
		p.stepDown(ctx, conn, "lock attempt failed", err)
		return nil
	}
	if !got {
		return conn
	}
	var epoch int64
	err := conn.QueryRow(qctx, `INSERT INTO cluster_leader(id, epoch, node_id, acquired_at) VALUES (1, 1, $1, $2)
ON CONFLICT (id) DO UPDATE SET epoch = cluster_leader.epoch + 1, node_id = excluded.node_id, acquired_at = excluded.acquired_at
RETURNING epoch`, p.local.Identity.NodeID, p.o.Now().UnixMilli()).Scan(&epoch)
	if err != nil {
		// Without a recorded epoch, give the lock back for another node.
		p.log.Warn("cluster: record leader epoch", "err", err)
		p.stepDown(ctx, conn, "epoch update failed", err)
		return nil
	}
	p.mu.Lock()
	resigned = p.resigned
	p.mu.Unlock()
	if resigned {
		// StepDown raced with lock acquisition; clear the newly recorded epoch
		// and release the lock without ever advertising leadership.
		dctx, cancel := context.WithTimeout(context.Background(), time.Second)
		if _, releaseErr := p.db.ExecContext(dctx, `UPDATE cluster_leader SET node_id='' WHERE id=1 AND epoch=? AND node_id=?`,
			epoch, p.local.Identity.NodeID); releaseErr != nil {
			p.log.Warn("cluster: could not clear leader membership", "err", releaseErr)
		}
		cancel()
		p.stepDown(ctx, conn, "stepping down for shutdown", nil)
		return nil
	}
	p.log.Info("cluster: acquired leadership", "epoch", epoch)
	p.lead.set(true, epoch)
	return conn
}

// othersCanLead reports whether another live node that is not draining
// could take leadership. On a database error it answers false, so a lone
// or isolated node keeps its role.
func (p *Postgres) othersCanLead(ctx context.Context) bool {
	qctx, cancel := context.WithTimeout(ctx, p.o.ProbeTimeout)
	defer cancel()
	rows, err := p.db.QueryContext(qctx, `SELECT caps FROM cluster_nodes WHERE id<>? AND draining=0 AND last_seen > (`+store.ClockMillisSQL(store.DialectOf(p.db))+` - ?) AND last_seen < (`+store.ClockMillisSQL(store.DialectOf(p.db))+` + ?)`,
		p.local.Identity.NodeID, p.o.LiveAfter.Milliseconds(), p.o.LiveAfter.Milliseconds())
	if err != nil {
		return false
	}
	defer rows.Close()
	eligible := false
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return false
		}
		var caps Caps
		if json.Unmarshal([]byte(raw), &caps) == nil && (Node{Caps: caps}).ServerEligible() {
			eligible = true
		}
	}
	return rows.Err() == nil && eligible
}

// StepDown gives up leadership for good (until the process restarts) and
// releases the leader lock at once, so another node takes over within an
// election interval instead of waiting for this node to leave the cluster.
// Call it at the start of a graceful shutdown. It waits (bounded by ctx)
// for stepDown — including leader worker exit and lock release — to complete.
func (p *Postgres) StepDown(ctx context.Context) {
	p.mu.Lock()
	p.resigned = true
	p.mu.Unlock()

	p.runMu.Lock()
	started := p.started
	electionDone := p.electionDone
	p.runMu.Unlock()
	if !started || electionDone == nil {
		return
	}
	if ctx.Err() != nil {
		select {
		case p.stepWake <- struct{}{}:
		default:
		}
		return
	}
	ack := make(chan struct{})
	select {
	case p.stepSync <- ack:
	case <-electionDone:
		return
	case <-ctx.Done():
		select {
		case p.stepWake <- struct{}{}:
		default:
		}
		return
	}
	select {
	case <-ack:
	case <-electionDone:
	case <-ctx.Done():
	}
}

// ---- event bus ---------------------------------------------------------------

func (p *Postgres) busDisconnected() {
	if p.busUp.Swap(false) {
		p.bus.deliver(TopicDisconnected, nil)
	}
}

func (p *Postgres) listenLoop(ctx context.Context) {
	defer p.wg.Done()
	defer p.busDisconnected()
	backoff := p.o.MinBackoff
	first := true
	sleep := func() bool {
		t := time.NewTimer(backoff)
		defer t.Stop()
		backoff = min(backoff*2, p.o.MaxBackoff)
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
			return true
		}
	}
	for ctx.Err() == nil {
		conn, err := p.connect(ctx, "bus", nil)
		if err == nil {
			_, err = conn.Exec(ctx, `LISTEN `+pgx.Identifier{p.Channel()}.Sanitize())
			if err == nil {
				_, err = conn.Exec(ctx, `LISTEN ether_cache_invalidation`)
			}
			if err != nil {
				conn.Close(context.Background())
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			p.busFail.Fail(err, "retry", backoff)
			if !sleep() {
				return
			}
			continue
		}
		// Resync after every LISTEN, the first one included: components
		// fill their caches before the node joins (and Start may give up
		// waiting for the bus or be retried), so events other nodes sent
		// before this node first listened were never received either. It
		// is delivered before Start returns.
		if first {
			p.log.Debug("cluster: event bus listening; resynchronising caches")
		} else {
			p.log.Debug("cluster: event bus reconnected; resynchronising caches")
		}
		p.bus.deliver(TopicResync, nil)
		p.busUp.Store(true)
		p.busFail.OK()
		p.busOnce.Do(func() { close(p.busReady) })
		first = false
		backoff = p.o.MinBackoff
		err = p.receive(ctx, conn)
		p.busDisconnected()
		conn.Close(context.Background())
		if ctx.Err() != nil {
			return
		}
		p.busFail.Fail(err)
		if !sleep() {
			return
		}
	}
}

// receive dispatches notifications until the connection fails.
func (p *Postgres) receive(ctx context.Context, conn *pgx.Conn) error {
	for {
		wctx, cancel := context.WithTimeout(ctx, p.o.ListenPing)
		n, err := conn.WaitForNotification(wctx)
		timedOut := wctx.Err() != nil
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !timedOut || conn.IsClosed() {
				return err
			}
			// Idle: make sure the connection is still alive.
			pctx, cancel := context.WithTimeout(ctx, p.o.ProbeTimeout)
			err = conn.Ping(pctx)
			cancel()
			if err != nil {
				return err
			}
			continue
		}
		if n == nil {
			continue
		}
		if n.Channel == "ether_cache_invalidation" {
			schema, topic, ok := strings.Cut(n.Payload, "\n")
			if ok && schema == p.busSchema && (strings.HasPrefix(topic, "invalidate:") || topic == "catalog-tallies") && validTopic(topic) {
				p.bus.deliver(topic, nil)
			}
			continue
		}
		p.dispatch(n.Payload)
	}
}

func (p *Postgres) dispatch(raw string) {
	env, payload, err := decodeEnvelope(raw)
	if err != nil {
		p.log.Debug("cluster: ignoring malformed event", "err", err)
		return
	}
	if env.Inc == p.inc {
		return // our own Publish, already delivered locally
	}
	if env.Topic == TopicResync || env.Topic == TopicDisconnected {
		return // local-only
	}
	p.bus.deliver(env.Topic, payload)
}

// ---- connections -------------------------------------------------------------

// connect opens a dedicated connection with server-side keepalives so a
// half-open session is noticed by the server too.
func (p *Postgres) connect(ctx context.Context, role string, params map[string]string) (*pgx.Conn, error) {
	cfg := p.connCfg.Copy()
	// A config copied from a live connection carries that connection's
	// notification buffer hook; pgx installs a fresh one when nil.
	cfg.OnNotification = nil
	// It also carries the pool's per-connection commit tracer and notice
	// hook. Leader and bus connections must not share them.
	cfg.Tracer = nil
	cfg.OnNotice = nil
	rp := map[string]string{}
	for k, v := range cfg.RuntimeParams {
		rp[k] = v
	}
	rp["application_name"] = "ether-" + role + "/" + shortID(p.local.Identity.NodeID)
	rp["tcp_keepalives_idle"] = "10"
	rp["tcp_keepalives_interval"] = "5"
	rp["tcp_keepalives_count"] = "3"
	for k, v := range params {
		rp[k] = v
	}
	cfg.RuntimeParams = rp
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return pgx.ConnectConfig(cctx, cfg)
}

// connConfigOf copies the configuration of one of db's connections.
func connConfigOf(ctx context.Context, db *sql.DB) (*pgx.ConnConfig, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("cluster: database connection: %w", err)
	}
	defer conn.Close()
	var cfg *pgx.ConnConfig
	err = conn.Raw(func(dc any) error {
		pc, ok := dc.(pgxConnection)
		if !ok {
			return errors.New("cluster: the database is not PostgreSQL")
		}
		cfg = pc.PgxConn().Config()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

// channelFor is the NOTIFY channel for a schema.
func channelFor(schema string) string {
	if schema == "" || schema == "public" {
		return DefaultChannel
	}
	h := fnv.New32a()
	h.Write([]byte(schema))
	return fmt.Sprintf("%s_%08x", DefaultChannel, h.Sum32())
}

// Writers cannot supply this timestamp. A bounded negative database age means
// the database clock stepped backward since its own write. Hold membership
// fresh for that correction; this grants no new placement/execution authority.
func (p *Postgres) membershipAge(age time.Duration) time.Duration {
	if age >= 0 || age <= -p.o.LiveAfter {
		return age
	}
	now := time.Now()
	p.mu.Lock()
	log := p.clampLogged.IsZero() || now.Sub(p.clampLogged) >= time.Minute
	skipped := p.clampSuppressed
	if log {
		p.clampLogged, p.clampSuppressed = now, 0
	} else {
		p.clampSuppressed++
	}
	p.mu.Unlock()
	if log {
		p.log.Warn("cluster: clamped backward database heartbeat age", "age", age, "minimum_exclusive", -p.o.LiveAfter, "suppressed", skipped)
	}
	return 0
}
