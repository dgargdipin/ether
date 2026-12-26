package plex

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/netip"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/faillog"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

// Clustering. A clustered node (Deps.Cluster set) shares with the others:
//
//   - its timeline-driven play sessions (plex_sessions), so /status/sessions
//     on any node lists every stream. Each node rewrites its own rows every
//     sessionHeartbeat and on every start/stop/state change, deletes them
//     when sessions end and, at startup, only its own leftovers; readers
//     skip rows older than sessionTTL and rows of nodes that are not live;
//   - termination requests ("session:terminate"): a kill for a session
//     another node serves is applied by that node through the same code a
//     local kill uses;
//   - notifications ("plex:notify"): every websocket/SSE notification is
//     also delivered to subscribers connected to the other nodes;
//   - play queues (plex_playqueues; see playqueue.go), so a client that
//     moves to another node keeps its queue.
//
// A standalone server (no Deps.Cluster) does none of this.

// Cluster topics.
const (
	topicNotify       = "plex:notify"
	topicViewerNotify = "plex:notify-viewer"
	topicTerminate    = "session:terminate"
)

const (
	sessionHeartbeat = 10 * time.Second
	sessionTTL       = 45 * time.Second
	liveCacheTTL     = 2 * time.Second
	dbTimeout        = 5 * time.Second
)

type clusterState struct {
	s      *Server
	db     *sql.DB
	node   frontend.ClusterNode
	self   string
	origin string
	unsubs []func()

	heartbeat time.Duration
	ttl       time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	kickMu sync.Mutex // orders wake registration with shutdown's discard
	kick   chan sessionSyncWake
	done   chan struct{}

	liveMu sync.Mutex
	liveAt time.Time
	live   map[string]bool

	warnMu   sync.Mutex
	lastWarn time.Time

	// syncFail and expireFail rate-limit the periodic loops' outage
	// warnings (first failure, a summary a minute, the recovery).
	syncFail   *faillog.Tracker
	expireFail *faillog.Tracker
}

type sessionSyncWake struct {
	request context.Context
	finish  func()
}

func newClusterState(s *Server, db *sql.DB, node frontend.ClusterNode) *clusterState {
	ctx, cancel := context.WithCancel(context.Background())
	return &clusterState{s: s, db: db, node: node, self: node.NodeID(), origin: frontend.NewClusterOrigin(),
		heartbeat: cmp.Or(s.sessionHeartbeat(), sessionHeartbeat), ttl: sessionTTL,
		ctx: ctx, cancel: cancel, kick: make(chan sessionSyncWake, 1), done: make(chan struct{}),
		syncFail:   faillog.New(s.log, "plex: cluster: heartbeat sessions"),
		expireFail: faillog.New(s.log, "plex: cluster: expire play queues")}
}

func (c *clusterState) start() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	if _, err := c.db.ExecContext(ctx, `DELETE FROM plex_sessions WHERE node_id=? AND surface IS NULL AND (protocol IS NULL OR protocol='plex')`, c.self); err != nil {
		c.warn("clear own stale sessions", err)
	}
	cancel()
	c.unsubs = []func(){
		c.node.Subscribe(topicNotify, c.onNotify),
		c.node.Subscribe(topicViewerNotify, c.onViewerNotify),
		c.node.Subscribe(topicTerminate, c.onTerminate),
		c.node.Subscribe("invalidate:playqueue", c.onQueueChanged),
		c.node.Subscribe(frontend.ClusterTopicResync, func([]byte) { c.s.queues.DropCache() }),
	}
	go func() {
		t := time.NewTicker(c.heartbeat)
		defer t.Stop()
		c.loop(t.C)
	}()
}

func (c *clusterState) close() {
	for _, u := range c.unsubs {
		u()
	}
	c.cancel()
	<-c.done
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()
	if _, err := c.db.ExecContext(ctx, `DELETE FROM plex_sessions WHERE node_id=? AND surface IS NULL AND (protocol IS NULL OR protocol='plex')`, c.self); err != nil {
		c.warn("remove own sessions", err)
	}
}

func (c *clusterState) warn(what string, err error) {
	c.warnMu.Lock()
	defer c.warnMu.Unlock()
	if time.Since(c.lastWarn) < time.Minute {
		return
	}
	c.lastWarn = time.Now()
	c.s.log.Warn("plex: cluster: "+what, "err", err)
}

// publish sends an origin-tagged event; failures are logged.
func (c *clusterState) publish(topic string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	msg := frontend.TagClusterMessage(c.origin, b)
	if len(msg) > frontend.ClusterMaxPayload {
		c.s.log.Debug("plex: cluster event too large to share", "topic", topic, "bytes", len(msg))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), frontend.ClusterPublishTimeout)
	defer cancel()
	if err := c.node.Publish(ctx, topic, msg); err != nil {
		c.warn("publish "+topic, err)
	}
}

// remote unwraps an event from another node (ok=false for our own).
func (c *clusterState) remote(msg []byte, v any) bool {
	origin, payload := frontend.UntagClusterMessage(msg)
	if origin == c.origin {
		return false
	}
	return json.Unmarshal(payload, v) == nil
}

// counter atomically reserves n consecutive values of a plex_counters row
// and returns the first.
func (c *clusterState) counter(ctx context.Context, name string, n int) (int64, error) {
	var last int64
	err := c.db.QueryRowContext(ctx, `UPDATE plex_counters SET value=value+? WHERE name=? RETURNING value`, n, name).Scan(&last)
	if err != nil {
		return 0, err
	}
	return last - int64(n) + 1, nil
}

func (c *clusterState) liveNodes(ctx context.Context) map[string]bool {
	c.liveMu.Lock()
	if c.live != nil && time.Since(c.liveAt) < liveCacheTTL {
		live := c.live
		c.liveMu.Unlock()
		return live
	}
	c.liveMu.Unlock()
	live, err := c.node.LiveNodes(ctx)
	if err != nil {
		return nil
	}
	c.liveMu.Lock()
	c.live, c.liveAt = live, time.Now()
	c.liveMu.Unlock()
	return live
}

// ---------------------------------------------------------------------------
// Shared play sessions

// sharedEntry is a playEntry as other nodes see it.
type sharedEntry struct {
	PlayingSeen  bool                 `json:"playingSeen,omitempty"`
	DecisionSeen bool                 `json:"decisionSeen,omitempty"`
	ID           string               `json:"id"`
	SessionKey   int                  `json:"sessionKey"`
	User         frontend.Viewer      `json:"user"`
	Client       sharedClient         `json:"client"`
	Key          frontend.RatingKey   `json:"key"`
	State        string               `json:"state"`
	OffsetMS     int64                `json:"offset"`
	DurationMS   int64                `json:"duration"`
	PQItemID     int64                `json:"playQueueItemID,omitempty"`
	TranscodeID  string               `json:"transcodeID,omitempty"`
	Transcode    *model.TranscodeSess `json:"transcode,omitempty"`
	StartedAt    time.Time            `json:"startedAt"`
	UpdatedAt    time.Time            `json:"updatedAt"`
	LastActionAt time.Time            `json:"lastActionAt,omitzero"`
}

type sharedClient struct {
	ProfileName     string `json:"profileName,omitempty"`
	ClientID        string `json:"clientID"`
	Product         string `json:"product,omitempty"`
	Version         string `json:"version,omitempty"`
	Platform        string `json:"platform,omitempty"`
	PlatformVersion string `json:"platformVersion,omitempty"`
	Device          string `json:"device,omitempty"`
	DeviceName      string `json:"deviceName,omitempty"`
	Model           string `json:"model,omitempty"`
	Vendor          string `json:"vendor,omitempty"`
	SessionID       string `json:"sessionID,omitempty"`
	RemoteIP        string `json:"remoteIP,omitempty"`
	Remote          bool   `json:"remote,omitempty"`
	Secure          bool   `json:"secure,omitempty"`
}

func (s *Server) toShared(e playEntry) sharedEntry {
	se := sharedEntry{ID: e.id, SessionKey: e.sessionKey, DecisionSeen: e.decisionSeen, PlayingSeen: e.playingSeen, User: e.user, Key: e.key, State: e.state,
		OffsetMS: e.offset.Milliseconds(), DurationMS: e.duration.Milliseconds(), PQItemID: e.playQueueItemID,
		TranscodeID: e.transcodeID, StartedAt: e.startedAt, UpdatedAt: e.updatedAt, LastActionAt: e.lastActionAt,
		Client: sharedClient{ClientID: e.client.ClientID, Product: e.client.Product, Version: e.client.Version,
			Platform: e.client.Platform, PlatformVersion: e.client.PlatformVersion, Device: e.client.Device,
			DeviceName: e.client.DeviceName, Model: e.client.Model, Vendor: e.client.Vendor, ProfileName: e.client.ProfileName,
			SessionID: e.client.SessionID, Remote: e.client.Remote, Secure: e.client.Secure}}
	if e.client.RemoteIP.IsValid() {
		se.Client.RemoteIP = e.client.RemoteIP.String()
	}
	if te, ok := s.activeTranscodeForSession(e); ok {
		se.TranscodeID = te.id
		ts := s.servedTranscodeSessionModel(te)
		se.Transcode = &ts
	} else {
		se.TranscodeID = ""
	}
	return se
}

func (se sharedEntry) entry(node string) playEntry {
	e := playEntry{id: se.ID, sessionKey: se.SessionKey, decisionSeen: se.DecisionSeen, playingSeen: se.PlayingSeen, user: se.User, key: se.Key, state: se.State,
		offset: time.Duration(se.OffsetMS) * time.Millisecond, duration: time.Duration(se.DurationMS) * time.Millisecond,
		playQueueItemID: se.PQItemID, transcodeID: se.TranscodeID, startedAt: se.StartedAt, updatedAt: se.UpdatedAt, lastActionAt: se.LastActionAt,
		node: node, remoteTS: se.Transcode,
		client: Request{ClientID: se.Client.ClientID, Product: se.Client.Product, Version: se.Client.Version,
			Platform: se.Client.Platform, PlatformVersion: se.Client.PlatformVersion, Device: se.Client.Device,
			DeviceName: se.Client.DeviceName, Model: se.Client.Model, Vendor: se.Client.Vendor, ProfileName: se.Client.ProfileName,
			SessionID: se.Client.SessionID, Remote: se.Client.Remote, Secure: se.Client.Secure}}
	e.client.RemoteIP = parseAddr(se.Client.RemoteIP)
	return e
}

// poke schedules a session sync soon.
func (c *clusterState) poke() {
	c.pokeContext(context.Background())
}

// The first wake in the queue owns the sync. Retain its accounting after the
// response while letting the cluster worker own cancellation and deadlines.
func (c *clusterState) pokeContext(request context.Context) {
	if c == nil {
		return
	}
	c.kickMu.Lock()
	defer c.kickMu.Unlock()
	if c.ctx.Err() != nil {
		return
	}
	wake := sessionSyncWake{
		request: frontend.CarryQueryStats(perftrace.WithOrigin(c.ctx, perftrace.Origin(request)), request),
		finish:  perftrace.BeginBackgroundWork(request),
	}
	select {
	case c.kick <- wake:
	default:
		wake.finish()
	}
}

func (c *clusterState) loop(ticks <-chan time.Time) {
	defer close(c.done)
	stop := context.AfterFunc(c.s.ctx, c.cancel)
	defer stop()
	defer func() {
		c.kickMu.Lock()
		defer c.kickMu.Unlock()
		select {
		case wake := <-c.kick:
			wake.finish()
		default:
		}
	}()
	reconcile := perftrace.WithOrigin(c.ctx, "plex session reconciliation")
	for {
		base := reconcile
		var finish func()
		select {
		case <-c.ctx.Done():
			return
		case <-ticks:
		case wake := <-c.kick:
			base, finish = wake.request, wake.finish
		}
		ctx, cancel := context.WithTimeout(base, 15*time.Second)
		err := c.syncSessions(ctx)
		cancel()
		if finish != nil {
			finish()
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			c.syncFail.Fail(err)
		} else if err == nil {
			c.syncFail.OK()
		}
	}
}

// syncSessions makes this node's plex_sessions rows match its tracker.
func (c *clusterState) syncSessions(ctx context.Context) error {
	entries := c.s.sessions.list()
	now := c.s.now().UnixMilli()
	if len(entries) == 0 {
		// Read before write: with no sessions here, the heartbeat only
		// deletes, and an idle cluster has nothing to delete.
		var stored bool
		if err := c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plex_sessions WHERE node_id=? AND surface IS NULL AND (protocol IS NULL OR protocol='plex'))
			OR EXISTS(SELECT 1 FROM plex_sessions WHERE surface IS NULL AND (protocol IS NULL OR protocol='plex') AND updated_at<?)`, c.self, now-(10*time.Minute).Milliseconds()).Scan(&stored); err != nil || !stored {
			return err
		}
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	args := []any{c.self}
	for _, e := range entries {
		b, err := json.Marshal(c.s.toShared(e))
		if err != nil {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO plex_sessions(id, node_id, user_id, session_key, data, updated_at, protocol) VALUES (?, ?, ?, ?, ?, ?, 'plex')
ON CONFLICT(id) DO UPDATE SET node_id=excluded.node_id, user_id=excluded.user_id, session_key=excluded.session_key,
	data=excluded.data, updated_at=excluded.updated_at, protocol='plex'
WHERE plex_sessions.surface IS NULL AND (plex_sessions.protocol IS NULL OR plex_sessions.protocol='plex')`, e.id, c.self, e.user.ID, e.sessionKey, string(b), now); err != nil {
			return err
		}
		args = append(args, e.id)
	}
	q := `DELETE FROM plex_sessions WHERE node_id=? AND surface IS NULL AND (protocol IS NULL OR protocol='plex')`
	if len(entries) > 0 {
		q += ` AND id NOT IN (` + frontend.SQLPlaceholders(len(entries)) + `)`
	}
	if _, err := tx.ExecContext(ctx, q, args...); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM plex_sessions WHERE surface IS NULL AND (protocol IS NULL OR protocol='plex') AND updated_at<?`, now-(10*time.Minute).Milliseconds()); err != nil {
		return err
	}
	return tx.Commit()
}

// remoteEntries lists the play sessions other live nodes are serving.
func (c *clusterState) remoteEntries(ctx context.Context) []playEntry {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	live := c.liveNodes(ctx)
	// Broker rows share this table but carry a surface. A timeline stop has
	// to find the tracker row, whose id is the user/client/session key.
	// The broker row's id is the client session alone, so treating it as
	// the play session drops the forwarded stop whenever it is visible first.
	rows, err := c.db.QueryContext(ctx, `SELECT node_id, data FROM plex_sessions WHERE node_id<>? AND protocol='plex' AND surface IS NULL AND updated_at>=?`,
		c.self, c.s.now().Add(-c.ttl).UnixMilli())
	if err != nil {
		c.warn("read other nodes' sessions", err)
		return nil
	}
	defer rows.Close()
	var out []playEntry
	for rows.Next() {
		var node, data string
		if rows.Scan(&node, &data) != nil {
			continue
		}
		if live != nil && !live[node] {
			continue
		}
		var se sharedEntry
		if json.Unmarshal([]byte(data), &se) != nil {
			continue
		}
		out = append(out, se.entry(node))
	}
	if err := rows.Err(); err != nil {
		c.warn("read other nodes' sessions", err)
	}
	return out
}

// allocSessionKey reserves a cluster-unique sessionKey (0 if the database
// is unreachable: the tracker then numbers locally).
func (c *clusterState) allocSessionKey() int {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()
	k, err := c.counter(ctx, "session_key", 1)
	if err != nil {
		c.warn("allocate session key", err)
		return 0
	}
	return int(k)
}

// sessionEntries is this node's sessions plus, when clustered, every other
// live node's. A client that moved here mid-play is listed once (this
// node's entry wins) until the old node's entry expires.
func (s *Server) sessionEntries(ctx context.Context) []playEntry {
	entries := s.sessions.list()
	if s.cl == nil {
		return entries
	}
	local := make(map[string]bool, len(entries))
	for _, e := range entries {
		local[e.id] = true
	}
	for _, e := range s.cl.remoteEntries(ctx) {
		if !local[e.id] {
			entries = append(entries, e)
		}
	}
	return entries
}

// endLocalSession applies a "stopped" timeline another node received for a
// session this node serves, as handleTimeline does for a local one.
func (s *Server) endLocalSession(tid string, offset time.Duration, item frontend.RatingKey) {
	var snapshot *playEntry
	for _, e := range s.sessions.list() {
		if e.id == tid {
			snapshot = &e
			break
		}
	}
	if snapshot == nil {
		return
	}
	unlockOwner, err := s.lockPlaybackOwner(s.ctx, snapshot.user.ID, snapshot.client.ClientID)
	if err != nil {
		return
	}
	defer unlockOwner()
	e, ok := s.sessions.removeItem(tid, item)
	if !ok {
		return
	}
	if s.playbackOwners.Stale(e.user.ID, e.client.ClientID, e.key, e.client.SessionID) {
		s.cleanSupersededEncoders(s.ctx, e.user.ID, e.client.ClientID, e.key, e.client.SessionID)
		return
	}
	e.offset = offset
	s.notifyPlaying(e, "stopped")
	if s.cl != nil {
		s.cl.poke()
	}
	s.endEntryPlayback(e, offset)
}

// expirePlaybackActivities retains silent timeline entries while their owned
// media session is serving requests. Work is bounded by active sessions.
func (s *Server) expirePlaybackActivities(now time.Time, ttl time.Duration) []playEntry {
	expired := s.sessions.expire(now, ttl)
	out := expired[:0]
	for _, e := range expired {
		last := e.updatedAt
		for _, id := range s.transcodes.forClient(e.user.ID, e.client.ClientID, e.key) {
			binding, ok := s.transcodes.get(id)
			if !ok || (e.client.SessionID != "" && binding.playbackID != "" && binding.playbackID != e.client.SessionID) {
				continue
			}
			if hls, ok := s.plexHLSSession(id); ok && hls.LastAccess().After(last) {
				last = hls.LastAccess()
			}
		}
		if e.state != "stopped" && now.Sub(last) <= ttl {
			s.sessions.update(e.id, func(current *playEntry) {
				if current.updatedAt.After(e.updatedAt) {
					return
				}
				*current = e
				current.updatedAt = last
			})
			continue
		}
		out = append(out, e)
	}
	return out
}

// endExpiredEntry ends playback for a now-playing entry the janitor expired
// after both timeline and media activity cease. Paused entries are left to
// their retention and idle clocks. The caller already removed the entry
// and sent the stopped notification.
func (s *Server) endExpiredEntry(e playEntry) {
	if e.state == "paused" {
		return
	}
	unlockOwner, err := s.lockPlaybackOwner(s.ctx, e.user.ID, e.client.ClientID)
	if err != nil {
		return
	}
	defer unlockOwner()
	if s.sessions.has(e.id) {
		return // a fresh timeline recreated the entry after expiry
	}
	if s.playbackOwners.Stale(e.user.ID, e.client.ClientID, e.key, e.client.SessionID) {
		s.cleanSupersededEncoders(s.ctx, e.user.ID, e.client.ClientID, e.key, e.client.SessionID)
		return
	}
	s.endEntryPlayback(e, e.offset)
}

// endEntryPlayback reports the stop to the broker and stops this client's
// encoders for the title. The entry must already be removed and its owner
// lock held.
func (s *Server) endEntryPlayback(e playEntry, offset time.Duration) {
	user := e.user
	s.reportBrokerTimeline(s.ctx, &Request{User: &user, ClientID: e.client.ClientID, SessionID: e.client.SessionID}, e.key, offset, e.duration, "stopped", sanitizeSessionID(e.transcodeID))
	for _, id := range s.transcodes.forClient(e.user.ID, e.client.ClientID, e.key) {
		unlock, err := s.lockEncoder(s.ctx, id)
		if err != nil {
			return
		}
		if current, ok := s.transcodes.get(id); ok && current.userID == e.user.ID && current.clientID == e.client.ClientID && current.key == e.key {
			if s.transcoder() != nil {
				s.stopPlexHLS(id)
			}
			s.dropTranscode(id)
		}
		unlock()
	}
}

// ---------------------------------------------------------------------------
// Termination

// terminateEvent asks the node serving a session to end it.
type terminateEvent struct {
	Scope  string `json:"scope"` // "plex": a /status/sessions/terminate match; "playback": an owner stop by playback/live TV session ID
	ID     string `json:"id"`
	Reason string `json:"reason"`
	Node   string `json:"node,omitempty"` // the node believed to serve it (informational)
	// OffsetMS is the final position of a "stopped" forward.
	OffsetMS int64              `json:"offset,omitempty"`
	Item     frontend.RatingKey `json:"item,omitempty"`
}

// forwardStop hands a client's "stopped" timeline to the node that serves
// its session (the client reached this node instead).
func (c *clusterState) forwardStop(ctx context.Context, tid string, offset time.Duration, item frontend.RatingKey) {
	for _, e := range c.remoteEntries(ctx) {
		if e.id == tid && e.key == item {
			c.publish(topicTerminate, terminateEvent{Scope: "stopped", ID: tid, Node: e.node, OffsetMS: offset.Milliseconds(), Item: item})
			return
		}
	}
}

func (c *clusterState) onTerminate(msg []byte) {
	var ev terminateEvent
	if !c.remote(msg, &ev) {
		return
	}
	// Bus callbacks must not block: stopping touches transcoders.
	go func() {
		switch ev.Scope {
		case "plex":
			if c.s.terminateLocal(ev.ID, ev.Reason) {
				c.s.log.Info("ended stream at another node's request", "session", ev.ID)
			}
		case "playback":
			if rt := c.s.brokerRuntime(); rt != nil && rt.StopPlayback(context.Background(), ev.ID) {
				c.s.log.Info("ended stream at another node's request", "session", ev.ID)
			}
		case "stopped":
			c.s.endLocalSession(ev.ID, time.Duration(ev.OffsetMS)*time.Millisecond, ev.Item)
		}
	}()
}

// ---------------------------------------------------------------------------
// Notifications

type notifyEvent struct {
	UserID int64           `json:"u"`
	Type   string          `json:"t"`
	Data   json.RawMessage `json:"d"`
}

func (c *clusterState) shareNotification(msg notification, userID int64) {
	c.publish(topicNotify, notifyEvent{UserID: userID, Type: msg.typ, Data: json.RawMessage(msg.data)})
}

func (c *clusterState) onNotify(msg []byte) {
	var ev notifyEvent
	if !c.remote(msg, &ev) || ev.Type == "" {
		return
	}
	if ev.Type == "activity" {
		var root struct{ NotificationContainer model.NotificationContainer }
		if json.Unmarshal(ev.Data, &root) == nil {
			c.s.recordActivities(root.NotificationContainer, ev.UserID, c.s.now().Add(peerActivityTTL))
		}
	}
	c.s.notifier.deliver(newNotification(ev.Type, []byte(ev.Data)), ev.UserID)
}

// A separate topic keeps viewer-only frames away from peers that still
// interpret the general notification topic as also visible to the owner.
func (c *clusterState) onViewerNotify(msg []byte) {
	var ev notifyEvent
	if !c.remote(msg, &ev) || ev.Type != "timeline" || ev.UserID == 0 {
		return
	}
	c.s.notifier.deliverScoped(newNotification(ev.Type, []byte(ev.Data)), ev.UserID, true)
}

// ---------------------------------------------------------------------------
// Play queues

func (c *clusterState) onQueueChanged(msg []byte) {
	var ev queueEvent
	if !c.remote(msg, &ev) {
		return
	}
	c.s.queues.Forget(ev.ID)
}

type queueEvent struct {
	ID int64 `json:"id"`
}

func parseAddr(s string) netip.Addr {
	a, _ := netip.ParseAddr(s)
	return a
}

func (c *clusterState) queuePersistence() *frontend.PlayQueuePersistence {
	return &frontend.PlayQueuePersistence{DB: c.db, Counter: c.counter,
		Invalidate: func(id int64) { c.publish("invalidate:playqueue", queueEvent{ID: id}) },
		Warn:       c.warn, ExpireResult: func(err error) {
			if err != nil {
				c.expireFail.Fail(err)
			} else {
				c.expireFail.OK()
			}
		},
	}
}
