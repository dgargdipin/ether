package app

import (
	"context"
	"encoding/json"
	"time"

	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/remote"
)

// A snapshot is refreshed by the active registrar. Its epoch prevents a
// previous leader's results from resurfacing during a handover.
const remoteSnapshotTTL = 25 * time.Second

func (a *App) activePlexLeader() bool {
	epoch := a.cluster.Epoch()
	return epoch != 0 && epoch == a.plexRegistrarEpoch.Load()
}

// remoteSnapshot is the last status writeRemoteSnapshot stored, so an
// unchanged status is rewritten only to keep it inside remoteSnapshotTTL.
type remoteSnapshot struct {
	data  string
	epoch int64
	at    time.Time
}

func (a *App) writeRemoteSnapshot(ctx context.Context, epoch int64, last *remoteSnapshot) {
	st := a.registrar.Status()
	shared := plextv.Status{
		Presence: st.Presence, Listed: st.Listed, PublishedURIs: st.PublishedURIs,
		LastPublish: st.LastPublish, LastPublishError: st.LastPublishError, RegisterError: st.RegisterError,
		ResourceConnections: st.ResourceConnections, PlexPass: st.PlexPass, OwnerFeatures: st.OwnerFeatures,
		Friends: st.Friends, LastFriendSync: st.LastFriendSync, FriendSyncError: st.FriendSyncError,
		TokenDiagnostics: st.TokenDiagnostics, ServerTokenRequired: st.ServerTokenRequired, TokenRejected: st.TokenRejected,
		PlexReachable: st.PlexReachable, PlexReachableCheckedAt: st.PlexReachableCheckedAt,
	}
	data, err := json.Marshal(shared)
	if err != nil {
		return
	}
	// The status is sampled every 2 s; it is written when it changes, and
	// otherwise a third of the TTL after the last write, which keeps it
	// fresh for readers without a write per sample.
	now := time.Now()
	if last != nil && last.epoch == epoch && last.data == string(data) && now.Sub(last.at) < remoteSnapshotTTL/3 {
		return
	}
	_, err = a.db.ExecContext(ctx, `INSERT INTO cluster_plex_status(id, epoch, seen_at, status)
SELECT id, epoch, CURRENT_TIMESTAMP, ? FROM cluster_leader WHERE id=1 AND epoch=?
ON CONFLICT(id) DO UPDATE SET epoch=excluded.epoch, seen_at=excluded.seen_at, status=excluded.status
WHERE cluster_plex_status.epoch <= excluded.epoch`, string(data), epoch)
	if err != nil {
		if ctx.Err() == nil {
			a.log.Debug("cluster: write Plex status", "err", err)
		}
		return
	}
	if last != nil {
		*last = remoteSnapshot{data: string(data), epoch: epoch, at: now}
	}
}

func (a *App) remoteStatus(ctx context.Context) plextv.Status {
	if !a.clustered() {
		st := a.registrar.Status()
		st.ContainerOnly = remote.ContainerOnly(st.Connections)
		check := a.registrar.HealthCheck(st, false, true)
		st.HealthWAN = &check
		return st
	}
	var epoch int64
	var data []byte
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err := a.db.QueryRowContext(ctx, `SELECT s.epoch, s.status FROM cluster_plex_status s
JOIN cluster_leader l ON l.id=s.id AND l.epoch=s.epoch
WHERE s.id=1 AND s.seen_at >= CURRENT_TIMESTAMP - (? * INTERVAL '1 second')`, int64(remoteSnapshotTTL/time.Second)).Scan(&epoch, &data)
	leader := a.activePlexLeader()
	st := a.registrar.NodeStatus(leader && epoch == a.plexRegistrarEpoch.Load())
	st.ClusterStatus = "waiting"
	st.Presence = plextv.PresenceStatus{}
	st.Listed, st.PlexPass, st.TokenRejected, st.ServerTokenRequired = false, false, false, false
	st.PublishedURIs, st.ResourceConnections, st.OwnerFeatures, st.TokenDiagnostics = nil, nil, nil, nil
	st.LastPublish, st.LastFriendSync, st.PlexReachableCheckedAt = time.Time{}, time.Time{}, time.Time{}
	st.LastPublishError, st.RegisterError, st.FriendSyncError, st.PublicAddress = "", "", "", ""
	st.Friends, st.PlexReachable = 0, nil
	var shared plextv.Status
	if err == nil && json.Unmarshal(data, &shared) == nil {
		st.ClusterStatus = "ready"
		st.Presence, st.Listed, st.PublishedURIs = shared.Presence, shared.Listed, shared.PublishedURIs
		st.LastPublish, st.LastPublishError, st.RegisterError = shared.LastPublish, shared.LastPublishError, shared.RegisterError
		st.ResourceConnections, st.PlexPass, st.OwnerFeatures = shared.ResourceConnections, shared.PlexPass, shared.OwnerFeatures
		st.Friends, st.LastFriendSync, st.FriendSyncError = shared.Friends, shared.LastFriendSync, shared.FriendSyncError
		st.TokenDiagnostics, st.ServerTokenRequired, st.TokenRejected = shared.TokenDiagnostics, shared.ServerTokenRequired, shared.TokenRejected
		st.PlexReachable, st.PlexReachableCheckedAt = shared.PlexReachable, shared.PlexReachableCheckedAt
	}
	st.PublicAddress = st.NodeWAN.Address
	st.ContainerOnly = remote.ContainerOnly(st.Connections)
	check := a.registrar.HealthCheck(st, true, leader)
	st.HealthWAN = &check
	return st
}

func (a *App) runNodeReachability(ctx context.Context) {
	a.runClusterRemoteChecks(ctx, a.cluster.Self().ID, 0, func(ctx context.Context) error {
		a.registrar.CheckNodeReachability(ctx, true)
		return ctx.Err()
	}, func(ctx context.Context) {
		a.registrar.CheckNodeReachability(ctx, false)
	})
}
