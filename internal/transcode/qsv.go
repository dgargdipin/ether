package transcode

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	qsvLA  = "la_icq"
	qsvICQ = "icq"
	qsvVBR = "vbr"

	qsvSessionUnsupportedReason     = "Quick Sync is not supported on this Intel graphics generation in this build. Switch Hardware acceleration to VA-API."
	qsvSessionUnsupportedAutoReason = "Quick Sync is not supported on this Intel graphics generation in this build, and VA-API could not start, so video conversion uses the CPU."
)

func isQSVSessionUnsupported(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "mfx session") && strings.Contains(s, "unsupported")
}

func qsvModes(s runSpec, enc string) []string {
	// Vela's switched renditions share an advertised delivery budget.
	// ICQ and look-ahead ICQ can exceed that budget, so prefer capped VBR.
	if s.requiresHLSPeak() || s.VelaRungSwitch && s.Protocol == core.ProtocolHLS && !s.LiveInput && s.Rate.TargetKbps > 0 &&
		s.Rate.MaxrateKbps > 0 && contains(s.Accel.QSVBitrateModes[enc], qsvVBR) {
		return []string{qsvVBR}
	}
	if s.Rate.Quality {
		if modes := s.Accel.QSVQualityModes[enc]; len(modes) > 0 {
			return modes
		}
		// Unprobed callers must not assume look-ahead support.
		return []string{qsvICQ, qsvVBR}
	}
	if modes := s.Accel.QSVBitrateModes[enc]; len(modes) > 0 {
		return modes
	}
	return []string{qsvVBR}
}

func qsvMode(s runSpec, enc string) string {
	if s.QSVMode != "" && !s.requiresHLSPeak() {
		return s.QSVMode
	}
	return qsvModes(s, enc)[0]
}

func qsvRateArgs(mode, bitrate, maxrate, buffer string) []string {
	args := []string{"-preset", "veryfast"}
	if mode == qsvVBR {
		args = append(args, "-b:v", bitrate)
	} else {
		args = append(args, "-global_quality", "23")
	}
	args = append(args, "-maxrate", maxrate, "-bufsize", buffer)
	if mode == qsvLA {
		args = append(args, "-look_ahead", "1")
	}
	return args
}

// Use the playback encoder planner, including profile, colour tags and VBV,
// rather than a second approximation of its rate-control flags. The synthetic
// picture fixes only input size/rate; real media can still need a runtime retry.
func qsvProbeArgs(device, enc, mode string) []string {
	codec := strings.TrimSuffix(enc, "_qsv")
	spec := runSpec{QSVMode: mode, Decision: core.Decision{VideoCodec: codec},
		Rate: rateControl{Quality: mode != qsvVBR, TargetKbps: 1800, MaxrateKbps: 2400, BufsizeKbps: 19200}}
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error"}
	if device != "" {
		args = append(args, "-qsv_device", device)
	}
	args = append(args, "-f", "lavfi", "-i", "testsrc=size=1280x720:rate=24", "-frames:v", "1", "-vf", "format=nv12")
	args = append(args, planEncodeArgs(spec, picturePlan{w: 1280, h: 720}, enc, codec, false)...)
	return append(args, "-f", "null", "-")
}

// qsvSurfaceProbeArgs runs the playback encoder arguments on Quick Sync
// surfaces written by vpp_qsv, the input of every full GPU pipeline. The
// system-memory probe above lets the runtime copy each picture into surfaces
// it allocates itself; it never hands the encoder an external D3D11 or VA
// surface. Look-ahead wraps that external surface for its analysis kernels,
// and a failure there surfaces only after the first frame, as "Error during
// encoding: device failed (-17)". Several frames make look-ahead run.
func qsvSurfaceProbeArgs(device, enc, mode string) []string {
	codec := strings.TrimSuffix(enc, "_qsv")
	spec := runSpec{QSVMode: mode, Decision: core.Decision{VideoCodec: codec},
		Rate: rateControl{Quality: mode != qsvVBR, TargetKbps: 1800, MaxrateKbps: 2400, BufsizeKbps: 19200}}
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error"}
	if device != "" {
		args = append(args, "-init_hw_device", "vaapi=va:"+device, "-init_hw_device", "qsv=qs@va")
	} else {
		args = append(args, "-init_hw_device", "qsv=qs")
	}
	args = append(args, "-filter_hw_device", "qs",
		"-f", "lavfi", "-i", "testsrc=size=1920x1080:rate=24", "-frames:v", "8",
		"-vf", "format=nv12,hwupload=extra_hw_frames=16,vpp_qsv=w=1280:h=720:format=nv12")
	args = append(args, planEncodeArgs(spec, picturePlan{w: 1280, h: 720}, enc, codec, true)...)
	return append(args, "-f", "null", "-")
}

// qsvSurfaceModes reports which of the modes, already proven on system
// memory, also encode GPU surfaces. It returns nil when the build cannot make
// such surfaces or none of the modes ran, because then the probe says nothing
// about any one rate control.
func (d hwDetector) qsvSurfaceModes(ctx context.Context, device, enc string, modes []string, f features) []string {
	if !f.hwaccels["qsv"] || !f.hasFilter("vpp_qsv") || !f.hasFilter("hwupload") {
		return nil
	}
	var verified []string
	for _, mode := range modes {
		if err := d.testRun(ctx, qsvSurfaceProbeArgs(device, enc, mode)); err != nil {
			d.log.Info("QSV rate control failed on GPU surfaces", "device", device, "encoder", enc, "mode", mode, "err", err)
			continue
		}
		verified = append(verified, mode)
	}
	return verified
}

// surfaceVerifiedFirst keeps every mode, in its order, with the modes proven
// on GPU surfaces ahead of those proven only on system memory.
func surfaceVerifiedFirst(modes, verified []string) []string {
	out := make([]string, 0, len(modes))
	for _, mode := range modes {
		if contains(verified, mode) {
			out = append(out, mode)
		}
	}
	for _, mode := range modes {
		if !contains(verified, mode) {
			out = append(out, mode)
		}
	}
	return out
}

func qsvDeinterlaceProbeArgs(device, enc string) []string {
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error"}
	if device != "" {
		args = append(args, "-qsv_device", device)
	}
	return append(args,
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24,setfield=tff",
		"-frames:v", "4", "-vf", "format=nv12,hwupload=extra_hw_frames=16,deinterlace_qsv=mode=advanced",
		"-c:v", enc, "-preset", "veryfast", "-f", "null", "-",
	)
}

func (d hwDetector) detectQSV(ctx context.Context, device string, f features) core.HWAccel {
	hw, _ := d.detectQSVDevice(ctx, device, f)
	return hw
}

func (d hwDetector) detectQSVDevice(ctx context.Context, device string, f features) (core.HWAccel, error) {
	hw := core.HWAccel{Name: AccelQSV, Device: device,
		QSVQualityModes: map[string][]string{}, QSVBitrateModes: map[string][]string{}}
	for _, enc := range []string{"h264_qsv", "hevc_qsv", "av1_qsv"} {
		if !f.hasEncoder(enc) {
			continue
		}
		for _, mode := range []string{qsvLA, qsvICQ, qsvVBR} {
			if err := d.testRun(ctx, qsvProbeArgs(device, enc, mode)); err == nil {
				hw.QSVQualityModes[enc] = append(hw.QSVQualityModes[enc], mode)
			} else {
				d.log.Debug("QSV rate control probe failed", "device", device, "encoder", enc, "mode", mode, "err", err)
				if isQSVSessionUnsupported(err) && len(hw.Encoders) == 0 && len(hw.QSVQualityModes[enc]) == 0 {
					return hw, err
				}
			}
		}
		modes := hw.QSVQualityModes[enc]
		if len(modes) == 0 {
			continue
		}
		// Explicit bitrate requests prefer capped VBR. Keep only modes that
		// passed the same planner above, with quality modes as a last resort.
		for _, mode := range []string{qsvVBR, qsvICQ, qsvLA} {
			if contains(modes, mode) {
				hw.QSVBitrateModes[enc] = append(hw.QSVBitrateModes[enc], mode)
			}
		}
		if verified := d.qsvSurfaceModes(ctx, device, enc, modes, f); len(verified) > 0 {
			hw.QSVQualityModes[enc] = surfaceVerifiedFirst(modes, verified)
			hw.QSVBitrateModes[enc] = surfaceVerifiedFirst(hw.QSVBitrateModes[enc], verified)
			modes = hw.QSVQualityModes[enc]
		}
		hw.Encoders = append(hw.Encoders, enc)
		d.log.Info("QSV rate control mode selected", "device", device, "encoder", enc, "qualityMode", modes[0], "bitrateMode", hw.QSVBitrateModes[enc][0])
	}
	if len(hw.Encoders) > 0 && f.hasFilter("deinterlace_qsv") {
		if err := d.testRun(ctx, qsvDeinterlaceProbeArgs(device, hw.Encoders[0])); err == nil {
			hw.QSVDeinterlace = true
		} else {
			d.log.Debug("QSV deinterlace probe failed", "device", device, "err", err)
		}
	}
	if len(hw.Encoders) > 0 && f.overlayEOF["overlay_qsv"] && d.testRun(ctx, qsvOverlayProbeArgs(device)) == nil {
		hw.BitmapOverlay = "overlay_qsv"
	}
	return hw, nil
}

func qsvParameterError(stderr string) bool {
	l := strings.ToLower(stderr)
	for _, marker := range []string{"invalid video parameters", "unsupported rate control", "unsupported video parameter", "encoding parameters are not supported", "ratecontrol mode is unsupported", "ratecontrol mode is not supported", "error while opening encoder", "error initializing the encoder", "invalid parameter"} {
		if strings.Contains(l, marker) {
			return true
		}
	}
	return false
}

// qsvEncodeFailed reports an Intel encode that the runtime stopped after it
// had started: FFmpeg's qsvenc prints "Error during encoding" only for a
// negative MFXVideoENCODE_EncodeFrameAsync status, and "device failed" is
// MFX_ERR_DEVICE_FAILED (-17). The H.264/HEVC runtimes latch a failure of an
// asynchronous encode stage (driver status, look-ahead kernels) as
// MFX_ERR_DEVICE_FAILED and return it from the next EncodeFrameAsync. That is
// one encode's operation failing on a working device; a lost or removed
// device is MFX_ERR_DEVICE_LOST (-13) or a device error at start-up, which
// hardwareInitCheck recognises.
func qsvEncodeFailed(s runSpec, stderr string) bool {
	if s.Accel.Name != AccelQSV || (hardwareInitCheck{device: true}).failed(stderr) {
		return false
	}
	l := strings.ToLower(stderr)
	return strings.Contains(l, "error during encoding") && strings.Contains(l, "device failed")
}

type qsvModeFailure struct {
	route         hardwareRoute
	encoder, mode string
	quality       bool
}

// noteQSVModeFailure remembers a rate control whose encode failed on this
// device, so later sessions start with the next mode instead of paying for
// the same failed start.
func (m *Manager) noteQSVModeFailure(s runSpec, enc, mode string) {
	if m == nil {
		return
	}
	m.qsvModeMu.Lock()
	defer m.qsvModeMu.Unlock()
	if m.qsvModeFailed == nil {
		m.qsvModeFailed = make(map[qsvModeFailure]bool)
	}
	m.qsvModeFailed[qsvModeFailure{routeFor(s.Accel), enc, mode, s.Rate.Quality}] = true
}

// qsvModeFor is the first rate control for s that has not failed on its
// device, or "" when the planner's own first choice stands.
func (m *Manager) qsvModeFor(s runSpec) string {
	if m == nil || s.Accel.Name != AccelQSV || s.QSVMode != "" {
		return ""
	}
	enc, hw := s.videoEncoder()
	if !hw || !strings.HasSuffix(enc, "_qsv") {
		return ""
	}
	m.qsvModeMu.Lock()
	defer m.qsvModeMu.Unlock()
	if len(m.qsvModeFailed) == 0 {
		return ""
	}
	modes := qsvModes(s, enc)
	for i, mode := range modes {
		if !m.qsvModeFailed[qsvModeFailure{routeFor(s.Accel), enc, mode, s.Rate.Quality}] {
			if i == 0 {
				return ""
			}
			return mode
		}
	}
	return ""
}

type qsvRetry struct {
	codec   string
	quality bool
	mode    string
}

// Called under the session lock, before both live and VOD hardware fallback.
// One retry per device bounds startup time, including later seeks and restarts.
func (s *Session) retryQSVLocked(r *run) bool {
	key := routeFor(r.spec.Accel)
	stderr := r.stderr.String()
	encodeFailed := qsvEncodeFailed(r.spec, stderr)
	if encodeFailed && r.hw && r.produced == 0 && !r.stalled {
		enc, _ := videoEncoder(r.spec.Decision.VideoCodec, r.spec.Accel, r.spec.Features)
		s.m.noteQSVModeFailure(r.spec, enc, qsvMode(r.spec, enc))
	}
	if _, retried := s.qsvRetries[key]; retried || s.forceCPU || r.stalled || r.produced != 0 || !r.hw || r.spec.Accel.Name != AccelQSV || !(qsvParameterError(stderr) || encodeFailed) {
		return false
	}
	enc, _ := videoEncoder(r.spec.Decision.VideoCodec, r.spec.Accel, r.spec.Features)
	modes := qsvModes(r.spec, enc)
	current := qsvMode(r.spec, enc)
	next := ""
	for i, mode := range modes {
		if mode == current && i+1 < len(modes) {
			next = modes[i+1]
			break
		}
	}
	// A driver can reject the startup sample but accept a real stream (or
	// the reverse). Always try a simpler QSV mode before leaving quality
	// encoding for software, even if the sample had rejected that mode.
	if next == "" {
		switch current {
		case qsvLA:
			next = qsvICQ
		case qsvICQ:
			next = qsvVBR
		}
	}
	if next == "" {
		return false
	}
	if s.qsvRetries == nil {
		s.qsvRetries = make(map[hardwareRoute]qsvRetry)
	}
	s.qsvRetries[key] = qsvRetry{codec: r.spec.Decision.VideoCodec, quality: r.spec.Rate.Quality, mode: next}
	cause := "parameters rejected"
	if encodeFailed {
		cause = "encode failed on the device"
	}
	s.log.Warn("QSV rate control failed; retrying on the same device", "encoder", enc, "from", current, "mode", next, "cause", cause)
	if err := s.retryRunHardwareLocked(r.startSeg, r.spec.BigProbe, "QSV rate control retry"); err != nil {
		s.failErr = err
	}
	return true
}

// qsvSoftwareFilterInput selects the proven Intel decoder when the video
// filter chain consumes system-memory frames. The returned filters must head
// that chain. Without -hwaccel_output_format, FFmpeg 7 and later still output
// QSV surfaces, which no software filter accepts. Decode to surfaces and
// download them in format, as the decode probe does.
func qsvSoftwareFilterInput(route, format string) (input, download []string) {
	if route == "d3d11va" {
		return []string{"-init_hw_device", intelD3D11Device, "-hwaccel", "d3d11va", "-hwaccel_device", "dx"}, nil
	}
	return []string{"-hwaccel", "qsv", "-hwaccel_output_format", "qsv"}, []string{"hwdownload", "format=" + format}
}
