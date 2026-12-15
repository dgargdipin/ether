package clusterplayback

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/placement"
)

type maintenanceMode uint8

const (
	maintainLease maintenanceMode = iota
	attachOwner
	retireBoot
	retireDisplacedBoot
)

const maintenancePageSize = 128

// Even after the current generation retires, a displaced worker may still
// require the current coordinator to obtain its exact retirement receipt.
const placementNeedsCoordination = `(p.retired=0 OR EXISTS (SELECT 1 FROM placement_displaced d WHERE d.session=p.session))`
const currentCoordinator = `c.generation=p.generation`
const currentRoute = `t.generation=p.generation`

type maintenanceKey struct {
	session    string
	generation int64
}

type maintenanceCandidate struct {
	fence              placement.Fence
	epoch, deadline    int64
	coordinatorPresent bool
	routePresent       bool
	displacedRecord    string
}

func (c maintenanceCandidate) key() maintenanceKey {
	return maintenanceKey{session: c.fence.Session, generation: c.fence.Generation}
}

// Callers own their cursor. A timeout resumes at the last completed page (or
// item for RPC work). Reaching the end wraps on the next invocation.
func (r *Runtime) sweepPlacements(ctx context.Context, mode maintenanceMode, cursor *maintenanceKey, maxPages int, visit func([]maintenanceCandidate, time.Time) error) error {
	limit := maintenancePageSize
	switch mode {
	case retireBoot:
		if r.o.HistoryCapacity > 0 {
			limit = min(limit, r.o.HistoryCapacity)
		}
	case retireDisplacedBoot:
		limit = r.o.HistoryCapacity
		if limit <= 0 {
			return nil
		}
	}
	for page := 0; maxPages == 0 || page < maxPages; page++ {
		now := time.Now()
		candidates, err := r.placementPage(ctx, mode, *cursor, now, limit+1)
		if err != nil {
			return err
		}
		more := len(candidates) > limit
		if more {
			candidates = candidates[:limit]
		}
		if len(candidates) > 0 {
			if err := visit(candidates, now); err != nil {
				return err
			}
			*cursor = candidates[len(candidates)-1].key()
		}
		if !more {
			*cursor = maintenanceKey{}
			return nil
		}
	}
	return nil
}

func (r *Runtime) placementPage(ctx context.Context, mode maintenanceMode, after maintenanceKey, now time.Time, limit int) ([]maintenanceCandidate, error) {
	if mode == retireDisplacedBoot {
		return r.displacedPlacementPage(ctx, after, limit)
	}
	const owned = `c.node=? AND c.boot=? AND c.deadline>?`
	const missingCoordinator = `(c.generation IS NULL OR c.generation<p.generation)`
	local := []any{r.o.Self.NodeID, r.o.Self.Boot, now.Add(r.o.ClockSkew).UnixMilli()}
	args := []any{after.session}
	var filter string
	switch mode {
	case maintainLease:
		filter = placementNeedsCoordination + ` AND ` + currentRoute + ` AND ((` + currentCoordinator + ` AND ((` + owned + `) OR c.deadline<?)) OR ` + missingCoordinator + `)`
		args = append(args, local...)
		args = append(args, now.Add(-r.o.ClockSkew).UnixMilli())
	case attachOwner:
		filter = `p.retired=0 AND ` + currentRoute + ` AND ` + currentCoordinator + ` AND ` + owned
		args = append(args, local...)
	case retireBoot:
		filter = `p.retired=0 AND ((` + currentRoute + ` AND ` + currentCoordinator + ` AND ` + owned + ` AND (
			EXISTS (SELECT 1 FROM placement_removed_targets m WHERE m.node=p.node AND m.boot=p.boot)
			OR EXISTS (SELECT 1 FROM cluster_nodes n WHERE n.id=p.node AND n.incarnation<>p.boot)
			OR EXISTS (SELECT 1 FROM placement_targets w WHERE w.node=p.node AND w.boot<>p.boot)
		)) OR ((t.generation IS NULL OR t.generation<p.generation) AND ` + missingCoordinator + ` AND (
			EXISTS (SELECT 1 FROM cluster_nodes n WHERE n.id=p.controller AND n.incarnation<>p.controller_boot)
			OR EXISTS (SELECT 1 FROM clusterplayback_unpublished u WHERE u.session=p.session AND u.generation=p.generation)
		)))`
		args = append(args, local...)
	}
	args = append(args, limit)
	rows, err := r.o.DB.QueryContext(ctx, `SELECT p.session,p.generation,p.controller,p.controller_boot,p.node,p.boot,
		COALESCE(c.epoch,0),COALESCE(c.deadline,0),COALESCE(`+currentCoordinator+`,FALSE),COALESCE(`+currentRoute+`,FALSE)
		FROM placement_sessions p
		LEFT JOIN clusterplayback_coordinators c ON c.session=p.session
		LEFT JOIN clusterplayback_routes t ON t.session=p.session
		WHERE p.session>? AND `+filter+` ORDER BY p.session LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var page []maintenanceCandidate
	for rows.Next() {
		var candidate maintenanceCandidate
		f := &candidate.fence
		if err := rows.Scan(&f.Session, &f.Generation, &f.Controller.ID, &f.Controller.Boot, &f.Target.NodeID, &f.Target.Boot,
			&candidate.epoch, &candidate.deadline, &candidate.coordinatorPresent, &candidate.routePresent); err != nil {
			return nil, err
		}
		page = append(page, candidate)
	}
	return page, rows.Err()
}

func (r *Runtime) displacedPlacementPage(ctx context.Context, after maintenanceKey, limit int) ([]maintenanceCandidate, error) {
	rows, err := r.o.DB.QueryContext(ctx, `SELECT session,generation,record FROM placement_displaced
		WHERE (session,generation)>(?,?) ORDER BY session,generation LIMIT ?`, after.session, after.generation, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var page []maintenanceCandidate
	for rows.Next() {
		var candidate maintenanceCandidate
		if err := rows.Scan(&candidate.fence.Session, &candidate.fence.Generation, &candidate.displacedRecord); err != nil {
			return nil, err
		}
		page = append(page, candidate)
	}
	return page, rows.Err()
}

type leaseUpdate uint8

const (
	renewLease leaseUpdate = iota
	takeOverLease
)

// Compare the selected generation, epoch and deadline in one bounded write.
// Concurrent renewal, takeover, supersession and retirement invalidate the
// corresponding candidate without preventing the rest of the batch.
func (r *Runtime) updateCoordination(ctx context.Context, mode leaseUpdate, page []maintenanceCandidate, now time.Time) error {
	if len(page) == 0 {
		return nil
	}
	deadline := now.Add(coordinationLease + 2*r.o.ClockSkew).UnixMilli()
	set := `deadline=?`
	args := []any{deadline}
	if mode == takeOverLease {
		set += `, node=?, boot=?, epoch=epoch+1`
		args = append(args, r.o.Self.NodeID, r.o.Self.Boot)
	}
	values := strings.TrimSuffix(strings.Repeat("(?,?,?,?),", len(page)), ",")
	for _, candidate := range page {
		args = append(args, candidate.fence.Session, candidate.fence.Generation, candidate.epoch, candidate.deadline)
	}
	_, err := r.o.DB.ExecContext(ctx, `UPDATE clusterplayback_coordinators AS c SET `+set+
		` WHERE (session,generation,epoch,deadline) IN (`+values+`)
		AND EXISTS (SELECT 1 FROM placement_sessions p JOIN clusterplayback_routes t ON t.session=p.session AND `+currentRoute+`
			WHERE p.session=c.session AND `+currentCoordinator+` AND `+placementNeedsCoordination+`)`, args...)
	return err
}

// Repair the durable state left by older writers. Exact route bytes fence a
// concurrent route move, and the generation guard preserves a winning owner.
func (r *Runtime) repairCoordinator(ctx context.Context, candidate maintenanceCandidate, now time.Time) error {
	f := candidate.fence
	var raw string
	err := r.o.DB.QueryRowContext(ctx, `SELECT route FROM clusterplayback_routes WHERE session=? AND generation=?`, f.Session, f.Generation).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	route, err := decodeRoute(raw, f.Session)
	if err != nil || route.Fence != f {
		return nil
	}
	_, err = r.o.DB.ExecContext(ctx, `INSERT INTO clusterplayback_coordinators(session,generation,node,boot,epoch,deadline)
		SELECT p.session,p.generation,CAST(? AS TEXT),CAST(? AS TEXT),1,CAST(? AS BIGINT) FROM placement_sessions p
		JOIN clusterplayback_routes t ON t.session=p.session AND `+currentRoute+`
		WHERE p.session=? AND p.generation=? AND t.route=? AND `+placementNeedsCoordination+`
		ON CONFLICT(session) DO UPDATE SET generation=excluded.generation,node=excluded.node,boot=excluded.boot,
		epoch=clusterplayback_coordinators.epoch+1,deadline=excluded.deadline
		WHERE clusterplayback_coordinators.generation<excluded.generation`,
		r.o.Self.NodeID, r.o.Self.Boot, now.Add(coordinationLease+2*r.o.ClockSkew).UnixMilli(), f.Session, f.Generation, raw)
	return err
}

func (r *Runtime) stillCoordinates(ctx context.Context, candidate maintenanceCandidate) bool {
	var ok int
	return r.o.DB.QueryRowContext(ctx, `SELECT 1 FROM clusterplayback_coordinators c JOIN placement_sessions p
		ON p.session=c.session AND `+currentCoordinator+` WHERE p.retired=0 AND c.session=? AND c.generation=?
		AND c.epoch=? AND c.node=? AND c.boot=? AND c.deadline>?`, candidate.fence.Session, candidate.fence.Generation,
		candidate.epoch, r.o.Self.NodeID, r.o.Self.Boot, time.Now().Add(r.o.ClockSkew).UnixMilli()).Scan(&ok) == nil
}

// Lock the selected coordinator through gate sealing. Renewal of the same
// epoch may extend the deadline between selection and this write.
func (r *Runtime) lockRetirementCoordinator(ctx context.Context, tx *sql.Tx, candidate maintenanceCandidate) error {
	result, err := tx.ExecContext(ctx, `UPDATE clusterplayback_coordinators AS c SET deadline=c.deadline
		WHERE c.session=? AND c.generation=? AND c.epoch=? AND c.node=? AND c.boot=? AND c.deadline>?
		AND EXISTS (SELECT 1 FROM placement_sessions p WHERE p.session=c.session AND `+currentCoordinator+` AND p.retired=0)`,
		candidate.fence.Session, candidate.fence.Generation, candidate.epoch, r.o.Self.NodeID, r.o.Self.Boot,
		time.Now().Add(r.o.ClockSkew).UnixMilli())
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrDenied
	}
	return nil
}
