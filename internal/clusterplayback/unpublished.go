package clusterplayback

import (
	"context"
	"database/sql"
	"errors"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/placement"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("clusterplayback", 11, `
CREATE TABLE clusterplayback_unpublished (
 session TEXT NOT NULL, generation BIGINT NOT NULL, PRIMARY KEY(session,generation));
`)
}

const unpublishedEvidence = "clusterplayback/sealed-before-publication"

func (r *Runtime) unpublishedSealed(ctx context.Context, f placement.Fence) bool {
	var found int
	return r.o.DB.QueryRowContext(ctx, `SELECT 1 FROM clusterplayback_unpublished u
		JOIN placement_sessions p ON p.session=u.session AND p.generation=u.generation
		WHERE p.session=? AND p.generation=? AND p.controller=? AND p.controller_boot=?
		AND p.node=? AND p.boot=?`, f.Session, f.Generation, f.Controller.ID, f.Controller.Boot, f.Target.NodeID, f.Target.Boot).Scan(&found) == nil
}

// Binding a source requires a published route. A worker also requires exact
// durable admission before Start. After authenticating the original controller's
// replacement, durably bar publication of this generation before releasing its
// reservation. Expiration and missing membership alone provide no evidence.
func (r *Runtime) retireUnpublished(ctx context.Context, f placement.Fence) error {
	if !r.unpublishedSealed(ctx, f) {
		var boot string
		err := r.o.DB.QueryRowContext(ctx, `SELECT incarnation FROM cluster_nodes WHERE id=?`, f.Controller.ID).Scan(&boot)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if boot == "" || boot == f.Controller.Boot || r.o.MemberRole(ctx, nodewire.Identity{
			Cluster: r.o.Self.Cluster, NodeID: f.Controller.ID, Boot: boot,
		}, config.RoleServer) != nil {
			return nil
		}
		sealed, err := r.sealUnpublished(ctx, f)
		if err != nil || !sealed {
			return err
		}
	}
	err := r.o.Placement.Retire(ctx, f, unpublishedEvidence)
	if errors.Is(err, placement.ErrFenced) {
		return nil
	}
	return err
}

func (r *Runtime) sealUnpublished(ctx context.Context, f placement.Fence) (bool, error) {
	tx, err := r.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// Publication and admission take this same transaction lock. The marker
	// survives a failed or interrupted Retire and makes the next pass safe.
	if err = r.lockAdmissionHistory(ctx, tx); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO clusterplayback_unpublished(session,generation)
		SELECT p.session,p.generation FROM placement_sessions p
		WHERE p.session=? AND p.generation=? AND p.controller=? AND p.controller_boot=? AND p.node=? AND p.boot=?
		AND p.retired=0 AND p.role=?
		AND NOT EXISTS (SELECT 1 FROM clusterplayback_routes t WHERE t.session=p.session AND t.generation>=p.generation)
		AND NOT EXISTS (SELECT 1 FROM clusterplayback_coordinators c WHERE c.session=p.session AND c.generation>=p.generation)
		AND NOT EXISTS (SELECT 1 FROM clusterplayback_admissions a WHERE a.cluster=? AND a.session=p.session AND a.generation=p.generation)
		AND NOT EXISTS (SELECT 1 FROM clusterplayback_operation_gates g WHERE g.cluster=? AND g.session=p.session AND g.generation=p.generation)
		ON CONFLICT(session,generation) DO NOTHING`, f.Session, f.Generation, f.Controller.ID, f.Controller.Boot,
		f.Target.NodeID, f.Target.Boot, config.RoleTranscode, r.o.Self.Cluster, r.o.Self.Cluster)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return count == 1 || r.unpublishedSealed(ctx, f), nil
}
