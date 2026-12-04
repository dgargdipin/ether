package uploadbudget

import (
	"sort"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	// TargetUtilizationPct leaves ~15% headroom for TCP/TLS overhead, ACKs,
	// metadata browsing and segment bitrate spikes.
	TargetUtilizationPct = 85

	constraintFloorKbps = 1500
	hdFloorKbps         = 3500
	uhdFloorKbps        = 8000

	// DefaultLiveStreamKbps is the fallback estimate for an active remote Live
	// TV stream whose bitrate has not been probed yet.
	DefaultLiveStreamKbps = 4000

	// StepUpMarginPct requires >= 15% headroom above the next quality step
	// before stepping an adaptive stream back up (hysteresis).
	StepUpMarginPct = 115

	// Cooldowns prevent flapping when viewers join, seek, pause or leave.
	StepDownCooldown = 8 * time.Second
	StepUpCooldown   = 20 * time.Second
)

// ActiveStream summarizes one running Ether stream for budget accounting.
type ActiveStream struct {
	ID              string
	Remote          bool
	Client          core.ClientCaps
	BufferEvents    int
	Live            bool
	DirectPlay      bool
	Adaptive        bool
	MinKbps         int   // minimum budget-imposed target
	BitrateKbps     int   // current effective stream bitrate
	BaseBitrateKbps int   // uncapped natural/base bitrate demand (0 = unknown/high)
	CurrentCapKbps  int   // runtime upload-budget cap (0 = uncapped)
	AdmittedCapKbps int   // configured cap used to construct the original output
	RungKbps        []int // optional descending ladder rung bitrates (base -> lowest)
}

// Adjustment asks a running adaptive remote stream to adopt a new upload
// budget cap (0 clears the budget cap so the stream steps back up to base).
type Adjustment struct {
	SessionID string
	CapKbps   int
	StepDown  bool
}

// UsableBudgetKbps returns ~85% of total upload capacity (0 when no budget).
func UsableBudgetKbps(capacityKbps int) int {
	if capacityKbps <= 0 {
		return 0
	}
	return max(1, capacityKbps*TargetUtilizationPct/100)
}

func effectiveStreamBitrate(s ActiveStream) int {
	if s.BitrateKbps > 0 {
		return s.BitrateKbps
	}
	if s.BaseBitrateKbps > 0 {
		return s.BaseBitrateKbps
	}
	if s.Live {
		return DefaultLiveStreamKbps
	}
	return 0
}

func congestionFloor(caps core.ClientCaps) int {
	// An unspecified height permits HD, as do TV profiles that declare
	// codec-specific ceilings instead of a global height limit.
	if caps.MaxHeight == 0 || caps.MaxHeight >= 1080 {
		return hdFloorKbps
	}
	for _, height := range caps.VideoMaxHeights {
		if height >= 1080 {
			return hdFloorKbps
		}
	}
	return constraintFloorKbps
}

func streamFloor(caps core.ClientCaps, usable int, congested bool) int {
	floor := congestionFloor(caps)
	if !congested {
		if caps.MaxHeight >= 2160 && usable >= uhdFloorKbps {
			floor = uhdFloorKbps
		}
		for _, height := range caps.VideoMaxHeights {
			if height >= 2160 && usable >= uhdFloorKbps {
				floor = uhdFloorKbps
			}
		}
	}
	if usable < floor {
		return 1
	}
	return floor
}

type elasticDemand struct {
	id     string
	demand int // 0 means unbounded.
	floor  int
}

func (s elasticDemand) atShare(share int) int {
	rate := max(share, s.floor, 1)
	if s.demand > 0 {
		rate = min(rate, s.demand)
	}
	return rate
}

// waterFill finds the largest common share that fits the pool, respecting
// each stream's floor and demand. Floors apply symmetrically under overload.
func waterFill(pool int, streams []elasticDemand) int {
	lo, hi := 0, max(0, pool)
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		total := 0
		for _, s := range streams {
			total += s.atShare(mid)
		}
		if total <= pool {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

// AllocateForNewStream includes the joining stream in the same fair share
// calculation as running adaptive Ether streams. Fixed Ether streams consume
// budget at their current bitrate.
func AllocateForNewStream(usableKbps, externalKbps int, active []ActiveStream, excludeID string, demandKbps, existingCapKbps, floorKbps int) int {
	if usableKbps <= 0 {
		return 0
	}
	if existingCapKbps > 0 && (demandKbps == 0 || existingCapKbps < demandKbps) {
		demandKbps = existingCapKbps
	}
	usableKbps -= max(0, externalKbps)
	joining := elasticDemand{demand: demandKbps, floor: floorKbps}
	elastics := []elasticDemand{joining}
	for _, s := range active {
		if !s.Remote || s.ID == excludeID {
			continue
		}
		current := effectiveStreamBitrate(s)
		if s.DirectPlay || !s.Adaptive {
			usableKbps -= current
			continue
		}
		elastics = append(elastics, s.elastic(current))
	}
	return joining.atShare(waterFill(usableKbps, elastics))
}

func (s ActiveStream) elastic(current int) elasticDemand {
	demand := s.BaseBitrateKbps
	if demand <= 0 {
		demand = current
	}
	return elasticDemand{id: s.ID, demand: demand, floor: s.MinKbps}
}

// HysteresisController tracks per-session step-down / step-up timing so
// running adaptive HLS remote streams step down promptly when capacity tightens
// and step back up smoothly without flapping once headroom stabilizes.
type HysteresisController struct {
	mu       sync.Mutex
	sessions map[string]*hysteresisEntry
}

type hysteresisEntry struct {
	appliedCap      int       // last cap handed to the session (0 = uncapped)
	lastDownAt      time.Time // most recent step-down timestamp
	lastChangeAt    time.Time // most recent adjustment in either direction
	upEligibleSince time.Time // when headroom for a step-up first appeared
}

// NewHysteresisController creates a stateful hysteresis controller for running
// adaptive remote streams.
func NewHysteresisController() *HysteresisController {
	return &HysteresisController{
		sessions: map[string]*hysteresisEntry{},
	}
}

// Reconcile computes budget cap adjustments for currently running adaptive
// remote streams. LAN streams and direct-play/non-adaptive streams are never
// adjusted.
func (h *HysteresisController) Reconcile(now time.Time, usableKbps, externalKbps int, active []ActiveStream, allowDownshift bool) []Adjustment {
	if h == nil {
		return nil
	}
	fixedKbps := max(0, externalKbps)
	totalCurrentKbps := fixedKbps
	var elastics []elasticDemand
	adaptiveByID := make(map[string]ActiveStream, len(active))
	liveIDs := make(map[string]struct{}, len(active))

	for _, s := range active {
		if !s.Remote {
			continue // LAN streams are completely exempt.
		}
		liveIDs[s.ID] = struct{}{}
		cur := effectiveStreamBitrate(s)
		totalCurrentKbps += cur
		if s.DirectPlay || !s.Adaptive {
			fixedKbps += cur
			continue
		}
		elastics = append(elastics, s.elastic(cur))
		adaptiveByID[s.ID] = s
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	// Prune ended sessions so memory stays O(active streams).
	for id := range h.sessions {
		if _, ok := liveIDs[id]; !ok {
			delete(h.sessions, id)
		}
	}

	if len(elastics) == 0 {
		return nil
	}

	var fairShare int
	if usableKbps > 0 {
		fairShare = waterFill(usableKbps-fixedKbps, elastics)
	}

	var out []Adjustment
	overBudget := usableKbps > 0 && totalCurrentKbps > usableKbps

	for _, ed := range elastics {
		s := adaptiveByID[ed.id]
		st := h.sessions[s.ID]
		if st == nil {
			st = &hysteresisEntry{appliedCap: s.CurrentCapKbps}
			h.sessions[s.ID] = st
		}
		currentCap := st.appliedCap
		if currentCap == 0 && s.CurrentCapKbps > 0 {
			currentCap = s.CurrentCapKbps
			st.appliedCap = currentCap
		}

		if usableKbps == 0 {
			if currentCap > 0 {
				out = append(out, Adjustment{SessionID: s.ID})
			}
			delete(h.sessions, s.ID)
			continue
		}

		// Desired cap: 0 means uncapped (base bitrate fits comfortably).
		desiredCap := 0
		share := ed.atShare(fairShare)
		base := s.BaseBitrateKbps
		if base <= 0 {
			base = effectiveStreamBitrate(s)
		}
		if base == 0 || share < base {
			desiredCap = share
		}

		// Determine if this is a step-down, step-up, or steady state.
		isStepDown := false
		isStepUp := false
		switch {
		case desiredCap > 0 && currentCap == 0:
			isStepDown = true
		case desiredCap > 0 && currentCap > 0 && desiredCap < currentCap:
			isStepDown = true
		case desiredCap == 0 && currentCap > 0:
			isStepUp = true
		case desiredCap > 0 && currentCap > 0 && desiredCap > currentCap:
			isStepUp = true
		}

		if isStepDown {
			st.upEligibleSince = time.Time{}
			if !allowDownshift || !overBudget {
				continue
			}
			if !st.lastChangeAt.IsZero() && now.Sub(st.lastChangeAt) < StepDownCooldown {
				continue
			}
			// Keep each change to one decoder-safe rung. Reconciliation
			// will continue toward the fair share after the cooldown.
			if len(s.RungKbps) > 1 {
				currentRung := s.RungKbps[0]
				for i, rung := range s.RungKbps {
					if currentCap > 0 && rung > currentCap {
						continue
					}
					currentRung = rung
					if i+1 < len(s.RungKbps) {
						nextRung := s.RungKbps[i+1]
						if nextRung >= s.MinKbps {
							desiredCap = max(desiredCap, nextRung)
						} else {
							desiredCap = max(desiredCap, currentRung)
						}
					}
					break
				}
				if desiredCap >= currentRung {
					continue
				}
			}
			st.appliedCap = desiredCap
			st.lastDownAt = now
			st.lastChangeAt = now
			out = append(out, Adjustment{SessionID: s.ID, CapKbps: desiredCap, StepDown: true})
			continue
		}

		if isStepUp {
			// Require clear headroom margin before stepping back up so small
			// oscillations never flap between rungs.
			neededForStepUp := stepUpThresholdKbps(s, currentCap)
			hasHeadroom := desiredCap == 0 || desiredCap >= neededForStepUp
			if !hasHeadroom {
				st.upEligibleSince = time.Time{}
				continue
			}
			if st.upEligibleSince.IsZero() {
				st.upEligibleSince = now
			}
			// Must hold headroom continuously for StepUpCooldown AND wait at
			// least StepUpCooldown since the last step-down/change.
			if now.Sub(st.upEligibleSince) < StepUpCooldown {
				continue
			}
			if !st.lastDownAt.IsZero() && now.Sub(st.lastDownAt) < StepUpCooldown {
				continue
			}
			if !st.lastChangeAt.IsZero() && now.Sub(st.lastChangeAt) < StepUpCooldown {
				continue
			}
			st.appliedCap = desiredCap
			st.lastChangeAt = now
			st.upEligibleSince = time.Time{}
			out = append(out, Adjustment{SessionID: s.ID, CapKbps: desiredCap, StepDown: false})
			continue
		}

		// Steady state.
		st.upEligibleSince = time.Time{}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out
}

// stepUpThresholdKbps computes the minimum cap required to step up cleanly
// with StepUpMarginPct hysteresis. When the session publishes discrete ladder
// rungs, it checks headroom above the next rung higher than currentCap;
// otherwise it checks StepUpMarginPct above currentCap.
func stepUpThresholdKbps(s ActiveStream, currentCap int) int {
	if currentCap <= 0 {
		return 0
	}
	nextHigher := 0
	for _, r := range s.RungKbps {
		if r > currentCap && (nextHigher == 0 || r < nextHigher) {
			nextHigher = r
		}
	}
	if nextHigher > 0 {
		return nextHigher * StepUpMarginPct / 100
	}
	return currentCap * StepUpMarginPct / 100
}
