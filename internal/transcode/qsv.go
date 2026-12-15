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
	if s.QSVMode != "" {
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

type qsvRetry struct {
	codec   string
	quality bool
	mode    string
}

// Called under the session lock, before both live and VOD hardware fallback.
// One retry per device bounds startup time, including later seeks and restarts.
func (s *Session) retryQSVLocked(r *run) bool {
	key := routeFor(r.spec.Accel)
	if _, retried := s.qsvRetries[key]; retried || s.forceCPU || r.stalled || r.produced != 0 || !r.hw || r.spec.Accel.Name != AccelQSV || !qsvParameterError(r.stderr.String()) {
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
	s.log.Warn("QSV parameter failure; retrying rate control", "encoder", enc, "from", current, "mode", next)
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
