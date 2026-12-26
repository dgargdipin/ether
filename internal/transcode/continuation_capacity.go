package transcode

import (
	"context"
	"errors"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
)

var errNoContinuation = errors.New("The graphics processor cannot keep this video playing right now.")

// Keep diagnostic details in owner history while returning the existing
// viewer-facing capacity message.
type continuationRefusal struct {
	cause  error
	detail string
}

func (e *continuationRefusal) Error() string                  { return e.cause.Error() }
func (e *continuationRefusal) Unwrap() error                  { return e.cause }
func (e *continuationRefusal) PlaybackDeliveryDetail() string { return e.detail }

func continuationPlan(spec runSpec, reason string) string {
	load := spec.hardwareLoad()
	encoder, _ := spec.videoEncoder()
	decode := "hardware decoding"
	if !hasHardwareDecode(continuationCommand(spec).Args) {
		decode = "software decoding"
	}
	rangeName := "SDR"
	if load.tenBit {
		rangeName = "10-bit"
	}
	if spec.Decision.ToneMap {
		rangeName = "HDR to SDR"
	}
	return fmt.Sprintf("%s %d×%d %s, %s, %s. %s", spec.Protocol, load.width, load.height, rangeName, encoder, decode, reason)
}

type continuationAttempt struct {
	route  hardwareRoute
	height int
}

const (
	ReasonEncoderBusy = string(core.AutoEncoderBusy)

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
	d.ToneMapCalibrationMaxHeight = 0
	d.BitrateKbps = min(decisionTotalKbps(spec.Info, d), bitrateCeiling(height, d.VideoCodec)+decisionAudioKbps(spec.Info, d))
	setContinuationQualityReason(&d, reason)
	return d
}

func setContinuationQualityReason(d *core.Decision, reason string) {
	d.Reason = reason
	switch reason {
	case lowerQualityForCapacity:
		d.ReasonCode = ReasonEncoderBusy
	case lowerQualityForSpeed:
		d.ReasonCode = errEncodeTooSlow.Code
	}
}

func lowerEncodeSpec(spec runSpec, height int, reason string) runSpec {
	spec.Decision = lowerEncodeDecision(spec, height, reason)
	spec.Target, spec.Rate = nil, rateControl{}
	return spec
}

func continuationCommand(spec runSpec) Command {
	encoder, _ := spec.videoEncoder()
	plan := planVideo(spec, spec.Info.Video())
	return Command{
		Args:           append(plan.inputArgs, "-filter_complex", plan.graph, "-c:v", encoder),
		hardwareDevice: spec.Accel.Device, hardwareLoad: spec.hardwareLoad(), hardwareTry: true,
		hardwareOwner: spec.hardwareOwner, hardwareReservation: spec.hardwareReservation,
	}
}

// An unmeasured software encoder can normally be tried at HD or below.
// Sessions that opt in can try the requested picture size and measure it.
func softwareEncodeFits(spec runSpec, speed float64) bool {
	pic := spec.hardwareLoad()
	return speed >= 1 || speed == 0 && (spec.tryUnmeasuredSoftware || pic.width <= 1920 && pic.height <= 1080)
}

// Source replacement checks whether an existing UHD contract can still
// run in real time if its hardware route is no longer available.
func (m *Manager) softwareUHDNeedsDownshift(spec runSpec) bool {
	pic := spec.hardwareLoad()
	if core.ResolutionTier(pic.width, pic.height) < 2160 {
		return false
	}
	speed := m.measuredEncodeSpeed(spec, continuationCommand(spec))
	return speed < 1 && (speed > 0 || !spec.tryUnmeasuredSoftware)
}

func (m *Manager) softwareUHDDownshift(spec runSpec) runSpec {
	hd := lowerEncodeSpec(spec, 1080, lowerQualityForSpeed)
	if m.measuredEncodeSpeed(hd, continuationCommand(hd)) >= 1 {
		return hd
	}
	return lowerEncodeSpec(spec, nextEncodeHeight(1080), lowerQualityForSpeed)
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
		switch {
		case softwareEncodeFits(spec, speed):
			if speed >= 1 || !measuredOnly && !autoQualityChanged(spec.Decision.Reason) {
				return spec, nil
			}
			if !measuredOnly && unmeasured == nil {
				candidate := spec
				unmeasured = &candidate
			}
		case speed > 0:
			spec.qualityRejectedSpeed = speed
			reason = lowerQualityForSpeed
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
	return spec, softwarePlaybackRefusal(spec, m.measuredEncodeSpeed(spec, continuationCommand(spec)))
}

func softwarePlaybackRefusal(spec runSpec, speed float64) error {
	reason := "Software encoding has no playback speed measurement for this size."
	if speed > 0 {
		reason = fmt.Sprintf("Software encoding measured %.2fx playback speed, needs at least 1x.", speed)
	}
	return &continuationRefusal{cause: errEncodeTooSlow, detail: continuationPlan(spec, reason)}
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
	var detail string
	rejection := func(reason string) {
		if detail == "" {
			detail = reason
		}
	}
	refuse := func(cause error) error {
		if detail == "" {
			detail = continuationPlan(original, "No compatible encoder with room for this video.")
		}
		return &continuationRefusal{cause: cause, detail: detail}
	}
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
				rejection(continuationPlan(candidate, fmt.Sprintf("Measured %.2fx playback speed, needs at least 1x.", speed)))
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
		var decodeBusy map[hardwareRoute]bool
		for {
			hw, picked := m.pickRunHardware(root, spec, skip, session, func(candidate *runSpec, device *hardwareState) {
				prepare(candidate, device)
				if decodeBusy[routeFor(candidate.Accel)] {
					candidate.SoftwareDecode = true
				}
			}, &contended, allow, rejection)
			if !picked.usesHW() {
				if m.opts.hardwareOnly && (contended || rejectedSpeed > 0) {
					break
				}
				if initial && (pinned || !contended && rejectedSpeed == 0) {
					picked.hardwareReservation = nil
					if contended {
						picked.Features = root.feat
						if !exactSoftwareCodec(picked) || graphFailure(picked) != nil {
							return root, original, refuse(errNoContinuation)
						}
						speed := m.measuredEncodeSpeed(picked, continuationCommand(picked))
						if !softwareEncodeFits(picked, speed) {
							return root, original, refuse(errEncodeTooSlow)
						}
						picked.hardwareSkipReason = keepSelectedQuality
						picked.softwareEncodeReason = core.SoftwareEncodeBusy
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
				setContinuationQualityReason(&picked.Decision, reason)
			}
			picked.qualityRejectedSpeed = rejectedSpeed
			cmd := continuationCommand(picked)
			if held := picked.hardwareReservation; held != nil {
				device, budget, weight := hardwareCommand(cmd)
				guard.gate.mu.Lock()
				usage := held.state.usage(held.key)
				err := held.refusalLocked(cmd, device, budget, weight, usage)
				if err == nil {
					held.extendLocked(cmd, weight, usage)
				}
				guard.gate.mu.Unlock()
				if err == nil {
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
			if errors.Is(err, errVAAPIUHDDecodeBusy) && !picked.SoftwareDecode {
				// Another run claimed the decoder between selection and reserve.
				// Recheck the same encoder with software decode before skipping it.
				if decodeBusy == nil {
					decodeBusy = make(map[hardwareRoute]bool)
				}
				decodeBusy[routeFor(picked.Accel)] = true
				continue
			}
			if err != nil {
				reason := err.Error()
				if denial := guard.gate.denial(cmd, nil); denial != nil {
					reason = denial.String()
				}
				rejection(continuationPlan(picked, reason))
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
	cpuHasRoom := !pinned && !m.opts.hardwareOnly && m.hasHardwareFallbackCPU()
	if !pinned && !m.opts.hardwareOnly && (cpuHasRoom || m.opts.cpuLoad == nil) {
		software := original
		software.Accel, software.Features = core.HWAccel{Name: AccelNone}, root.feat
		software.hardwareReservation = nil
		software.softwareEncodeReason = core.SoftwareEncodeBusy
		if reason == lowerQualityForSpeed {
			software.softwareEncodeReason = core.SoftwareEncodeSpeed
		}
		if exactSoftwareCodec(software) && graphFailure(software) == nil {
			speed := m.measuredEncodeSpeed(software, continuationCommand(software))
			if speed >= 1 || cpuHasRoom && softwareEncodeFits(software, speed) {
				software.hardwareSkipReason = fasterEncoderSelected
				if reason == lowerQualityForCapacity {
					software.hardwareSkipReason = keepSelectedQuality
				}
				software.qualityRejectedSpeed = rejectedSpeed
				return root, software, ctx.Err()
			}
			if smaller {
				if picked, err := m.autoSoftwareQuality(software, !cpuHasRoom); err == nil {
					if picked.Decision.Reason == lowerQualityForCapacity {
						setContinuationQualityReason(&picked.Decision, reason)
					}
					return root, picked, ctx.Err()
				}
			}
		}
	}
	if rejectedSpeed > 0 {
		return root, original, refuse(errEncodeTooSlow)
	}
	return root, original, refuse(errNoContinuation)
}

func (s *Session) continuationErrorLocked(seg int, err error) error {
	if errors.Is(err, errNoContinuation) || errors.Is(err, errEncodeTooSlow) {
		s.releaseContinuationLocked()
		// Failure to start one HLS variant must not prevent a client from
		// asking for another variant or retrying when capacity returns.
		if !s.fixedHLSEncodeQualityLocked() || len(s.rungs) <= 1 {
			s.failErr = err
		}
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
	reason := err.Error()
	var refusal *continuationRefusal
	if errors.As(err, &refusal) {
		reason = refusal.PlaybackDeliveryDetail()
	}
	s.log.Warn(err.Error(), "segment", seg, "reason", reason)
	s.diagnosticLocked(core.HLSDiagnosticRecord{Resource: "encoder", Error: reason})
	if observe := s.m.opts.onEncoder; observe != nil {
		observe(s.id, false, reason)
	}
}
