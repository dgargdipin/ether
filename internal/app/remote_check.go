package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/google/uuid"
)

const (
	remoteCheckTTL       = 26 * time.Second
	plexCheckParticipant = "plex.tv"
	remoteCheckTopic     = "plex:check"
)

type remoteCheckResult struct {
	plextv.WANCheck
	Complete bool `json:"complete"`
}

func (a *App) checkRemoteAccess(ctx context.Context) (remoteCheckResult, error) {
	if a.registrar == nil || !a.cfg.Read().Server.NodeRoles.Has(config.RoleServer) {
		return remoteCheckResult{}, errors.New("remote access checks are unavailable")
	}
	if a.clustered() {
		return a.checkClusterRemoteAccess(ctx)
	}
	runCtx := a.registrar.RunContext()
	if runCtx == nil {
		return remoteCheckResult{}, errors.New("remote access checks are unavailable")
	}
	result := a.remoteCheck.DoChan("plex", func() (any, error) {
		ctx, cancel := context.WithTimeout(runCtx, remoteCheckTTL)
		defer cancel()
		plex := make(chan error, 1)
		go func() { plex <- a.registrar.CheckPlexReachability(ctx) }()
		a.registrar.CheckNodeReachability(ctx, true)
		complete := <-plex == nil && ctx.Err() == nil
		return remoteCheckResult{a.registrar.Status().WANCheck(), complete}, nil
	})
	select {
	case <-ctx.Done():
		return remoteCheckResult{}, ctx.Err()
	case checked := <-result:
		if checked.Err != nil {
			return remoteCheckResult{}, checked.Err
		}
		return checked.Val.(remoteCheckResult), nil
	}
}

// Lock the leadership record briefly so concurrent callers on different
// nodes join one job. Completed rows survive long enough for its callers
// to read the outcome even if the owner starts another check immediately.
func (a *App) beginClusterRemoteCheck(ctx context.Context) (string, int64, error) {
	nodes, err := a.cluster.Nodes(ctx)
	if err != nil {
		return "", 0, err
	}
	pending := []string{plexCheckParticipant}
	for _, node := range nodes {
		if node.Caps.Roles.Has(config.RoleServer) {
			pending = append(pending, node.ID)
		}
	}
	data, err := json.Marshal(pending)
	if err != nil {
		return "", 0, err
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return "", 0, err
	}
	defer tx.Rollback()
	var epoch int64
	if err := tx.QueryRowContext(ctx, `SELECT epoch FROM cluster_leader WHERE id=1 FOR UPDATE`).Scan(&epoch); err != nil {
		return "", 0, err
	}
	var id string
	err = tx.QueryRowContext(ctx, `SELECT id FROM cluster_plex_checks
WHERE epoch=? AND expires_at > CURRENT_TIMESTAMP AND pending <> '[]'`, epoch).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM cluster_plex_checks WHERE expires_at < CURRENT_TIMESTAMP - INTERVAL '1 minute'`); err != nil {
			return "", 0, err
		}
		id = uuid.NewString()
		_, err = tx.ExecContext(ctx, `INSERT INTO cluster_plex_checks(id, epoch, expires_at, pending)
VALUES (?, ?, CURRENT_TIMESTAMP + (? * INTERVAL '1 second'), ?)`, id, epoch, int64(remoteCheckTTL/time.Second), string(data))
	}
	if err != nil {
		return "", 0, err
	}
	return id, epoch, tx.Commit()
}

func (a *App) checkClusterRemoteAccess(ctx context.Context) (remoteCheckResult, error) {
	ctx, cancel := context.WithTimeout(ctx, remoteCheckTTL+2*time.Second)
	defer cancel()
	id, epoch, err := a.beginClusterRemoteCheck(ctx)
	if err != nil {
		return remoteCheckResult{}, err
	}
	// Polling also picks up requests if a bus subscriber missed the wake.
	_ = a.cluster.Publish(ctx, remoteCheckTopic, nil)
	t := time.NewTicker(300 * time.Millisecond)
	defer t.Stop()
	for {
		var finished, failed, expired, changedLeader bool
		err := a.db.QueryRowContext(ctx, `SELECT c.pending='[]', c.failed<>0, c.expires_at <= CURRENT_TIMESTAMP, c.epoch<>l.epoch
FROM cluster_plex_checks c CROSS JOIN cluster_leader l WHERE c.id=? AND c.epoch=? AND l.id=1`, id, epoch).
			Scan(&finished, &failed, &expired, &changedLeader)
		if err != nil {
			return remoteCheckResult{}, err
		}
		if finished || expired || changedLeader {
			check := a.registrar.NodeStatus(a.activePlexLeader()).WANCheck()
			return remoteCheckResult{check, finished && !failed && !changedLeader}, nil
		}
		select {
		case <-ctx.Done():
			return remoteCheckResult{}, ctx.Err()
		case <-t.C:
		}
	}
}

func (a *App) runClusterRemoteChecks(ctx context.Context, participant string, leaderEpoch int64, check func(context.Context) error, periodic func(context.Context)) {
	wake := make(chan struct{}, 1)
	defer a.cluster.Subscribe(remoteCheckTopic, func([]byte) {
		select {
		case wake <- struct{}{}:
		default:
		}
	})()
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	var attempted string
	var failed int
	for ctx.Err() == nil {
		var id string
		var remaining float64
		err := a.db.QueryRowContext(ctx, `SELECT c.id, EXTRACT(EPOCH FROM (c.expires_at - CURRENT_TIMESTAMP))::double precision
FROM cluster_plex_checks c JOIN cluster_leader l ON l.id=1 AND l.epoch=c.epoch
WHERE c.expires_at > CURRENT_TIMESTAMP AND jsonb_exists(c.pending::jsonb, ?) AND (?=0 OR c.epoch=?)`, participant, leaderEpoch, leaderEpoch).Scan(&id, &remaining)
		if err == nil {
			if id != attempted {
				attempted, failed = id, 0
				checkCtx, cancel := context.WithTimeout(ctx, time.Duration(remaining*float64(time.Second)))
				err := check(checkCtx)
				cancel()
				if err != nil {
					a.log.Debug("Plex reachability check", "participant", participant, "err", err)
					failed = 1
				}
			}
			if ctx.Err() == nil {
				_, err = a.db.ExecContext(ctx, `UPDATE cluster_plex_checks
SET pending=(pending::jsonb - CAST(? AS text))::text, failed=GREATEST(failed, ?)
WHERE id=? AND epoch=(SELECT epoch FROM cluster_leader WHERE id=1)`, participant, failed, id)
				if err != nil && ctx.Err() == nil {
					a.log.Debug("cluster: record remote access check", "err", err)
				}
			}
		}
		if periodic != nil {
			periodic(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-wake:
		}
	}
}
