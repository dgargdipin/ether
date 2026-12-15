package transcode

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

var errNoContinuation = errors.New("The graphics processor cannot keep this video playing right now.")

type continuationAttempt struct {
	route  hardwareRoute
	height int
}

const (
	lowerQualityForCapacity = "Playing at a lower quality because the graphics processor is busy."
	lowerQualityForSpeed    = "Playing at a lower quality so the server can keep up."
	keepSelectedQuality     = "Keeping the selected quality because the graphics processor is busy."
	fasterEncoderSelected   = "Auto selected a faster encoder."
)

var errEncodeTooSlow = &GraphError{Message: "The server is too busy to play this video smoothly.", Code: "encoder_cannot_keep_up"}

var encodeHeights = [...]int{1440, 1080, 720, 480, 360}

func nextEncodeHeight(height int) int {
	for _, limit := range encodeHeights {
		if limit < height {
			return limit
		}
	}
	return 0
}

func autoQualityChanged(reason string) bool {
	return reason == lowerQualityForCapacity || reason == lowerQualityForSpeed
}

func lowerEncodeDecision(spec runSpec, height int, reason string) core.Decision {
	d := spec.Decision
	d.MaxHeight = height
	d.BitrateKbps = min(decisionTotalKbps(spec.Info, d), bitrateCeiling(height, d.VideoCodec)+decisionAudioKbps(spec.Info, d))
	d.Reason = reason
	return d
}

func lowerEncodeSpec(spec runSpec, height int, reason string) runSpec {
	spec.Decision = lowerEncodeDecision(spec, height, reason)
	spec.Target, spec.Rate = nil, rateControl{}
	return spec
}

func continuationCommand(spec runSpec) Command {
	encoder, _ := spec.videoEncoder()
	return Command{
		Args:           append(planVideo(spec, spec.Info.Video()).inputArgs, "-c:v", encoder),
		hardwareDevice: spec.Accel.Device, hardwareLoad: spec.hardwareLoad(), hardwareTry: true,
		hardwareReservation: spec.hardwareReservation,
	}
}

// An unmeasured software route can start when software is the ordinary
// fallback. During hardware contention require evidence that it can keep up.
func (m *Manager) autoSoftwareQuality(spec runSpec, measuredOnly bool) (runSpec, error) {
	reason := lowerQualityForSpeed
	if measuredOnly {
		reason = lowerQualityForCapacity
	}
	var unmeasured *runSpec
	for {
		speed := m.measuredEncodeSpeed(spec, continuationCommand(spec))
		if speed >= 1 || speed == 0 && !measuredOnly && !autoQualityChanged(spec.Decision.Reason) {
			return spec, nil
		}
		if speed > 0 {
			spec.qualityRejectedSpeed = speed
			reason = lowerQualityForSpeed
		} else if unmeasured == nil {
			candidate := spec
			unmeasured = &candidate
		}
		height := nextEncodeHeight(spec.hardwareLoad().height)
		if height == 0 {
			break
		}
		spec = lowerEncodeSpec(spec, height, reason)
	}
	if !measuredOnly && unmeasured != nil {
		return *unmeasured, nil
	}
	return spec, errEncodeTooSlow
}

func exactSoftwareCodec(spec runSpec) bool {
	encoder, _ := spec.videoEncoder()
	switch spec.Decision.VideoCodec {
	case "hevc":
		return encoder == "libx265"
	case "", "h264":
		return encoder == "libx264"
	default:
		return false
	}
}

func (m *Manager) managesContinuation(hw *hardwareState, spec runSpec) bool {
	if _, ok := m.runner.(hardwareRunner); !ok || enhancementSelected(spec.Decision) {
		return false
	}
	for _, device := range hw.devices() {
		spec.Accel, spec.Features = device.hw, device.feat
		if spec.usesHW() {
			return true
		}
	}
	return false
}

// Prefer the largest hardware rendition that fits and has no recent evidence
// of being too slow. Keep the reservation through opening and continuation.
func (m *Manager) reserveContinuation(ctx context.Context, root *hardwareState, spec runSpec, busy map[continuationAttempt]bool, session string, smaller, pinned bool, prepare func(*runSpec, *hardwareState)) (*hardwareState, runSpec, error) {
	guard := m.runner.(hardwareRunner)
	original := spec
	if err := ctx.Err(); err != nil {
		return root, original, err
	}
	reason := lowerQualityForCapacity
	var rejectedSpeed float64
	initial, preferMeasured, unmeasured := true, true, false
	for {
		allow := func(candidate runSpec, cmd Command) bool {
			if !smaller {
				return true
			}
			speed := m.measuredEncodeSpeed(candidate, cmd)
			switch {
			case speed > 0 && speed < 1:
				rejectedSpeed = speed
				return false
			case speed == 0 && !initial && preferMeasured:
				unmeasured = true
				return false
			default:
				return true
			}
		}
		skip := make(map[hardwareRoute]bool)
		contended := false
		outputHeight := spec.hardwareLoad().height
		for attempt := range busy {
			if attempt.height == outputHeight {
				skip[attempt.route] = true
				contended = true
			}
		}
		for {
			hw, picked := m.pickRunHardware(root, spec, skip, session, prepare, &contended, allow)
			if !picked.usesHW() {
				if initial && (pinned || !contended && rejectedSpeed == 0) {
					picked.hardwareReservation = nil
					if contended {
						picked.Features = root.feat
						if !exactSoftwareCodec(picked) || graphFailure(picked) != nil {
							return root, original, errNoContinuation
						}
						picked.hardwareSkipReason = keepSelectedQuality
					} else if smaller {
						picked.Features = root.feat
						picked, err := m.autoSoftwareQuality(picked, false)
						return hw, picked, err
					}
					return hw, picked, ctx.Err()
				}
				break
			}
			if !initial {
				picked.Decision.Reason = reason
			}
			picked.qualityRejectedSpeed = rejectedSpeed
			cmd := continuationCommand(picked)
			if held := picked.hardwareReservation; held != nil {
				device, budget, weight := hardwareCommand(cmd)
				guard.gate.mu.Lock()
				fits := held.fitsLocked(cmd, device, budget, weight)
				if fits {
					held.extendLocked(cmd, weight)
				}
				guard.gate.mu.Unlock()
				if fits {
					return hw, picked, nil
				}
			}
			res, err := guard.gate.acquire(ctx, cmd, guard.log)
			if err == nil && res != nil {
				res.route = routeFor(picked.Accel)
				picked.hardwareReservation = res
				return hw, picked, nil
			}
			if ctx.Err() != nil {
				return root, spec, ctx.Err()
			}
			contended = contended || errors.Is(err, errHardwareCapacity) && !errors.Is(err, errHardwareCoolingDown)
			skip[routeFor(picked.Accel)] = true
		}
		if initial && rejectedSpeed > 0 {
			reason = lowerQualityForSpeed
		}
		initial = false
		next := nextEncodeHeight(spec.hardwareLoad().height)
		if smaller && next != 0 {
			spec = lowerEncodeSpec(spec, next, reason)
			continue
		}
		if preferMeasured && unmeasured {
			// No lower rendition had a usable measurement. Let the best
			// candidate that fits the reservation prove itself during play.
			preferMeasured, initial = false, true
			spec = original
			continue
		}
		break
	}
	if !pinned {
		software := original
		software.Accel, software.Features = core.HWAccel{Name: AccelNone}, root.feat
		software.hardwareReservation = nil
		if exactSoftwareCodec(software) && graphFailure(software) == nil {
			if speed := m.measuredEncodeSpeed(software, continuationCommand(software)); speed >= 1 {
				software.hardwareSkipReason = fasterEncoderSelected
				software.qualityRejectedSpeed = rejectedSpeed
				return root, software, ctx.Err()
			}
			if smaller {
				if picked, err := m.autoSoftwareQuality(software, true); err == nil {
					return root, picked, ctx.Err()
				}
			}
		}
	}
	if rejectedSpeed > 0 {
		return root, original, errEncodeTooSlow
	}
	return root, original, errNoContinuation
}

func (s *Session) continuationErrorLocked(seg int, err error) error {
	if errors.Is(err, errNoContinuation) || errors.Is(err, errEncodeTooSlow) {
		s.releaseContinuationLocked()
		s.failErr = err
		if s.playbackDelivered {
			s.notifyCapacityFailureLocked(seg, err)
		}
	}
	return err
}

func (s *Session) releaseContinuationLocked() {
	s.continuation.release()
	s.continuation = nil
}

// Record device capacity loss with the current playback, independent of source
// failover. Reopening a different file cannot restore the lost device.
func (s *Session) notifyCapacityFailureLocked(seg int, err error) {
	s.log.Warn(err.Error(), "segment", seg)
	s.diagnosticLocked(core.HLSDiagnosticRecord{Resource: "encoder", Error: err.Error()})
	if observe := s.m.opts.onEncoder; observe != nil {
		observe(s.id, false, err.Error())
	}
}
