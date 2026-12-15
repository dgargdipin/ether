package uploadbudget

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	// CapSourceUploadBudget marks a stream whose bitrate cap was chosen by the
	// shared remote upload budget.
	CapSourceUploadBudget = "upload_budget"

	reconcileTick = 5 * time.Second
)

// Options wires the upload budget coordinator into Ether's live runtime.
type Options struct {
	Logger *slog.Logger
	Now    func() time.Time

	// OverrideKbps reads transcode.remoteUploadBudgetKbps (0 = auto).
	OverrideKbps func() int
	// VideoTranscodingOff reports whether movies/shows forbid video encoding.
	VideoTranscodingOff func() bool

	// ActiveSessions snapshots Ether VOD and Live TV sessions, including paused
	// and starting sessions. Only playing sessions contribute current demand.
	ActiveSessions func() []*core.PlaySession
	// AdaptiveTarget captures the live encoder and an apply function bound to it.
	AdaptiveTarget func(sessionID string) AdaptiveTarget
	// AdaptiveInfo returns a running HLS session's ladder rung bitrates (kbps,
	// high->low) and current budget cap, or ok=false when not an adaptive HLS
	// session.
	AdaptiveInfo func(sessionID string) (rungsKbps []int, currentCapKbps int, adaptive bool)
	// ApplySessionCap updates a running adaptive HLS remote stream's dynamic
	// upload budget cap (0 clears the cap to step back up).
	ApplySessionCap func(sessionID string, capKbps int) (applied bool, rungID string)

	// Poller optionally queries already-linked sibling PMS servers while Ether
	// has active remote streams.
	Poller *PMSPoller
}

// AdaptiveTarget describes the live encoder at reconciliation time.
type AdaptiveTarget struct {
	ID            string
	Encoder       core.HLSSession
	RungsKbps     []int
	CurrentCap    int
	ClampFloorGap bool
	Apply         func(capKbps, floorKbps int) (bool, string)
}

// StatusSnapshot is the live upload budget status exposed to the owner console.
type StatusSnapshot struct {
	Enabled             bool                   `json:"enabled"`
	Source              string                 `json:"source"` // "override" | "learning"
	OverrideKbps        int                    `json:"overrideKbps"`
	MeasuredKbps        int                    `json:"measuredKbps"`
	MeasuredSamples     int                    `json:"measuredSamples"`
	EffectiveKbps       int                    `json:"effectiveKbps"`
	UsableKbps          int                    `json:"usableKbps"`
	EtherRemoteKbps     int                    `json:"etherRemoteKbps"`
	EtherRemoteStreams  int                    `json:"etherRemoteStreams"`
	BudgetCappedStreams int                    `json:"budgetCappedStreams"`
	OtherPMSKbps        int                    `json:"otherPmsKbps"`
	OtherPMSStreams     int                    `json:"otherPmsStreams"`
	TotalUsedKbps       int                    `json:"totalUsedKbps"`
	OtherServers        []ExternalServerStatus `json:"otherServers,omitempty"`
}

type sessionCapRecord struct {
	capKbps    int
	fromBudget bool
	updatedAt  time.Time
}

// Manager coordinates passive upload capacity estimation, dynamic remote
// stream admission caps, adaptive HLS rung stepping with hysteresis, and
// conditional sibling PMS bandwidth polling.
type Manager struct {
	opts       Options
	log        *slog.Logger
	now        func() time.Time
	estimator  *Estimator
	hysteresis *HysteresisController
	poller     *PMSPoller

	admissionMu   sync.Mutex
	mu            sync.Mutex
	opening       map[*Reservation]openingDemand
	capped        map[string]sessionCapRecord
	lastBufEvents map[string]int
	lastStallAt   map[string]time.Time

	wake chan struct{}
}

// NewManager creates an upload budget coordinator. Call Run in a background
// goroutine to keep sibling PMS readings and adaptive rungs reconciled while
// remote streams are active.
func NewManager(opts Options) *Manager {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Manager{
		opts:          opts,
		log:           opts.Logger,
		now:           opts.Now,
		estimator:     NewEstimator(opts.Now),
		hysteresis:    NewHysteresisController(),
		poller:        opts.Poller,
		capped:        map[string]sessionCapRecord{},
		opening:       map[*Reservation]openingDemand{},
		lastBufEvents: map[string]int{},
		lastStallAt:   map[string]time.Time{},
		wake:          make(chan struct{}, 1),
	}
}

// configuredCapacity returns the owner-configured total. Passive delivery
// measurements are used only in Status.
func (m *Manager) configuredCapacity() int {
	if m.opts.OverrideKbps == nil {
		return 0
	}
	return max(0, m.opts.OverrideKbps())
}

// NoteBufferEvents tracks a session's cumulative client BufferEvents count and
// returns true only when BufferEvents increased since the previous check.
func (m *Manager) NoteBufferEvents(sessionID string, bufferEvents int) bool {
	if m == nil || sessionID == "" || bufferEvents <= 0 {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lastBufEvents == nil {
		m.lastBufEvents = map[string]int{}
	}
	prev := m.lastBufEvents[sessionID]
	if bufferEvents > prev {
		m.lastBufEvents[sessionID] = bufferEvents
		m.lastStallAt[sessionID] = m.now()
		m.OnSessionsChanged()
		return true
	}
	return false
}

// RemoteCapForNewStream computes the dynamic bitrate cap for a newly starting
// stream. LAN streams (!remote) are never affected. Direct-play-only streams
// (allowTranscoding == false or VideoTranscodingOff) are never forced to
// transcode.
func (m *Manager) RemoteCapForNewStream(ctx context.Context, sessionID string, caps core.ClientCaps, allowTranscoding bool, existingCapKbps int, demandKbps int) (capKbps int, fromBudget bool) {
	cap, fromBudget, _ := m.admit(ctx, sessionID, caps, allowTranscoding, existingCapKbps, demandKbps, 0)
	return cap, fromBudget
}

// ReserveNewStream computes a cap and records its demand atomically with
// respect to other admissions.
func (m *Manager) ReserveNewStream(ctx context.Context, sessionID string, caps core.ClientCaps, allowTranscoding bool, existingCapKbps, demandKbps int, ttl time.Duration) (int, bool, *Reservation) {
	return m.admit(ctx, sessionID, caps, allowTranscoding, existingCapKbps, demandKbps, ttl)
}

func (m *Manager) admit(ctx context.Context, sessionID string, caps core.ClientCaps, allowTranscoding bool, existingCapKbps, demandKbps int, ttl time.Duration) (int, bool, *Reservation) {
	if m == nil || !caps.Remote {
		return existingCapKbps, false, nil
	}
	allowTranscoding = allowTranscoding && (m.opts.VideoTranscodingOff == nil || !m.opts.VideoTranscodingOff())
	if !allowTranscoding && ttl == 0 {
		return existingCapKbps, false, nil
	}

	m.OnSessionsChanged()
	usableKbps := UsableBudgetKbps(m.configuredCapacity())
	if usableKbps <= 0 {
		return existingCapKbps, false, nil
	}

	m.admissionMu.Lock()
	defer m.admissionMu.Unlock()

	sessions := m.sessions()
	active := m.activeStreams(sessions)
	now := m.now()
	congested := m.recentStall(active, now)
	for i := range active {
		active[i].MinKbps = streamFloor(active[i].Client, usableKbps, congested)
	}
	externalKbps := m.poller.Snapshot().TotalKbps
	capKbps, fromBudget := existingCapKbps, false
	self, _ := ctx.Value(reservationKey{}).(*Reservation)

	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneOpeningLocked(sessions, now)
	if allowTranscoding {
		for r, demand := range m.opening {
			if r != self {
				externalKbps += demand.kbps
			}
		}
		floor := streamFloor(caps, usableKbps, congested)
		budgetCap := AllocateForNewStream(usableKbps, externalKbps, active, sessionID, demandKbps, existingCapKbps, floor)
		if budgetCap > 0 && (existingCapKbps == 0 || budgetCap < existingCapKbps) {
			capKbps = budgetCap
			fromBudget = demandKbps <= 0 || demandKbps > budgetCap
		}
	}
	var reservation *Reservation
	if ttl > 0 {
		expected := demandKbps
		if allowTranscoding && capKbps > 0 && (expected <= 0 || capKbps < expected) {
			expected = capKbps
		}
		if expected <= 0 {
			expected = usableKbps
		}
		reservation = &Reservation{manager: m}
		m.opening[reservation] = openingDemand{kbps: expected, expiresAt: now.Add(ttl)}
	}
	return capKbps, fromBudget, reservation
}

// RecordSessionCap records or clears whether sessionID's active bitrate cap
// came from the shared upload budget.
func (m *Manager) RecordSessionCap(sessionID string, capKbps int, fromBudget bool) {
	if m == nil || sessionID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !fromBudget || capKbps <= 0 {
		delete(m.capped, sessionID)
		return
	}
	m.capped[sessionID] = sessionCapRecord{
		capKbps:    capKbps,
		fromBudget: true,
		updatedAt:  m.now(),
	}
}

// SessionBudgetCap reports whether sessionID is currently capped by the shared
// upload budget and at what kbps ceiling.
func (m *Manager) SessionBudgetCap(sessionID string) (capKbps int, active bool) {
	if m == nil || sessionID == "" {
		return 0, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.capped[sessionID]
	if !ok || !rec.fromBudget || rec.capKbps <= 0 {
		return 0, false
	}
	return rec.capKbps, true
}

// ObserveDelivery records a passive remote delivery timing/backlog measurement
// into the upload capacity estimator, combining it with any concurrent remote
// Ether streams and sibling PMS WAN bandwidth.
func (m *Manager) ObserveDelivery(sessionID string, obs Observation) bool {
	if m == nil {
		return false
	}
	if obs.At.IsZero() {
		obs.At = m.now()
	}
	if obs.SessionID == "" {
		obs.SessionID = sessionID
	}
	streamRate := obs.StreamRateKbps
	if streamRate <= 0 && obs.Bytes > 0 && obs.Duration > 0 {
		streamRate = int(float64(obs.Bytes*8) / obs.Duration.Seconds() / 1000)
	}
	obs.StreamRateKbps = streamRate

	// Combine with other concurrently active remote streams so aggregate uplink
	// usage is measured rather than one stream's fraction of a shared pipe.
	otherKbps := 0
	concurrent := 1
	for _, s := range m.snapshotActiveStreams() {
		if !s.Remote || (sessionID != "" && s.ID == sessionID) {
			continue
		}
		concurrent++
		if s.BitrateKbps > 0 {
			otherKbps += s.BitrateKbps
		}
	}
	if m.poller != nil {
		ext := m.poller.Snapshot()
		otherKbps += ext.TotalKbps
		concurrent += ext.RemoteStreams
	}
	if obs.AggregateKbps < streamRate+otherKbps {
		obs.AggregateKbps = streamRate + otherKbps
	}
	if obs.ConcurrentStreams < concurrent {
		obs.ConcurrentStreams = concurrent
	}

	return m.estimator.Observe(obs)
}

// InvalidateLinkedPMS drops cached readings when an owner edits a link.
func (m *Manager) InvalidateLinkedPMS() {
	if m.poller != nil {
		m.poller.invalidate()
	}
	m.OnSessionsChanged()
}

// OnSessionsChanged signals the background coordinator to reconcile active
// remote streams and conditional sibling PMS polling.
func (m *Manager) OnSessionsChanged() {
	if m == nil {
		return
	}
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Run refreshes linked PMS usage and reconciles adaptive HLS rungs until ctx
// is cancelled. Network requests run separately from the controller.
func (m *Manager) Run(ctx context.Context) {
	if m == nil {
		return
	}
	ticker := time.NewTicker(reconcileTick)
	defer ticker.Stop()
	var poll, refreshed chan struct{}
	if m.poller != nil {
		poll = make(chan struct{}, 1)
		refreshed = make(chan struct{}, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				select {
				case <-ctx.Done():
					return
				case <-poll:
					if m.hasActiveRemoteStream() && m.poller.pollIfDue(ctx, false) {
						select {
						case refreshed <- struct{}{}:
						default:
						}
					}
				}
			}
		}()
		defer func() { <-done }()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
		case <-ticker.C:
		case <-refreshed:
			m.reconcile()
			continue
		}
		select {
		case poll <- struct{}{}:
		default:
		}
		m.reconcile()
	}
}

func (m *Manager) hasActiveRemoteStream() bool {
	if m.opts.ActiveSessions == nil {
		return false
	}
	for _, ps := range m.opts.ActiveSessions() {
		if core.SessionActiveStream(ps) && ps.Client.Remote {
			return true
		}
	}
	return false
}

// ReconcileOnce refreshes linked PMS usage before running a synchronous
// controller pass. Run uses the same controller with cached usage.
func (m *Manager) ReconcileOnce(ctx context.Context) []Adjustment {
	if m == nil {
		return nil
	}
	if m.poller != nil && m.hasActiveRemoteStream() {
		m.poller.pollIfDue(ctx, false)
	}
	return m.reconcile()
}

func (m *Manager) reconcile() []Adjustment {
	m.admissionMu.Lock()
	sessions := m.sessions()
	now := m.now()
	m.reconcileLifecycle(sessions, now)
	active := m.activeStreams(sessions)
	m.admissionMu.Unlock()

	remoteCount := 0
	for _, s := range active {
		if s.Remote {
			remoteCount++
			m.NoteBufferEvents(s.ID, s.BufferEvents)
		}
	}

	if remoteCount == 0 {
		// Still tick hysteresis with empty active list so state cleans up.
		_ = m.hysteresis.Reconcile(now, 0, 0, nil, false)
		return nil
	}

	if m.opts.VideoTranscodingOff != nil && m.opts.VideoTranscodingOff() {
		return nil
	}

	override := m.configuredCapacity()
	usableKbps := UsableBudgetKbps(override)
	externalKbps := m.poller.Snapshot().TotalKbps
	allowDownshift := m.recentStall(active, now)
	for i := range active {
		active[i].MinKbps = streamFloor(active[i].Client, usableKbps, allowDownshift)
	}
	adjustments := m.hysteresis.Reconcile(now, usableKbps, externalKbps, active, allowDownshift)
	if len(adjustments) == 0 || (m.opts.AdaptiveTarget == nil && m.opts.ApplySessionCap == nil) {
		return adjustments
	}
	targets := make(map[string]ActiveStream, len(active))
	for _, stream := range active {
		targets[stream.ID] = stream
	}
	applied := make([]Adjustment, 0, len(adjustments))
	for _, adj := range adjustments {
		stream := targets[adj.SessionID]
		var ok bool
		var rungID string
		if stream.target.Apply != nil {
			floor := 0
			if adj.StepDown {
				floor = stream.MinKbps
			}
			ok, rungID = stream.target.Apply(adj.CapKbps, floor)
		} else if m.opts.ApplySessionCap != nil {
			ok, rungID = m.opts.ApplySessionCap(adj.SessionID, adj.CapKbps)
		} else {
			continue
		}
		m.hysteresis.acknowledge(m.now(), adj.SessionID, stream.target.Encoder, ok)
		if !ok {
			continue
		}
		m.log.Info("adjusted remote stream for shared upload budget",
			"session", adj.SessionID,
			"capKbps", adj.CapKbps,
			"stepDown", adj.StepDown,
			"rung", rungID,
			"usableKbps", usableKbps,
			"otherPmsKbps", externalKbps)
		applied = append(applied, adj)
	}
	return applied
}

// Status returns a fast, non-blocking snapshot of the upload budget and live
// remote usage across Ether and any linked sibling Plex Media Servers.
func (m *Manager) Status() StatusSnapshot {
	if m == nil {
		return StatusSnapshot{Source: "learning"}
	}
	overrideKbps := m.configuredCapacity()
	source := "learning"
	if overrideKbps > 0 {
		source = "override"
	}
	observedKbps := m.estimator.ObservedKbps()
	_, samples := m.estimator.Estimate()
	usable := UsableBudgetKbps(overrideKbps)

	var etherKbps, etherStreams, budgetCapped int
	for _, s := range m.snapshotActiveStreams() {
		if !s.Remote {
			continue
		}
		etherStreams++
		etherKbps += effectiveStreamBitrate(s)
		if s.CurrentCapKbps > 0 || s.AdmittedCapKbps > 0 {
			budgetCapped++
		}
	}

	var ext ExternalUsage
	if m.poller != nil && etherStreams > 0 {
		ext = m.poller.Snapshot()
	}

	return StatusSnapshot{
		Enabled:             overrideKbps > 0,
		Source:              source,
		OverrideKbps:        overrideKbps,
		MeasuredKbps:        observedKbps,
		MeasuredSamples:     samples,
		EffectiveKbps:       overrideKbps,
		UsableKbps:          usable,
		EtherRemoteKbps:     etherKbps,
		EtherRemoteStreams:  etherStreams,
		BudgetCappedStreams: budgetCapped,
		OtherPMSKbps:        ext.TotalKbps,
		OtherPMSStreams:     ext.RemoteStreams,
		TotalUsedKbps:       etherKbps + ext.TotalKbps,
		OtherServers:        ext.Servers,
	}
}

func (m *Manager) reconcileLifecycle(sessions []*core.PlaySession, now time.Time) {
	live := make(map[string]*core.PlaySession, len(sessions))
	for _, ps := range sessions {
		switch core.PlaySessionLiveness(ps) {
		case core.SessionLivenessPlaying, core.SessionLivenessPaused, core.SessionLivenessStarting:
			live[ps.ID] = ps
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneOpeningLocked(sessions, now)
	for id, rec := range m.capped {
		if _, ok := live[id]; !ok && now.Sub(rec.updatedAt) > 30*time.Second {
			delete(m.capped, id)
		}
	}
	for id, ps := range live {
		if core.SessionPaused(ps) && ps.Experience != nil && !ps.Client.NoPlaybackTelemetry {
			m.lastBufEvents[id] = max(m.lastBufEvents[id], ps.Experience.BufferEvents)
		}
	}
	for id := range m.lastBufEvents {
		ps, exists := live[id]
		if !core.SessionActiveStream(ps) {
			delete(m.lastStallAt, id)
		}
		if !exists {
			delete(m.lastBufEvents, id)
		}
	}
}

func (m *Manager) sessions() []*core.PlaySession {
	if m == nil || m.opts.ActiveSessions == nil {
		return nil
	}
	return m.opts.ActiveSessions()
}

func (m *Manager) snapshotActiveStreams() []ActiveStream {
	return m.activeStreams(m.sessions())
}

func (m *Manager) activeStreams(sessions []*core.PlaySession) []ActiveStream {
	if len(sessions) == 0 {
		return nil
	}
	out := make([]ActiveStream, 0, len(sessions))
	for _, ps := range sessions {
		if !core.SessionActiveStream(ps) {
			continue
		}
		isLive := ps.LiveChannel != nil
		curKbps, baseKbps := sessionBitrates(ps)
		directPlay := ps.Decision == core.DecisionDirectPlay

		var rungsKbps []int
		var currentCap int
		adaptive := false
		var target AdaptiveTarget
		if !directPlay && !isLive {
			if m.opts.AdaptiveTarget != nil {
				target = m.opts.AdaptiveTarget(ps.ID)
				rungsKbps, currentCap, adaptive = target.RungsKbps, target.CurrentCap, target.Apply != nil
			} else if m.opts.AdaptiveInfo != nil {
				rungsKbps, currentCap, adaptive = m.opts.AdaptiveInfo(ps.ID)
			}
			if len(rungsKbps) > 0 && rungsKbps[0] > 0 {
				baseKbps = rungsKbps[0]
			}
		}
		admittedCap := 0
		if currentCap == 0 {
			admittedCap = m.EffectiveAdmissionCap(ps, target.ID)
		}
		bufferEvents := 0
		if ps.Experience != nil && !ps.Client.NoPlaybackTelemetry {
			bufferEvents = ps.Experience.BufferEvents
		}
		out = append(out, ActiveStream{
			ID:              ps.ID,
			Remote:          ps.Client.Remote,
			Client:          ps.Client,
			BufferEvents:    bufferEvents,
			Live:            isLive,
			DirectPlay:      directPlay,
			Adaptive:        adaptive,
			ClampFloorGap:   target.ClampFloorGap,
			target:          target,
			BitrateKbps:     curKbps,
			BaseBitrateKbps: baseKbps,
			CurrentCapKbps:  currentCap,
			AdmittedCapKbps: admittedCap,
			RungKbps:        rungsKbps,
		})
	}
	return out
}

// EffectiveAdmissionCap is shared by individual and aggregate Activity.
func (m *Manager) EffectiveAdmissionCap(ps *core.PlaySession, encoderID string) int {
	if ps == nil || !ps.Client.Remote {
		return 0
	}
	encoderCap, _ := m.SessionBudgetCap(encoderID)
	playCap, _ := m.SessionBudgetCap(ps.ID)
	for _, cap := range []int{encoderCap, playCap, ps.Client.UploadBudgetCapKbps} {
		if cap <= 0 {
			continue
		}
		if ps.Decision == core.DecisionTranscode ||
			(ps.LiveChannel != nil && ps.Client.MaxBitrateKbps > 0 && ps.Client.MaxBitrateKbps <= cap) {
			return cap
		}
		_, source := sessionBitrates(ps)
		if source > cap {
			return cap
		}
	}
	return 0
}

func sessionBitrates(ps *core.PlaySession) (currentKbps, baseKbps int) {
	if ps == nil {
		return 0, 0
	}
	src := ps.Info.BitrateKbps
	if src <= 0 && ps.Info.Size > 0 && ps.Info.Duration > 0 {
		src = int(float64(ps.Info.Size*8) / ps.Info.Duration.Seconds() / 1000)
	}
	baseKbps = src

	d := ps.DeliveryDecision
	if ps.Encoder != nil {
		d = &ps.Encoder.Decision
	}
	currentKbps = src
	videoEncoded := ps.Encoder != nil && d.EncodesVideo(ps.Info)
	if ps.Encoder != nil && ps.Encoder.OutputBitrateKbps > 0 {
		currentKbps = ps.Encoder.OutputBitrateKbps
	} else if videoEncoded || ps.Decision == core.DecisionTranscode || (ps.Decision == core.DecisionRemux && d != nil && !d.AudioCopy) {
		if d != nil && d.BitrateKbps > 0 {
			currentKbps = d.BitrateKbps
		}
	}
	if baseKbps <= 0 {
		baseKbps = currentKbps
	}
	if currentKbps <= 0 && ps.LiveChannel != nil {
		if ps.Client.MaxBitrateKbps > 0 {
			currentKbps = ps.Client.MaxBitrateKbps
		} else {
			currentKbps = DefaultLiveStreamKbps
		}
		if baseKbps <= 0 {
			baseKbps = currentKbps
		}
	}
	return currentKbps, baseKbps
}

// recentStall requires a new client-reported mid-play buffer event on an
// active remote stream. Transport measurements alone never trigger stepping.
func (m *Manager) recentStall(active []ActiveStream, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, stream := range active {
		if at := m.lastStallAt[stream.ID]; stream.Remote && !at.IsZero() && now.Sub(at) <= starvedSessionTTL {
			return true
		}
	}
	return false
}
