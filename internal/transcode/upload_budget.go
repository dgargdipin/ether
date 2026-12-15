package transcode

import (
	"os"
	"reflect"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/sockerr"
)

// RemoteDeliveryEvent reports one completed media-segment delivery write phase
// so the upload budget estimator can passively measure link upload throughput
// and TCP send congestion from real remote streams.
type RemoteDeliveryEvent struct {
	SessionID        string
	RemoteAddr       string
	Bytes            int64
	Duration         time.Duration
	SegDuration      time.Duration
	MediaBitrateKbps int
	TCPBacklogBytes  int
	TCPStall         sockerr.TCPStallKind
	BufferFilling    bool
}

// SetRemoteDeliveryObserver installs an optional callback invoked after
// completed non-loopback media segment deliveries.
func (m *Manager) SetRemoteDeliveryObserver(fn func(RemoteDeliveryEvent)) {
	if m == nil {
		return
	}
	if fn == nil {
		m.remoteDelivery.Store(nil)
		return
	}
	m.remoteDelivery.Store(&fn)
}

func (m *Manager) notifyRemoteDelivery(ev RemoteDeliveryEvent) {
	if m == nil {
		return
	}
	if ptr := m.remoteDelivery.Load(); ptr != nil && *ptr != nil {
		(*ptr)(ev)
	}
}

// AdaptiveBudgetInfo returns the ladder rung bitrates (kbps, descending), the
// currently applied budget cap (0 = uncapped), and whether sessionID supports
// mid-stream adaptive budget stepping.
func (m *Manager) AdaptiveBudgetInfo(sessionID string) (rungsKbps []int, currentCapKbps int, adaptive bool) {
	if m == nil || sessionID == "" {
		return nil, 0, false
	}
	m.mu.Lock()
	s := m.sessions[sessionID]
	m.mu.Unlock()
	if s == nil {
		return nil, 0, false
	}
	return s.AdaptiveBudgetInfo()
}

// SetSessionBudgetCap applies (or clears when capKbps <= 0) a dynamic shared
// upload budget cap on a running adaptive HLS session.
func (m *Manager) SetSessionBudgetCap(sessionID string, capKbps int) (applied bool, rungID string) {
	if m == nil || sessionID == "" {
		return false, ""
	}
	m.mu.Lock()
	s := m.sessions[sessionID]
	m.mu.Unlock()
	if s == nil {
		return false, ""
	}
	return s.SetBudgetCapKbps(capKbps)
}

// SessionBudgetStatus returns the active budget cap (kbps), whether a budget
// cap is active, and the active stepped rung id (if any) for sessionID.
func (m *Manager) SessionBudgetStatus(sessionID string) (capKbps int, active bool, rungID string) {
	if m == nil || sessionID == "" {
		return 0, false, ""
	}
	m.mu.Lock()
	s := m.sessions[sessionID]
	m.mu.Unlock()
	if s == nil {
		return 0, false, ""
	}
	return s.BudgetStatus()
}

// AdaptiveBudgetInfo reports ladder rung bitrates (descending) and whether
// this session can step down/up mid-stream for the shared upload budget.
func (s *Session) AdaptiveBudgetInfo() (rungsKbps []int, currentCapKbps int, adaptive bool) {
	rungsKbps, currentCapKbps, _, adaptive = s.BudgetRateOptions()
	return rungsKbps, currentCapKbps, adaptive
}

// BudgetRateOptions includes whether an encoded track can be held above a
// quality floor when the next discrete rung falls below it.
func (s *Session) BudgetRateOptions() (rungsKbps []int, currentCapKbps int, canClamp, adaptive bool) {
	if s == nil {
		return nil, 0, false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.supportsBudgetSteppingLocked() {
		return nil, 0, false, false
	}
	tracks := s.rungs
	if s.container == ContainerFMP4 {
		activeTrack := s.budgetTrackLocked()
		tracks = tracks[activeTrack : activeTrack+1]
	}
	rungs := make([]int, 0, len(tracks))
	for _, r := range tracks {
		if r.avgKbps > 0 {
			rungs = append(rungs, r.avgKbps)
		}
		canClamp = canClamp || r.decision.EncodesVideo(s.info)
	}
	plan := s.trackRatePlanLocked(s.wantTrack, s.decision, s.budgetCapKbps, s.budgetRung, steadyTrackPlan)
	return rungs, plan.capKbps, canClamp, true
}

func (s *Session) budgetTrackLocked() int {
	if s.wantTrack >= 0 && s.wantTrack < len(s.rungs) {
		return s.wantTrack
	}
	return 0
}

// BudgetStatus reports the session's active shared upload budget cap.
func (s *Session) BudgetStatus() (capKbps int, active bool, rungID string) {
	if s == nil {
		return 0, false, ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.budgetCapKbps <= 0 {
		return 0, false, ""
	}
	plan := s.trackRatePlanLocked(s.wantTrack, s.decision, s.budgetCapKbps, s.budgetRung, steadyTrackPlan)
	if plan.track > 0 {
		rungID = s.budgetTrackIDLocked(plan.track)
	}
	return plan.capKbps, true, rungID
}

func (s *Session) supportsBudgetSteppingLocked() bool {
	if s.closed || s.adaptiveHLS || s.liveInput || s.proto != core.ProtocolHLS || len(s.rungs) == 0 {
		return false
	}
	if s.videoTranscodingOff() {
		return false
	}
	switch s.container {
	case ContainerMPEGTS:
		// MPEG-TS carries SPS/PPS inline so stepping between rungs or clamping
		// bitrate mid-stream is decoder-safe.
		return len(s.rungs) > 1 || s.rungs[0].decision.EncodesVideo(s.info)
	case ContainerFMP4:
		// For fMP4, init.mp4 fixes the codec/resolution; only already-encoded
		// tracks can smoothly vary their bitrate without invalidating init.mp4.
		return s.rungs[s.budgetTrackLocked()].decision.EncodesVideo(s.info)
	default:
		return false
	}
}

// SetBudgetCapKbps steps a running adaptive HLS session down when capKbps > 0
// tightens its allowance and back up when capKbps widens or clears (0).
// Cached media is invalidated and the encoder stops until the next request
// needs media at the new bitrate or rung.
func (s *Session) SetBudgetCapKbps(capKbps int) (applied bool, rungID string) {
	_, applied, rungID = s.setBudgetCap(capKbps, 0)
	return applied, rungID
}

// SetBudgetCapWithFloor acknowledges a valid cap even when the encoder can
// keep its current run. An encoded track can be clamped across a rung gap.
func (s *Session) SetBudgetCapWithFloor(capKbps, floorKbps int) (accepted bool, rungID string) {
	accepted, _, rungID = s.setBudgetCap(capKbps, floorKbps)
	return accepted, rungID
}

func (s *Session) setBudgetCap(capKbps, floorKbps int) (accepted, changed bool, rungID string) {
	if s == nil {
		return false, false, ""
	}
	if capKbps > 0 {
		capKbps = max(capKbps, core.MinUploadBudgetKbps)
	} else {
		capKbps = 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.supportsBudgetSteppingLocked() {
		return false, false, ""
	}

	baseTrack := 0
	if s.container == ContainerFMP4 {
		baseTrack = s.budgetTrackLocked()
	}
	baseAvg := s.rungs[baseTrack].avgKbps
	newCap := capKbps
	if newCap > 0 && baseAvg > 0 && newCap >= baseAvg {
		newCap = 0
	}

	targetRung, feasible := s.budgetRungForCapLocked(newCap, floorKbps)
	if !feasible {
		return false, false, ""
	}

	oldCap, oldRung := s.budgetCapKbps, s.budgetRung
	next := s.trackRatePlanLocked(s.wantTrack, s.decision, newCap, targetRung, steadyTrackPlan)
	rungID = s.budgetTrackIDLocked(next.track)
	if oldCap == newCap && oldRung == targetRung {
		return true, false, rungID
	}

	plansDiffer := func(track, seg int) bool {
		before := s.trackRatePlanLocked(track, s.decision, oldCap, oldRung, seg)
		after := s.trackRatePlanLocked(track, s.decision, newCap, targetRung, seg)
		s.boundHLSRateLocked(track, &before.runPlan)
		s.boundHLSRateLocked(track, &after.runPlan)
		before.budgeted, after.budgeted = false, false
		before.decision.Reason, after.decision.Reason = "", ""
		return before.track != after.track || !reflect.DeepEqual(before.runPlan, after.runPlan)
	}
	for track := range s.rungs {
		if plansDiffer(track, steadyTrackPlan) {
			changed = true
			break
		}
	}
	if !changed {
		changed = plansDiffer(0, 0)
	}
	if !changed && s.plan != nil {
		for seg := range s.plan.clamps {
			if plansDiffer(0, seg) {
				changed = true
				break
			}
		}
	}

	s.budgetCapKbps, s.budgetRung = newCap, targetRung
	if !changed {
		return true, false, rungID
	}
	if s.pendingStart {
		// A launch outside the lock may already hold the old plan.
		s.runSeq++
		s.pendingStart = false
	}
	s.stopRunForLocked("upload budget")
	s.resumeAt = -1

	// Retire every rendition's cached media so seeks and late writes
	// cannot reuse paths from the previous encoder plan.
	for track, done := range s.done {
		for seg := range done {
			_ = os.Remove(s.trackSegPath(track, seg))
		}
		clear(done)
	}
	s.budgetGeneration++
	s.segSizes = nil
	s.replayKey, s.replaySegments = [32]byte{}, nil
	if s.changed != nil {
		s.broadcastLocked()
	}
	return true, true, rungID
}

// budgetRungForCapLocked finds a floor-safe MPEG-TS rung. If the ladder
// has a gap, hold the lowest higher encoded track and clamp its bitrate.
func (s *Session) budgetRungForCapLocked(capKbps, floorKbps int) (int, bool) {
	if capKbps == 0 || s.container != ContainerMPEGTS || len(s.rungs) == 1 {
		return 0, true
	}
	clamp := -1
	for i, r := range s.rungs {
		if r.avgKbps <= 0 || r.avgKbps < floorKbps {
			continue
		}
		if r.avgKbps <= capKbps {
			return i, true
		}
		if r.decision.EncodesVideo(s.info) {
			clamp = i
		}
	}
	if floorKbps == 0 {
		return len(s.rungs) - 1, true
	}
	// Copy-only tracks cannot honor the requested rate across a rung gap.
	return clamp, clamp >= 0
}

func (s *Session) budgetTrackIDLocked(track int) string {
	if track >= 0 && track < len(s.rungs) {
		return s.rungs[track].id
	}
	return ""
}
