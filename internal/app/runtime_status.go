package app

import (
	"runtime"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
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

// runsNode reports whether the private runtime is the runtime this node
// actually serves from, so its readiness is the node's readiness. Configured
// deployments and auto-managed specialists (which never open the full
// server's public listener) run on it. An auto-managed full server serves
// from its public listener and only adds an optional private offload runtime.
func (p *deploymentRuntime) runsNode() bool {
	return p != nil && (!p.autoManaged || !p.settings.Roles.FullServer())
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
	if !p.runsNode() || self.ID == "" || self.Incarnation == "" {
		return nil
	}
	st := &selfRuntimeStatus{NodeID: self.ID, Boot: self.Incarnation, RuntimeSampledAt: time.Now().UTC(), Protocol: p.protocol.Load(), Started: p.started.Load(), ReadyExisting: p.ready.Load(), AcceptingNew: a.privateAdmissionReady(), Draining: a.nodeDraining()}
	if q := p.quota.Load(); q != nil {
		copy := *q
		st.Quota = &copy
	}
	if tel := p.getTelemetry(); tel != nil {
		resources := tel.Snapshot()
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
// Each node reports the runtime it actually runs: a full server without its
// own private runtime reports its public listener, every other node (including
// an auto-managed specialist, which has no public listener) its private one.
func (a *App) nodeDiagnostics() *cluster.Diagnostics {
	p := a.deployment
	if !p.runsNode() {
		if !a.clustered() {
			return nil
		}
		return a.fullServerDiagnostics()
	}
	d := &cluster.Diagnostics{SampledAt: time.Now().UTC(), ReadyExisting: p.ready.Load(), AcceptingNew: a.privateAdmissionReady(), Draining: a.nodeDraining()}
	if loss := p.readinessLoss.Load(); loss != nil {
		d.ReadinessReason = string(loss.reason)
	}
	// Placement can leave a healthy Live TV specialist idle. Keep this
	// independent of readiness so a failure is visible even while idle.
	if p.settings.Roles.Has(config.RoleLiveTV) && a.cfg != nil && a.cluster != nil {
		selected := a.cfg.Get().LiveTV.NodeID
		switch {
		case selected == "":
			d.Inactive, d.InactiveReason = true, "liveTVServerNodes"
		case selected != a.cluster.Self().ID:
			d.Inactive, d.InactiveReason = true, "liveTVOtherNode"
		}
	}
	a.addClockDiagnostics(d)
	if p.settings.Roles.Has("transcode") && !p.settings.Roles.FullServer() {
		capacity := p.settings.Capacity
		d.TranscodeCapacity = &capacity
		if p.encoder != nil {
			used := p.encoder.EncodingCount()
			remote := used
			d.Transcodes = &used
			d.RemoteTranscodes = &remote
			d.Codecs = append([]string(nil), p.encoder.HWAccel().Encoders...)
		}
	} else if p.settings.Roles.FullServer() {
		a.addFullServerTranscodeDiagnostics(d)
	}
	if p.settings.Roles.Has("source") {
		a.addSourceDiagnostics(d)
	}
	a.attachSystemLoadDiagnostics(d)
	return d
}

// Servers without private playback use this advisory threshold. The actual
// private playback admission limit comes from the configured pairwise bound.
const fullServerClockSkewWarn = 2 * time.Second

func (a *App) fullServerDiagnostics() *cluster.Diagnostics {
	serving := a.serving.Load()
	draining := a.nodeDraining()
	d := &cluster.Diagnostics{SampledAt: time.Now().UTC(), ReadyExisting: serving, AcceptingNew: serving && !draining, Draining: draining}
	a.addClockDiagnostics(d)
	a.addFullServerTranscodeDiagnostics(d)
	a.addSourceDiagnostics(d)
	a.attachSystemLoadDiagnostics(d)
	return d
}

type diagnosticsTranscoder interface {
	EncodingCount() int
	HWAccel() core.HWAccel
}

func (a *App) diagnosticsTranscoder() diagnosticsTranscoder {
	if a.transcoder != nil {
		return a.transcoder
	}
	if tc, ok := any(a.opts.FixtureTranscoder).(diagnosticsTranscoder); ok && tc != nil {
		return tc
	}
	return nil
}

func (a *App) addFullServerTranscodeDiagnostics(d *cluster.Diagnostics) {
	tc := a.diagnosticsTranscoder()
	if tc == nil {
		return
	}
	var capacity int
	if lim, ok := any(tc).(interface{ VideoEncoderLimit() int }); ok {
		capacity = lim.VideoEncoderLimit()
	} else if a.cfg != nil {
		capacity = max(0, a.cfg.Read().Transcode.MaxTranscodes)
	}
	d.TranscodeCapacity = &capacity
	used := tc.EncodingCount()
	d.Transcodes = &used
	if rc, ok := any(tc).(interface{ RemoteEncodingCount() int }); ok {
		remote := rc.RemoteEncodingCount()
		d.RemoteTranscodes = &remote
	}
	hw := tc.HWAccel
	// Node status never waits for a hardware detection in progress.
	if current, ok := tc.(interface{ CurrentHWAccel() core.HWAccel }); ok {
		hw = current.CurrentHWAccel
	}
	d.Codecs = append([]string(nil), hw().Encoders...)
}

func (a *App) addSourceDiagnostics(d *cluster.Diagnostics) {
	if a.fetcher == nil || d == nil {
		return
	}
	used, capacity := 0, 0
	for _, provider := range a.fetcher.Stats() {
		used += provider.ActiveConnections
		capacity += provider.MaxConnections
	}
	d.SourceConnections, d.SourceConnectionCapacity = &used, &capacity
}

func (a *App) attachSystemLoadDiagnostics(d *cluster.Diagnostics) {
	if a.load == nil || d == nil {
		return
	}
	snap := a.load.Snapshot()
	if snap.Current != nil {
		if snap.Current.CPUAt != nil {
			cpu := snap.Current.CPU
			d.CPUPercent = &cpu
		}
		if snap.Current.MemUsed > 0 || snap.Current.MemTotal > 0 || snap.MemTotal > 0 {
			used := snap.Current.MemUsed
			d.MemoryUsedBytes = &used
		}
	}
	memTotal := snap.MemTotal
	if memTotal == 0 && snap.Current != nil {
		memTotal = snap.Current.MemTotal
	}
	if memTotal > 0 {
		d.MemoryTotalBytes = &memTotal
	}
}

// addClockDiagnostics mirrors the private playback gate or reports an advisory
// on a full server without a private playback clock bound.
func (a *App) addClockDiagnostics(d *cluster.Diagnostics) {
	clock, ok := a.cluster.(interface{ ClockStatus() cluster.ClockStatus })
	if !ok {
		return
	}
	sample := clock.ClockStatus()
	d.OS = runtime.GOOS
	bounded := a.deployment.runsNode() || sample.BoundKnown || sample.Bound > 0
	if bounded || !sample.SampledAt.IsZero() {
		d.Clock = &sample
	}
	if bounded {
		if reason := sample.AdmissionIssue(); reason != "" {
			d.AcceptingNew = false
			if d.ReadinessReason == "" {
				d.ReadinessReason = reason
			}
		}
	} else if sample.OffsetExceeds(fullServerClockSkewWarn) {
		d.ReadinessReason = "clock_skew"
	}
}
