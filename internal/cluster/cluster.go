// Package cluster is Ether's multi-node runtime: node identity, liveness
// heartbeats, leader election and a small cross-node event bus.
//
// A standalone server (SQLite) uses Solo: it is always the leader, its bus
// is in-process and it is the only member. A clustered node (PostgreSQL)
// uses Postgres: heartbeats in the cluster_nodes table, leadership through a
// PostgreSQL session advisory lock held on a dedicated connection, and an
// event bus over LISTEN/NOTIFY.
//
// Singleton work (catalogue sync, plex.tv publication, scheduled backups…)
// runs through RunAsLeader so exactly one node performs it at a time.
package cluster

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// Modes reported by Cluster.Mode.
const (
	ModeSolo     = "solo"
	ModePostgres = "postgres"
)

// Well-known topics.
const (
	// TopicMembers is published when a node joins, leaves or changes its
	// addresses. The payload is the node ID.
	TopicMembers = "cluster:members"
	// TopicResync is delivered locally (never sent to other nodes) after the
	// event bus starts listening and after every reconnect: notifications may
	// have been missed, so caches that rely on bus invalidations should drop
	// everything.
	TopicResync = "bus:resync"
	// TopicDisconnected is delivered locally when the LISTEN connection drops.
	TopicDisconnected = "bus:disconnected"
)

// MaxPayload is the largest event payload Publish accepts. PostgreSQL
// limits a NOTIFY payload to 8000 bytes; the envelope (topic, sender) must
// fit as well.
const MaxPayload = 7 * 1024

// maxTopic bounds topic names.
const maxTopic = 64

var (
	// ErrPayloadTooLarge is returned by Publish for payloads over MaxPayload
	// (or whose encoded envelope would exceed PostgreSQL's NOTIFY limit).
	ErrPayloadTooLarge = errors.New("cluster: event payload too large (max 7 KB; PostgreSQL NOTIFY is limited to 8000 bytes)")
	// ErrBadTopic is returned by Publish for an empty, overlong or binary
	// topic.
	ErrBadTopic = errors.New("cluster: invalid event topic")
)

// Caps are a node's capabilities.
type Caps struct {
	LiveTVPlacement  bool `json:"liveTVPlacement,omitempty"`
	LiveTVRecordings int  `json:"liveTVRecordings,omitempty"`
	LiveTVWorker     bool `json:"liveTVWorker,omitempty"`
	LiveTVSessions   int  `json:"liveTVSessions,omitempty"`
	// LiveTVWaiting reports a node that should serve Live TV but cannot yet
	// take the placement lock because another node still holds it.
	LiveTVWaiting bool         `json:"liveTVWaiting,omitempty"`
	Diagnostics   *Diagnostics `json:"diagnostics,omitempty"`
	// Roles describes configured responsibilities. Empty means full server.
	// Local.Roles is the sole source of truth for locally published roles.
	Roles config.NodeRoles `json:"roles,omitempty"`
	// Transcode is true when ffmpeg is available on the node.
	Transcode bool `json:"transcode"`
	// VideoTranscoding is "off" when this node has disabled movie/show video
	// re-encoding (empty or "on" means enabled).
	VideoTranscoding string `json:"videoTranscoding,omitempty"`
	// HWAccel names the hardware transcoder ("videotoolbox", "nvenc", …);
	// empty or "none" for software only.
	HWAccel         string         `json:"hwAccel,omitempty"`
	HardwareDevices []core.HWAccel `json:"hardwareDevices,omitempty"`
	// AcceptRemoteTranscodes reports whether this full-server node is opted in
	// to accept video transcodes from other cluster nodes.
	AcceptRemoteTranscodes bool `json:"acceptRemoteTranscodes,omitempty"`
	// HardwareEncoderWorking reports whether this node currently has a detected,
	// working hardware encoder available for video transcoding.
	HardwareEncoderWorking bool `json:"hardwareEncoderWorking,omitempty"`
	// Weight is the node's share weight for account-wide budgets such as
	// Usenet connections (config server.clusterWeight; 0 means 1).
	Weight int `json:"weight,omitempty"`
	// EgressIP is the public address the node reaches the internet from,
	// when known (providers may flag one account used from several).
	EgressIP string `json:"egressIp,omitempty"`
	// OnAirAssets is the On Air asset file format the node supports
	// (onair.AssetFilesVersion); 0 means it reads asset bytes from the
	// database only.
	OnAirAssets int `json:"onairAssets,omitempty"`
	// WebPlayers contains browser-facing launch URLs for locally mounted players.
	WebPlayers map[string]string `json:"webPlayers,omitempty"`
}

// Node is one cluster member.
type Node struct {
	seenAge    time.Duration
	seenSample time.Time
	// InternalAddress is a private authenticated transport origin. Never use
	// Addrs as a fallback or publish this address to clients.
	InternalAddress string `json:"internalAddress,omitempty"`
	// ProtocolVersion is the private wire version. Zero is unknown/disabled;
	// ordinary membership and leadership do not depend on wire compatibility.
	ProtocolVersion uint32 `json:"protocolVersion,omitempty"`
	// Incarnation identifies this process boot, not its persistent identity.
	// Address changes do not change it. It is not an authorization credential.
	Incarnation string `json:"incarnation,omitempty"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	// Addrs are the connection URIs this node would publish to plex.tv
	// (LAN, WAN and custom URLs, as the registrar builds them).
	Addrs     []string  `json:"addrs"`
	Caps      Caps      `json:"caps"`
	Load      int       `json:"load"` // active playback sessions
	StartedAt time.Time `json:"startedAt"`
	LastSeen  time.Time `json:"lastSeen"`
	Leader    bool      `json:"leader"`
	// Live is true when the node heartbeated recently (always true from
	// Nodes, may be false from AllNodes).
	Live bool `json:"live"`
	// Draining is true while the node prepares to restart for an update:
	// it serves its existing sessions but admits no new ones, and its
	// addresses are left out of the published connections.
	Draining bool `json:"draining,omitempty"`
	// Migrations are the schema migrations the node's binary knows
	// (component -> highest version); nil when the node predates this
	// report.
	Migrations map[string]int `json:"migrations,omitempty"`
}

// LastSeenAge uses the database's age observation for persisted membership,
// advanced only by elapsed monotonic time. Solo and synthetic nodes retain
// their local timestamp behavior. LastSeen itself is for display, not authority.
func (n Node) LastSeenAge(now time.Time) time.Duration {
	if !n.seenSample.IsZero() {
		return n.seenAge + time.Since(n.seenSample)
	}
	return now.Sub(n.LastSeen)
}

// Cluster is the runtime the rest of the app uses.
type Cluster interface {
	// Mode is ModeSolo or ModePostgres.
	Mode() string
	// Self describes this node.
	Self() Node
	// IsLeader reports whether this node currently holds leadership.
	IsLeader() bool
	// Epoch is the leadership epoch this node acquired (0 while not
	// leading; always 1 for Solo). Every acquisition anywhere in the
	// cluster increments it, so a singleton writer can fence a write with
	// "... WHERE (SELECT epoch FROM cluster_leader WHERE id=1) = ?".
	Epoch() int64
	// OnLeaderChange calls fn (synchronously, from the election goroutine;
	// keep it quick) whenever leadership is gained or lost.
	OnLeaderChange(fn func(leader bool)) (unsubscribe func())
	// RunAsLeader runs fn while this node leads, cancelling its context as
	// soon as leadership is lost and starting it again when regained. It
	// blocks until ctx ends and the last fn has returned. A fn that returns
	// on its own is not restarted until leadership is lost and regained.
	RunAsLeader(ctx context.Context, name string, fn func(ctx context.Context))
	// Publish sends payload (≤ MaxPayload) to every subscriber of topic on
	// every node, this one included (local subscribers synchronously).
	Publish(ctx context.Context, topic string, payload []byte) error
	// Subscribe registers fn for topic. fn runs on the bus goroutine (or
	// the publisher's, for local events); it must not block and must treat
	// payload as read-only.
	Subscribe(topic string, fn func(payload []byte)) (unsubscribe func())
	// Nodes lists live members, ordered by name.
	Nodes(ctx context.Context) ([]Node, error)
	// AllNodes lists every recorded member, dead or alive, ordered by name.
	AllNodes(ctx context.Context) ([]Node, error)
	// Start begins heartbeats, election and the bus (no-op for Solo).
	Start(ctx context.Context) error
	// Close leaves the cluster: stops background work, releases
	// leadership and removes this node's heartbeat row.
	Close() error
}

// TxPublisher is a cluster whose bus can send an event as part of a
// database transaction on its shared database: other nodes receive it
// once the transaction commits, and never when it rolls back. Local
// subscribers are not called; the caller delivers locally after its commit.
// A writer whose event must not be lost uses it, since a separate
// publication after the commit can fail once the change is committed.
type TxPublisher interface {
	PublishTx(ctx context.Context, tx *sql.Tx, topic string, payload []byte) error
}

// Local describes this node to the runtime. Addrs, Caps and Load are
// optional and read on every heartbeat.
type Local struct {
	// Roles is an immutable process snapshot, authoritative for both election
	// and heartbeated Caps.Roles. Caps callbacks cannot override it.
	Roles               config.NodeRoles
	InternalAddress     string
	InternalAddressFunc func() string
	ProtocolVersion     uint32
	// Protocol reports currently usable private services; called outside runtime locks.
	// Nil preserves the fixed ProtocolVersion behavior.
	Protocol func() uint32
	Identity Identity
	Version  string
	Addrs    func(ctx context.Context) []string
	Caps     func() Caps
	Load     func() int
	// Draining reports whether the node is draining for an update; a
	// draining node also hands leadership to another live node.
	Draining func() bool
	// Migrations are the schema migrations this binary knows
	// (store.KnownMigrations), heartbeated for the schema compatibility
	// check.
	Migrations map[string]int
}

func (l Local) internalAddress() string {
	if l.InternalAddressFunc != nil {
		if addr := l.InternalAddressFunc(); addr != "" {
			return addr
		}
	}
	return l.InternalAddress
}

func (l Local) protocol() uint32 {
	if l.Protocol != nil {
		return l.Protocol()
	}
	return l.ProtocolVersion
}

func (l Local) draining() bool { return l.Draining != nil && l.Draining() }

func (l Local) caps() Caps {
	var caps Caps
	if l.Caps != nil {
		caps = l.Caps()
	}
	caps.Roles = slices.Clone(l.Roles)
	return caps
}

func (l Local) load() int {
	if l.Load == nil {
		return 0
	}
	return l.Load()
}

// PeerAddrs returns the connection URIs of every node except selfID that
// heartbeated within grace of now and is not draining, ordered by node
// name (then ID) and de-duplicated. The registrar appends them to the leader's own URIs.
func PeerAddrs(nodes []Node, selfID string, now time.Time, grace time.Duration) []string {
	peers := make([]Node, 0, len(nodes))
	for _, n := range nodes {
		// A draining node is about to restart: clients should reach the
		// server through the other nodes.
		age := n.LastSeenAge(now)
		if n.ID == selfID || !n.ServerEligible() || n.Draining || age < 0 || age > grace {
			continue
		}
		peers = append(peers, n)
	}
	sort.SliceStable(peers, func(i, j int) bool {
		if peers[i].Name != peers[j].Name {
			return peers[i].Name < peers[j].Name
		}
		return peers[i].ID < peers[j].ID
	})
	var out []string
	for _, n := range peers {
		for _, a := range n.Addrs {
			if a != "" && !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
	}
	return out
}

// ServerEligible separates coordinator/singleton eligibility from liveness.
// Invalid roles fail closed; old members with no roles remain full servers.
func (n Node) ServerEligible() bool {
	return n.Caps.Roles.Validate() == nil && n.Caps.Roles.Has(config.RoleServer)
}

// RemoteCompatible only describes explicitly equal nonzero wire versions.
// Callers must also check authenticated identity, incarnation, role, freshness,
// drain state and operation-specific capabilities before dispatching any work.
func (n Node) RemoteCompatible(version uint32) bool {
	return version != 0 && n.ProtocolVersion == version
}

// RemoteCompatibleRange reports whether this node's nonzero private wire
// version falls within the inclusive [minVersion, maxVersion] range. Future
// private wire upgrades must accept an N/N-1 window during rolling upgrades so
// upgraded and not-yet-upgraded nodes can continue interoperating until the
// rollout completes. Callers must still check authenticated identity,
// incarnation, role, freshness, drain state and operation-specific capabilities
// before dispatching any work.
func (n Node) RemoteCompatibleRange(minVersion, maxVersion uint32) bool {
	return minVersion != 0 && maxVersion >= minVersion && n.ProtocolVersion >= minVersion && n.ProtocolVersion <= maxVersion
}

func (l Local) serverEligible() bool {
	return l.Roles.Validate() == nil && l.Roles.Has(config.RoleServer)
}
