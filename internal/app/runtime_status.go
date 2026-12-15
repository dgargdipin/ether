package app

import (
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/placement"
)

// Runtime observations are local to this exact process. They are not membership
// heartbeats, remote readiness observations or assignment/retirement evidence.
type selfRuntimeStatus struct {
	NodeID           string                 `json:"nodeId"`
	Boot             string                 `json:"boot"`
	RuntimeSampledAt time.Time              `json:"runtimeSampledAt"`
	Protocol         uint32                 `json:"protocol"`
	Started          bool                   `json:"started"`
	ReadyExisting    bool                   `json:"readyExisting"`
	AcceptingNew     bool                   `json:"acceptingNew"`
	Draining         bool                   `json:"draining"`
	Quota            *runtimeQuotaSnapshot  `json:"quota,omitempty"`
	Resources        *hoststat.NodeSnapshot `json:"resources,omitempty"`
}

type runtimeQuotaSnapshot struct {
	SampledAt time.Time             `json:"sampledAt"`
	Status    placement.QuotaStatus `json:"status"`
}

func (a *App) privateAdmissionReady() bool {
	p := a.deployment
	return p != nil && p.ready.Load() && p.quotaOpen.Load() && !a.nodeDraining() && a.privateClockReady()
}

func (p *deploymentRuntime) quotaStatus() *placement.QuotaStatus {
	if q := p.quota.Load(); q != nil {
		status := q.Status
		return &status
	}
	return nil
}

// self is the SAME captured local identity emitted by clusterHandler. Nothing
// is inferred from Nodes or from a caller-supplied node/boot. Cached telemetry
// keeps each metric's original At/State; response time never refreshes its age.
func (a *App) selfRuntimeSnapshot(self cluster.Node) *selfRuntimeStatus {
	p := a.deployment
	if p == nil || self.ID == "" || self.Incarnation == "" {
		return nil
	}
	st := &selfRuntimeStatus{NodeID: self.ID, Boot: self.Incarnation, RuntimeSampledAt: time.Now().UTC(), Protocol: p.protocol.Load(), Started: p.started.Load(), ReadyExisting: p.ready.Load(), AcceptingNew: a.privateAdmissionReady(), Draining: a.nodeDraining()}
	if q := p.quota.Load(); q != nil {
		copy := *q
		st.Quota = &copy
	}
	if p.telemetry != nil {
		resources := p.telemetry.Snapshot()
		st.Resources = &resources
	}
	return st
}

func (a *App) privateClockReady() bool {
	if clock, ok := a.cluster.(interface{ ClockReady() bool }); ok {
		return clock.ClockReady()
	}
	return true
}
func (a *App) privateAdmissionReason() string {
	if !a.privateClockReady() {
		return "clock_skew"
	}
	return ""
}

// Diagnostics uses local observations only, without membership callbacks.
func (a *App) nodeDiagnostics() *cluster.Diagnostics {
	p := a.deployment
	if p == nil {
		if !a.clustered() {
			return nil
		}
		return a.fullServerDiagnostics()
	}
	d := &cluster.Diagnostics{SampledAt: time.Now().UTC(), ReadyExisting: p.ready.Load(), AcceptingNew: a.privateAdmissionReady(), Draining: a.nodeDraining()}
	if loss := p.readinessLoss.Load(); loss != nil {
		d.ReadinessReason = string(loss.reason)
	}
	a.addClockDiagnostics(d)
	if p.settings.Roles.Has("transcode") && !p.settings.Roles.FullServer() {
		capacity := p.settings.Capacity
		d.TranscodeCapacity = &capacity
		if p.encoder != nil {
			used := p.encoder.EncodingCount()
			d.Transcodes = &used
			d.Codecs = append([]string(nil), p.encoder.HWAccel().Encoders...)
			d.Codecs = append([]string(nil), p.encoder.HWAccel().Encoders...)
		}
	}
	if p.settings.Roles.Has("source") && a.fetcher != nil {
		used, capacity := 0, 0
		for _, provider := range a.fetcher.Stats() {
			used += provider.ActiveConnections
			capacity += provider.MaxConnections
		}
		d.SourceConnections, d.SourceConnectionCapacity = &used, &capacity
	}
	return d
}

// fullServerClockSkewWarn matches SKEW_WARN_NS in the cluster console.
// Full servers without a deployment file have no configured pairwise placement
// clock bound (ClockBoundKnown is false, so ClockStatus.Ready is always false);
// warn on measured skew beyond this threshold without relaxing placement fences.
const fullServerClockSkewWarn = 2 * time.Second

// fullServerDiagnostics is readiness for a cluster node started without a
// deployment file: the Docker, desktop and binary installs that join with a
// token. They have no private playback runtime, so readiness is the public
// listener itself: it serves existing streams once it is open, and takes new
// ones unless the node drains or its clock is too far off the database's.
// Without this the console has nothing to show for these nodes and reports
// "Playback readiness is not reported" for every one of them.
func (a *App) fullServerDiagnostics() *cluster.Diagnostics {
	serving := a.serving.Load()
	draining := a.nodeDraining()
	d := &cluster.Diagnostics{SampledAt: time.Now().UTC(), ReadyExisting: serving, AcceptingNew: serving && !draining, Draining: draining}
	if clock, ok := a.cluster.(interface{ ClockStatus() cluster.ClockStatus }); ok {
		sample := clock.ClockStatus()
		if !sample.SampledAt.IsZero() {
			d.Clock = &sample
		}
		if sample.Bound > 0 {
			if !sample.Ready {
				d.AcceptingNew = false
				d.ReadinessReason = "clock_skew"
			}
		} else if !sample.SampledAt.IsZero() && (sample.ClockSkew > fullServerClockSkewWarn || sample.ClockSkew < -fullServerClockSkewWarn) {
			d.AcceptingNew = false
			d.ReadinessReason = "clock_skew"
		}
	}
	return d
}

// addClockDiagnostics attaches this node's clock sample. A clock outside the
// bound stops new work and names the reason.
func (a *App) addClockDiagnostics(d *cluster.Diagnostics) {
	clock, ok := a.cluster.(interface{ ClockStatus() cluster.ClockStatus })
	if !ok {
		return
	}
	sample := clock.ClockStatus()
	d.Clock = &sample
	if !sample.Ready {
		d.AcceptingNew = false
		d.ReadinessReason = "clock_skew"
	}
}
