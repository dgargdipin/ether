package clusterplayback

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/placement"
	"github.com/braedonsaunders/ether/internal/remotetranscode"
	"github.com/braedonsaunders/ether/internal/transcode"
	"log/slog"
	"net/http"
	"time"
)

type execution struct {
	activitySourceID              string
	epoch                         int64
	adopted                       bool
	replacement                   *execution
	failed                        []*execution
	previous                      []*bufferedSession
	recoveryCaps                  remotetranscode.Capabilities
	failedSince                   time.Time
	failedProbes                  int
	initial                       *initialAdmission
	output                        *bufferedSession
	foreign                       bool
	done                          chan struct{}
	busy, reservePending, retired bool
	route                         Route
	request                       placement.Request
	adapter                       *remotetranscode.Adapter
	session                       *remotetranscode.Session
	retirement                    core.EncoderRetirement
	stopping                      bool
	reserved                      bool
	obsoleteOutput                int64     // prior route still owns the session's local buffer slot
	outputReleased                bool      // ReleaseOutput succeeded after durable retirement
	forgetAt                      time.Time // forgetTerminal grace deadline
	localFallback                 core.HLSSession
	localFallbackFrom             int
	localFallbackClosed           bool
	abandonedForLocal             bool
	localRecoverDone              chan struct{}
	encoderRecoverDone            chan struct{}
}

func (x *execution) hasOutput() bool { return x.output != nil || x.obsoleteOutput != 0 }

// Supports is a side-effect-free admission gate. Unsupported requests must use
// the existing local backend before any distributed ownership is allocated.
func Supports(q core.HLSRequest) bool { return supportedRequest(q, remotetranscode.Supported()) }
func supportedRequest(q core.HLSRequest, caps remotetranscode.Capabilities) bool {
	return unsupportedRequestReason(q, caps) == ""
}

// unsupportedRequestReason names the rule that keeps q off remote encoders,
// or returns "" when q can be placed remotely.
func unsupportedRequestReason(q core.HLSRequest, caps remotetranscode.Capabilities) string {
	if reason := remotetranscode.UnsupportedReason(q, caps); reason != "" {
		return reason
	}
	if len(q.SessionID) == 0 || len(q.SessionID) > 128 {
		return "session identity"
	}
	for _, c := range q.SessionID {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return "session identity"
		}
	}
	return ""
}

// StartDistributedHLS starts from the exact source already prepared by the
// authenticated broker. ErrUnsupported is returned exclusively before side effects.
func (r *Runtime) StartDistributedHLS(ctx context.Context, viewer int64, playID, revision string, q core.HLSRequest) (core.HLSSession, error) {
	prepared, err := r.distributedHLSSource(viewer, playID, revision)
	if err != nil {
		return nil, err
	}
	return r.StartPreparedHLS(ctx, viewer, prepared, q)
}

// CheckDistributedHLSSource checks the prepared source before the broker retires
// its current encoder. StartDistributedHLS checks again before admission.
func (r *Runtime) CheckDistributedHLSSource(viewer int64, playID, revision string, q core.HLSRequest) error {
	prepared, err := r.distributedHLSSource(viewer, playID, revision)
	if err != nil {
		return err
	}
	if !matchesCopyTimeline(prepared, q) {
		return core.ErrSourceChanged
	}
	return nil
}

func (r *Runtime) distributedHLSSource(viewer int64, playID, revision string) (PreparedSource, error) {
	if playID == "" || revision == "" {
		return PreparedSource{}, core.ErrSourceChanged
	}
	r.mu.Lock()
	remote := r.remotePlayback
	r.mu.Unlock()
	if remote != nil {
		if prepared, ok := remote.prepared(playID); ok {
			if prepared.Revision != revision {
				return PreparedSource{}, core.ErrSourceChanged
			}
			return prepared, nil
		}
	}
	if r.o.Playback == nil {
		return PreparedSource{}, core.ErrSourceChanged
	}
	ps, ok := r.o.Playback.Session(playID)
	if !ok || ps == nil || ps.UserID != viewer || core.SourceRevision(ps) != revision {
		return PreparedSource{}, core.ErrSourceChanged
	}
	return PreparedSource{Owner: r.o.Self, PlayID: ps.ID, Revision: revision, ReleaseID: ps.SourceReleaseID(), Info: core.CloneMediaInfo(ps.Info)}, nil
}

func matchesCopyTimeline(prepared PreparedSource, q core.HLSRequest) bool {
	want, have := q.Info.CopyTimeline, prepared.Info.CopyTimeline
	return !q.Decision.VideoCopy || want == nil || have != nil && *have == *want
}

// StartPreparedHLS composes a concrete remote source-owner preparation with the
// same durable encoder placement. The broker's remote planning seam can use it.
func (r *Runtime) StartPreparedHLS(ctx context.Context, viewer int64, prepared PreparedSource, q core.HLSRequest) (core.HLSSession, error) {
	if !r.clockReady() {
		return nil, ErrDenied
	}
	q = cloneAdmissionRequest(q)
	q = transcode.AuthorCopyTimeline(q)
	// Full-server offload targets hardware workers, whose private contract
	// rejects the libx264-only fast-start ramp (distributed_support.go). Defer
	// ramp authoring until target selection for full servers so hardware workers
	// stay on the steady contract while specialist libx264 workers keep ramps.
	if r.o.AuthorRamp != nil && !r.o.FullServerOffload {
		q = r.o.AuthorRamp(q)
	}
	if !matchesCopyTimeline(prepared, q) {
		return nil, ErrDenied
	}
	playID, revision := prepared.PlayID, prepared.Revision
	if r.o.Eligible(ctx, r.o.Self, config.RoleServer) != nil || r.o.Eligible(ctx, prepared.Owner, config.RoleSource) != nil {
		return nil, ErrDenied
	}
	if !r.Supports(q) {
		return nil, remotetranscode.ErrUnsupported
	}
	if !r.fullServerAllowsOffload(q) {
		return nil, ErrNoEligibleTarget
	}
	if q.RecoveryStart != nil && (q.RecoveryStart.Audio == nil || q.RecoveryStart.Audio.SourceRevision != revision) {
		// A transported expectation cannot substitute another immutable source.
		// Actual same-lease AU validation and held output proof remain mandatory.
		return nil, remotetranscode.ErrUnsupported
	}
	if r.o.Decide == nil || viewer <= 0 || revision == "" {
		return nil, ErrDenied
	}
	r.mu.Lock()
	prior := r.executions[q.SessionID]
	if !r.closed && prior != nil && prior.retired && !prior.busy && prior.hasOutput() && !prior.outputReleased {
		_ = r.closeRetiredOutputLocked(q.SessionID, prior)
	}
	if !r.executionSlotLocked(q.SessionID) {
		r.mu.Unlock()
		return nil, ErrPending
	}
	x := &execution{activitySourceID: q.ActivitySourceID, busy: true, done: make(chan struct{})}
	r.executions[q.SessionID] = x
	r.mu.Unlock()
	if prior != nil {
		// Tick can reattach displaced retirement from the placement ledger.
		for _, displaced := range prior.failed {
			if displaced.adapter != nil {
				displaced.adapter.Close()
			}
		}
	}
	running := false
	defer func() {
		r.mu.Lock()
		x.busy = false
		if !running && x.reserved {
			x.stopping = true
		}
		if !x.reserved && !x.reservePending && r.executions[q.SessionID] == x {
			x.retired = true
			if x.done != nil {
				close(x.done)
			}
			delete(r.executions, q.SessionID)
		}
		r.mu.Unlock()
	}()

	// The durable session index is checked even after coordinator reboot. An old
	// generation may not be replaced without exact retirement proof.
	old, e := r.o.Placement.Lookup(ctx, q.SessionID)
	if e == nil && !old.Retired {
		return nil, ErrPending
	}
	if e != nil && !errors.Is(e, sql.ErrNoRows) && !errors.Is(e, placement.ErrFenced) {
		return nil, e
	}
	expected := int64(0)
	if e == nil {
		expected = old.Generation
	}
	target, claims, capabilities, encoder, e := r.selectTarget(ctx, q, prepared.Owner)
	if e != nil {
		return nil, e
	}
	operation, e := randomToken()
	if e != nil {
		return nil, e
	}
	// The authored namespace survives encoder recovery, but never a new start.
	q.MediaGeneration = operation[:32]
	baseQ := cloneAdmissionRequest(q)
	request := placement.Request{Session: q.SessionID, Operation: operation, ExpectedGeneration: expected, Controller: placement.Controller{ID: r.o.Self.NodeID, Boot: r.o.Self.Boot}, Target: target, Role: config.RoleTranscode, Claims: claims, Lease: 2 * time.Minute}
	var rec placement.Record
	e = r.retryTargetCapacity(ctx, baseQ, prepared.Owner, "", target, claims, capabilities, encoder, func(t placement.Target, c []placement.Claim, caps remotetranscode.Capabilities, chosenEncoder string) error {
		effectiveQ := cloneAdmissionRequest(baseQ)
		if r.o.FullServerOffload && chosenEncoder == "cpu" && r.o.AuthorRamp != nil && effectiveQ.Ramp == (core.HLSRamp{}) {
			ramped := r.o.AuthorRamp(cloneAdmissionRequest(effectiveQ))
			if ramped.Ramp.Segments > 0 && supportedRequest(ramped, caps) {
				if _, hwEnc, rampErr := r.workerCapabilities(ctx, nodewire.Identity{Cluster: r.o.Self.Cluster, NodeID: t.NodeID, Boot: t.Boot}, ramped); rampErr == nil && hwEnc == "" {
					effectiveQ = ramped
				}
			}
		}
		q = effectiveQ
		target, capabilities, encoder = t, caps, chosenEncoder
		request.Target, request.Claims = t, c
		r.mu.Lock()
		x.request = request
		x.route = Route{Fence: placement.Fence{Session: q.SessionID, Generation: expected + 1, Controller: request.Controller, Target: target}, Source: prepared.Owner, Viewer: viewer, PlayID: playID, Revision: revision, Encoder: encoder}
		x.reservePending = true
		r.mu.Unlock()
		var err error
		rec, err = r.o.Placement.Reserve(ctx, request)
		return err
	})
	if e != nil {
		var unknown *placement.UnknownOutcome
		if !errors.As(e, &unknown) {
			r.mu.Lock()
			x.reservePending = false
			r.mu.Unlock()
		}
		return nil, e
	}
	rt := Route{Fence: rec.Fence, Source: prepared.Owner, Viewer: viewer, PlayID: playID, Revision: revision, Encoder: encoder}
	r.mu.Lock()
	x.route = rt
	x.reserved = true
	x.reservePending = false
	r.mu.Unlock()
	if e = r.putRoute(ctx, rt); e != nil {
		return nil, e
	}
	bound, e := r.sourceCall(ctx, rt, sourceRequest{Op: "bind"})
	if e != nil {
		return nil, e
	}
	deadline := rec.Deadline.Add(-2 * r.o.ClockSkew).UTC()
	endpoint, tc, check, e := r.peer(ctx, nodewire.Identity{Cluster: r.o.Self.Cluster, NodeID: target.NodeID, Boot: target.Boot}, WorkerPath)
	if e != nil {
		return nil, e
	}
	coordinator, e := r.CurrentCoordinator(ctx, q.SessionID)
	if e != nil {
		return nil, e
	}
	r.mu.Lock()
	x.epoch = coordinator.Epoch
	r.mu.Unlock()
	adapter, e := remotetranscode.NewAdapter(remotetranscode.AdapterOptions{RequestHeaders: r.coordinatorHeaders(q.SessionID, coordinator.Epoch), CommitStart: func(c context.Context, id remotetranscode.Identity, hash [32]byte) error {
		return r.persistAdmission(c, x, id, hash)
	}, Capabilities: capabilities, Endpoint: endpoint, Client: &http.Client{Transport: &http.Transport{TLSClientConfig: tc}, Timeout: 0}, RecheckServer: check, Assign: func(context.Context, core.HLSRequest) (remotetranscode.Assignment, error) {
		return remotetranscode.Assignment{Identity: remoteIdentity(rt), Grant: bound.Stable, Expires: deadline}, nil
	}, Decide: r.o.Decide, Hardware: r.hardware(), HardwareFunc: r.hardware, Capacity: 1})
	if e != nil {
		return nil, e
	}
	r.mu.Lock()
	x.adapter = adapter
	blocked := r.closed || x.stopping
	if !blocked {
		x.initial = newInitialAdmission(rt, q)
		// The transport receives a separate mutable copy; callbacks cannot alter
		// the retained original admission even on an uncertain start result.
		q = cloneAdmissionRequest(x.initial.request)
	}
	r.mu.Unlock()
	if blocked {
		return nil, ErrPending
	}
	startCtx, cancelStart := context.WithTimeout(ctx, 30*time.Second)
	defer cancelStart()
	hs, token, e := adapter.StartHLSOwned(startCtx, q)
	committed := r.retainStartCommitment(x, token)
	if e != nil || hs == nil || !committed {
		return nil, ErrPending
	}
	running = true
	r.mu.Lock()
	stopped := x.stopping || r.closed
	r.mu.Unlock()
	if stopped {
		r.Stop(q.SessionID)
		return nil, ErrPending
	}
	if r.o.OnTranscodeNodeChanged != nil {
		r.o.OnTranscodeNodeChanged(rt.PlayID, rt.Fence.Session, rt.Fence.Target.NodeID)
	}
	if output := r.newBufferedSession(rt, q, x.session); output != nil {
		r.mu.Lock()
		x.output = output
		r.mu.Unlock()
		slog.Info("encoder recovery armed", "session", rt.Fence.Session, "generation", rt.Fence.Generation, "worker", rt.Fence.Target.NodeID, "worker_boot", rt.Fence.Target.Boot)
		return r.recoveryDelivery(output), nil
	}
	if encoderRecoverySupported(q, rt.Encoder) {
		slog.Warn("encoder recovery unavailable", "session", rt.Fence.Session, "generation", rt.Fence.Generation, "detector", "output-buffer-unavailable", "rungs", len(x.session.Rungs()), "protocol", q.Protocol)
	}
	return &controlledSession{Session: x.session, r: r, sessionID: rt.Fence.Session}, nil
}
func (r *Runtime) selectTarget(ctx context.Context, q core.HLSRequest, source nodewire.Identity) (placement.Target, []placement.Claim, remotetranscode.Capabilities, string, error) {
	return r.selectTargetExcept(ctx, q, "", source)
}
func (r *Runtime) selectTargetExcept(ctx context.Context, q core.HLSRequest, exclude string, source nodewire.Identity) (placement.Target, []placement.Claim, remotetranscode.Capabilities, string, error) {
	candidates, e := r.placementCandidates(ctx)
	if e != nil {
		return placement.Target{}, nil, remotetranscode.Capabilities{}, "", e
	}
	return r.selectTargetCandidates(ctx, q, map[string]bool{exclude: true}, source, candidates)
}

type placementCandidate struct {
	target                placement.Target
	rolesJSON, scopesJSON string
}

func (r *Runtime) placementCandidates(ctx context.Context) ([]placementCandidate, error) {
	rows, e := r.o.DB.QueryContext(ctx, `SELECT node,boot,roles,scopes FROM placement_targets ORDER BY node LIMIT 4096`)
	if e != nil {
		return nil, e
	}
	var candidates []placementCandidate
	for rows.Next() {
		var c placementCandidate
		if e = rows.Scan(&c.target.NodeID, &c.target.Boot, &c.rolesJSON, &c.scopesJSON); e != nil {
			rows.Close()
			return nil, e
		}
		candidates = append(candidates, c)
	}
	err := rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	return candidates, nil
}

func (r *Runtime) selectTargetCandidates(ctx context.Context, q core.HLSRequest, excluded map[string]bool, source nodewire.Identity, candidates []placementCandidate) (placement.Target, []placement.Claim, remotetranscode.Capabilities, string, error) {
	if !r.fullServerAllowsOffload(q) {
		return placement.Target{}, nil, remotetranscode.Capabilities{}, "", ErrNoEligibleTarget
	}
	var e error
	failure := &SelectionError{}
	var bestTarget placement.Target
	var bestClaims []placement.Claim
	var bestCaps remotetranscode.Capabilities
	var bestEncoder string
	var bestScore transcodeTargetScore
	chosen := false
	for _, candidate := range candidates {
		target, rolesJSON, scopesJSON := candidate.target, candidate.rolesJSON, candidate.scopesJSON
		if excluded[target.NodeID] || (r.o.FullServerOffload && target.NodeID == r.o.Self.NodeID) {
			continue
		}
		var roles config.NodeRoles
		var scopes map[config.NodeRole][]string
		if json.Unmarshal([]byte(rolesJSON), &roles) != nil || !roles.Has(config.RoleTranscode) || json.Unmarshal([]byte(scopesJSON), &scopes) != nil {
			continue
		}
		names := scopes[config.RoleTranscode]
		if len(names) == 0 {
			continue
		}
		if e = r.o.Eligible(ctx, nodewire.Identity{Cluster: r.o.Self.Cluster, NodeID: target.NodeID, Boot: target.Boot}, config.RoleTranscode); e != nil {
			continue
		}
		failure.Eligible++
		claims := make([]placement.Claim, len(names))
		available := true
		spare := int64(0)
		for i, name := range names {
			var remaining int64
			err := r.o.DB.QueryRowContext(ctx, `SELECT p.capacity-COALESCE(SUM(c.units),0) FROM placement_pools p LEFT JOIN (SELECT scope,units FROM placement_claims UNION ALL SELECT scope,units FROM placement_displaced_claims) c ON c.scope=p.scope WHERE p.scope=? AND p.role=? GROUP BY p.scope,p.capacity`, name, string(config.RoleTranscode)).Scan(&remaining)
			if err != nil {
				failure.Unavailable++
				available = false
				break
			}
			if remaining < 1 {
				failure.Exhausted++
				available = false
				break
			}
			if i == 0 || remaining < spare {
				spare = remaining
			}
			claims[i] = placement.Claim{Scope: name, Units: 1}
		}
		// This read is advisory only; Reserve remains the atomic admission authority.
		if !available {
			continue
		}
		caps, hardwareEncoder, e := r.workerCapabilities(ctx, nodewire.Identity{Cluster: r.o.Self.Cluster, NodeID: target.NodeID, Boot: target.Boot}, q)
		if e != nil {
			if errors.Is(e, remotetranscode.ErrUnsupported) {
				failure.Unsupported++
			} else {
				failure.Unavailable++
			}
			continue
		}
		// Reencoded AAC recovery is proven only on the software encoder. This
		// also applies to capacity retries, which pass through this selector.
		if q.Resume != nil && !q.Decision.AudioCopy && (!encoderRecoverySupported(q, "cpu") || hardwareEncoder != "") {
			failure.Unsupported++
			continue
		}
		if !supportedRequest(q, caps) {
			failure.Unsupported++
			continue
		}
		score := transcodeTargetScore{hardware: hardwareEncoder != "" && !q.Decision.VideoCopy && q.Info.Video() != nil, spare: spare, local: target.NodeID == source.NodeID && target.Boot == source.Boot, target: target}
		if !chosen || score.betterThan(bestScore) {
			bestTarget, bestClaims, bestCaps, bestScore, chosen = target, claims, caps, score, true
			bestEncoder = "cpu"
			if score.hardware {
				bestEncoder = hardwareEncoder
			}
		}
	}
	if chosen {
		return bestTarget, bestClaims, bestCaps, bestEncoder, nil
	}
	return placement.Target{}, nil, remotetranscode.Capabilities{}, "", failure
}

// Eligibility and exact-plan support are hard gates. Scores rank only admitted
// candidates; remaining capacity is the bottleneck across all required scopes.
// Reserve still rechecks capacity atomically, including displaced claims.
type transcodeTargetScore struct {
	hardware bool
	spare    int64
	local    bool
	target   placement.Target
}

func (s transcodeTargetScore) betterThan(other transcodeTargetScore) bool {
	if s.hardware != other.hardware {
		return s.hardware
	}
	if s.spare != other.spare {
		return s.spare > other.spare
	}
	if s.local != other.local {
		return s.local
	}
	if s.target.NodeID != other.target.NodeID {
		return s.target.NodeID < other.target.NodeID
	}
	return s.target.Boot < other.target.Boot
}

func (r *Runtime) Session(id string) (core.HLSSession, bool) {
	r.mu.Lock()
	x := r.executions[id]
	var a *remotetranscode.Adapter
	var output *bufferedSession
	var localFallback core.HLSSession
	var abandoned bool
	active := x != nil && !x.stopping && !x.retired && !x.abandonedForLocal && !r.closed
	if x != nil {
		a = x.adapter
		output = x.output
		localFallback = x.localFallback
		abandoned = x.abandonedForLocal
	}
	r.mu.Unlock()
	if abandoned {
		return nil, false
	}
	if x != nil && !active {
		return nil, false
	}
	if localFallback != nil {
		if output != nil {
			return r.recoveryDelivery(output), true
		}
		return &controlledSession{r: r, sessionID: id}, true
	}
	if a == nil {
		if x != nil && !active {
			return nil, false
		}
		return r.mediaSession(id)
	}
	// Published local bytes remain available after an encoder failure, while
	// exact current authority is rechecked at every cache request. This is not
	// evidence of worker retirement or permission to replace it.
	if output != nil {
		if !active {
			return nil, false
		}
		if output.published.Load() {
			return r.recoveryDelivery(output), true
		}
	}
	session, ok := a.Session(id)
	if ok && output != nil {
		return r.recoveryDelivery(output), true
	}
	if ok {
		return &controlledSession{Session: session.(*remotetranscode.Session), r: r, sessionID: id}, true
	}
	return session, ok
}

// OwnsPlexExecution checks the local start, including pending allocation.
// A media replica can read a durable execution without owning this source.
func (r *Runtime) OwnsPlexExecution(id, playID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	x := r.executions[id]
	return x != nil && playID != "" && x.activitySourceID == playID && !x.retired && !x.abandonedForLocal
}

func (r *Runtime) EncoderRetirement(id string) (core.EncoderRetirement, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	x := r.executions[id]
	if x == nil || x.retired || x.abandonedForLocal {
		return nil, false
	}
	return executionRetirement{r: r, id: id, x: x}, true
}

type executionRetirement struct {
	r  *Runtime
	id string
	x  *execution
}

func (t executionRetirement) EncoderDone() <-chan struct{} {
	t.r.mu.Lock()
	defer t.r.mu.Unlock()
	return t.x.done
}
func (t executionRetirement) EncoderErr() error {
	t.r.mu.Lock()
	defer t.r.mu.Unlock()
	if t.x.retired {
		return nil
	}
	return core.ErrEncoderPending
}

func (r *Runtime) Stop(id string) {
	// Publish cancellation for the exact durable generation even when this
	// replica never started it. The coordinator still collects independent
	// encoder, input and source retirement proof before releasing capacity.
	r.stop(context.Background(), id)
}

// RetireForVersionSwitch seals the outgoing execution within the caller's
// budget. A replacement still has to pass the durable placement fence.
func (r *Runtime) RetireForVersionSwitch(ctx context.Context, id string) error {
	outcome, known := r.EncoderRetirement(id)
	if !known {
		prior, err := r.o.Placement.Lookup(ctx, id)
		switch {
		case errors.Is(err, sql.ErrNoRows), errors.Is(err, placement.ErrFenced), err == nil && prior.Retired:
			return nil
		case err != nil:
			return err
		default:
			r.stop(ctx, id)
			return core.ErrEncoderPending
		}
	}
	r.stop(ctx, id)
	select {
	case <-outcome.EncoderDone():
		return outcome.EncoderErr()
	case <-ctx.Done():
		return core.ErrEncoderPending
	}
}

func (r *Runtime) stop(ctx context.Context, id string) {
	// Public Stop seals authority; only the controller maintenance loop may
	// perform worker retirement RPCs. A hung encoder cannot delay this path.
	r.stopLocal(id)
	ctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	if route, err := r.route(ctx, id); err == nil {
		if h, err := r.readOperationGate(ctx, operationKey{r.o.Self.Cluster, id, route.Fence.Generation}); err == nil && h.Gate.Seal == nil && h.Gate.Binding.Route.Fence == route.Fence && r.o.MemberRole(ctx, r.o.Self, config.RoleServer) == nil {
			_, _ = r.recordOperationSeal(ctx, h.Gate.Binding, operationSeal{Actor: r.o.Self, Reason: sealCancellation})
		}
	}
}

func (r *Runtime) stopLocal(id string) {
	var local core.HLSSession
	r.mu.Lock()
	x := r.executions[id]
	if x != nil {
		x.stopping = true
		if x.localFallback != nil && !x.localFallbackClosed {
			x.localFallbackClosed = true
			local = x.localFallback
		}
	}
	r.mu.Unlock()
	if local != nil {
		retireLocalFallbackSession(local)
		r.finishLocalFallbackRetirement(id, local)
	}
}

type bufferedProbeResult struct {
	failedSince           time.Time
	failedProbes          int
	firstFailure          bool
	continuingReplacement bool
	recoverNow            bool
}

func (r *Runtime) recordBufferedProbe(probed *execution, detector string, probeErr error) (bufferedProbeResult, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// A probe can finish after its execution has stopped or changed owners.
	current := r.executions[probed.route.Fence.Session]
	if current == nil || current.route != probed.route || current.epoch != probed.epoch ||
		current.session != probed.session || current.stopping || current.retired || current.localFallback != nil {
		return bufferedProbeResult{}, false
	}

	result := bufferedProbeResult{continuingReplacement: current.replacement != nil}
	if probeErr != nil {
		current.failedProbes++
		if current.failedSince.IsZero() {
			current.failedSince = time.Now()
			result.firstFailure = true
		}
	} else if !result.continuingReplacement {
		current.failedSince = time.Time{}
		current.failedProbes = 0
	}
	result.failedSince, result.failedProbes = current.failedSince, current.failedProbes
	// Positive loss evidence can start recovery without the transient failure grace.
	switch detector {
	case "worker-boot-replaced", "encoder-retired", "status-denied", "status-unreachable":
		result.recoverNow = true
	default:
		result.recoverNow = result.continuingReplacement || result.failedProbes >= 3 &&
			!result.failedSince.IsZero() && time.Since(result.failedSince) >= r.o.EncoderFailureGrace
	}
	return result, true
}

// Tick owns only bounded control work; Cleanup runs separately. A lost renewal
// response is reconciled through worker accepted history, never source replay.
func (r *Runtime) Tick(ctx context.Context) error {
	if !r.control.TryLock() {
		return ErrPending
	}
	defer r.control.Unlock()
	if err := r.maintainCoordinators(ctx); err != nil {
		return err
	}
	r.mu.Lock()
	list := make([]*execution, 0, len(r.executions))
	for _, x := range r.executions {
		copy := *x
		list = append(list, &copy)
	}
	r.mu.Unlock()
	if r.o.ProtocolSealer != nil && r.clockReady() {
		// Read first: Tick runs every second, and an idle node has no
		// expired binding to delete.
		now := time.Now().UnixMilli()
		var expired bool
		if err := r.o.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM clusterplayback_neutral_bindings WHERE expires<?)`, now).Scan(&expired); err != nil {
			return err
		}
		if expired {
			if _, err := r.o.DB.ExecContext(ctx, `DELETE FROM clusterplayback_neutral_bindings WHERE expires<?`, now); err != nil {
				return err
			}
		}
	}
	var result error
	if err := r.reconcileBootRetirements(ctx); err != nil {
		result = err
	}
	if err := r.persistPreparationReceipts(ctx); err != nil {
		result = err
	}
	for _, x := range list {
		if e := ctx.Err(); e != nil {
			return e
		}
		if x.busy {
			continue
		}
		if x.retired {
			if x.hasOutput() && !x.outputReleased {
				// Exact retirement is already proven locally. Retry when
				// the last reader or pending reservation drains.
				_ = r.closeRetiredOutput(x.route.Fence.Session, x.route.Fence)
			}
			if x.replacement != nil || r.hasUnretiredDisplaced(x) {
				if x.localFallback != nil {
					r.reconcileLocalFallbackFailed(ctx, x)
				} else if !r.reconcileStaleExecution(ctx, x) {
					r.reconcileDisplaced(ctx, x)
				}
			}
			continue
		}
		if x.obsoleteOutput != 0 {
			r.releaseObsoleteOutput(ctx, x)
		}
		if x.localFallback != nil {
			if err := r.tickLocalFallback(ctx, x); err != nil {
				result = err
			}
			continue
		}
		if x.reserved && !r.ownsExecution(ctx, x) {
			if r.reconcileStaleExecution(ctx, x) || !x.stopping {
				continue
			}
		}
		if x.reservePending {
			if !r.clockReady() {
				result = ErrDenied
				continue
			}
			rec, e := r.o.Placement.Reserve(ctx, x.request)
			if e != nil {
				var unknown *placement.UnknownOutcome
				if !errors.As(e, &unknown) {
					observed, lookupErr := r.o.Placement.Lookup(ctx, x.request.Session)
					// A business rejection plus a fresh ledger observation proves this
					// immutable operation never reserved. No execution RPC was sent.
					absent := errors.Is(lookupErr, placement.ErrFenced)
					other := lookupErr == nil && observed.Operation != x.request.Operation && observed.Generation <= x.request.ExpectedGeneration
					if absent || other {
						r.mu.Lock()
						current := r.executions[x.request.Session]
						if current != nil && current.request.Operation == x.request.Operation && !current.reserved {
							current.retired = true
							if current.done != nil {
								close(current.done)
							}
							delete(r.executions, x.request.Session)
						}
						r.mu.Unlock()
					}
				}
				result = e
				continue
			}
			x.route.Fence = rec.Fence
			x.reserved = true
			x.reservePending = false
			x.stopping = true
			r.mu.Lock()
			current := r.executions[x.route.Fence.Session]
			if current != nil && current.request.Operation == x.request.Operation {
				current.route = x.route
				current.reserved = true
				current.reservePending = false
				current.stopping = true
			}
			r.mu.Unlock()
		}
		if !x.reserved {
			continue
		}
		if x.replacement != nil {
			r.mu.Lock()
			current := r.executions[x.route.Fence.Session]
			r.mu.Unlock()
			if current != nil {
				if e := r.finishSupersession(ctx, current); e != nil {
					result = e
				}
			}
			continue
		}
		// Stop intent survives frontend changes and coordinator takeover. A seal
		// requests cleanup; it never attests that any producer has exited.
		if h, err := r.readOperationGate(ctx, operationKey{r.o.Self.Cluster, x.route.Fence.Session, x.route.Fence.Generation}); err == nil && h.Gate.Binding.Route.Fence == x.route.Fence && h.Gate.Seal != nil && h.Gate.Seal.Reason == sealCancellation {
			r.stopLocal(x.route.Fence.Session)
			x.stopping = true
		}
		// Remux (and a session that gave up buffering) has no recovery probe.
		// Without status reconciliation an encoder closed by its idle reaper
		// leaves a durable claim charged forever.
		if !x.stopping && x.session != nil && (x.output == nil || x.output.isUnbuffered()) && (r.o.LocalRecovery == nil || x.initial == nil) {
			c, cancel := context.WithTimeout(ctx, r.o.EncoderRPCDeadline)
			err := x.session.Reconcile(c)
			cancel()
			if err == nil {
				r.stopLocal(x.route.Fence.Session)
				x.stopping = true
			}
		}
		r.reconcileDisplaced(ctx, x)
		if e := r.putRoute(ctx, x.route); e != nil {
			if errors.Is(e, ErrDenied) && r.reconcileStaleExecution(ctx, x) {
				continue
			}
			result = e
			continue
		}
		if x.stopping {
			if x.localRecoverDone != nil {
				result = ErrPending
				continue
			}
			if e := r.retire(ctx, x); e != nil {
				result = e
			} else {
				r.mu.Lock()
				current := r.executions[x.route.Fence.Session]
				if current != nil && current.route == x.route {
					if current.localRecoverDone != nil {
						r.mu.Unlock()
						result = ErrPending
						continue
					}
					if !current.retired {
						current.retired = true
						if current.done != nil {
							close(current.done)
						}
					}
				}
				r.mu.Unlock()
				if x.hasOutput() {
					_ = r.closeRetiredOutput(x.route.Fence.Session, x.route.Fence)
				}
				if x.adapter != nil {
					x.adapter.Close()
				}
			}
			continue
		}
		if x.session == nil {
			result = ErrPending
			continue
		}
		if x.output != nil && !x.output.isUnbuffered() && x.initial != nil && encoderRecoverySupported(x.initial.request, x.route.Encoder) {
			probeStarted := time.Now()
			detector, probeErr := r.probeEncoder(ctx, x)
			probeElapsed := time.Since(probeStarted)
			slog.Debug("encoder recovery probe", "session", x.route.Fence.Session, "detector", detector, "probe_elapsed", probeElapsed, "probe_deadline", r.o.EncoderRPCDeadline)
			// A worker idle close after viewer activity ceased is terminal, not
			// an invitation to place an endless chain of replacement encoders.
			if x.session.EncoderErr() == nil && time.Since(x.output.LastAccess()) > 2*time.Minute {
				r.stopLocal(x.route.Fence.Session)
				continue
			}
			probe, current := r.recordBufferedProbe(x, detector, probeErr)
			if !current {
				continue
			}
			if probe.firstFailure {
				slog.Warn("encoder recovery probe failed", "session", x.route.Fence.Session, "generation", x.route.Fence.Generation, "detector", detector, "probe_elapsed", probeElapsed, "probe_deadline", r.o.EncoderRPCDeadline, "failure_grace", r.o.EncoderFailureGrace)
			}
			if probe.recoverNow {
				slog.Warn("encoder recovery decision", "session", x.route.Fence.Session, "generation", x.route.Fence.Generation, "worker", x.route.Fence.Target.NodeID, "worker_boot", x.route.Fence.Target.Boot, "detector", detector, "probe_elapsed", probeElapsed, "probe_deadline", r.o.EncoderRPCDeadline, "failure_grace", r.o.EncoderFailureGrace, "failure_since", probe.failedSince, "failure_elapsed", time.Since(probe.failedSince), "consecutive_failures", probe.failedProbes, "continuing_replacement", probe.continuingReplacement)
				if e := r.recoverEncoder(ctx, x); e != nil {
					result = e
				}
				continue
			}
			if probeErr != nil {
				result = probeErr
				continue
			}
		} else if r.o.LocalRecovery != nil && x.localFallback == nil && x.initial != nil {
			handled, probeErr := r.probeUnbufferedForLocalRecovery(ctx, x)
			if probeErr != nil {
				result = probeErr
			}
			if handled {
				continue
			}
		}
		lease := x.session.Lease()
		if !x.adopted && lease.Deadline.After(time.Now().Add(time.Minute)) {
			continue
		}
		if !r.clockReady() {
			result = ErrDenied
			continue
		}
		deadline := time.Now().Add(2 * time.Minute).UTC().Truncate(time.Millisecond)
		if e := r.o.Placement.Renew(ctx, x.route.Fence, deadline.Add(2*r.o.ClockSkew)); e != nil {
			result = e
			continue
		}
		n := remotetranscode.Renewal{Identity: remoteIdentity(x.route), Operation: lease.Version + 1, PreviousVersion: lease.Version, PreviousDeadline: lease.Deadline, Deadline: deadline}
		if _, e := x.session.Renew(ctx, n); e != nil {
			_ = x.session.Reconcile(ctx)
			accepted := x.session.Lease().Accepted
			if accepted == nil || !equalRenewal(*accepted, n) {
				// A peer may be clock-quarantined. Refusing extension does not
				// revoke the previously accepted monotonic lease; retry until its cap.
				result = ErrPending
				continue
			}
		}
		r.mu.Lock()
		if current := r.executions[x.route.Fence.Session]; current != nil && current.session == x.session {
			current.adopted = false
		}
		r.mu.Unlock()
	}
	// Source activity/retirement can wait on a paused old source after movement.
	// Reconcile healthy encoders and extend their leases before spending the
	// remaining tick budget on that I/O.
	if err := r.tickReopenLives(ctx); err != nil {
		result = err
	}
	r.mu.Lock()
	remote := r.remotePlayback
	r.mu.Unlock()
	if remote != nil {
		if e := remote.tick(ctx); e != nil {
			result = e
		}
	}
	r.forgetTerminal(ctx)
	return result
}
func (r *Runtime) retire(ctx context.Context, x *execution) error {
	// Source handovers preserve the execution fence but change the source
	// PlayID/binding used by terminal evidence. Keep the initial admission
	// immutable and collect receipts against the current durable source route.
	current, err := r.route(ctx, x.route.Fence.Session)
	if err != nil || current.Fence != x.route.Fence {
		return ErrPending
	}
	view := *x
	view.route = current
	x = &view
	if retired, e := r.retainedReceipt(ctx, x.route); e != nil {
		return e
	} else if retired {
		return nil
	}
	if x.foreign {
		return r.retireForeign(ctx, x)
	}
	// A public Stop with an expired SQL budget retains local intent. Persist
	// its cancellation before worker cleanup, so takeover cannot resurrect it.
	if x.initial != nil && x.initial.hasCommitment {
		h, err := r.readOperationGate(ctx, operationKey{r.o.Self.Cluster, x.route.Fence.Session, x.route.Fence.Generation})
		if err != nil {
			return err
		}
		if h.Gate.Seal == nil {
			if _, err = r.recordOperationSeal(ctx, h.Gate.Binding, operationSeal{Actor: r.o.Self, Reason: sealCancellation}); err != nil {
				return err
			}
		}
	}
	if x.session != nil {
		c, cancel := context.WithTimeout(ctx, r.o.EncoderRPCDeadline)
		_ = x.session.RetireEncoderContext(c)
		_ = x.session.Reconcile(c)
		cancel()
		if e := x.session.EncoderErr(); e != nil {
			return e
		}
	} else if x.retirement != nil {
		return ErrPending
	}
	if e := r.retireSourceRoutes(ctx, x.route, "retire"); e != nil {
		return e
	}
	return r.retireWithEvidence(ctx, x.route, "clusterplayback/exact-retirement")
}
func (r *Runtime) verifyRetired(ctx context.Context, f placement.Fence) error {
	if r.unpublishedSealed(ctx, f) {
		return nil
	}
	if route, err := r.route(ctx, f.Session); err == nil && route.Fence == f && r.retiredWorkerBoot(ctx, f) == nil {
		if err := r.sourcesAfterWorkerBoot(ctx, route, "status"); err == nil {
			return nil
		}
	}
	var displacedRaw string
	if err := r.o.DB.QueryRowContext(ctx, `SELECT record FROM placement_displaced WHERE session=? AND generation=?`, f.Session, f.Generation).Scan(&displacedRaw); err == nil {
		var old placement.Record
		if json.Unmarshal([]byte(displacedRaw), &old) == nil && old.Fence == f && r.retiredWorkerBoot(ctx, f) == nil {
			return nil
		}
	}
	r.mu.Lock()
	x := r.executions[f.Session]
	if x != nil {
		for _, old := range x.failed {
			if old.route.Fence == f {
				session := old.session
				localFallback := x.localFallback != nil
				r.mu.Unlock()
				if session != nil && session.EncoderErr() == nil {
					return nil
				}
				if localFallback && r.retiredWorkerBoot(ctx, f) == nil {
					return nil
				}
				return ErrPending
			}
		}
	}
	if x == nil || x.route.Fence != f || x.busy || !x.stopping {
		r.mu.Unlock()
		return ErrPending
	}
	s := x.session
	foreign := x.foreign
	rt := x.route
	r.mu.Unlock()
	if foreign {
		return r.verifyForeign(ctx, rt)
	}
	if s != nil && s.EncoderErr() != nil {
		return ErrPending
	}
	if e := r.retireSourceRoutes(ctx, rt, "status"); e != nil {
		return e
	}
	return nil
}

// Supports answers for the request StartPreparedHLS will actually admit. A
// frontend submits the bounded-copy request before the copy grid is authored,
// so judging the raw request rejects every valid bounded copy.
func (r *Runtime) Supports(q core.HLSRequest) bool { return r.UnsupportedReason(q) == "" }

// UnsupportedReason explains a false Supports for logs: it names the first
// rule that keeps q on the local encoder, or returns "" when q is supported.
func (r *Runtime) UnsupportedReason(q core.HLSRequest) string {
	if !r.fullServerSupportsRequest(q) {
		return "no video conversion"
	}
	return unsupportedRequestReason(transcode.AuthorCopyTimeline(q), r.o.RemoteCapabilities)
}
func (r *Runtime) Allocated(id string) bool {
	r.mu.Lock()
	local := r.executions[id] != nil
	r.mu.Unlock()
	if local {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if r.o.MemberRole(ctx, r.o.Self, config.RoleServer) != nil {
		return false
	}
	record, err := r.o.Placement.Lookup(ctx, id)
	return err == nil && !record.Retired
}

func equalRenewal(a, b remotetranscode.Renewal) bool {
	return a.Identity == b.Identity && a.Operation == b.Operation && a.PreviousVersion == b.PreviousVersion && a.PreviousDeadline.Equal(b.PreviousDeadline) && a.Deadline.Equal(b.Deadline)
}
