package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

const brokerStopTopic = "sessions:broker-stop"
const brokerReportTopic = "sessions:broker-report"
const brokerRetireTopic = "sessions:broker-retire"
const brokerOwnershipTopic = "sessions:ownership-changed"
const brokerHeartbeatOrigin = "session broker heartbeat"

type brokerCluster struct {
	store                clusterStore
	node                 clusterbus.Node
	broker               *Broker
	stop                 chan struct{}
	done                 chan struct{}
	unsubscribe          func()
	unsubscribeReport    func()
	unsubscribeRetire    func()
	unsubscribeOwnership func()
	kick                 chan struct{}
}

// A bus delivery is already targeted. It must not bounce between owner gates
// if the row moves again before the recipient processes it.
type forwardedBrokerControl struct{}

type remoteStop struct {
	Node, ID, DeviceID string
	SourceID           string
	ActorID            int64
	Protocol           frontend.Protocol
	Owner              bool
	Item               core.RatingKey
	DecisionStop       *frontend.StoppedDecisionSource `json:",omitempty"`
}

type remoteReport struct {
	Node, ID, DeviceID string
	ActorID            int64
	Protocol           frontend.Protocol
	Owner              bool
	Timeline           frontend.Timeline
	Item               core.RatingKey
}
type remoteRetired struct {
	ID       string
	ViewerID int64
	Protocol frontend.Protocol
	DeviceID string
	Item     core.RatingKey
}

func startBrokerCluster(b *Broker, db *sql.DB, node clusterbus.Node) (*brokerCluster, error) {
	c := &brokerCluster{store: clusterStore{db: db, node: node.NodeID(), policy: b.policy}, node: node, broker: b, stop: make(chan struct{}), done: make(chan struct{}), kick: make(chan struct{}, 1)}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	n, err := c.store.migrateEntries(ctx)
	if err == nil && n > 0 {
		slog.Info("sessions: converted stored broker snapshots", "rows", n)
	}
	if err == nil {
		err = c.store.cleanup(ctx)
	}
	cancel()
	if err != nil {
		return nil, err
	}
	c.unsubscribe = node.Subscribe(brokerStopTopic, c.receiveStop)
	c.unsubscribeReport = node.Subscribe(brokerReportTopic, c.receiveReport)
	c.unsubscribeRetire = node.Subscribe(brokerRetireTopic, c.receiveRetired)
	c.unsubscribeOwnership = node.Subscribe(brokerOwnershipTopic, func([]byte) {
		select {
		case c.kick <- struct{}{}:
		default:
		}
	})
	go c.heartbeat()
	return c, nil
}

func (c *brokerCluster) heartbeat() {
	defer close(c.done)
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-ticker.C:
		case <-c.kick:
		}
		{
			c.reconcile()
			c.broker.mu.Lock()
			ids := make([]string, 0, len(c.broker.sessions))
			var external []brokerSession
			for id, session := range c.broker.sessions {
				if c.broker.policy(session.public.Protocol).ExternalAdmission {
					external = append(external, *session)
					continue
				}
				ids = append(ids, id)
			}
			c.broker.mu.Unlock()
			ctx, cancel := context.WithTimeout(perftrace.WithOrigin(context.Background(), brokerHeartbeatOrigin), 5*time.Second)
			for _, id := range ids {
				if err := c.store.touch(ctx, id, c.broker.deps.Now()); err != nil && c.broker.deps.OnEventError != nil {
					c.broker.deps.OnEventError(err)
				}
			}
			if err := c.store.expire(ctx, c.broker.deps.Now().Add(-10*time.Minute)); err != nil && c.broker.deps.OnEventError != nil {
				c.broker.deps.OnEventError(err)
			}
			for i := range external {
				c.reconcileExternal(ctx, &external[i])
			}
			if err := c.store.expireExternal(ctx, c.broker.deps.Now().Add(-externalSessionIdle)); err != nil && c.broker.deps.OnEventError != nil {
				c.broker.deps.OnEventError(err)
			}
			cancel()
		}
	}
}

// Adoption moves the row to the new broker. The old owner's teardown is
// local and its node-scoped retirement cannot modify the adopted row.
func (c *brokerCluster) reconcileExternal(ctx context.Context, s *brokerSession) {
	b := c.broker
	unlock, ok := b.gates.TryAcquire(ownerGateKey(s.public.ViewerID, s.clientID))
	if !ok {
		// A long source transition can hold the owner gate across several
		// heartbeats. Refresh only an existing local row for a live source.
		if ps, exists := b.deps.Playback.Session(s.playID); exists && ps != nil && ps.Liveness != core.SessionLivenessStopped {
			if _, err := c.store.touchExternal(ctx, s.public.ID, b.deps.Now()); err != nil && b.deps.OnEventError != nil {
				b.deps.OnEventError(err)
			}
		}
		return
	}
	defer unlock()
	b.mu.Lock()
	current := b.sessions[s.public.ID]
	same := current != nil && current.playID == s.playID && current.public.StartedAt.Equal(s.public.StartedAt)
	b.mu.Unlock()
	if !same {
		return
	}
	retireEncoder := true
	localExecution := false
	if runtime, ok := b.deps.DistributedHLS.(interface {
		OwnsPlexExecution(id, playID string) bool
	}); ok {
		localExecution = runtime.OwnsPlexExecution(s.public.ID, s.playID)
		retireEncoder = localExecution || (b.canFallbackLocally() && !ownsDistributed(b.deps.DistributedHLS, s.public.ID))
	}
	var owned bool
	var err error
	if ps, exists := b.deps.Playback.Session(s.playID); exists && ps != nil && ps.Liveness != core.SessionLivenessStopped {
		owned, err = c.store.touchExternal(ctx, s.public.ID, b.deps.Now())
		// Another frontend can publish a decision under the same public ID.
		// Keep the preparation feeding this frontend's live execution.
		if err == nil && localExecution {
			return
		}
	}
	if err == nil && !owned {
		// Retire the old local preparation. A read replica's lookup by
		// public ID can resolve a different frontend's active encoder.
		err = b.stopSessionLocked(ctx, s, retireEncoder)
	}
	if err != nil && b.deps.OnEventError != nil {
		b.deps.OnEventError(err)
	}
}

func (c *brokerCluster) close() {
	c.unsubscribe()
	c.unsubscribeReport()
	c.unsubscribeRetire()
	c.unsubscribeOwnership()
	close(c.stop)
	<-c.done
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.store.cleanup(ctx); err != nil && c.broker.deps.OnEventError != nil {
		c.broker.deps.OnEventError(err)
	}
}

func (c *brokerCluster) ownershipChanged(ctx context.Context) {
	if err := c.node.Publish(ctx, brokerOwnershipTopic, nil); err != nil && c.broker.deps.OnEventError != nil {
		c.broker.deps.OnEventError(err)
	}
}

// Recheck the elected row while holding the existing owner gate; a losing
// node tears down only its own output and never sends Stop to the device.
func (c *brokerCluster) reconcile() {
	ctx, cancel := context.WithTimeout(perftrace.WithOrigin(context.Background(), brokerHeartbeatOrigin), 5*time.Second)
	defer cancel()
	rows, err := c.store.db.QueryContext(ctx, `SELECT id FROM plex_sessions WHERE node_id=? AND active IN (0,3) AND broker_managed=1`, c.store.node)
	if err != nil {
		if c.broker.deps.OnEventError != nil {
			c.broker.deps.OnEventError(err)
		}
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		if c.broker.deps.OnEventError != nil {
			c.broker.deps.OnEventError(err)
		}
		return
	}
	if len(ids) > 0 {
		// Allow an in-flight Open to return its local grant. The database
		// already suppresses timeline reports from these superseded rows.
		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-c.stop:
			timer.Stop()
			return
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
	for _, id := range ids {
		c.broker.mu.Lock()
		s := c.broker.sessions[id]
		if s != nil {
			copy := *s
			s = &copy
		}
		c.broker.mu.Unlock()
		if s == nil {
			continue
		}
		unlock, err := c.broker.gates.Acquire(ctx, fmt.Sprintf("broker/owner/%d/%s", s.public.ViewerID, s.clientID))
		if err != nil {
			continue
		}
		active, updated, err := c.store.brokerRowState(ctx, id)
		if err == nil && active == 0 {
			if err := c.broker.stopLocked(ctx, s); err != nil && c.broker.deps.OnEventError != nil {
				c.broker.deps.OnEventError(err)
			}
		}
		if err == nil && active == 3 && !s.outgoing {
			c.broker.adoptOutgoing(ctx, id, updated.Add(OutgoingHandover))
		}
		unlock()
	}
}

func (c *brokerCluster) announceRetired(ctx context.Context, s *brokerSession) {
	data, err := json.Marshal(remoteRetired{ID: s.public.ID, ViewerID: s.public.ViewerID, Protocol: s.public.Protocol, DeviceID: s.public.Device.ID, Item: s.public.Item})
	if err == nil {
		err = c.node.Publish(ctx, brokerRetireTopic, data)
	}
	if err != nil && c.broker.deps.OnEventError != nil {
		c.broker.deps.OnEventError(err)
	}
}
func (c *brokerCluster) receiveRetired(data []byte) {
	var r remoteRetired
	if json.Unmarshal(data, &r) != nil || r.ID == "" || r.ViewerID <= 0 || r.Protocol == "" || r.DeviceID == "" {
		return
	}
	c.broker.mu.Lock()
	defer c.broker.mu.Unlock()
	if len(c.broker.retired) >= 4096 {
		for key := range c.broker.retired {
			delete(c.broker.retired, key)
			break
		}
	}
	c.broker.retired[r.ID] = retiredSession{viewerID: r.ViewerID, protocol: r.Protocol, deviceID: r.DeviceID, item: r.Item, until: c.broker.deps.Now().Add(2 * time.Hour)}
}

func (c *brokerCluster) forwardReport(ctx context.Context, a frontend.SessionAccess, id string, timeline frontend.Timeline) error {
	if ctx.Value(forwardedBrokerControl{}) != nil {
		return nil
	}
	v, err := c.broker.viewer(ctx, a.Viewer)
	if err != nil {
		return err
	}
	owner := a.Owner && v.IsOwner && !v.Delegated
	if a.Owner && !owner {
		return core.ErrUnauthorized
	}
	remote, err := c.remote(ctx)
	if err != nil {
		return err
	}
	for _, r := range remote {
		if r.session.ID != id {
			continue
		}
		if !owner && (r.session.ViewerID != v.ID || r.session.Protocol != a.Protocol || a.Device.ID == "" || r.session.Device.ID != a.Device.ID) {
			return core.ErrUnauthorized
		}
		if a.Item != 0 && a.Item != r.session.Item {
			return nil
		}
		payload, err := json.Marshal(remoteReport{Node: r.node, ID: id, ActorID: v.ID, DeviceID: a.Device.ID, Protocol: a.Protocol, Owner: owner, Timeline: timeline, Item: a.Item})
		if err != nil {
			return err
		}
		return c.node.Publish(ctx, brokerReportTopic, payload)
	}
	// A just-stopped or superseded session may already be absent from the
	// shared table before its retirement event reaches this node. Treat late
	// reports as idempotent no-ops, as Stop already does.
	return nil
}

func (c *brokerCluster) receiveReport(payload []byte) {
	var msg remoteReport
	if json.Unmarshal(payload, &msg) != nil || msg.Node != c.node.NodeID() || msg.ActorID <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	actor, err := c.broker.deps.ActiveViewer(ctx, msg.ActorID)
	if err != nil || actor == nil {
		return
	}
	err = c.broker.Report(context.WithValue(ctx, forwardedBrokerControl{}, true), frontend.SessionAccess{Viewer: actor, Protocol: msg.Protocol, Device: core.Device{ID: msg.DeviceID}, Owner: msg.Owner, Item: msg.Item}, msg.ID, msg.Timeline)
	if err != nil && c.broker.deps.OnEventError != nil {
		c.broker.deps.OnEventError(err)
	}
}

func (c *brokerCluster) remote(ctx context.Context) ([]remoteSession, error) {
	live, err := c.node.LiveNodes(ctx)
	if err != nil {
		return nil, err
	}
	return c.store.list(ctx, c.broker.deps.Now().Add(-90*time.Second), live)
}

func (c *brokerCluster) receiveStop(payload []byte) {
	var msg remoteStop
	if json.Unmarshal(payload, &msg) != nil || msg.Node != c.node.NodeID() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// This internal bus command is sent only by the owner Activity callback.
	if msg.SourceID != "" {
		c.broker.StopPlayback(ctx, msg.SourceID)
		return
	}
	if msg.ActorID <= 0 {
		return
	}
	actor, err := c.broker.deps.ActiveViewer(ctx, msg.ActorID)
	if err != nil || actor == nil {
		return
	}
	if err := c.broker.Stop(context.WithValue(ctx, forwardedBrokerControl{}, true), frontend.SessionAccess{Viewer: actor, Protocol: msg.Protocol, Device: core.Device{ID: msg.DeviceID}, Owner: msg.Owner, Item: msg.Item, DecisionStop: msg.DecisionStop}, msg.ID); err != nil && c.broker.deps.OnEventError != nil {
		c.broker.deps.OnEventError(err)
	}
}

// HasRemotePlaybackOwner uses the same live-node and session expiry checks as
// broker control routing before a timeline can revive local activity.
func (b *Broker) HasRemotePlaybackOwner(ctx context.Context, viewer int64, device string, item core.RatingKey, protocol frontend.Protocol) (bool, error) {
	if b.cluster == nil {
		return false, nil
	}
	remote, err := b.cluster.remote(ctx)
	if err != nil {
		return false, err
	}
	for _, row := range remote {
		s := row.session
		if s.ViewerID == viewer && s.Device.ID == device && s.Item == item && s.Protocol == protocol {
			return true, nil
		}
	}
	return false, nil
}
