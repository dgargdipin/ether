package app

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/clusterplayback"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/sessions"
)

// autoDistributedHLS delegates broker calls dynamically to the active
// auto-managed clusterplayback.Runtime so offload can activate and tear down
// without restarting the broker. When dormant (p.getPlayback() == nil), all
// playback stays 100% local.
type autoDistributedHLS struct {
	p *deploymentRuntime
}

func (d *autoDistributedHLS) active() privatePlayback {
	if d == nil || d.p == nil {
		return nil
	}
	return d.p.getPlayback()
}

func (d *autoDistributedHLS) Supports(q core.HLSRequest) bool {
	rt, ok := d.active().(sessions.DistributedHLS)
	return ok && rt.Supports(q)
}

// UnsupportedReason explains a false Supports for logs.
func (d *autoDistributedHLS) UnsupportedReason(q core.HLSRequest) string {
	active := d.active()
	if active == nil {
		return "node link not ready"
	}
	if rt, ok := active.(interface{ UnsupportedReason(core.HLSRequest) string }); ok {
		return rt.UnsupportedReason(q)
	}
	if rt, ok := active.(sessions.DistributedHLS); !ok || !rt.Supports(q) {
		return "not supported by the node link"
	}
	return ""
}

func (d *autoDistributedHLS) Allocated(id string) bool {
	rt, ok := d.active().(sessions.DistributedHLS)
	return ok && rt.Allocated(id)
}

func (d *autoDistributedHLS) StartDistributedHLS(ctx context.Context, viewerID int64, playID, rev string, q core.HLSRequest) (core.HLSSession, error) {
	rt, ok := d.active().(sessions.DistributedHLS)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return rt.StartDistributedHLS(ctx, viewerID, playID, rev, q)
}

func (d *autoDistributedHLS) Session(id string) (core.HLSSession, bool) {
	rt, ok := d.active().(sessions.DistributedHLS)
	if !ok {
		return nil, false
	}
	return rt.Session(id)
}

func (d *autoDistributedHLS) Stop(id string) {
	if rt, ok := d.active().(sessions.DistributedHLS); ok {
		rt.Stop(id)
	}
}

func (d *autoDistributedHLS) AbandonForLocalFallback(id string) {
	if rt, ok := d.active().(interface{ AbandonForLocalFallback(string) }); ok {
		rt.AbandonForLocalFallback(id)
	}
}

func (d *autoDistributedHLS) OwnsPublicSession(id string) bool {
	rt, ok := d.active().(interface{ OwnsPublicSession(string) bool })
	return ok && rt.OwnsPublicSession(id)
}

func (d *autoDistributedHLS) CheckDistributedHLSSource(viewerID int64, playID, rev string, q core.HLSRequest) error {
	rt, ok := d.active().(interface {
		CheckDistributedHLSSource(int64, string, string, core.HLSRequest) error
	})
	if !ok {
		return core.ErrNotAvailable
	}
	return rt.CheckDistributedHLSSource(viewerID, playID, rev, q)
}

func (d *autoDistributedHLS) EncoderRetirement(id string) (core.EncoderRetirement, bool) {
	rt, ok := d.active().(interface {
		EncoderRetirement(string) (core.EncoderRetirement, bool)
	})
	if !ok {
		return nil, false
	}
	return rt.EncoderRetirement(id)
}

func (d *autoDistributedHLS) RetireForVersionSwitch(ctx context.Context, id string) error {
	rt, ok := d.active().(interface {
		RetireForVersionSwitch(context.Context, string) error
	})
	if !ok {
		return nil
	}
	return rt.RetireForVersionSwitch(ctx, id)
}

func (d *autoDistributedHLS) BindDelivery(fn func(http.ResponseWriter, *http.Request, string)) error {
	if d != nil && d.p != nil {
		d.p.setDeliveryCallback(fn)
	}
	if rt, ok := d.active().(interface {
		BindDelivery(func(http.ResponseWriter, *http.Request, string)) error
	}); ok {
		return rt.BindDelivery(fn)
	}
	return nil
}

func (d *autoDistributedHLS) BindNeutralControl(fn func(context.Context, frontend.SessionAccess, string, string, frontend.Timeline, frontend.StreamRequest) (string, error)) error {
	if d != nil && d.p != nil {
		d.p.setNeutralControlCallback(fn)
	}
	if rt, ok := d.active().(interface {
		BindNeutralControl(func(context.Context, frontend.SessionAccess, string, string, frontend.Timeline, frontend.StreamRequest) (string, error)) error
	}); ok {
		return rt.BindNeutralControl(fn)
	}
	return nil
}

func (d *autoDistributedHLS) BindMediaBrowserDelivery(h http.Handler) error {
	if d != nil && d.p != nil {
		d.p.setDeliveryHandlers(h, nil)
	}
	if rt, ok := d.active().(interface{ BindMediaBrowserDelivery(http.Handler) error }); ok {
		return rt.BindMediaBrowserDelivery(h)
	}
	return nil
}

func (d *autoDistributedHLS) BindPlexDelivery(h http.Handler) error {
	if d != nil && d.p != nil {
		d.p.setDeliveryHandlers(nil, h)
	}
	if rt, ok := d.active().(interface{ BindPlexDelivery(http.Handler) error }); ok {
		return rt.BindPlexDelivery(h)
	}
	return nil
}

func (d *autoDistributedHLS) BindLocalClientSession(ctx context.Context, id string, ps *core.PlaySession) error {
	if rt, ok := d.active().(interface {
		BindLocalClientSession(context.Context, string, *core.PlaySession) error
	}); ok {
		return rt.BindLocalClientSession(ctx, id, ps)
	}
	return nil
}

func (d *autoDistributedHLS) ForwardMedia(w http.ResponseWriter, r *http.Request, id, protocol string) bool {
	rt, ok := d.active().(interface {
		ForwardMedia(http.ResponseWriter, *http.Request, string, string) bool
	})
	return ok && rt.ForwardMedia(w, r, id, protocol)
}

func (d *autoDistributedHLS) ForwardEncodedMedia(w http.ResponseWriter, r *http.Request, id string) bool {
	rt, ok := d.active().(interface {
		ForwardEncodedMedia(http.ResponseWriter, *http.Request, string) bool
	})
	return ok && rt.ForwardEncodedMedia(w, r, id)
}

func (d *autoDistributedHLS) ForwardGrantMedia(w http.ResponseWriter, r *http.Request, id string) bool {
	rt, ok := d.active().(interface {
		ForwardGrantMedia(http.ResponseWriter, *http.Request, string) bool
	})
	return ok && rt.ForwardGrantMedia(w, r, id)
}

func (d *autoDistributedHLS) ForwardNeutralControl(ctx context.Context, a frontend.SessionAccess, id, operation string, timeline frontend.Timeline, request frontend.StreamRequest) (string, bool, error) {
	rt, ok := d.active().(interface {
		ForwardNeutralControl(context.Context, frontend.SessionAccess, string, string, frontend.Timeline, frontend.StreamRequest) (string, bool, error)
	})
	if !ok {
		return "", false, nil
	}
	return rt.ForwardNeutralControl(ctx, a, id, operation, timeline, request)
}

func (d *autoDistributedHLS) SavePlexBinding(ctx context.Context, id string, raw []byte) error {
	rt, ok := d.active().(interface {
		SavePlexBinding(context.Context, string, []byte) error
	})
	if !ok {
		return nil
	}
	return rt.SavePlexBinding(ctx, id, raw)
}

func (d *autoDistributedHLS) LoadPlexBinding(ctx context.Context, id string) ([]byte, error) {
	rt, ok := d.active().(interface {
		LoadPlexBinding(context.Context, string) ([]byte, error)
	})
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return rt.LoadPlexBinding(ctx, id)
}

func (d *autoDistributedHLS) DeleteBinding(ctx context.Context, id string) error {
	rt, ok := d.active().(interface {
		DeleteBinding(context.Context, string) error
	})
	if !ok {
		return nil
	}
	return rt.DeleteBinding(ctx, id)
}

func (d *autoDistributedHLS) SaveNeutralBinding(ctx context.Context, id, protocol string, viewerID int64, deviceID string, raw []byte) error {
	rt, ok := d.active().(interface {
		SaveNeutralBinding(context.Context, string, string, int64, string, []byte) error
	})
	if !ok {
		return core.ErrNotAvailable
	}
	return rt.SaveNeutralBinding(ctx, id, protocol, viewerID, deviceID, raw)
}

func (d *autoDistributedHLS) LoadNeutralBinding(ctx context.Context, id string) ([]byte, error) {
	rt, ok := d.active().(interface {
		LoadNeutralBinding(context.Context, string) ([]byte, error)
	})
	if !ok {
		return nil, core.ErrNotFound
	}
	return rt.LoadNeutralBinding(ctx, id)
}

func (d *autoDistributedHLS) NeutralBindingIDs(ctx context.Context, protocol string, viewerID int64, deviceID string) ([]string, error) {
	rt, ok := d.active().(interface {
		NeutralBindingIDs(context.Context, string, int64, string) ([]string, error)
	})
	if !ok {
		return nil, nil
	}
	return rt.NeutralBindingIDs(ctx, protocol, viewerID, deviceID)
}

func (d *autoDistributedHLS) ClaimNeutralBinding(ctx context.Context, id, node string) error {
	rt, ok := d.active().(interface {
		ClaimNeutralBinding(context.Context, string, string) error
	})
	if !ok {
		return core.ErrNotAvailable
	}
	return rt.ClaimNeutralBinding(ctx, id, node)
}

func (d *autoDistributedHLS) DeleteNeutralBinding(ctx context.Context, id string) error {
	rt, ok := d.active().(interface {
		DeleteNeutralBinding(context.Context, string) error
	})
	if !ok {
		return nil
	}
	return rt.DeleteNeutralBinding(ctx, id)
}

func (d *autoDistributedHLS) NeutralSessionCurrent(ctx context.Context, id string) bool {
	rt, ok := d.active().(interface {
		NeutralSessionCurrent(context.Context, string) bool
	})
	return ok && rt.NeutralSessionCurrent(ctx, id)
}

func (d *autoDistributedHLS) NeutralMediaCurrent(ctx context.Context, id string) bool {
	rt, ok := d.active().(interface {
		NeutralMediaCurrent(context.Context, string) bool
	})
	return ok && rt.NeutralMediaCurrent(ctx, id)
}

func (a *App) distributedHLS() sessions.DistributedHLS {
	if a.deployment == nil {
		return nil
	}
	if a.deployment.autoManaged {
		return &autoDistributedHLS{p: a.deployment}
	}
	runtime, _ := a.deployment.getPlayback().(sessions.DistributedHLS)
	return runtime
}

type drainBarrierSnapshot struct {
	total, runtime, sessions int
	categories               *clusterconfig.DrainPendingCategories
}

func (a *App) privatePending(ctx context.Context) (int, error) {
	st, err := a.privatePendingSnapshot(ctx)
	return st.total, err
}

func (a *App) privatePendingSnapshot(ctx context.Context) (drainBarrierSnapshot, error) {
	st := drainBarrierSnapshot{total: -1, runtime: -1}
	if a.brokerPlayback != nil {
		st.sessions = len(a.brokerPlayback.Sessions())
	} else if a.playback != nil {
		st.sessions = len(a.playback.Sessions())
	}
	if a.deployment == nil {
		return st, errors.New("retirement accounting unavailable")
	}
	pb := a.deployment.getPlayback()
	if pb == nil && a.deployment.autoManaged {
		st.runtime = 0
		st.total = st.sessions
		return st, nil
	}
	if rt, ok := pb.(interface {
		PendingDetails(context.Context) (clusterplayback.ResponsibilityCounts, error)
	}); ok {
		counts, err := rt.PendingDetails(ctx)
		if err != nil {
			return st, err
		}
		st.runtime = counts.Total()
		st.categories = &clusterconfig.DrainPendingCategories{
			SourcePreparations: counts.SourcePreparations, PreparationLifetimes: counts.PreparationLifetimes, PreparationReceipts: counts.PreparationReceipts,
			SourceLifetimes: counts.SourceLifetimes, SourceCallbacks: counts.SourceCallbacks,
			EncoderStarts: counts.EncoderStarts, EncoderTokens: counts.EncoderTokens, Inputs: counts.Inputs,
			RemotePreparing: counts.RemotePreparing, RemoteLive: counts.RemoteLive, RemoteRetiring: counts.RemoteRetiring,
			Executions: counts.Executions, Reopens: counts.Reopens, Placements: counts.Placements,
		}
	} else if rt, ok := pb.(interface {
		Pending(context.Context) (int, error)
	}); ok {
		n, err := rt.Pending(ctx)
		if err != nil {
			return st, err
		}
		st.runtime = n
	} else {
		return st, errors.New("retirement accounting unavailable")
	}
	if st.runtime < 0 {
		return drainBarrierSnapshot{total: -1, runtime: -1, sessions: st.sessions}, errors.New("retirement accounting unconfirmed")
	}
	st.total = st.runtime + st.sessions
	return st, nil
}
func (a *App) pollDrain(ctx context.Context) {
	if a.deployment == nil || a.deployment.autoManaged {
		return
	}
	req, err := clusterconfig.ReadDrainControl(a.opts.DataDir, clusterconfig.DrainRequestFile)
	if err != nil || req.Boot != a.cluster.Self().Incarnation || req.Operation == "" || req.State != "requested" {
		return
	}
	a.draining.Store(true)
	a.emitClusterNodeDraining(req.Operation)
	if remote, ok := a.brokerPlayback.(interface{ SetDraining(bool) }); ok {
		remote.SetDraining(true)
	}
	if a.playback != nil {
		a.playback.SetDraining(true)
	}
	st, err := a.privatePendingSnapshot(ctx)
	req.Pending = st.total
	req.PendingRuntime, req.PendingCategories = nil, nil
	req.PendingSessions = &st.sessions
	if err == nil {
		req.PendingRuntime, req.PendingCategories = &st.runtime, st.categories
	}
	req.State = "draining"
	if err == nil && st.total == 0 {
		req.State = "drained"
	}
	_ = clusterconfig.WriteDrainControl(a.opts.DataDir, clusterconfig.DrainStatusFile, req)
}

// drainPrivate keeps membership, TLS, existing-media handlers and independent
// Tick/cleanup alive. Deadline ends waiting, never proves ownership retirement.
func (a *App) drainPrivate() {
	if a.deployment == nil {
		return
	}
	if a.deployment.autoManaged && a.deployment.getPlayback() == nil {
		// Dormant auto-managed node has no private runtime or remote ownership.
		return
	}
	a.draining.Store(true)
	a.emitClusterNodeDraining("shutdown")
	if remote, ok := a.brokerPlayback.(interface{ SetDraining(bool) }); ok {
		remote.SetDraining(true)
	}
	if a.playback != nil {
		a.playback.SetDraining(true)
	}
	a.stepDownForShutdown()
	drainSeconds := a.deployment.settings.DrainSeconds
	if a.deployment.autoManaged && drainSeconds <= 0 {
		drainSeconds = 5
	}
	deadline := time.NewTimer(time.Duration(drainSeconds) * time.Second)
	defer deadline.Stop()
	expired := false
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		op, done := context.WithTimeout(context.Background(), time.Second)
		pending, err := a.privatePending(op)
		done()
		if err == nil && pending == 0 {
			return
		}
		select {
		case <-deadline.C:
			if a.deployment.autoManaged {
				if a.log != nil {
					a.log.Warn("auto private runtime drain deadline reached; proceeding with shutdown")
				}
				return
			}
			if !expired {
				a.log.Warn("private runtime drain deadline reached; keeping membership and cleanup alive with unresolved ownership")
				expired = true
			}
		case <-tick.C:
		}
	}
}
