package transcode

import (
	"errors"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type hardwareRoute struct {
	backend, device string
}

func routeFor(hw core.HWAccel) hardwareRoute {
	return hardwareRoute{hw.Name, hw.Device}
}

// A session tries a failed route at most once. Capacity skips are local to
// the current start, so future runs can use the preferred device again.
type hardwareFailover struct {
	failed           map[hardwareRoute]bool
	from             core.HWAccel
	last             hardwareRoute
	reason           string
	diag             fallbackDiagnostics
	softwareToneOnly bool
}

func (f *hardwareFailover) reject(hw core.HWAccel, reason string) {
	if f.failed == nil {
		f.failed = make(map[hardwareRoute]bool)
	}
	f.failed[routeFor(hw)] = true
	f.from, f.reason, f.diag = hw, reason, fallbackDiagnostics{}
}

// rejectFor excludes hw for this session and records the runtime failure on m,
// notifying capability listeners immediately if WorkingHardwareEncoder flipped.
func (f *hardwareFailover) rejectFor(m *Manager, hw core.HWAccel, reason string) {
	f.reject(hw, reason)
	if m != nil && m.recordHardwareFailure(hw) {
		go m.notifyChange()
	}
}

// rejectEncoderFailure takes a failed encoder route out of this session. A
// device fault also records the route as unhealthy for every session. A run
// stopped by its own rate control, or an Intel encode that failed after the
// device opened (MFX_ERR_DEVICE_FAILED, qsvEncodeFailed), showed no device
// fault: other sessions and later runs keep the GPU, without a recovery
// cooldown.
// args is the failed command; the fallback problem carries it, redacted,
// with the source picture and FFmpeg's error.
func (f *hardwareFailover) rejectEncoderFailure(m *Manager, spec runSpec, args []string, stderr, reason string) {
	switch {
	case rateControlFailure(spec, stderr):
		f.reject(spec.Accel, "hardware encoder could not keep to this video's bitrate limit")
	case qsvEncodeFailed(spec, stderr):
		f.reject(spec.Accel, "hardware encoder could not convert this video")
	default:
		f.rejectFor(m, spec.Accel, reason)
	}
	f.diag = fallbackDiagnosticsFor(spec, args, stderr)
}

func (f *hardwareFailover) emit(m *Manager, session string, preferred, selected core.HWAccel, encoder string) {
	from, reason, diag := f.from, f.reason, f.diag
	f.from, f.reason, f.diag = core.HWAccel{}, "", fallbackDiagnostics{}
	selectedRoute := routeFor(selected)
	last := f.last
	f.last = selectedRoute
	if from.Name == "" {
		if selectedRoute == last {
			return
		}
		if selected.Name == AccelNone || routeFor(preferred) == routeFor(selected) {
			return
		}
		from, reason = preferred, "preferred graphics processor unavailable"
	}
	if selected.Name != AccelNone && selected.Name != "" {
		fromName, toName := hardwareDisplayName(from), hardwareDisplayName(selected)
		if m.log != nil {
			m.log.Info(fromName+" → "+toName, "session", session, "reason", reason)
		}
		m.publishTranscodeFallback(session, fromName, encoder, toName, reason, diag)
	} else {
		m.publishTranscodeFallback(session, from.Name, encoder, "", reason, diag)
	}
}

func (f *hardwareFailover) logSoftwareRun(log *slog.Logger, spec runSpec, encoder string) {
	if spec.Accel.Name != AccelNone || !spec.Decision.EncodesVideo(spec.Info) {
		return
	}
	reason := spec.hardwareSkipReason
	if f.reason != "" {
		reason = f.reason
	}
	if reason == "" {
		reason = "software selected after a previous run"
	}
	log.Info("Using software video processing", "encoder", encoder, "reason", reason)
}

func logVAAPIHDRRun(log *slog.Logger, spec runSpec, encoder string, args []string) {
	if spec.Accel.Name != AccelVAAPI {
		return
	}
	v := spec.Info.Video()
	if v == nil {
		return
	}
	pic := planPicture(spec, v, spec.Decision.VideoCodec)
	if !pic.tenBit && !spec.Decision.VAAPISDRFallback {
		return
	}
	reason := "qualified Main10 rate control"
	var method vaapiToneMethod
	if spec.Decision.VAAPISDRFallback {
		reason = "HDR hardware encode unavailable"
		method = spec.vaapiToneMethod(v, pic)
	}
	rc := ""
	if i := slices.Index(args, "-rc_mode"); i >= 0 && i+1 < len(args) {
		rc = args[i+1]
	}
	log.Info("Using VAAPI video processing", "encoder", encoder, "outputRange", pic.outRange,
		"rateControl", rc, "gpuToneMap", method, "softwareDecode", resolvedSoftwareDecode(spec, args, false), "reason", reason)
}

// resolvedSoftwareDecode is the decode path the built command actually takes.
// spec.SoftwareDecode only records a forced software decode; an unadmitted
// source format also decodes in software without setting it.
func resolvedSoftwareDecode(spec runSpec, args []string, rtx bool) bool {
	return spec.SoftwareDecode || (!rtx && !spec.Decision.VideoCopy && !hasHardwareDecode(args))
}

func hardwareDisplayName(hw core.HWAccel) string {
	name := accelDisplayName(hw.Name)
	if hw.Device != "" && (hw.Name == AccelVAAPI || hw.Name == AccelNVENC && hw.Device != "0") {
		return name + " (" + filepath.Base(hw.Device) + ")"
	}
	return name
}

func (m *Manager) hardwareAvailable(c Command) bool {
	if runner, ok := m.runner.(hardwareRunner); ok {
		available, _ := runner.gate.availability(c, runner.log)
		return available
	}
	return true
}

func supportsVelaFloorRate(spec runSpec, encoder string) bool {
	switch spec.Accel.Name {
	case AccelQSV:
		return qsvMode(spec, encoder) == qsvVBR
	case AccelVAAPI:
		if encoder == "hevc_vaapi" && planPicture(spec, spec.Info.Video(), "hevc").tenBit {
			encoder = vaapiMain10
		}
		return spec.Accel.VAAPIBitrateRC[encoder] != "CQP"
	}
	return true
}

func (m *Manager) selectRunHardware(root *hardwareState, original runSpec, failed map[hardwareRoute]bool, session string, prepare func(*runSpec, *hardwareState)) (*hardwareState, runSpec) {
	return m.pickRunHardware(root, original, failed, session, prepare, nil, nil, nil)
}

func (m *Manager) pickRunHardware(root *hardwareState, original runSpec, failed map[hardwareRoute]bool, session string, prepare func(*runSpec, *hardwareState), contended *bool, allow func(runSpec, Command) bool, rejected func(string)) (*hardwareState, runSpec) {
	if !original.Decision.EncodesVideo(original.Info) {
		return root, original
	}
	if original.hardwareOwner.session == "" {
		original.hardwareOwner = hardwareOwner{m, session}
	}
	var hybrid *runSpec
	var hybridDevice *hardwareState
	var skipped []string
	var softwareReason core.SoftwareEncodeReason
	noteReason := func(reason core.SoftwareEncodeReason) {
		if softwareReason == "" || reason == core.SoftwareEncodeBusy {
			softwareReason = reason
		}
	}
	noteDenial := func(denial *hardwareDenial) {
		if errors.Is(denial.cause, errHardwareCoolingDown) {
			noteReason(core.SoftwareEncodeFailed)
		} else {
			noteReason(core.SoftwareEncodeBusy)
		}
	}
	skip := func(st *hardwareState, reason string) {
		skipped = append(skipped, hardwareDisplayName(st.hw)+": "+reason)
	}
	devices := root.devices()
	if held := original.hardwareReservation; held != nil {
		if i := slices.IndexFunc(devices, func(st *hardwareState) bool { return routeFor(st.hw) == held.route }); i > 0 {
			copy(devices[1:i+1], devices[:i])
			devices[0] = root.alternatives[i-1]
		}
	}
	for _, st := range devices {
		if st.hw.Name == "" || st.hw.Name == AccelNone {
			continue
		}
		if failed[routeFor(st.hw)] {
			skip(st, "route previously failed or was busy")
			continue
		}
		spec := original
		spec.Accel, spec.Features = st.hw, st.feat
		spec.vaapiToneDecision = nil
		if routeFor(original.Accel) != routeFor(st.hw) {
			spec.QSVMode = ""
		}
		prepare(&spec, st)
		encoder, hardwareEncode := spec.videoEncoder()
		// Apply the family setting to the encoder selected for this run.
		// Software encodes can still use a device for decode or filters.
		if family := root.configuredEncoderFamily; hardwareEncode && family != "" && !strings.HasSuffix(encoder, "_"+family) {
			continue
		}
		if !hardwareEncode && !spec.startupAVCHybrid() {
			reason := "no compatible hardware encoder"
			if spec.Accel.Name == AccelVAAPI && spec.Decision.VideoCodec == "hevc" &&
				planPicture(spec, spec.Info.Video(), "hevc").tenBit && vaapiMain10RC(spec.Accel, spec.Rate.Quality) == "" {
				reason = "no qualified VAAPI Main10 rate control or GPU SDR output"
			}
			if spec.Decision.StartupAVC && spec.Decision.H264Level > 0 {
				reason = "startup recovery requires a constrained H.264 encoder"
			}
			skip(st, reason)
			noteReason(core.SoftwareEncodeFormat)
			continue
		}
		if spec.VelaFloor && !m.opts.hardwareOnly && !spec.startupAVCHybrid() && !supportsVelaFloorRate(spec, encoder) {
			// A quality-only mode ignores the floor's VBV. Prefer another
			// accelerator or bounded software encoding when allowed.
			skip(st, "no capped bitrate mode for the low rendition")
			noteReason(core.SoftwareEncodeFormat)
			continue
		}
		load := spec.hardwareLoad()
		cmd := Command{Args: []string{"-c:v", encoder}, hardwareDevice: spec.Accel.Device, hardwareLoad: load, hardwareOwner: spec.hardwareOwner, hardwareReservation: spec.hardwareReservation}
		// Check encode capacity before queuing source-specific decode probes.
		runner, guarded := m.runner.(hardwareRunner)
		if contended == nil && guarded {
			if denial := runner.gate.denial(cmd, runner.log); denial != nil {
				skip(st, "device is busy or cooling down")
				noteDenial(denial)
				continue
			}
		}
		alternate := st != root || len(failed) != 0
		if alternate && !spec.SoftwareDecode && !spec.startupAVCHybrid() {
			if cache, ok := spec.Features.decode.(*decodeProbeCache); ok {
				cache.supportsWithin(spec.Accel, spec.Info.Video(), 300*time.Millisecond)
			}
			if !spec.canGPUDecode() {
				if spec.LiveInput {
					skip(st, "source decoder unavailable")
					noteReason(core.SoftwareEncodeFormat)
					continue
				}
				spec.SoftwareDecode = true
			}
		}
		spec.waitDecode = spec.Decision.ToneMap || spec.waitsForStartupAVCDecode()
		plan := planVideo(spec, spec.Info.Video())
		cmd.Args = append(plan.inputArgs, "-filter_complex", plan.graph, "-c:v", encoder)
		decodeBusy := false
		if guarded && load.amdUHDDecode && hasHardwareDecode(plan.inputArgs) {
			if denial := runner.gate.denial(cmd, nil); denial != nil && errors.Is(denial.cause, errVAAPIUHDDecodeBusy) {
				// Decoder occupancy is independent of the encoder budget.
				decodeBusy = true
				spec.SoftwareDecode = true
				plan = planVideo(spec, spec.Info.Video())
				cmd.Args = append(plan.inputArgs, "-filter_complex", plan.graph, "-c:v", encoder)
				cmd.hardwareLoad = spec.hardwareLoad()
			}
		}
		gpuTone := hardwareToneGraph(plan)
		if plan.err != nil {
			skip(st, plan.err.Error())
			noteReason(core.SoftwareEncodeFormat)
			continue
		}
		if spec.startupAVCHybrid() && !hasHardwareDecode(plan.inputArgs) && !gpuTone {
			skip(st, "no hardware decode or tone mapping for the startup recovery format")
			noteReason(core.SoftwareEncodeFormat)
			continue
		}
		softwareTone := planPicture(spec, spec.Info.Video(), spec.Decision.VideoCodec).tonemap && !gpuTone
		if alternate && spec.LiveInput && !spec.startupAVCHybrid() && softwareTone {
			skip(st, "hardware tone mapping unavailable")
			noteReason(core.SoftwareEncodeFormat)
			continue
		}
		if err := m.checkVAAPIToneFor(st, spec, session); err != nil {
			skip(st, err.Error())
			if errors.Is(err, ErrVAAPIToneCapacity) {
				noteReason(core.SoftwareEncodeBusy)
			} else {
				noteReason(core.SoftwareEncodeSpeed)
			}
			if rejected != nil {
				var refusal *continuationRefusal
				if errors.As(err, &refusal) {
					rejected(refusal.PlaybackDeliveryDetail())
				} else {
					rejected(continuationPlan(spec, err.Error()))
				}
			}
			if contended != nil && errors.Is(err, ErrVAAPIToneCapacity) {
				available, full := m.runner.(hardwareRunner).gate.availability(cmd, nil)
				*contended = *contended || available || full
			}
			continue
		}
		if guarded {
			if denial := runner.gate.denial(cmd, runner.log); denial != nil {
				if contended != nil {
					*contended = *contended || denial.cause != errHardwareCoolingDown
				}
				if rejected != nil {
					rejected(continuationPlan(spec, denial.String()))
				}
				skip(st, "device is busy or cooling down")
				noteDenial(denial)
				continue
			}
		}
		if allow != nil && !allow(spec, cmd) {
			skip(st, "measured speed below real time")
			noteReason(core.SoftwareEncodeSpeed)
			continue
		}
		// Prefer a fully accelerated alternate when it exists, but keep
		// GPU encoding available with software decode or tone mapping.
		if decodeBusy || (!spec.LiveInput && alternate && !spec.startupAVCHybrid() && (!hasHardwareDecode(plan.inputArgs) || softwareTone)) {
			if hybrid == nil {
				hybridDevice, hybrid = st, &spec
			}
			continue
		}
		return st, spec
	}
	if hybrid != nil {
		return hybridDevice, *hybrid
	}
	spec := original
	spec.Accel = core.HWAccel{Name: AccelNone}
	spec.hardwareSkipReason = strings.Join(skipped, "; ")
	spec.softwareEncodeReason = softwareReason
	if spec.hardwareSkipReason == "" {
		spec.hardwareSkipReason = "no graphics processor configured or available"
	}
	return root, spec
}

// Decode-only failures can keep the existing hardware-encode/software-decode
// recovery when no other device can read this input.
func (m *Manager) tryAlternateDecode(root *hardwareState, fallback *hardwareFailover, spec runSpec, session string) bool {
	if len(root.alternatives) == 0 || !spec.usesHardwarePipeline() {
		return false
	}
	failed := make(map[hardwareRoute]bool, len(fallback.failed)+1)
	maps.Copy(failed, fallback.failed)
	failed[routeFor(spec.Accel)] = true
	_, next := m.pickRunHardware(root, spec, failed, session, func(next *runSpec, _ *hardwareState) {
		m.guardDecode(next, "")
	}, nil, func(next runSpec, cmd Command) bool {
		return hasHardwareDecode(cmd.Args) && (next.startupAVCHybrid() || !planPicture(next, next.Info.Video(), next.Decision.VideoCodec).tonemap ||
			hardwareToneGraph(planVideo(next, next.Info.Video())))
	}, nil)
	if !next.usesHardwarePipeline() || next.SoftwareDecode {
		return false
	}
	fallback.reject(spec.Accel, "hardware decoder failed")
	return true
}

func hardwareToneGraph(plan videoPlan) bool {
	for _, filter := range []string{"tonemap_cuda=", "tonemap_vaapi=", "tonemap_videotoolbox=", "tonemap_d3d11=", "tonemap=1", "color_transfer=bt709"} {
		if strings.Contains(plan.graph, filter) {
			return true
		}
	}
	// The generic fallback graph can also use OpenCL or libplacebo.
	// Only count one of these when the graph selects a hardware device.
	for _, arg := range plan.inputArgs {
		switch {
		case arg == vaapiVulkanDevice:
			return strings.Contains(plan.graph, "libplacebo=")
		case arg == vaapiOpenCLDevice || arg == "opencl=ocl@va" || strings.Contains(arg, "device_vendor=Intel"):
			return strings.Contains(plan.graph, "tonemap_opencl=")
		}
	}
	return false
}
