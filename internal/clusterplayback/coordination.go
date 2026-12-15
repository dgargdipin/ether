package clusterplayback

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/store"
)

// Coordinator is the mutable control-plane owner. Epoch fences coordination;
// neither Epoch nor Identity changes the immutable execution fence/generation.
type Coordinator struct {
	Identity nodewire.Identity
	Epoch    int64
	Deadline time.Time
}

func init() {
	store.Register("clusterplayback", 6, `
CREATE TABLE clusterplayback_coordinators (
 session TEXT PRIMARY KEY, generation BIGINT NOT NULL,
 node TEXT NOT NULL, boot TEXT NOT NULL, epoch BIGINT NOT NULL,
 deadline BIGINT NOT NULL);
CREATE TABLE clusterplayback_plex_bindings (
 session TEXT PRIMARY KEY, generation BIGINT NOT NULL, binding TEXT NOT NULL);
`)
}

// CurrentCoordinator resolves the current control owner independently of the
// execution controller retained in Route.Fence. Callers must not infer encoder
// replacement or retirement from a coordination deadline.
func (r *Runtime) CurrentCoordinator(ctx context.Context, id string) (Coordinator, error) {
	route, err := r.route(ctx, id)
	if err != nil {
		return Coordinator{}, err
	}
	var c Coordinator
	var generation, deadline int64
	err = r.o.DB.QueryRowContext(ctx, `SELECT generation,node,boot,epoch,deadline FROM clusterplayback_coordinators WHERE session=?`, id).Scan(&generation, &c.Identity.NodeID, &c.Identity.Boot, &c.Epoch, &deadline)
	if errors.Is(err, sql.ErrNoRows) {
		if route.Fence.Generation > 0 {
			return Coordinator{}, ErrPending
		}
		return Coordinator{Identity: nodewire.Identity{Cluster: r.o.Self.Cluster, NodeID: route.Fence.Controller.ID, Boot: route.Fence.Controller.Boot}}, nil
	}
	if err != nil {
		return Coordinator{}, err
	}
	if generation != route.Fence.Generation {
		return Coordinator{}, ErrPending
	}
	c.Identity.Cluster = r.o.Self.Cluster
	c.Deadline = time.UnixMilli(deadline)
	return c, nil
}

const coordinationLease = 2 * time.Second

func (r *Runtime) initializeCoordinator(ctx context.Context, tx *sql.Tx, route Route) error {
	if !r.clockReady() {
		return ErrDenied
	}
	if route.Fence.Generation <= 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO clusterplayback_coordinators(session,generation,node,boot,epoch,deadline) VALUES(?,?,?,?,1,?) ON CONFLICT(session) DO UPDATE SET generation=excluded.generation,node=excluded.node,boot=excluded.boot,epoch=clusterplayback_coordinators.epoch+1,deadline=excluded.deadline WHERE clusterplayback_coordinators.generation<excluded.generation`, route.Fence.Session, route.Fence.Generation, route.Fence.Controller.ID, route.Fence.Controller.Boot, time.Now().Add(coordinationLease+2*r.o.ClockSkew).UnixMilli())
	return err
}

func (r *Runtime) ownsCoordination(ctx context.Context, id string) bool {
	c, err := r.CurrentCoordinator(ctx, id)
	return err == nil && c.Identity == r.o.Self && c.Deadline.After(time.Now().Add(r.o.ClockSkew))
}

// MaintainCoordination performs only membership and SQL work. Source RPCs
// and adoption run on Tick and cannot hold the renewal lock.
func (r *Runtime) MaintainCoordination(ctx context.Context) error {
	return r.maintainCoordination(ctx, 0)
}

func (r *Runtime) maintainCoordination(ctx context.Context, maxPages int) error {
	if !r.clockReady() || !r.o.Roles.Has(config.RoleServer) || r.o.Eligible(ctx, r.o.Self, config.RoleServer) != nil || !r.coordinationSweep.TryLock() {
		return nil
	}
	defer r.coordinationSweep.Unlock()
	return r.sweepPlacements(ctx, maintainLease, &r.leaseCursor, maxPages, func(page []maintenanceCandidate, now time.Time) error {
		if !r.clockReady() {
			return ErrDenied
		}
		var renewals, takeovers []maintenanceCandidate
		for _, candidate := range page {
			switch {
			case !candidate.coordinatorPresent:
				if err := r.repairCoordinator(ctx, candidate, now); err != nil {
					return err
				}
			case candidate.deadline > now.Add(r.o.ClockSkew).UnixMilli():
				renewals = append(renewals, candidate)
			default:
				takeovers = append(takeovers, candidate)
			}
		}
		if err := r.updateCoordination(ctx, renewLease, renewals, now); err != nil {
			return err
		}
		return r.updateCoordination(ctx, takeOverLease, takeovers, now)
	})
}

func (r *Runtime) maintainCoordinators(ctx context.Context) error {
	if !r.clockReady() || !r.o.Roles.Has(config.RoleServer) || r.o.Eligible(ctx, r.o.Self, config.RoleServer) != nil {
		return nil
	}
	if err := r.maintainCoordination(ctx, 1); err != nil {
		return err
	}
	return r.sweepPlacements(ctx, attachOwner, &r.attachmentCursor, 1, func(page []maintenanceCandidate, _ time.Time) error {
		for _, candidate := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			id := candidate.fence.Session
			r.mu.Lock()
			x := r.executions[id]
			needs := x == nil || x.epoch != candidate.epoch
			r.mu.Unlock()
			if needs {
				_ = r.attachExecution(ctx, candidate)
			}
			r.attachmentCursor = candidate.key()
		}
		return ctx.Err()
	})
}

const coordinatorEpochHeader = "X-Ether-Coordinator-Epoch"

func (r *Runtime) coordinatorHeaders(id string, epoch int64) func(context.Context) (http.Header, error) {
	return func(ctx context.Context) (http.Header, error) {
		c, err := r.CurrentCoordinator(ctx, id)
		if err != nil || c.Identity != r.o.Self || c.Epoch != epoch || !c.Deadline.After(time.Now().Add(r.o.ClockSkew)) {
			return nil, ErrDenied
		}
		return http.Header{coordinatorEpochHeader: []string{strconv.FormatInt(epoch, 10)}}, nil
	}
}

func (r *Runtime) ownsExecution(ctx context.Context, x *execution) bool {
	c, err := r.CurrentCoordinator(ctx, x.route.Fence.Session)
	return err == nil && c.Identity == r.o.Self && c.Epoch == x.epoch && c.Deadline.After(time.Now().Add(r.o.ClockSkew))
}
