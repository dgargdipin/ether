package clusterplayback

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/remotetranscode"
)

func (r *Runtime) attachExecution(ctx context.Context, candidate maintenanceCandidate) error {
	id := candidate.fence.Session
	route, err := r.route(ctx, id)
	if err != nil {
		return err
	}
	record, err := r.o.Placement.Lookup(ctx, id)
	if err != nil || record.Fence != route.Fence || route.Fence != candidate.fence || !record.Authority || record.Retired || !r.stillCoordinates(ctx, candidate) {
		return ErrDenied
	}
	admission, err := r.readExecutionAdmission(ctx, route)
	if err != nil {
		return err
	}
	target := nodewire.Identity{Cluster: r.o.Self.Cluster, NodeID: route.Fence.Target.NodeID, Boot: route.Fence.Target.Boot}
	ep, tc, check, err := r.peer(ctx, target, WorkerPath)
	if err != nil {
		return err
	}
	adapter, err := remotetranscode.NewAdapter(remotetranscode.AdapterOptions{RequestHeaders: r.coordinatorHeaders(id, candidate.epoch), Capabilities: r.o.RemoteCapabilities, Endpoint: ep, Client: &http.Client{Transport: &http.Transport{TLSClientConfig: tc}}, RecheckServer: check, Capacity: 1, Decide: r.o.Decide, Assign: func(context.Context, core.HLSRequest) (remotetranscode.Assignment, error) {
		return remotetranscode.Assignment{}, ErrDenied
	}})
	if err != nil {
		return err
	}
	session, err := adapter.Attach(ctx, remoteIdentity(route))
	if err != nil {
		adapter.Close()
		return err
	}
	// Coordination adoption transfers the registry once. Media readers never do
	// this, and a repeated Stop must remain valid after the registry is removed.
	if !r.stillCoordinates(ctx, candidate) {
		adapter.Close()
		return ErrDenied
	}
	if _, err := r.o.DB.ExecContext(ctx, `UPDATE plex_sessions SET node_id=?,updated_at=? WHERE id=? AND active=1 AND broker_managed=1 AND EXISTS (SELECT 1 FROM clusterplayback_coordinators c JOIN placement_sessions p ON p.session=c.session AND p.generation=c.generation WHERE p.retired=0 AND c.session=? AND c.generation=? AND c.node=? AND c.boot=? AND c.epoch=? AND c.deadline>?)`, r.o.Self.NodeID, time.Now().UnixMilli(), id, id, candidate.fence.Generation, r.o.Self.NodeID, r.o.Self.Boot, candidate.epoch, time.Now().Add(r.o.ClockSkew).UnixMilli()); err != nil {
		adapter.Close()
		return err
	}
	x := &execution{epoch: candidate.epoch, adopted: true, route: route, reserved: true, adapter: adapter, session: session, retirement: session, done: make(chan struct{}), initial: &initialAdmission{route: route, request: cloneAdmissionRequest(admission.Request), commitmentIdentity: admission.Identity, commitment: admission.StartHash, hasCommitment: true}}
	if err := r.installAttachedExecution(id, x); err != nil {
		adapter.Close()
		return err
	}
	return nil
}

func (r *Runtime) installAttachedExecution(id string, x *execution) error {
	r.mu.Lock()
	old := r.executions[id]
	if r.closed || old != nil && (old.busy || old.epoch >= x.epoch) || old == nil && len(r.executions) >= r.o.HistoryCapacity {
		r.mu.Unlock()
		return ErrPending
	}
	if old == nil {
		r.executions[id] = x
		r.mu.Unlock()
		return nil
	}
	adapter := old.adapter
	if !old.retired {
		// Preserve existing retirement observers across an epoch change.
		x.done = old.done
		x.failed = old.failed
		if old.route.Fence == x.route.Fence || old.replacement != nil && old.replacement.route.Fence == x.route.Fence {
			x.stopping = old.stopping
		}
	}
	if !old.outputReleased {
		x.obsoleteOutput = old.obsoleteOutput
		if old.output != nil {
			x.obsoleteOutput = old.output.route.Fence.Generation
		}
	}
	if old.route == x.route && old.output != nil && !old.outputReleased && !old.retired {
		x.output = r.bufferedHandle(x.route, x.session, old.output.bufferedOutput)
		x.previous = old.previous
		if old.replacement != nil && !old.replacement.reserved {
			x.replacement = old.replacement
		}
		x.obsoleteOutput = 0
	}
	// Existing executionRetirement handles refer to this entry by pointer.
	// A fully retired execution keeps its own completed handles.
	if old.retired {
		r.executions[id] = x
	} else {
		*old = *x
	}
	r.mu.Unlock()
	if adapter != nil {
		adapter.Close()
	}
	return nil
}

// workerAuthenticate authenticates the actual certificate. Control requests
// require the coordinator lease; media observers require a server-role peer
// and are restricted to read operations by authorizeWorker. The primitive's
// execution identity retains its original controller boot.
func (r *Runtime) workerAuthenticate(q *http.Request) (string, error) {
	peer, err := r.o.Guard.Request(q)
	if err != nil {
		return "", err
	}
	// Authenticate cannot consume the bounded protocol body. The wrapper installs
	// the exact execution session in context after decoding a copy of that body.
	id, ok := q.Context().Value(workerSessionKey{}).(string)
	if !ok {
		return "", fmt.Errorf("%w: worker session context missing", ErrDenied)
	}
	if q.Header.Get(mediaReadHeader) == "1" && r.o.MemberRole(q.Context(), peer, config.RoleServer) == nil {
		route, err := r.route(q.Context(), id)
		return route.Fence.Controller.Boot, err
	}
	c, err := r.CurrentCoordinator(q.Context(), id)
	if err != nil {
		return "", fmt.Errorf("%w: coordinator lookup", ErrDenied)
	}
	if c.Identity != peer {
		return "", fmt.Errorf("%w: coordinator peer changed", ErrDenied)
	}
	if q.Header.Get(coordinatorEpochHeader) != strconv.FormatInt(c.Epoch, 10) {
		return "", fmt.Errorf("%w: coordinator epoch mismatch", ErrDenied)
	}
	if !c.Deadline.After(time.Now().Add(r.o.ClockSkew)) {
		return "", fmt.Errorf("%w: coordinator lease expired", ErrDenied)
	}
	if r.o.MemberRole(q.Context(), peer, config.RoleServer) != nil {
		return "", fmt.Errorf("%w: coordinator server membership", ErrDenied)
	}

	route, err := r.route(q.Context(), id)
	if err != nil {
		return "", err
	}
	return route.Fence.Controller.Boot, nil
}

type workerSessionKey struct{}
type workerAuthorityKey struct{}
type workerAuthority struct {
	readOnly bool
	peer     nodewire.Identity
	epoch    string
}

func (r *Runtime) workerHTTP(w http.ResponseWriter, q *http.Request) {
	peer, err := r.o.Guard.Request(q)
	if err != nil {
		http.Error(w, "denied", 401)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, q.Body, remotetranscode.MaxMessage))
	if err != nil {
		http.Error(w, "request", 400)
		return
	}
	var envelope struct{ Identity remotetranscode.Identity }
	if json.Unmarshal(raw, &envelope) != nil {
		http.Error(w, "request", 400)
		return
	}
	ctx := context.WithValue(q.Context(), workerAuthorityKey{}, workerAuthority{peer: peer, epoch: q.Header.Get(coordinatorEpochHeader), readOnly: q.Header.Get(mediaReadHeader) == "1"})
	clone := q.Clone(context.WithValue(ctx, workerSessionKey{}, envelope.Identity.Session))
	clone.Body = io.NopCloser(bytes.NewReader(raw))
	r.worker.ServeHTTP(w, clone)
}

// Source movement changes routing beneath the admitted execution. Only a
// recorded exact source-move chain can supply its historical admission.
func (r *Runtime) readExecutionAdmission(ctx context.Context, route Route) (admissionRecord, error) {
	if route.SourceGeneration == 0 {
		return r.readAdmission(ctx, route)
	}
	prior := r.sourceRoutes(ctx, route)
	if len(prior) != int(route.SourceGeneration) || len(prior) == 0 {
		return admissionRecord{}, ErrDenied
	}
	original := prior[0]
	if original.SourceGeneration != 0 || original.Fence != route.Fence || original.Viewer != route.Viewer || original.Revision != route.Revision {
		return admissionRecord{}, ErrDenied
	}
	return r.readAdmission(ctx, original)
}
