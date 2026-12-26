package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

const externalSessionIdle = 2 * time.Minute

// clusterStore uses historical table names with protocol-neutral content.
// Broker rows store protocol-neutral facts; native Plex rows are separate.
type clusterStore struct {
	db     *sql.DB
	node   string
	policy func(frontend.Protocol) core.SessionPolicy
}

// clusterEntry contains only the non-secret facts remote session readers need.
type clusterEntry struct {
	ID              string         `json:"id"`
	ViewerID        int64          `json:"viewerID"`
	Item            core.RatingKey `json:"item"`
	StartedAt       time.Time      `json:"startedAt"`
	SourceID        string         `json:"sourceID,omitempty"`
	Channel         string         `json:"channel,omitempty"`
	ClientSessionID string         `json:"clientSessionID,omitempty"`
	MultiviewGroup  string         `json:"multiviewGroup,omitempty"`
	MultiviewTile   int            `json:"multiviewTile,omitempty"`
}

func (c clusterStore) put(ctx context.Context, s frontend.Session, sourceID string, viewer core.Viewer, now time.Time) error {
	return c.putPlayback(ctx, s, sourceID, viewer, now, false)
}

func (c clusterStore) putPlayback(ctx context.Context, s frontend.Session, sourceID string, viewer core.Viewer, now time.Time, queued bool) error {
	var err error
	for attempt := 0; attempt < 8; attempt++ {
		err = c.putOnce(ctx, s, sourceID, viewer, now, queued)
		if err == nil || !retryElection(err) {
			return err
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 20 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return err
}

// retryElection covers uniqueness races, serialization failures, and SQLite
// writer contention. Other database failures are returned immediately.
func retryElection(err error) bool {
	var pg interface{ SQLState() string }
	if errors.As(err, &pg) {
		switch pg.SQLState() {
		case "23505", "40001", "40P01":
			return true
		}
	}
	var sqlite interface{ Code() int }
	if errors.As(err, &sqlite) {
		switch sqlite.Code() & 0xff {
		case 5, 6, 19:
			return true
		}
	}
	return false
}

func (c clusterStore) putOnce(ctx context.Context, s frontend.Session, sourceID string, viewer core.Viewer, now time.Time, queued bool) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var key int64
	if err := tx.QueryRowContext(ctx, `UPDATE plex_counters SET value=value+1 WHERE name='session_key' RETURNING value`).Scan(&key); err != nil {
		return err
	}
	// Persist neither a media grant nor credential.
	d := s.Device
	d.Client = ""
	mvGroup := ""
	mvTile := -1
	entry := clusterEntry{ID: s.ID, ViewerID: viewer.ID, Item: s.Item, StartedAt: s.StartedAt, SourceID: sourceID, Channel: s.Channel, ClientSessionID: s.ClientSessionID}
	if s.Multiview != nil && s.Multiview.GroupID != "" {
		mvGroup = s.Multiview.GroupID
		mvTile = s.Multiview.Tile
		entry.MultiviewGroup = mvGroup
		entry.MultiviewTile = mvTile
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	device, err := json.Marshal(d)
	if err != nil {
		return err
	}
	// Queued broker rows (active=2) can serve media beside the current item.
	active := 1
	// Raw range bindings are local to each broker. Each broker retires its
	// own replaced or idle files without interrupting reads on another node.
	external := c.policy != nil && c.policy(s.Protocol).ExternalAdmission
	if s.Protocol != "webdav" && !s.StaticRead && !external {
		if queued {
			active = 2
			if _, err = tx.ExecContext(ctx, `UPDATE plex_sessions SET active=0 WHERE active=2 AND user_id=? AND surface=? AND device_id=? AND protocol=?`, s.ViewerID, s.Protocol, d.ID, s.Protocol); err != nil {
				return err
			}
		} else if mvGroup == "" {
			if _, err = tx.ExecContext(ctx, `UPDATE plex_sessions SET active=0 WHERE active IN (1,2,3) AND user_id=? AND surface=? AND device_id=? AND protocol=?`, s.ViewerID, s.Protocol, d.ID, s.Protocol); err != nil {
				return err
			}
		} else {
			if _, err = tx.ExecContext(ctx, `UPDATE plex_sessions SET active=0 WHERE active IN (1,2,3) AND user_id=? AND surface=? AND device_id=? AND protocol=? AND (multiview_group<>? OR multiview_tile=?)`, s.ViewerID, s.Protocol, d.ID, s.Protocol, mvGroup, mvTile); err != nil {
				return err
			}
		}
	}
	managed := 1
	if external {
		managed = 0
		// Serialize with retirement before inspecting the previous incarnation.
		if _, err := tx.ExecContext(ctx, `UPDATE plex_sessions SET active=active WHERE id=?`, s.ID); err != nil {
			return err
		}
		var oldData, oldProtocol, oldDevice string
		var oldViewer, oldKey, updatedAt int64
		var oldActive, oldManaged int
		err := tx.QueryRowContext(ctx, `SELECT user_id,COALESCE(protocol,''),COALESCE(device_id,''),data,session_key,updated_at,active,broker_managed FROM plex_sessions WHERE id=?`, s.ID).Scan(&oldViewer, &oldProtocol, &oldDevice, &oldData, &oldKey, &updatedAt, &oldActive, &oldManaged)
		if err == nil {
			if oldManaged != 0 || oldViewer != s.ViewerID || oldProtocol != string(s.Protocol) || oldDevice != d.ID {
				return core.ErrUnauthorized
			}
			// Decision and start may arrive on different brokers. Keep the key
			// and start time only when adopting a still-current matching item.
			var old clusterEntry
			if oldActive == 1 && updatedAt >= now.Add(-externalSessionIdle).UnixMilli() &&
				json.Unmarshal([]byte(oldData), &old) == nil && old.ID == s.ID &&
				old.ViewerID == s.ViewerID && old.Item == s.Item && old.Channel == s.Channel {
				key = oldKey
				entry.StartedAt = old.StartedAt
				data, err = json.Marshal(entry)
				if err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE plex_sessions SET node_id=?,session_key=?,data=?,device_data=?,updated_at=?,active=1,report_sequence=NULL WHERE id=?`, c.node, key, string(data), string(device), now.UnixMilli(), s.ID); err != nil {
				return err
			}
			return tx.Commit()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	staticRead := 0
	if s.StaticRead {
		staticRead = 1
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO plex_sessions(id,node_id,user_id,session_key,data,updated_at,protocol,surface,device_id,device_data,active,broker_managed,multiview_group,multiview_tile,static_read) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, s.ID, c.node, s.ViewerID, key, string(data), now.UnixMilli(), s.Protocol, s.Protocol, d.ID, string(device), active, managed, mvGroup, mvTile, staticRead); err != nil {
		return err
	}
	return tx.Commit()
}

func (c clusterStore) retireOtherItems(ctx context.Context, viewerID int64, protocol frontend.Protocol, device string, item core.RatingKey) error {
	itemExpr := store.JSONInt(store.DialectOf(c.db), "data", "item")
	_, err := c.db.ExecContext(ctx, `UPDATE plex_sessions SET active=0
		WHERE active IN (1,2,3) AND user_id=? AND surface=? AND device_id=? AND protocol=?
		AND `+itemExpr+`<>?`, viewerID, protocol, device, protocol, item)
	return err
}

// promoteQueued elects the queued row and preserves only the local outgoing
// sessions that the broker will retire at the end of the handover.
func (c clusterStore) promoteQueued(ctx context.Context, s frontend.Session, outgoing []string, now time.Time) (bool, error) {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// Serialize election with putOnce, including an open on another node.
	if _, err := tx.ExecContext(ctx, `UPDATE plex_counters SET value=value WHERE name='session_key'`); err != nil {
		return false, err
	}
	var active int
	err = tx.QueryRowContext(ctx, `SELECT active FROM plex_sessions WHERE id=? AND node_id=? AND broker_managed=1`, s.ID, c.node).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || active != 2 {
		return false, err
	}
	// A queued item can open on another broker. Keep the former broker's
	// eligible item available until that broker observes the handover.
	rows, err := tx.QueryContext(ctx, `SELECT id,data FROM plex_sessions WHERE active=1 AND broker_managed=1 AND node_id<>? AND user_id=? AND surface=? AND device_id=? AND protocol=? AND multiview_group=''`, c.node, s.ViewerID, s.Protocol, s.Device.ID, s.Protocol)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var id, data string
		if err := rows.Scan(&id, &data); err != nil {
			rows.Close()
			return false, err
		}
		var entry clusterEntry
		if json.Unmarshal([]byte(data), &entry) == nil && entry.Channel == "" && entry.Item != s.Item {
			outgoing = append(outgoing, id)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	// Outgoing rows remain addressable during handover and release the
	// unique active-device slot before the queued row takes ownership.
	state := "0"
	var args []any
	if len(outgoing) > 0 {
		state = "CASE WHEN active=1 AND id IN (?" + strings.Repeat(",?", len(outgoing)-1) + ") THEN 3 ELSE 0 END"
		for _, id := range outgoing {
			args = append(args, id)
		}
	}
	query := "UPDATE plex_sessions SET active=" + state + `,updated_at=? WHERE active IN (1,2,3) AND user_id=? AND surface=? AND device_id=? AND protocol=? AND id<>?`
	args = append(args, now.UnixMilli(), s.ViewerID, s.Protocol, s.Device.ID, s.Protocol, s.ID)
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE plex_sessions SET active=1,updated_at=? WHERE id=? AND node_id=? AND active=2`, now.UnixMilli(), s.ID, c.node); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (c clusterStore) updateSource(ctx context.Context, s frontend.Session, sourceID string, viewer core.Viewer, now time.Time) error {
	entry := clusterEntry{ID: s.ID, ViewerID: viewer.ID, Item: s.Item, StartedAt: s.StartedAt, SourceID: sourceID, Channel: s.Channel, ClientSessionID: s.ClientSessionID}
	if s.Multiview != nil && s.Multiview.GroupID != "" {
		entry.MultiviewGroup = s.Multiview.GroupID
		entry.MultiviewTile = s.Multiview.Tile
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	_, err = c.db.ExecContext(ctx, `UPDATE plex_sessions SET data=?, updated_at=? WHERE id=? AND node_id=? AND protocol IS NOT NULL AND active IN (1,2)`, string(data), now.UnixMilli(), s.ID, c.node)
	return err
}

// cleanup leaves native Plex tracker snapshots to the protocol adapter.
func (c clusterStore) cleanup(ctx context.Context) error {
	if _, err := c.db.ExecContext(ctx, `DELETE FROM plex_sessions WHERE node_id=? AND broker_managed=1`, c.node); err != nil {
		return err
	}
	_, err := c.db.ExecContext(ctx, `UPDATE plex_sessions SET active=0 WHERE node_id=? AND broker_managed=0 AND surface IS NOT NULL AND active=1`, c.node)
	return err
}

// expire and expireExternal read before they write: the heartbeat calls
// them every 15 s, and an idle cluster has nothing to expire.
func (c clusterStore) expire(ctx context.Context, cutoff time.Time) error {
	var due bool
	if err := c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plex_sessions WHERE broker_managed=1 AND updated_at<?)`, cutoff.UnixMilli()).Scan(&due); err != nil || !due {
		return err
	}
	_, err := c.db.ExecContext(ctx, `DELETE FROM plex_sessions WHERE broker_managed=1 AND updated_at<?`, cutoff.UnixMilli())
	return err
}

func (c clusterStore) expireExternal(ctx context.Context, cutoff time.Time) error {
	var due bool
	if err := c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plex_sessions WHERE broker_managed=0 AND surface IS NOT NULL AND active=1 AND updated_at<?)`, cutoff.UnixMilli()).Scan(&due); err != nil || !due {
		return err
	}
	_, err := c.db.ExecContext(ctx, `UPDATE plex_sessions SET active=0 WHERE broker_managed=0 AND surface IS NOT NULL AND active=1 AND updated_at<?`, cutoff.UnixMilli())
	return err
}

func (c clusterStore) remove(ctx context.Context, id string) error {
	if _, err := c.db.ExecContext(ctx, `UPDATE plex_sessions SET active=0 WHERE id=? AND node_id=? AND broker_managed=0 AND surface IS NOT NULL AND active=1`, id, c.node); err != nil {
		return err
	}
	_, err := c.db.ExecContext(ctx, `DELETE FROM plex_sessions WHERE id=? AND node_id=? AND broker_managed=1`, id, c.node)
	return err
}

func (c clusterStore) touch(ctx context.Context, id string, now time.Time) error {
	_, err := c.db.ExecContext(ctx, `UPDATE plex_sessions SET updated_at=? WHERE id=? AND node_id=? AND protocol IS NOT NULL AND active IN (1,2)`, now.UnixMilli(), id, c.node)
	return err
}

func (c clusterStore) active(ctx context.Context, id string) (bool, error) {
	state, _, err := c.brokerRowState(ctx, id)
	return state == 1, err
}

func (c clusterStore) brokerRowState(ctx context.Context, id string) (int, time.Time, error) {
	var active int
	var updated int64
	err := c.db.QueryRowContext(ctx, `SELECT active,updated_at FROM plex_sessions WHERE id=? AND node_id=? AND broker_managed=1`, id, c.node).Scan(&active, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return -1, time.Time{}, nil
	}
	return active, time.UnixMilli(updated), err
}

func (c clusterStore) current(ctx context.Context, id string) (bool, error) {
	var active int
	err := c.db.QueryRowContext(ctx, `SELECT active FROM plex_sessions WHERE id=? AND broker_managed=1`, id).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return active == 1 || active == 2 || active == 3, err
}

func (c clusterStore) touchExternal(ctx context.Context, id string, now time.Time) (bool, error) {
	result, err := c.db.ExecContext(ctx, `UPDATE plex_sessions SET updated_at=? WHERE id=? AND node_id=? AND broker_managed=0 AND surface IS NOT NULL AND active=1`, now.UnixMilli(), id, c.node)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (c clusterStore) ownsExternal(ctx context.Context, id string) (bool, error) {
	var owned bool
	err := c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plex_sessions WHERE id=? AND node_id=? AND broker_managed=0 AND surface IS NOT NULL AND active=1)`, id, c.node).Scan(&owned)
	return owned, err
}

type remoteSession struct {
	session  frontend.Session
	node     string
	sourceID string
}

func (c clusterStore) list(ctx context.Context, cutoff time.Time, live map[string]bool) ([]remoteSession, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT node_id,user_id,data,protocol,device_data,static_read FROM plex_sessions WHERE node_id<>? AND protocol IS NOT NULL AND active IN (1,2,3) AND updated_at>=?`, c.node, cutoff.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []remoteSession
	for rows.Next() {
		var node, data, protocol string
		var device sql.NullString
		var viewer int64
		var staticRead int
		if err := rows.Scan(&node, &viewer, &data, &protocol, &device, &staticRead); err != nil {
			return nil, err
		}
		if live != nil && !live[node] {
			continue
		}
		var e clusterEntry
		var d core.Device
		if json.Unmarshal([]byte(data), &e) != nil || !device.Valid || json.Unmarshal([]byte(device.String), &d) != nil || e.ID == "" || e.ViewerID != viewer {
			continue
		}
		d.Client = ""
		sess := frontend.Session{StaticRead: staticRead != 0, ID: e.ID, ViewerID: viewer, Protocol: frontend.Protocol(protocol), Item: e.Item, Channel: e.Channel, ClientSessionID: e.ClientSessionID, Device: d, StartedAt: e.StartedAt}
		if e.MultiviewGroup != "" {
			sess.Multiview = &frontend.MultiviewTarget{GroupID: e.MultiviewGroup, Tile: e.MultiviewTile}
		}
		out = append(out, remoteSession{node: node, sourceID: e.SourceID, session: sess})
	}
	return out, rows.Err()
}

// migrateEntries converts pre-v0.3.4 broker snapshots atomically at startup.
// Native Plex snapshots (surface IS NULL) remain owned by the Plex protocol.
func (c clusterStore) migrateEntries(ctx context.Context) (int, error) {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT id,user_id,data FROM plex_sessions WHERE surface IS NOT NULL")
	if err != nil {
		return 0, err
	}
	type record struct {
		id     string
		viewer int64
		raw    string
	}
	var all []record
	for rows.Next() {
		var r record
		if err := rows.Scan(&r.id, &r.viewer, &r.raw); err != nil {
			rows.Close()
			return 0, err
		}
		all = append(all, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	changed := 0
	for _, r := range all {
		var probe map[string]json.RawMessage
		if err := json.Unmarshal([]byte(r.raw), &probe); err != nil {
			return 0, err
		}
		if _, current := probe["viewerID"]; current {
			continue
		}
		// Only this converter knows the retired snapshot shape.
		var old struct {
			ID                                 string
			User                               struct{ ID int64 }
			Key                                core.RatingKey
			StartedAt                          time.Time
			SourceID, Channel, ClientSessionID string
		}
		if err := json.Unmarshal([]byte(r.raw), &old); err != nil {
			return 0, err
		}
		if old.ID != r.id || old.User.ID != r.viewer {
			return 0, errors.New("invalid stored broker session identity")
		}
		raw, err := json.Marshal(clusterEntry{ID: r.id, ViewerID: r.viewer, Item: old.Key, StartedAt: old.StartedAt, SourceID: old.SourceID, Channel: old.Channel, ClientSessionID: old.ClientSessionID})
		if err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE plex_sessions SET data=? WHERE id=? AND data=?", string(raw), r.id, r.raw); err != nil {
			return 0, err
		}
		changed++
	}
	return changed, tx.Commit()
}
