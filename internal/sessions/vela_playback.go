package sessions

import (
	"context"
	"encoding/json"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// VelaPlaybackBinding holds the two identities of a current Vela play. The
// source ID is for joining activity snapshots. The session and device IDs
// are the public identities used by the frontend event stream.
type VelaPlaybackBinding struct {
	SessionID string
	SourceID  string
	DeviceID  string
	ViewerID  int64
	Item      frontend.RatingKey
	Channel   string
	StartedAt time.Time
}

// VelaPlaybackBindings reads current bindings without restoring sessions or
// consulting the playback backends. The authenticated requester's delegated
// role determines scope even when they use the owner's viewer ID.
func (b *Broker) VelaPlaybackBindings(ctx context.Context, viewer *frontend.Viewer) ([]VelaPlaybackBinding, error) {
	if b == nil || viewer == nil || viewer.ID <= 0 {
		return nil, nil
	}
	owner := viewer.IsOwner && !viewer.Delegated
	if b.cluster != nil {
		live, err := b.cluster.node.LiveNodes(ctx)
		if err != nil {
			return nil, err
		}
		return b.cluster.store.velaPlaybackBindings(ctx, viewer.ID, owner, b.deps.Now().Add(-90*time.Second), live)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var bindings []VelaPlaybackBinding
	for _, s := range b.sessions {
		if s.public.Protocol != "vela" || s.queued || s.outgoing || s.public.Purpose == "preview" ||
			s.playID == "" || (!owner && s.public.ViewerID != viewer.ID) {
			continue
		}
		bindings = append(bindings, VelaPlaybackBinding{
			SessionID: s.public.ID, SourceID: s.playID, DeviceID: s.public.Device.ID,
			ViewerID: s.public.ViewerID, Item: s.public.Item, Channel: s.public.Channel, StartedAt: s.public.StartedAt,
		})
	}
	return bindings, nil
}

// Include this node in the same query as peers. The shared election can
// retire a local binding before its in-memory copy receives reconciliation.
func (c clusterStore) velaPlaybackBindings(ctx context.Context, viewer int64, owner bool, cutoff time.Time, live map[string]bool) ([]VelaPlaybackBinding, error) {
	query := `SELECT id,node_id,user_id,device_id,data FROM plex_sessions
		WHERE surface='vela' AND protocol='vela' AND broker_managed=1 AND active=1 AND updated_at>=?`
	args := []any{cutoff.UnixMilli()}
	if !owner {
		query += ` AND user_id=?`
		args = append(args, viewer)
	}
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var bindings []VelaPlaybackBinding
	for rows.Next() {
		var binding VelaPlaybackBinding
		var node, data string
		if err := rows.Scan(&binding.SessionID, &node, &binding.ViewerID, &binding.DeviceID, &data); err != nil {
			return nil, err
		}
		if node != c.node && live != nil && !live[node] {
			continue
		}
		var entry clusterEntry
		if json.Unmarshal([]byte(data), &entry) != nil || entry.ID != binding.SessionID ||
			entry.ViewerID != binding.ViewerID || entry.SourceID == "" {
			continue
		}
		binding.SourceID, binding.Item, binding.Channel, binding.StartedAt = entry.SourceID, entry.Item, entry.Channel, entry.StartedAt
		bindings = append(bindings, binding)
	}
	return bindings, rows.Err()
}
