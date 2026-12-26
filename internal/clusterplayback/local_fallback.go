package clusterplayback

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nodeauthority"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/placement"
)

// LocalRecovery starts a local replacement encoder on a full-server node
// when a remote transcode worker is lost mid-stream and no other remote
// worker can take over. Nil on specialist server nodes.
type LocalRecovery interface {
	StartLocalRecovery(ctx context.Context, playID string, q core.HLSRequest) (core.HLSSession, error)
}

var errLocalFallbackActive = errors.New("clusterplayback: local fallback active")

type retiredToken struct{}

func (retiredToken) EncoderDone() <-chan struct{} { return alreadyDone }
func (retiredToken) EncoderErr() error            { return nil }

func (r *Runtime) hasLocalFallbackConfig() bool {
	return r != nil && r.o.LocalRecovery != nil
}

// hasActiveLocalFallback reports whether this node currently owns id via an
// active, non-stopping local fallback execution (after remote worker loss).
func (r *Runtime) hasActiveLocalFallback(id string) bool {
	if r == nil || id == "" {
		return false
	}
	r.mu.Lock()
	x := r.executions[id]
	ok := !r.closed && x != nil && x.localFallback != nil && !x.stopping && !x.retired && !x.abandonedForLocal
	r.mu.Unlock()
	return ok
}

// isLocalFallbackExecution reports whether id has transitioned to local
// fallback on this node (even if Stop has already marked it stopping).
func (r *Runtime) isLocalFallbackExecution(id string) bool {
	if r == nil || id == "" {
		return false
	}
	r.mu.Lock()
	x := r.executions[id]
	ok := !r.closed && x != nil && x.localFallback != nil && !x.abandonedForLocal
	r.mu.Unlock()
	return ok
}

// isExecutionActive reports whether id is an active, non-stopping execution on
// this controller.
func (r *Runtime) isExecutionActive(id string) bool {
	if r == nil || id == "" {
		return false
	}
	r.mu.Lock()
	x := r.executions[id]
	ok := !r.closed && x != nil && !x.stopping && !x.retired && !x.abandonedForLocal
	r.mu.Unlock()
	return ok
}

// AbandonForLocalFallback relinquishes public ownership of id on a full-server
// node after a failed remote start so the local transcoder can own the session,
// while still marking any post-reserve placement fence stopping so Tick retires
// it cleanly without leaking remote worker capacity.
func (r *Runtime) AbandonForLocalFallback(id string) {
	r.mu.Lock()
	x := r.executions[id]
	var reserved bool
	var local core.HLSSession
	if x != nil {
		x.abandonedForLocal = true
		x.stopping = true
		reserved = x.reserved || x.reservePending
		if x.localFallback != nil && !x.localFallbackClosed {
			x.localFallbackClosed = true
			local = x.localFallback
		}
	}
	r.mu.Unlock()
	if local != nil {
		retireLocalFallbackSession(local)
	}
	if reserved {
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		r.stop(ctx, id)
	}
}

// OwnsPublicSession reports whether this Runtime currently owns the public
// session id. Sessions abandoned for local fallback return false so broker
// serving and stopping route directly to the local transcoder.
func (r *Runtime) OwnsPublicSession(id string) bool {
	r.mu.Lock()
	x := r.executions[id]
	if x != nil {
		owned := !x.abandonedForLocal && !x.retired
		r.mu.Unlock()
		return owned
	}
	hasLocal := r.hasLocalFallbackConfig()
	r.mu.Unlock()
	if hasLocal {
		return false
	}
	return r.Allocated(id)
}

func retireLocalFallbackSession(s core.HLSSession) {
	if s == nil {
		return
	}
	// RetireEncoder only seals the encoder lifetime barrier; Close actually
	// stops the local transcoder session and releases its EncoderInputLease.
	if owned, ok := s.(core.OwnedEncoderSession); ok {
		_ = owned.RetireEncoder()
	}
	_ = s.Close()
}

// finishLocalFallbackRetirement closes x.done as soon as a stopped local
// fallback encoder finishes draining (releasing its EncoderInputLease), so
// Broker.Stop does not have to wait for the next 1s Tick cycle to retire the
// playback source and mark the play row ended.
func (r *Runtime) finishLocalFallbackRetirement(sessionID string, local core.HLSSession) {
	if r == nil || sessionID == "" {
		return
	}
	var done <-chan struct{}
	if owned, ok := local.(core.OwnedEncoderSession); ok {
		if ret := owned.EncoderRetirement(); ret != nil {
			done = ret.EncoderDone()
		}
	}
	complete := func() {
		r.mu.Lock()
		current := r.executions[sessionID]
		if current == nil || !current.stopping || current.localFallback == nil || current.localRecoverDone != nil {
			r.mu.Unlock()
			return
		}
		alreadyRetired := current.retired
		if !current.retired {
			current.retired = true
			if current.done != nil {
				close(current.done)
			}
		}
		hasOutput := current.hasOutput()
		fence := current.route.Fence
		r.mu.Unlock()
		if !alreadyRetired {
			if hasOutput {
				_ = r.closeRetiredOutput(fence.Session, fence)
			}
			r.markLocalSourcesRetiring(&execution{route: Route{Fence: fence}})
		}
	}
	if done == nil {
		complete()
		return
	}
	select {
	case <-done:
		complete()
	default:
		go func() {
			<-done
			complete()
		}()
	}
}

// acquireEncoderRecoveryLock serializes remote/local encoder recovery for one
// execution so concurrent Tick probes, preemption notifications, and on-demand
// segment requests never race inside recoverEncoder.
func (r *Runtime) acquireEncoderRecoveryLock(ctx context.Context, sessionID string) (func(), bool, error) {
	for {
		r.mu.Lock()
		x := r.executions[sessionID]
		if x == nil || x.stopping || x.retired || x.abandonedForLocal || r.closed {
			r.mu.Unlock()
			return nil, false, ErrDenied
		}
		if x.localFallback != nil {
			r.mu.Unlock()
			return nil, true, nil
		}
		if x.encoderRecoverDone != nil {
			wait := x.encoderRecoverDone
			r.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
		done := make(chan struct{})
		x.encoderRecoverDone = done
		r.mu.Unlock()
		return func() {
			r.mu.Lock()
			if current := r.executions[sessionID]; current != nil && current.encoderRecoverDone == done {
				current.encoderRecoverDone = nil
			}
			r.mu.Unlock()
			close(done)
		}, false, nil
	}
}

// acquireLocalRecoveryLock serializes local recovery for one execution so
// concurrent Tick probes and viewer segment requests share a single
// StartLocalRecovery call. It returns (doneFn, alreadyRecovered, err).
func (r *Runtime) acquireLocalRecoveryLock(ctx context.Context, sessionID string) (func(), bool, error) {
	for {
		r.mu.Lock()
		x := r.executions[sessionID]
		if x == nil || x.stopping || x.retired || x.abandonedForLocal || r.closed {
			r.mu.Unlock()
			return nil, false, ErrDenied
		}
		if x.localFallback != nil {
			r.mu.Unlock()
			return nil, true, nil
		}
		if x.localRecoverDone != nil {
			wait := x.localRecoverDone
			r.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
		done := make(chan struct{})
		x.localRecoverDone = done
		r.mu.Unlock()
		return func() {
			r.mu.Lock()
			if current := r.executions[sessionID]; current != nil && current.localRecoverDone == done {
				current.localRecoverDone = nil
			}
			r.mu.Unlock()
			close(done)
		}, false, nil
	}
}

// recoverSessionNow triggers immediate recovery for an active remote execution
// when a preemption notification arrives or a segment/playlist request observes
// a closed/failed remote worker. When force is false, it probes the worker
// first so transient 503s on a healthy worker do not trigger spurious failover.
func (r *Runtime) recoverSessionNow(ctx context.Context, sessionID string, force bool) error {
	if r == nil || sessionID == "" {
		return ErrDenied
	}
	r.mu.Lock()
	x := r.executions[sessionID]
	if r.closed || x == nil || x.stopping || x.retired || x.abandonedForLocal {
		r.mu.Unlock()
		return ErrDenied
	}
	if x.localFallback != nil {
		r.mu.Unlock()
		return nil
	}
	if x.initial == nil {
		r.mu.Unlock()
		return ErrDenied
	}
	view := *x
	isBuffered := x.output != nil && !x.output.isUnbuffered() && encoderRecoverySupported(x.initial.request, x.route.Encoder)
	r.mu.Unlock()

	if !force {
		if view.session == nil {
			return ErrPending
		}
		detector, probeErr := r.probeEncoder(ctx, &view)
		if probeErr == nil {
			return nil
		}
		if detector != "worker-boot-replaced" && detector != "encoder-retired" && detector != "status-denied" && detector != "status-unreachable" {
			return probeErr
		}
	}

	r.mu.Lock()
	if current := r.executions[sessionID]; current != nil && current.failedSince.IsZero() {
		current.failedSince = time.Now()
	}
	r.mu.Unlock()

	if isBuffered {
		return r.recoverEncoder(ctx, &view)
	}
	if r.o.LocalRecovery != nil {
		return r.recoverUnbufferedLocally(ctx, &view)
	}
	return ErrNoEligibleTarget
}

// NotifyEncoderPreempted asynchronously notifies the controller coordinating
// sessionID that this worker preempted its remote encode, so the controller
// can begin recovery immediately instead of waiting for its next Tick probe.
func (r *Runtime) NotifyEncoderPreempted(sessionID string) {
	if r == nil || sessionID == "" {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	var rt Route
	var found bool
	for id, in := range r.inputs {
		if id.Session == sessionID && (!found || in.route.Fence.Generation > rt.Fence.Generation) {
			rt = in.route
			found = true
		}
	}
	r.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if !found {
			var err error
			rt, err = r.route(ctx, sessionID)
			if err != nil {
				return
			}
		}
		if rt.Fence.Target.NodeID != r.o.Self.NodeID || rt.Fence.Target.Boot != r.o.Self.Boot {
			return
		}
		controller := nodewire.Identity{
			Cluster: r.o.Self.Cluster,
			NodeID:  rt.Fence.Controller.ID,
			Boot:    rt.Fence.Controller.Boot,
		}
		if c, err := r.CurrentCoordinator(ctx, sessionID); err == nil && c.Identity.NodeID != "" {
			controller = c.Identity
		}
		if controller.NodeID == "" || controller == r.o.Self {
			return
		}
		if err := r.notifyControllerPreempted(ctx, controller, rt); err != nil {
			slog.Debug("encoder preemption notification failed", "session", sessionID, "controller", controller.NodeID, "err", err)
		}
	}()
}

func (r *Runtime) notifyControllerPreempted(ctx context.Context, controller nodewire.Identity, rt Route) error {
	c, ep, err := r.controlClient(ctx, controller)
	if err != nil {
		return err
	}
	defer c.CloseIdleConnections()
	raw, err := json.Marshal(sourceRequest{Version: 1, Op: "encoder-preempted", Route: rt})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return ErrDenied
	}
	return nil
}

func (r *Runtime) handleEncoderPreempted(_ context.Context, peer nodewire.Identity, route Route) (sourceResponse, error) {
	sessionID := route.Fence.Session
	if sessionID == "" {
		return sourceResponse{}, ErrDenied
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return sourceResponse{}, nil
	}
	x := r.executions[sessionID]
	if x == nil || x.stopping || x.retired || x.abandonedForLocal || x.localFallback != nil {
		r.mu.Unlock()
		return sourceResponse{}, nil
	}
	if x.route.Fence != route.Fence ||
		peer.Cluster != r.o.Self.Cluster ||
		peer.NodeID != x.route.Fence.Target.NodeID ||
		peer.Boot != x.route.Fence.Target.Boot {
		r.mu.Unlock()
		return sourceResponse{}, ErrDenied
	}
	if x.failedSince.IsZero() {
		x.failedSince = time.Now()
	}
	r.mu.Unlock()

	slog.Info("received worker preemption notice; starting immediate recovery", "session", sessionID, "generation", route.Fence.Generation, "worker", peer.NodeID)
	go func() {
		wait := r.o.EncoderSegmentWait
		if wait <= 0 {
			wait = 30 * time.Second
		}
		rctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		if err := r.recoverSessionNow(rctx, sessionID, true); err != nil && !errors.Is(err, ErrDenied) {
			slog.Warn("immediate recovery after preemption deferred", "session", sessionID, "err", err)
		}
	}()
	return sourceResponse{}, nil
}

// localRecoveryRequest normalizes the replaced remote execution's request so
// local recovery reproduces the exact segment plan the remote worker served.
// Mirrors remotetranscode's backendRamp: an unversioned Ramp (Version == 0)
// ran remotely on the steady no-ramp contract, so Version=1 with Segments=0
// keeps the local transcoder from authoring a fresh FastStart ramp that would
// shift segment start timestamps backward.
func localRecoveryRequest(base core.HLSRequest) core.HLSRequest {
	q := cloneAdmissionRequest(base)
	if q.Ramp.Version == 0 {
		q.Ramp = core.HLSRamp{Version: 1}
	}
	// Clear local-only planning fields that remotetranscode.Start never sent
	// to the remote worker so local recovery matches the published timeline.
	q.AdaptiveHLS = false
	q.AdaptiveEncodeTop = false
	q.AdaptiveUnavailable = ""
	q.AdaptiveMaxKbps = 0
	q.QualityRungs = false
	q.QualityRungIDs = nil
	q.QualityVariants = nil
	q.SDRFallbackRungID = ""
	q.LazyStart = false
	q.StartupSegments = 0
	q.IndexedCopyOpening = 0
	q.StableTSOpening = false
	q.Continuous = false
	q.FirstSegmentAt = 0
	q.Decision.ColdSourceOpening = false
	return q
}

// recoverEncoderLocally recovers a buffered fixed-grid session onto the local
// transcoder when no other remote worker is available.
func (r *Runtime) recoverEncoderLocally(ctx context.Context, x *execution, next int) error {
	if r.o.LocalRecovery == nil {
		return ErrNoEligibleTarget
	}
	r.mu.Lock()
	sessionID := x.route.Fence.Session
	r.mu.Unlock()

	release, already, err := r.acquireLocalRecoveryLock(ctx, sessionID)
	if err != nil {
		return err
	}
	if already {
		return nil
	}
	defer release()

	r.mu.Lock()
	current := r.executions[sessionID]
	if current == nil || current.stopping || current.retired || current.abandonedForLocal || current.initial == nil || r.closed {
		r.mu.Unlock()
		return ErrDenied
	}
	if current.localFallback != nil {
		r.mu.Unlock()
		return nil
	}
	oldRoute := current.route
	baseReq := localRecoveryRequest(current.initial.request)
	r.mu.Unlock()

	q := cloneAdmissionRequest(baseReq)
	q.Resume = &core.HLSResume{FirstSegment: next, Generation: uint64(oldRoute.Fence.Generation + 1)}
	localSession, err := r.o.LocalRecovery.StartLocalRecovery(ctx, oldRoute.PlayID, q)
	if err != nil || localSession == nil {
		slog.Warn("local fixed-grid recovery failed; retrying seek-on-demand local takeover", "session", sessionID, "next", next, "err", err)
		qFallback := cloneAdmissionRequest(baseReq)
		qFallback.Resume = nil
		localSession, err = r.o.LocalRecovery.StartLocalRecovery(ctx, oldRoute.PlayID, qFallback)
		if err != nil || localSession == nil {
			if err == nil {
				err = core.ErrNotAvailable
			}
			return err
		}
	}

	r.mu.Lock()
	current = r.executions[sessionID]
	if current == nil || current.stopping || current.retired || current.abandonedForLocal || r.closed {
		r.mu.Unlock()
		retireLocalFallbackSession(localSession)
		return ErrDenied
	}
	if current.localFallback != nil {
		r.mu.Unlock()
		retireLocalFallbackSession(localSession)
		return nil
	}
	failed := &execution{
		epoch:    current.epoch,
		route:    oldRoute,
		adapter:  current.adapter,
		session:  current.session,
		stopping: true,
		reserved: current.reserved,
	}
	current.failed = append(current.failed, failed)
	if current.output != nil {
		current.output.supersededAt = int64(next)
		alreadyPrev := false
		for _, prev := range current.previous {
			if prev == current.output {
				alreadyPrev = true
				break
			}
		}
		if !alreadyPrev {
			current.previous = append(current.previous, current.output)
		}
	}
	failedSince := current.failedSince
	current.localFallback = localSession
	current.localFallbackFrom = next
	current.session = nil
	current.adapter = nil
	current.replacement = nil
	current.failedSince = time.Time{}
	current.failedProbes = 0
	current.route.Fence.Target = placement.Target{NodeID: r.o.Self.NodeID, Boot: r.o.Self.Boot}
	r.mu.Unlock()

	r.finishLocalRecoverySideEffects(ctx, oldRoute, failedSince)
	slog.Info("encoder recovered locally", "session", sessionID, "from_node", oldRoute.Fence.Target.NodeID, "to_node", r.o.Self.NodeID, "resume_from", next)
	return nil
}

// recoverUnbufferedLocally recovers an unbuffered / non-fixed-grid remote
// execution (fMP4, HW + audio re-encode, non-zero StartOffset, DASH, HTTP)
// onto the local transcoder when the remote worker is lost mid-stream.
func (r *Runtime) recoverUnbufferedLocally(ctx context.Context, x *execution) error {
	if r.o.LocalRecovery == nil {
		return ErrNoEligibleTarget
	}
	r.mu.Lock()
	sessionID := x.route.Fence.Session
	r.mu.Unlock()

	release, already, err := r.acquireLocalRecoveryLock(ctx, sessionID)
	if err != nil {
		return err
	}
	if already {
		return nil
	}
	defer release()

	r.mu.Lock()
	current := r.executions[sessionID]
	if current == nil || current.stopping || current.retired || current.abandonedForLocal || current.initial == nil || r.closed {
		r.mu.Unlock()
		return ErrDenied
	}
	if current.localFallback != nil {
		r.mu.Unlock()
		return nil
	}
	oldRoute := current.route
	localReq := localRecoveryRequest(current.initial.request)
	r.mu.Unlock()

	localReq.Resume = nil
	localSession, err := r.o.LocalRecovery.StartLocalRecovery(ctx, oldRoute.PlayID, localReq)
	if err != nil || localSession == nil {
		if err == nil {
			err = core.ErrNotAvailable
		}
		return err
	}

	r.mu.Lock()
	current = r.executions[sessionID]
	if current == nil || current.stopping || current.retired || current.abandonedForLocal || r.closed {
		r.mu.Unlock()
		retireLocalFallbackSession(localSession)
		return ErrDenied
	}
	if current.localFallback != nil {
		r.mu.Unlock()
		retireLocalFallbackSession(localSession)
		return nil
	}
	failed := &execution{
		epoch:    current.epoch,
		route:    oldRoute,
		adapter:  current.adapter,
		session:  current.session,
		stopping: true,
		reserved: current.reserved,
	}
	current.failed = append(current.failed, failed)
	failedSince := current.failedSince
	current.localFallback = localSession
	current.localFallbackFrom = -1
	current.session = nil
	current.adapter = nil
	current.replacement = nil
	current.failedSince = time.Time{}
	current.failedProbes = 0
	current.route.Fence.Target = placement.Target{NodeID: r.o.Self.NodeID, Boot: r.o.Self.Boot}
	r.mu.Unlock()

	r.finishLocalRecoverySideEffects(ctx, oldRoute, failedSince)
	slog.Info("unbuffered encoder recovered locally", "session", sessionID, "from_node", oldRoute.Fence.Target.NodeID, "to_node", r.o.Self.NodeID)
	return nil
}

func (r *Runtime) recoverUnbufferedByID(ctx context.Context, id string) (core.HLSSession, error) {
	if r == nil || r.o.LocalRecovery == nil || id == "" {
		return nil, ErrDenied
	}
	r.mu.Lock()
	x := r.executions[id]
	if x == nil || x.stopping || x.retired || x.abandonedForLocal || r.closed {
		r.mu.Unlock()
		return nil, ErrDenied
	}
	if x.localFallback != nil {
		local := x.localFallback
		r.mu.Unlock()
		return local, nil
	}
	if x.initial == nil {
		r.mu.Unlock()
		return nil, ErrDenied
	}
	r.mu.Unlock()

	if err := r.recoverUnbufferedLocally(ctx, x); err != nil {
		return nil, err
	}
	r.mu.Lock()
	var local core.HLSSession
	if current := r.executions[id]; current != nil && !current.stopping && !current.retired && !r.closed {
		local = current.localFallback
	}
	r.mu.Unlock()
	if local == nil {
		return nil, ErrDenied
	}
	return local, nil
}

func (r *Runtime) finishLocalRecoverySideEffects(ctx context.Context, oldRoute Route, failedSince time.Time) {
	r.revokeLocalSourceHandle(oldRoute)
	r.sealOperationGateBestEffort(ctx, oldRoute, sealAuthorityLoss)
	r.recordLocalRecoveryEvent(ctx, oldRoute, failedSince)
	if r.o.DB != nil {
		delCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		_, _ = r.o.DB.ExecContext(delCtx, `DELETE FROM clusterplayback_neutral_bindings WHERE session=?`, oldRoute.Fence.Session)
		cancel()
	}
	if r.o.OnTranscodeNodeChanged != nil {
		r.o.OnTranscodeNodeChanged(oldRoute.PlayID, oldRoute.Fence.Session, r.o.Self.NodeID)
	}
}

// revokeLocalSourceHandle revokes the remote worker's byte-serving grant
// without retiring the underlying playback PlayID that the local fallback
// encoder continues reading from.
func (r *Runtime) revokeLocalSourceHandle(rt Route) {
	if r.authority == nil {
		return
	}
	r.mu.Lock()
	s := r.sources[sourceKey(rt.Fence, rt.SourceGeneration)]
	var handle nodeauthority.Handle
	if s != nil {
		handle = s.handle
	}
	r.mu.Unlock()
	if handle.Value() != "" {
		_ = r.authority.Revoke(handle)
	}
}

func (r *Runtime) sealOperationGateBestEffort(ctx context.Context, route Route, reason operationSealReason) {
	if r.o.DB == nil {
		return
	}
	sealCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	h, err := r.readOperationGate(sealCtx, operationKey{r.o.Self.Cluster, route.Fence.Session, route.Fence.Generation})
	if err != nil || h.Gate.Seal != nil || h.Gate.Binding.Route.Fence != route.Fence {
		return
	}
	_, _ = r.recordOperationSeal(sealCtx, h.Gate.Binding, operationSeal{Actor: r.o.Self, Reason: reason})
}

func (r *Runtime) recordLocalRecoveryEvent(ctx context.Context, oldRoute Route, failedSince time.Time) {
	if r.o.DB == nil {
		return
	}
	evCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	now := time.Now().UTC()
	started := failedSince.UTC()
	if started.IsZero() {
		started = now
	}
	elapsed := now.Sub(started).Milliseconds()
	if elapsed < 0 {
		elapsed = 0
	}
	event := RecoveryEvent{
		SessionID:         oldRoute.Fence.Session,
		Role:              "transcode",
		FailedNodeID:      oldRoute.Fence.Target.NodeID,
		ReplacementNodeID: r.o.Self.NodeID,
		Generation:        oldRoute.Fence.Generation + 1,
		StartedAt:         started,
		CompletedAt:       &now,
		Status:            "recovered",
		InterruptionMS:    &elapsed,
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return
	}
	tx, err := r.o.DB.BeginTx(evCtx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	if err = r.lockAdmissionHistory(evCtx, tx); err != nil {
		return
	}
	if _, err = tx.ExecContext(evCtx, `DELETE FROM clusterplayback_recovery_events WHERE cluster=? AND ordinal IN (SELECT ordinal FROM clusterplayback_recovery_events WHERE cluster=? ORDER BY ordinal DESC LIMIT 4096 OFFSET 255)`, r.o.Self.Cluster, r.o.Self.Cluster); err != nil {
		return
	}
	var ordinal int64
	if err = tx.QueryRowContext(evCtx, `SELECT COALESCE(MAX(ordinal),0)+1 FROM clusterplayback_recovery_events WHERE cluster=?`, r.o.Self.Cluster).Scan(&ordinal); err != nil {
		return
	}
	if _, err = tx.ExecContext(evCtx, `INSERT INTO clusterplayback_recovery_events(cluster,ordinal,session,generation,event) VALUES(?,?,?,?,?)`, r.o.Self.Cluster, ordinal, event.SessionID, event.Generation, string(raw)); err != nil {
		return
	}
	_ = tx.Commit()
}

// probeUnbufferedForLocalRecovery probes an active unbuffered / non-fixed-grid
// remote execution on a full-server node and transitions it to local recovery
// when the remote worker is lost. Returns handled=true if Tick should skip
// lease renewal for this execution.
func (r *Runtime) probeUnbufferedForLocalRecovery(ctx context.Context, x *execution) (bool, error) {
	detector, probeErr := r.probeEncoder(ctx, x)
	slog.Debug("unbuffered encoder recovery probe", "session", x.route.Fence.Session, "detector", detector)
	if x.session.EncoderErr() == nil && time.Since(x.session.LastAccess()) > 2*time.Minute {
		r.stopLocal(x.route.Fence.Session)
		return true, nil
	}
	r.mu.Lock()
	current := r.executions[x.route.Fence.Session]
	if probeErr == nil && current != nil {
		current.failedSince = time.Time{}
		current.failedProbes = 0
	}
	if probeErr != nil && current != nil {
		current.failedProbes++
	}
	if probeErr != nil && current != nil && current.failedSince.IsZero() {
		current.failedSince = time.Now()
	}
	recoverNow := current != nil && current.failedProbes >= 3 && !current.failedSince.IsZero() && time.Since(current.failedSince) >= r.o.EncoderFailureGrace
	r.mu.Unlock()
	if !recoverNow && (detector == "worker-boot-replaced" || detector == "encoder-retired" || detector == "status-denied" || detector == "status-unreachable") {
		recoverNow = true
	}
	if recoverNow {
		return true, r.recoverUnbufferedLocally(ctx, x)
	}
	if probeErr != nil {
		return true, probeErr
	}
	return false, nil
}

// tickLocalFallback reconciles an execution that has transitioned to local
// fallback: retires displaced/failed remote placement fences asynchronously,
// observes idle exit of the local encoder, and handles stop/retirement cleanly.
func (r *Runtime) tickLocalFallback(ctx context.Context, x *execution) error {
	r.reconcileLocalFallbackFailed(ctx, x)

	stopping := x.stopping
	if !stopping {
		if owned, ok := x.localFallback.(core.OwnedEncoderSession); ok {
			if ret := owned.EncoderRetirement(); ret != nil {
				select {
				case <-ret.EncoderDone():
					r.stopLocal(x.route.Fence.Session)
					stopping = true
				default:
				}
			}
		}
	}
	if !stopping {
		return nil
	}

	var localToClose core.HLSSession
	r.mu.Lock()
	current := r.executions[x.route.Fence.Session]
	if current != nil {
		if current.localFallback != nil && !current.localFallbackClosed {
			current.localFallbackClosed = true
			localToClose = current.localFallback
		}
	}
	r.mu.Unlock()
	if localToClose != nil {
		retireLocalFallbackSession(localToClose)
	}

	r.reconcileLocalFallbackFailed(ctx, x)

	r.mu.Lock()
	current = r.executions[x.route.Fence.Session]
	if current != nil && current.localFallback != nil && !current.retired {
		if current.localRecoverDone != nil {
			r.mu.Unlock()
			return ErrPending
		}
		if owned, ok := current.localFallback.(core.OwnedEncoderSession); ok {
			if ret := owned.EncoderRetirement(); ret != nil && ret.EncoderDone() != nil {
				select {
				case <-ret.EncoderDone():
				default:
					r.mu.Unlock()
					return ErrPending
				}
			}
		}
		current.retired = true
		if current.done != nil {
			close(current.done)
		}
	}
	hasOutput := current != nil && current.hasOutput()
	fence := x.route.Fence
	if current != nil {
		fence = current.route.Fence
	}
	r.mu.Unlock()

	if hasOutput {
		_ = r.closeRetiredOutput(fence.Session, fence)
	}
	r.markLocalSourcesRetiring(x)
	return nil
}

func (r *Runtime) markLocalSourcesRetiring(x *execution) {
	r.mu.Lock()
	current := r.executions[x.route.Fence.Session]
	var routes []Route
	if current != nil {
		for _, old := range current.failed {
			routes = append(routes, old.route)
		}
	}
	for _, rt := range routes {
		if s := r.sources[sourceKey(rt.Fence, rt.SourceGeneration)]; s != nil && rt.Source == r.o.Self {
			s.retiring = true
			s.sealed = true
		}
	}
	r.mu.Unlock()
}

// reconcileLocalFallbackFailed retires remote worker placement fences moved to
// x.failed during local fallback without touching the live playback source.
func (r *Runtime) reconcileLocalFallbackFailed(ctx context.Context, x *execution) {
	r.mu.Lock()
	current := r.executions[x.route.Fence.Session]
	if current == nil {
		r.mu.Unlock()
		return
	}
	failed := append([]*execution(nil), current.failed...)
	r.mu.Unlock()

	for _, old := range failed {
		r.mu.Lock()
		retired := old.retired
		r.mu.Unlock()
		if retired {
			continue
		}
		var displaced int
		if err := r.o.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM placement_displaced WHERE session=? AND generation=?`, old.route.Fence.Session, old.route.Fence.Generation).Scan(&displaced); err == nil && displaced > 0 {
			r.reconcileDisplaced(ctx, x)
			continue
		}
		rec, err := r.o.Placement.Lookup(ctx, old.route.Fence.Session)
		if errors.Is(err, placement.ErrFenced) || errors.Is(err, sql.ErrNoRows) || (err == nil && (rec.Retired || rec.Fence != old.route.Fence)) {
			r.mu.Lock()
			old.retired = true
			r.mu.Unlock()
			if old.adapter != nil {
				old.adapter.Close()
			}
			continue
		}
		if err != nil {
			continue
		}
		if old.session != nil && old.session.EncoderErr() != nil {
			c, cancel := context.WithTimeout(ctx, r.o.EncoderRPCDeadline)
			_ = old.session.RetireEncoderContext(c)
			_ = old.session.Reconcile(c)
			cancel()
		}
		workerDone := old.session != nil && old.session.EncoderErr() == nil
		bootDead := !workerDone && r.retiredWorkerBoot(ctx, old.route.Fence) == nil
		if !workerDone && !bootDead {
			continue
		}
		if err := r.o.Placement.Retire(ctx, old.route.Fence, "clusterplayback/local-fallback-retirement"); err == nil {
			r.mu.Lock()
			old.retired = true
			r.mu.Unlock()
			if old.adapter != nil {
				old.adapter.Close()
			}
		}
	}
}

// serveRetainedLocal serves a historical immutable segment from the local
// output buffer after an execution has transitioned to localFallback, without
// requiring remote placement authority.
func (s *bufferedSession) serveRetainedLocal(w http.ResponseWriter, q *http.Request, n int) bool {
	if s == nil || s.r == nil || s.r.o.OutputBuffer == nil || n < 0 {
		return false
	}
	key := s.key(n)
	s.headers.mu.RLock()
	headers := s.headers.byKey[key].Clone()
	s.headers.mu.RUnlock()
	if headers == nil {
		return false
	}
	lease, err := s.r.o.OutputBuffer.Acquire(key)
	if err != nil {
		return false
	}
	defer lease.Close()
	s.r.mu.Lock()
	x := s.r.executions[s.route.Fence.Session]
	active := !s.r.closed && x != nil && x.localFallback != nil && !x.stopping && !x.retired
	s.r.mu.Unlock()
	if !active {
		http.Error(w, "execution stopped", http.StatusGone)
		return true
	}
	s.access.Store(time.Now().UnixNano())
	for name, values := range headers {
		w.Header()[name] = values
	}
	length, _ := strconv.ParseInt(headers.Get("Content-Length"), 10, 64)
	w.WriteHeader(http.StatusOK)
	if q.Method != http.MethodHead {
		_, _ = io.Copy(w, io.NewSectionReader(lease, 0, length))
	}
	return true
}

func (s *recoverySession) localFallbackSession() core.HLSSession {
	if s == nil || s.r == nil {
		return nil
	}
	s.r.mu.Lock()
	x := s.r.executions[s.route.Fence.Session]
	var local core.HLSSession
	if x != nil && !x.stopping && !x.retired && !s.r.closed {
		local = x.localFallback
	}
	s.r.mu.Unlock()
	return local
}

func localFallbackEncoderStatus(local core.HLSSession) *core.EncoderStatus {
	switch source := local.(type) {
	case interface{ DeliveredEncoderStatus() *core.EncoderStatus }:
		return source.DeliveredEncoderStatus()
	case interface{ EncoderStatus() *core.EncoderStatus }:
		return source.EncoderStatus()
	default:
		return nil
	}
}

func (s *recoverySession) DeliveredEncoderStatus() *core.EncoderStatus {
	return localFallbackEncoderStatus(s.localFallbackSession())
}

func (s *controlledSession) DeliveredEncoderStatus() *core.EncoderStatus {
	return localFallbackEncoderStatus(s.localFallbackSession())
}

func (s *recoverySession) serveLocalFallbackSegment(w http.ResponseWriter, q *http.Request, rung string, n int) bool {
	if s == nil || s.r == nil {
		return false
	}
	s.r.mu.Lock()
	x := s.r.executions[s.route.Fence.Session]
	if x == nil || x.localFallback == nil {
		s.r.mu.Unlock()
		return false
	}
	if x.stopping || x.retired || s.r.closed {
		s.r.mu.Unlock()
		http.Error(w, "execution stopped", http.StatusGone)
		return true
	}
	local := x.localFallback
	var hist *bufferedSession
	if n >= 0 && x.localFallbackFrom >= 0 && n < x.localFallbackFrom && (rung == "" || rung == "base") {
		for _, old := range x.previous {
			if int64(n) < old.supersededAt {
				hist = old
				break
			}
		}
	}
	s.r.mu.Unlock()

	if hist != nil && hist.serveRetainedLocal(w, q, n) {
		return true
	}
	if rung == "" {
		local.ServeSegment(w, q, n)
	} else if ladder, ok := local.(core.HLSLadderSession); ok {
		ladder.ServeRungSegment(w, q, rung, n)
	} else {
		local.ServeSegment(w, q, n)
	}
	return true
}

// --- controlledSession delegation & on-demand local fallback ---

func (s *controlledSession) ID() string {
	if s == nil {
		return ""
	}
	if s.sessionID != "" {
		return s.sessionID
	}
	if s.Session != nil {
		return s.Session.ID()
	}
	return ""
}

func (s *controlledSession) localFallbackSession() core.HLSSession {
	if s == nil || s.r == nil {
		return nil
	}
	id := s.ID()
	if id == "" {
		return nil
	}
	s.r.mu.Lock()
	x := s.r.executions[id]
	var local core.HLSSession
	if x != nil && !x.stopping && !x.retired && !s.r.closed {
		local = x.localFallback
	}
	s.r.mu.Unlock()
	return local
}

func (s *controlledSession) canRecoverUnbufferedOnDemand() bool {
	if s == nil || s.r == nil || s.r.o.LocalRecovery == nil {
		return false
	}
	id := s.ID()
	if id == "" {
		return false
	}
	s.r.mu.Lock()
	x := s.r.executions[id]
	ok := x != nil && x.localFallback == nil && !x.stopping && !x.retired && !x.abandonedForLocal && !s.r.closed && x.initial != nil &&
		(x.output == nil || x.output.isUnbuffered() || !encoderRecoverySupported(x.initial.request, x.route.Encoder))
	s.r.mu.Unlock()
	return ok
}

type fallbackResponseWriter struct {
	dst         http.ResponseWriter
	headers     http.Header
	status      int
	passthrough bool
	intercepted bool
}

func (w *fallbackResponseWriter) Header() http.Header {
	if w.passthrough {
		return w.dst.Header()
	}
	return w.headers
}

func (w *fallbackResponseWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	if status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusNotFound || status == http.StatusConflict || status == http.StatusGatewayTimeout || status == http.StatusGone {
		w.intercepted = true
		return
	}
	w.passthrough = true
	for k, v := range w.headers {
		w.dst.Header()[k] = v
	}
	w.dst.WriteHeader(status)
}

func (w *fallbackResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.intercepted {
		return len(p), nil
	}
	return w.dst.Write(p)
}

func (w *fallbackResponseWriter) Flush() {
	if w.passthrough {
		if f, ok := w.dst.(http.Flusher); ok {
			f.Flush()
		}
	}
}

func (s *controlledSession) serveWithLocalFallback(
	w http.ResponseWriter,
	q *http.Request,
	remoteServe func(http.ResponseWriter, *http.Request),
	localServe func(core.HLSSession, http.ResponseWriter, *http.Request),
) {
	if local := s.localFallbackSession(); local != nil {
		localServe(local, w, q)
		return
	}
	if s.Session == nil {
		http.Error(w, "execution stopped", http.StatusGone)
		return
	}
	if !s.canRecoverUnbufferedOnDemand() {
		remoteServe(w, q)
		return
	}
	fw := &fallbackResponseWriter{dst: w, headers: make(http.Header)}
	remoteServe(fw, q)
	if !fw.intercepted && fw.status != 0 {
		return
	}
	if q.Context().Err() == nil {
		if local, err := s.r.recoverUnbufferedByID(q.Context(), s.ID()); err == nil && local != nil {
			localServe(local, w, q)
			return
		}
	}
	status := fw.status
	if status == 0 || (status == http.StatusGone && s.r.isExecutionActive(s.ID())) {
		status = http.StatusServiceUnavailable
	}
	for k, v := range fw.headers {
		w.Header()[k] = v
	}
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "1")
	}
	http.Error(w, "remote execution unavailable", status)
}

func (s *controlledSession) ServeSegment(w http.ResponseWriter, q *http.Request, n int) {
	s.serveWithLocalFallback(w, q,
		func(rw http.ResponseWriter, r *http.Request) { s.Session.ServeSegment(rw, r, n) },
		func(local core.HLSSession, rw http.ResponseWriter, r *http.Request) { local.ServeSegment(rw, r, n) },
	)
}

func (s *controlledSession) ServePlaylist(w http.ResponseWriter, q *http.Request) {
	s.serveWithLocalFallback(w, q,
		func(rw http.ResponseWriter, r *http.Request) { s.Session.ServePlaylist(rw, r) },
		func(local core.HLSSession, rw http.ResponseWriter, r *http.Request) { local.ServePlaylist(rw, r) },
	)
}

func (s *controlledSession) ServeInit(w http.ResponseWriter, q *http.Request, rep int) {
	s.serveWithLocalFallback(w, q,
		func(rw http.ResponseWriter, r *http.Request) { s.Session.ServeInit(rw, r, rep) },
		func(local core.HLSSession, rw http.ResponseWriter, r *http.Request) {
			if dash, ok := local.(core.DASHSession); ok {
				dash.ServeInit(rw, r, rep)
				return
			}
			http.Error(rw, "unsupported representation", http.StatusUnprocessableEntity)
		},
	)
}

func (s *controlledSession) ServeMedia(w http.ResponseWriter, q *http.Request, rep, n int) {
	s.serveWithLocalFallback(w, q,
		func(rw http.ResponseWriter, r *http.Request) { s.Session.ServeMedia(rw, r, rep, n) },
		func(local core.HLSSession, rw http.ResponseWriter, r *http.Request) {
			if dash, ok := local.(core.DASHSession); ok {
				dash.ServeMedia(rw, r, rep, n)
				return
			}
			http.Error(rw, "unsupported representation", http.StatusUnprocessableEntity)
		},
	)
}

func (s *controlledSession) ServeManifest(w http.ResponseWriter, q *http.Request) {
	s.serveWithLocalFallback(w, q,
		func(rw http.ResponseWriter, r *http.Request) { s.Session.ServeManifest(rw, r) },
		func(local core.HLSSession, rw http.ResponseWriter, r *http.Request) {
			if dash, ok := local.(core.DASHSession); ok {
				dash.ServeManifest(rw, r)
				return
			}
			http.Error(rw, "unsupported representation", http.StatusUnprocessableEntity)
		},
	)
}

func (s *controlledSession) ServeRungPlaylist(w http.ResponseWriter, q *http.Request, rung string) {
	s.serveWithLocalFallback(w, q,
		func(rw http.ResponseWriter, r *http.Request) { s.Session.ServeRungPlaylist(rw, r, rung) },
		func(local core.HLSSession, rw http.ResponseWriter, r *http.Request) {
			if ladder, ok := local.(core.HLSLadderSession); ok {
				ladder.ServeRungPlaylist(rw, r, rung)
				return
			}
			local.ServePlaylist(rw, r)
		},
	)
}

func (s *controlledSession) ServeRungSegment(w http.ResponseWriter, q *http.Request, rung string, n int) {
	s.serveWithLocalFallback(w, q,
		func(rw http.ResponseWriter, r *http.Request) { s.Session.ServeRungSegment(rw, r, rung, n) },
		func(local core.HLSSession, rw http.ResponseWriter, r *http.Request) {
			if ladder, ok := local.(core.HLSLadderSession); ok {
				ladder.ServeRungSegment(rw, r, rung, n)
				return
			}
			local.ServeSegment(rw, r, n)
		},
	)
}

func (s *controlledSession) ServeHTTP(w http.ResponseWriter, q *http.Request) {
	s.serveWithLocalFallback(w, q,
		func(rw http.ResponseWriter, r *http.Request) { s.Session.ServeHTTP(rw, r) },
		func(local core.HLSSession, rw http.ResponseWriter, r *http.Request) {
			if stream, ok := local.(core.HTTPSession); ok {
				stream.ServeHTTP(rw, r)
				return
			}
			http.Error(rw, "unsupported representation", http.StatusUnprocessableEntity)
		},
	)
}

func (s *controlledSession) ServeSoftSubtitle(w http.ResponseWriter, q *http.Request, index int) bool {
	if local := s.localFallbackSession(); local != nil {
		if sub, ok := local.(interface {
			ServeSoftSubtitle(http.ResponseWriter, *http.Request, int) bool
		}); ok {
			return sub.ServeSoftSubtitle(w, q, index)
		}
		return false
	}
	if s.Session == nil {
		return false
	}
	if s.Session.ServeSoftSubtitle(w, q, index) {
		return true
	}
	if q.Context().Err() == nil && s.canRecoverUnbufferedOnDemand() {
		if local, err := s.r.recoverUnbufferedByID(q.Context(), s.ID()); err == nil && local != nil {
			if sub, ok := local.(interface {
				ServeSoftSubtitle(http.ResponseWriter, *http.Request, int) bool
			}); ok {
				return sub.ServeSoftSubtitle(w, q, index)
			}
		}
	}
	return false
}

func (s *controlledSession) LastAccess() time.Time {
	if local := s.localFallbackSession(); local != nil {
		return local.LastAccess()
	}
	if s.Session != nil {
		return s.Session.LastAccess()
	}
	return time.Time{}
}

func (s *controlledSession) SwapInput(ctx context.Context, inputURL string, info core.MediaInfo, at time.Duration) error {
	if local := s.localFallbackSession(); local != nil {
		return local.SwapInput(ctx, inputURL, info, at)
	}
	if s.Session != nil {
		return s.Session.SwapInput(ctx, inputURL, info, at)
	}
	return ErrDenied
}

func (s *controlledSession) Rungs() []core.HLSRung {
	if local := s.localFallbackSession(); local != nil {
		if ladder, ok := local.(core.HLSLadderSession); ok {
			return ladder.Rungs()
		}
		return nil
	}
	if s.Session != nil {
		return s.Session.Rungs()
	}
	return nil
}

func (s *controlledSession) IndependentSegments() bool {
	if local := s.localFallbackSession(); local != nil {
		if ind, ok := local.(core.HLSIndependentSegments); ok {
			return ind.IndependentSegments()
		}
		return false
	}
	if s.Session != nil {
		return s.Session.IndependentSegments()
	}
	return false
}

func (s *controlledSession) Touch() {
	if local := s.localFallbackSession(); local != nil {
		if t, ok := local.(interface{ Touch() }); ok {
			t.Touch()
		}
		return
	}
	if s.Session != nil {
		s.Session.Touch()
	}
}

func (s *controlledSession) PlaybackState(state string) {
	if local := s.localFallbackSession(); local != nil {
		if p, ok := local.(interface{ PlaybackState(string) }); ok {
			p.PlaybackState(state)
		}
		return
	}
	if s.Session != nil {
		s.Session.PlaybackState(state)
	}
}

func (s *controlledSession) PlaybackDelivered() bool {
	if local := s.localFallbackSession(); local != nil {
		if d, ok := local.(interface{ PlaybackDelivered() bool }); ok && d.PlaybackDelivered() {
			return true
		}
		return false
	}
	if s.Session != nil {
		return s.Session.PlaybackDelivered()
	}
	return false
}
