package transcode

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/core"
)

// SwapVideoCost orders replacements for a failed copy by the work required
// to continue the representation the client opened.
type SwapVideoCost int

const (
	SwapVideoCopy SwapVideoCost = iota
	SwapVideoEncode
	SwapVideoUnknown
	SwapVideoSoftwareUHD
)

func (s *Session) SwapVideoCost(info core.MediaInfo) SwapVideoCost {
	s.mu.Lock()
	defer s.mu.Unlock()
	if info.Estimated {
		return SwapVideoUnknown
	}
	next := s.replacementDecisionLocked(info)
	if !next.EncodesVideo(info) {
		return SwapVideoCopy
	}
	if s.softwareUHDReplacementLocked(info, next) {
		return SwapVideoSoftwareUHD
	}
	return SwapVideoEncode
}

func (s *Session) replacementDecisionLocked(info core.MediaInfo) core.Decision {
	next := adaptToContract(s.audioMatchBaseDecision(), s.info, info, s.container, s.contract)
	if s.isDASH() {
		next = dashDecision(info, next)
	}
	return next
}

// softwareUHDReplacementLocked uses the original target because a short
// widescreen source can still be encoded to the taller delivered picture.
func (s *Session) softwareUHDReplacementLocked(info core.MediaInfo, next core.Decision) bool {
	if info.Video() == nil || !next.EncodesVideo(info) {
		return false
	}
	return s.softwareUHDRequiredLocked(runSpec{Info: info, Decision: next, Target: s.contract}, 0)
}

func (s *Session) softwareUHDRequiredLocked(spec runSpec, track int) bool {
	spec.hardwareOwner = hardwareOwner{s.m, s.hardwareSessionID()}
	pic := spec.hardwareLoad()
	if core.ResolutionTier(pic.width, pic.height) < 2160 {
		return false
	}
	hw := s.hardware()
	if !s.forceCPU {
		failed := s.failedRoutesForRungLocked(track)
		for _, dev := range hw.devices() {
			if s.gpuFailover.failed[routeFor(dev.hw)] || failed[routeFor(dev.hw)] {
				continue
			}
			spec.Accel, spec.Features = dev.hw, s.featuresForLocked(dev)
			cmd := continuationCommand(spec)
			if _, hardware := spec.videoEncoder(); hardware && graphFailure(spec) == nil && s.m.hardwareAvailable(cmd) {
				return false
			}
		}
	}
	spec.Accel, spec.Features, spec.SoftwareDecode = core.HWAccel{Name: AccelNone}, hw.feat, true
	spec.tryUnmeasuredSoftware = s.tryUnmeasuredSoftware
	return s.m == nil || s.m.softwareUHDNeedsDownshift(spec)
}

// ReplacementRestartHeight gives playback the lower starting rung when the
// current playlist cannot advertise a new picture format at a boundary.
func (s *Session) ReplacementRestartHeight(info core.MediaInfo) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil || s.liveInput || info.Estimated || s.videoTranscodingOff() || s.m.opts.hardwareOnly {
		return 0
	}
	next := s.replacementDecisionLocked(info)
	if !s.softwareUHDReplacementLocked(info, next) {
		return 0
	}
	return s.softwareReplacementDecisionLocked(info, next).MaxHeight
}

func (s *Session) softwareReplacementDecisionLocked(info core.MediaInfo, next core.Decision) core.Decision {
	spec := runSpec{Info: info, Decision: next, Accel: core.HWAccel{Name: AccelNone}, Features: s.hardware().feat, SoftwareDecode: true}
	spec.tryUnmeasuredSoftware = s.tryUnmeasuredSoftware
	// Start software recovery at a conservative rung. Retain the codec for
	// an in-place handoff and use existing workload samples to step lower.
	spec = s.m.softwareUHDDownshift(spec)
	picked, _ := s.m.autoSoftwareQuality(spec, false)
	return picked.Decision
}

// RequireReplacementRestart retires the previous producer without retiring
// playback ownership or making the new source available under the old header.
func (s *Session) RequireReplacementRestart(input string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.input != input {
		return
	}
	s.replacementRestart.Store(true)
	s.inputFailed = true
	s.inputRecoveryPending = false
	s.stopRunForLocked("replacement needs a new stream")
	s.broadcastLocked()
}

func (s *Session) rejectRetiredRepresentation(w http.ResponseWriter) bool {
	if !s.replacementRestart.Load() {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, http.StatusText(http.StatusConflict), http.StatusConflict)
	return true
}
