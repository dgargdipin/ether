// Package clusterplayback composes exact source authority and fenced HLS execution.
package clusterplayback

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/placement"
	"github.com/braedonsaunders/ether/internal/store"
)

var ErrDenied = errors.New("clusterplayback: denied")
var ErrPending = errors.New("clusterplayback: responsibility pending")

func init() {
	store.Register("clusterplayback", 1, `
CREATE TABLE clusterplayback_routes (session TEXT PRIMARY KEY, generation BIGINT NOT NULL, route TEXT NOT NULL);
`)
	store.Register("clusterplayback", 2, `
CREATE TABLE clusterplayback_preparation_receipts (
 cluster TEXT NOT NULL, source TEXT NOT NULL, source_boot TEXT NOT NULL,
 controller TEXT NOT NULL, controller_boot TEXT NOT NULL, operation_hash TEXT NOT NULL,
 receipt TEXT NOT NULL,
 PRIMARY KEY(cluster,source,source_boot,controller,controller_boot,operation_hash));
`)
	store.Register("clusterplayback", 5, `
CREATE TABLE clusterplayback_source_recovery (session TEXT NOT NULL, generation BIGINT NOT NULL, request TEXT NOT NULL, PRIMARY KEY(session,generation));
CREATE TABLE clusterplayback_source_moves (session TEXT NOT NULL, generation BIGINT NOT NULL, source_generation BIGINT NOT NULL, route TEXT NOT NULL, operation TEXT NOT NULL, PRIMARY KEY(session,generation,source_generation));
`)
}

type Route struct {
	// Encoder is the request-specific plan selected at placement, not node capability.
	Encoder          string `json:",omitempty"`
	SourceGeneration uint64
	Fence            placement.Fence
	Source           nodewire.Identity
	Viewer           int64
	PlayID, Revision string
}

func (r *Runtime) route(ctx context.Context, id string) (Route, error) {
	return readRoute(ctx, r.o.DB, id)
}

func readRoute(ctx context.Context, q store.Querier, id string) (Route, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT route FROM clusterplayback_routes WHERE session=?`, id).Scan(&raw)
	if err != nil {
		return Route{}, err
	}
	return decodeRoute(raw, id)
}

func decodeRoute(raw, id string) (Route, error) {
	var out Route
	if json.Unmarshal([]byte(raw), &out) != nil || out.Fence.Session != id {
		return Route{}, ErrDenied
	}
	return out, nil
}
func (r *Runtime) putRoute(ctx context.Context, route Route) error {
	b, e := json.Marshal(route)
	if e != nil {
		return e
	}
	tx, e := r.o.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if e = r.lockAdmissionHistory(ctx, tx); e != nil {
		return e
	}
	result, e := tx.ExecContext(ctx, `INSERT INTO clusterplayback_routes(session,generation,route,touched_at) SELECT CAST(? AS TEXT),CAST(? AS BIGINT),CAST(? AS TEXT),CAST(? AS BIGINT) WHERE NOT EXISTS (
		SELECT 1 FROM clusterplayback_unpublished WHERE session=? AND generation=?
	)
	AND (CAST(? AS BIGINT)=0 OR CAST(? AS BIGINT)>(SELECT generation_floor FROM placement_ledger WHERE id=1)
		OR EXISTS (SELECT 1 FROM placement_sessions WHERE session=? AND generation=?))
	ON CONFLICT(session) DO UPDATE SET generation=excluded.generation,route=excluded.route,touched_at=excluded.touched_at
	WHERE clusterplayback_routes.generation<excluded.generation`, route.Fence.Session, route.Fence.Generation, string(b), time.Now().UnixMilli(),
		route.Fence.Session, route.Fence.Generation, route.Fence.Generation, route.Fence.Generation, route.Fence.Session, route.Fence.Generation)
	if e != nil {
		return e
	}
	got, e := readRoute(ctx, tx, route.Fence.Session)
	if e != nil || (got != route && (got.Fence != route.Fence || got.SourceGeneration <= route.SourceGeneration)) {
		return ErrDenied
	}
	if e = r.initializeCoordinator(ctx, tx, route); e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	if changed, err := result.RowsAffected(); err == nil && changed > 0 {
		r.routeChanged(ctx, route.Fence.Session)
	}
	return nil
}

// Verifier is constructed before placement.New and bound once after NewRuntime.
// An unbound verifier denies retirement. There is no timeout-based release.
type Verifier struct{ runtime *Runtime }

func NewVerifier() *Verifier { return &Verifier{} }
func (v *Verifier) Bind(r *Runtime) error {
	if v.runtime != nil || r == nil {
		return ErrDenied
	}
	v.runtime = r
	return nil
}
func (v *Verifier) VerifyRetired(ctx context.Context, f placement.Fence, _ string) error {
	if v.runtime == nil {
		return ErrPending
	}
	return v.runtime.verifyRetired(ctx, f)
}

var _ placement.RetirementVerifier = (*Verifier)(nil)
