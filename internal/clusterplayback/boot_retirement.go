package clusterplayback

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/nodewire"
)

// A different boot must be authenticated as a current role member. Missing or
// expired membership never proves process death. RemoveTarget is an explicit
// operator attestation of fencing, not membership pruning.
func (r *Runtime) retiredSourceBoot(ctx context.Context, old nodewire.Identity) error {
	var removed int
	if err := r.o.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM placement_removed_targets WHERE node=? AND boot=?`, old.NodeID, old.Boot).Scan(&removed); err != nil {
		return err
	}
	if removed > 0 {
		return nil
	}
	var boot string
	if err := r.o.DB.QueryRowContext(ctx, `SELECT incarnation FROM cluster_nodes WHERE id=?`, old.NodeID).Scan(&boot); err != nil {
		return err
	}
	if boot == "" || boot == old.Boot {
		return ErrPending
	}
	return r.o.MemberRole(ctx, nodewire.Identity{Cluster: old.Cluster, NodeID: old.NodeID, Boot: boot}, config.RoleSource)
}

// Worker process death covers the encoder and its local input gateway. Each
// source generation must independently prove death or exact joined retirement.
func (r *Runtime) sourcesAfterWorkerBoot(ctx context.Context, route Route, op string) error {
	prior := r.sourceRoutes(ctx, route)
	if len(prior) != int(route.SourceGeneration) {
		return ErrPending
	}
	for _, source := range append(prior, route) {
		if r.retiredSourceBoot(ctx, source.Source) == nil {
			continue
		}
		reply, err := r.sourceCall(ctx, source, sourceRequest{Op: op})
		if err != nil || !reply.Retired {
			return ErrPending
		}
	}
	return nil
}

func (r *Runtime) sealDeadBoot(ctx context.Context, route Route, candidate maintenanceCandidate) error {
	h, err := r.readOperationGate(ctx, operationKey{r.o.Self.Cluster, route.Fence.Session, route.Fence.Generation})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	} // no gate was ever published
	if err != nil {
		return err
	}
	if h.Gate.Binding.Route.Fence != route.Fence {
		return ErrDenied
	}
	if h.Gate.Seal != nil {
		return nil
	}
	_, err = r.mutateOperationGate(ctx, h.Gate.Binding, gateMutation{
		Seal: &operationSeal{Actor: r.o.Self, Reason: sealAuthorityLoss}, Coordinator: &candidate,
	})
	return err
}

func (r *Runtime) reconcileOrdinaryBootRetirements(ctx context.Context) error {
	if !r.o.Roles.Has(config.RoleServer) || r.o.MemberRole(ctx, r.o.Self, config.RoleServer) != nil {
		return nil
	}
	return r.sweepBootRetirements(ctx, retireBoot, &r.retirementCursor, r.reconcileBootRetirement)
}

func (r *Runtime) sweepBootRetirements(ctx context.Context, mode maintenanceMode, cursor *maintenanceKey, retire func(context.Context, maintenanceCandidate) error) error {
	return r.sweepPlacements(ctx, mode, cursor, 1, func(page []maintenanceCandidate, _ time.Time) error {
		var result error
		for _, candidate := range page {
			if err := ctx.Err(); err != nil {
				return errors.Join(result, err)
			}
			if err := retire(ctx, candidate); err != nil {
				result = errors.Join(result, err)
			}
			*cursor = candidate.key()
		}
		return result
	})
}

func (r *Runtime) reconcileBootRetirement(ctx context.Context, candidate maintenanceCandidate) error {
	if !candidate.routePresent {
		return r.retireUnpublished(ctx, candidate.fence)
	}
	id := candidate.fence.Session
	if !r.stillCoordinates(ctx, candidate) {
		return nil
	}
	route, err := r.route(ctx, id)
	if err != nil || route.Fence != candidate.fence || r.retiredWorkerBoot(ctx, route.Fence) != nil {
		return nil
	}
	record, err := r.o.Placement.Lookup(ctx, id)
	if err != nil || record.Retired || record.Fence != route.Fence {
		return nil
	}
	// Tick holds control across this decision and encoder supersession. A
	// dead boot proves the OLD process exited, not that the viewer stopped.
	// Never seal a recoverable current gate here: Supersede must seal it in
	// the same ledger transaction that publishes generation+1. Its displaced
	// claim can then retire independently on the next reconciliation.
	active, err := r.preserveDeadBootRecovery(ctx, route)
	if err != nil {
		return err
	}
	if active {
		return nil
	}
	if !r.stillCoordinates(ctx, candidate) {
		return nil
	}
	if err = r.sealDeadBoot(ctx, route, candidate); err != nil {
		return err
	}
	if r.sourcesAfterWorkerBoot(ctx, route, "retire") != nil {
		return nil
	}
	if !r.stillCoordinates(ctx, candidate) {
		return nil
	}
	// The placement verifier independently repeats these exact boot/source
	// checks; Retire then compares the full fence under the ledger lock.
	if err = r.o.Placement.Retire(ctx, route.Fence, "clusterplayback/authenticated-dead-boots"); err != nil {
		return err
	}
	var closeAdapter func()
	r.mu.Lock()
	local := r.executions[id]
	if local != nil && local.route.Fence == route.Fence && !local.retired {
		local.stopping, local.retired = true, true
		if local.done != nil {
			close(local.done)
		}
		if local.adapter != nil {
			closeAdapter = local.adapter.Close
		}
	}
	r.mu.Unlock()
	if closeAdapter != nil {
		closeAdapter()
	}
	slog.Info("retired playback capacity after authenticated boot replacement", "session", id, "generation", route.Fence.Generation, "worker", route.Fence.Target.NodeID, "worker_boot", route.Fence.Target.Boot, "source", route.Source.NodeID, "source_boot", route.Source.Boot)
	return nil
}

// Missing local memory (for example during coordinator takeover) cannot prove
// abandonment. Use durable admission to preserve a supported recovery plan until
// the coordinator can attach it. Cancellation is durable and wins against the
// recovery transaction's unsealed-gate CAS.
func (r *Runtime) preserveDeadBootRecovery(ctx context.Context, route Route) (bool, error) {
	h, err := r.readOperationGate(ctx, operationKey{r.o.Self.Cluster, route.Fence.Session, route.Fence.Generation})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if err == nil && h.Gate.Seal != nil && h.Gate.Seal.Reason == sealCancellation {
		return false, nil
	}
	r.mu.Lock()
	x := r.executions[route.Fence.Session]
	stopped := x != nil && x.route.Fence == route.Fence && (x.stopping || x.retired)
	localRecoverable := x != nil && !x.stopping && !x.retired && (x.localFallback != nil || (x.route.Fence == route.Fence && r.o.LocalRecovery != nil))
	r.mu.Unlock()
	if stopped {
		return false, nil
	}
	if localRecoverable {
		return true, nil
	}
	a, err := r.readExecutionAdmission(ctx, route)
	if err != nil {
		// Unknown admission is not evidence that the session is unrecoverable.
		return true, nil
	}
	return encoderRecoverySupported(a.Request, a.Route.Encoder), nil
}
