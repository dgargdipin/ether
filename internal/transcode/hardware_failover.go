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
	softwareToneOnly bool
}

func (f *hardwareFailover) reject(hw core.HWAccel, reason string) {
	if f.failed == nil {
		f.failed = make(map[hardwareRoute]bool)
	}
	f.failed[routeFor(hw)] = true
	f.from, f.reason = hw, reason
}

func (f *hardwareFailover) emit(m *Manager, session string, preferred, selected core.HWAccel, encoder string) {
	from, reason := f.from, f.reason
	f.from, f.reason = core.HWAccel{}, ""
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
		m.publishTranscodeFallback(session, fromName, encoder, toName, reason)
	} else {
		m.emitTranscodeFallback(session, from.Name, encoder, reason)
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

func hardwareDisplayName(hw core.HWAccel) string {
	name := accelDisplayName(hw.Name)
	if hw.Device != "" && (hw.Name == AccelVAAPI || hw.Name == AccelNVENC && hw.Device != "0") {
		return name + " (" + filepath.Base(hw.Device) + ")"
	}
	return name
}

func (m *Manager) hardwareAvailable(c Command) bool {
	if runner, ok := m.runner.(hardwareRunner); ok {
		return runner.gate.available(c)
	}
	return true
}

func (m *Manager) selectRunHardware(root *hardwareState, original runSpec, failed map[hardwareRoute]bool, session string, prepare func(*runSpec, *hardwareState)) (*hardwareState, runSpec) {
	return m.pickRunHardware(root, original, failed, session, prepare, nil, nil)
}

func (m *Manager) pickRunHardware(root *hardwareState, original runSpec, failed map[hardwareRoute]bool, session string, prepare func(*runSpec, *hardwareState), contended *bool, allow func(runSpec, Command) bool) (*hardwareState, runSpec) {
	if !original.Decision.EncodesVideo(original.Info) {
		return root, original
	}
	var hybrid *runSpec
	var skipped []string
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
		if !spec.usesHardwarePipeline() {
			reason := "no compatible hardware encoder"
			if spec.Decision.StartupAVC && spec.Decision.H264Level > 0 {
				reason = "startup recovery requires a constrained H.264 encoder"
			}
			skip(st, reason)
			continue
		}
		encoder, _ := spec.videoEncoder()
		load := spec.hardwareLoad()
		cmd := Command{Args: []string{"-c:v", encoder}, hardwareDevice: spec.Accel.Device, hardwareLoad: load, hardwareReservation: spec.hardwareReservation}
		// Check encode capacity before queuing source-specific decode probes.
		if !m.hardwareAvailable(cmd) && contended == nil {
			skip(st, "device is busy or cooling down")
			continue
		}
		alternate := st != root || len(failed) != 0
		if alternate && !spec.SoftwareDecode && !spec.startupAVCHybrid() {
			if cache, ok := spec.Features.decode.(*decodeProbeCache); ok {
				cache.supportsWithin(spec.Accel, spec.Info.Video(), 300*time.Millisecond)
			}
			if !spec.canGPUDecode() {
				skip(st, "source decoder unavailable")
				continue
			}
		}
		spec.waitDecode = spec.Decision.ToneMap || spec.startupAVCHybrid()
		plan := planVideo(spec, spec.Info.Video())
		gpuTone := hardwareToneGraph(plan)
		if plan.err != nil {
			skip(st, plan.err.Error())
			continue
		}
		if spec.startupAVCHybrid() && !hasHardwareDecode(plan.inputArgs) && !gpuTone {
			skip(st, "no hardware decode or tone mapping for the startup recovery format")
			continue
		}
		if alternate && !spec.startupAVCHybrid() && planPicture(spec, spec.Info.Video(), spec.Decision.VideoCodec).tonemap && !gpuTone {
			skip(st, "hardware tone mapping unavailable")
			continue
		}
		cmd.Args = append(plan.inputArgs, cmd.Args...)
		if err := m.checkVAAPIToneFor(st, spec, session); err != nil {
			skip(st, err.Error())
			if contended != nil && errors.Is(err, ErrVAAPIToneCapacity) {
				available, full := m.runner.(hardwareRunner).gate.availability(cmd)
				*contended = *contended || available || full
			}
			continue
		}
		var available bool
		if contended != nil {
			var full bool
			available, full = m.runner.(hardwareRunner).gate.availability(cmd)
			*contended = *contended || full
		} else {
			available = m.hardwareAvailable(cmd)
		}
		if available {
			if allow == nil || allow(spec, cmd) {
				return st, spec
			}
			skip(st, "measured speed below real time")
			continue
		}
		skip(st, "device is busy or cooling down")
		if !spec.startupAVCHybrid() && st == root && cmd.hardwareLoad.amdUHDDecode {
			cmd.hardwareLoad.amdUHDDecode = false
			spec.SoftwareDecode = true
			if m.hardwareAvailable(cmd) && graphFailure(spec) == nil {
				cmd = continuationCommand(spec)
				if allow == nil || allow(spec, cmd) {
					hybrid = &spec
				}
			}
		}
	}
	if hybrid != nil {
		return root, *hybrid
	}
	spec := original
	spec.Accel = core.HWAccel{Name: AccelNone}
	spec.hardwareSkipReason = strings.Join(skipped, "; ")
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
	_, next := m.selectRunHardware(root, spec, failed, session, func(next *runSpec, _ *hardwareState) {
		m.guardDecode(next, "")
	})
	if !next.usesHardwarePipeline() || next.SoftwareDecode ||
		(next.startupAVCHybrid() && !hasHardwareDecode(planVideo(next, next.Info.Video()).inputArgs)) {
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
		case arg == "opencl=ocl@va" || strings.Contains(arg, "device_vendor=Intel"):
			return strings.Contains(plan.graph, "tonemap_opencl=")
		}
	}
	return false
}
