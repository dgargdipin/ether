package transcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const liveCPUDeinterlace = "bwdif=mode=send_field:deint=interlaced"

// LiveDecodeState belongs to one granted source. A hardware failure sticks
// across decoder splices on that grant, so recovery can't keep retrying the
// graph that just failed. A different source gets its own state.
type LiveDecodeState struct {
	fallback      atomic.Pointer[string]
	mu            sync.Mutex
	failover      hardwareFailover
	tryHardware   liveDecodeSpeedKey
	retested      bool
	softwareCodec string
}

// FallbackReason is empty until hardware ingest has to switch to the CPU.
func (s *LiveDecodeState) FallbackReason() string {
	if reason := s.fallback.Load(); reason != nil {
		return *reason
	}
	return ""
}

func (m *Manager) liveDecodeFallback(r DecoderRequest, reason string) bool {
	if !r.LiveDecode.fallback.CompareAndSwap(nil, &reason) {
		return false
	}
	if m.log != nil {
		m.log.Warn("Live TV switched video input to the CPU", "session", r.SessionID, "hardware", m.hardware().hw.Name, "reason", reason)
	}
	return true
}

type liveDecodeGraph struct {
	input                            []string
	filters                          []string
	cpuDeinterlace, cpuScale, gpuPad bool
}

func liveFit(f RawFormat) (string, string) {
	return fmt.Sprintf("'if(gte(dar,%[1]d/%[2]d),%[1]d,max(2,2*trunc(%[2]d*dar/2)))'", f.Width, f.Height),
		fmt.Sprintf("'if(gte(dar,%[1]d/%[2]d),max(2,2*trunc(%[1]d/dar/2)),%[2]d)'", f.Width, f.Height)
}

func liveDecoderVideoFilter(f RawFormat, hw liveDecodeGraph) string {
	chain := append([]string(nil), hw.filters...)
	if len(hw.input) == 0 || hw.cpuDeinterlace {
		chain = append(chain, liveCPUDeinterlace)
	}
	if len(hw.input) == 0 || hw.cpuScale {
		w, h := liveFit(f)
		chain = append(chain, "scale=w="+w+":h="+h)
	}
	chain = append(chain, "setsar=1")
	if !hw.gpuPad {
		chain = append(chain, livePad("pad", f)+":color=black")
	}
	return strings.Join(append(chain, fmt.Sprintf("fps=%d/%d", f.FPSNum, f.FPSDen)), ",")
}

func livePad(name string, f RawFormat) string {
	return fmt.Sprintf("%s=%d:%d:(ow-iw)/2:(oh-ih)/2", name, f.Width, f.Height)
}

// Use the same scan facts for the hardware graph and the speed cache.
func liveScan(v *core.StreamInfo) string {
	if v == nil {
		return ""
	}
	switch v.FieldOrder {
	case "tt", "bb", "tb", "bt":
		return "interlaced"
	}
	if v.ProbedInterlaced != nil && *v.ProbedInterlaced {
		return "interlaced"
	}
	if v.FieldOrder == "progressive" || v.ProbedInterlaced != nil {
		return "progressive"
	}
	return ""
}

func liveHardwareGraph(hw core.HWAccel, feat features, r DecoderRequest, route string) liveDecodeGraph {
	f, v := r.Format, r.InputVideo
	interlaced := liveScan(v) == "interlaced"
	w, h := liveFit(f)
	var graph liveDecodeGraph
	var scaler, deinterlacer, pad string
	download := "nv12"
	if v != nil && (v.BitDepth > 8 || v.PixelFormat == "yuv420p10le" || v.PixelFormat == "p010le") {
		download = "p010le"
	}
	surface := route
	switch route {
	case AccelQSV:
		if hw.Device != "" {
			graph.input = []string{"-init_hw_device", "qsv=live:hw,child_device=" + hw.Device, "-hwaccel_device", "live"}
		}
		if feat.hasFilter("vpp_qsv") {
			scaler = "vpp_qsv=w=" + w + ":h=" + h + ":format=" + download
			if interlaced {
				scaler += ":deinterlace=advanced:rate=field"
			}
		}
	case AccelVAAPI:
		device := hw.Device
		if device == "" {
			device = DefaultVAAPIDevice
		}
		graph.input = []string{"-hwaccel_device", device}
		if feat.hasFilter("scale_vaapi") {
			// The raw broadcast canvas uses limited-range YUV.
			scaler = "scale_vaapi=w=" + w + ":h=" + h + ":format=" + download + ":out_range=tv"
		}
		if feat.hasFilter("deinterlace_vaapi") {
			deinterlacer = "deinterlace_vaapi=mode=motion_adaptive:rate=field:auto=1"
		}
		// Fill the fixed output canvas after the download. VAAPI decoding
		// and scaling still use the GPU, but driver surface borders never
		// become visible letterbox pixels.
	case "cuda":
		if gpu := nvencDevice(hw); gpu != "" {
			graph.input = append(graph.input, "-hwaccel_device", gpu)
		}
		if feat.hasFilter("scale_cuda") {
			// Frames are downloaded before fps can hold them. Let matching
			// CUDA frames pass through the scaler without a device copy.
			scaler = "scale_cuda=w=" + w + ":h=" + h + ":format=" + download
		}
		deinterlacer = liveFieldFilter(feat, "bwdif_cuda", "yadif_cuda")
		pad = "pad_cuda"
	case AccelVideoToolbox:
		surface = "videotoolbox_vld"
		if feat.hasFilter("scale_vt") {
			scaler = "scale_vt=w=" + w + ":h=" + h
			if feat.scaleVTFormat {
				scaler += ":format=" + download
			}
		}
		deinterlacer = liveFieldFilter(feat, "bwdif_videotoolbox", "yadif_videotoolbox")
	case "d3d11va":
		surface = "d3d11"
		if hw.Name == AccelQSV {
			graph.input = []string{"-init_hw_device", intelD3D11Device, "-hwaccel_device", "dx"}
		} else {
			deinterlacer = liveFieldFilter(feat, hw.AMFDeinterlace)
			// scale_d3d11 accepts expressions. vpp_amf's integer dimensions
			// cannot preserve display aspect across a format change.
			if feat.hasFilter("scale_d3d11") {
				scaler = "scale_d3d11=width=" + w + ":height=" + h + ":format=" + download
			}
		}
	case "dxva2":
		surface = "dxva2_vld"
	default:
		return liveDecodeGraph{}
	}
	if !feat.hwaccels[route] || !feat.hasFilter("hwdownload") {
		return liveDecodeGraph{}
	}
	graph.input = append(graph.input, "-hwaccel", route, "-hwaccel_output_format", surface)
	if interlaced && deinterlacer != "" {
		graph.filters = append(graph.filters, deinterlacer)
	}
	graph.cpuDeinterlace = interlaced && deinterlacer == "" && (route != AccelQSV || scaler == "")
	// Resizing interlaced pictures before a CPU deinterlacer would mix fields.
	graph.cpuScale = scaler == "" || graph.cpuDeinterlace
	if !graph.cpuScale {
		graph.filters = append(graph.filters, scaler)
		if pad != "" && feat.hasFilter(pad) {
			graph.filters = append(graph.filters, livePad(pad, f))
			graph.gpuPad = true
		}
	}
	graph.filters = append(graph.filters, "hwdownload", "format="+download)
	return graph
}

func liveFieldFilter(feat features, candidates ...string) string {
	for _, name := range candidates {
		if feat.hasFilter(name) {
			return name + "=mode=send_field:deint=interlaced"
		}
	}
	return ""
}

func liveDecodeRouteFor(st *hardwareState, v *core.StreamInfo) string {
	route, _ := liveDecodeAdmission(st, v)
	return route
}

func liveDecodeAdmission(st *hardwareState, v *core.StreamInfo) (route string, softwareFormat bool) {
	if st.hw.Name == "" || st.hw.Name == AccelNone {
		return "", false
	}
	allowed, softwareFormat := st.feat.decodeAdmission(st.hw, v, 0, true)
	if !allowed {
		return "", softwareFormat
	}
	if cache, ok := st.feat.decode.(*decodeProbeCache); ok && v != nil {
		if route := cache.route(st.hw, v); route != "" {
			return route, false
		}
	}
	switch st.hw.Name {
	case AccelNVENC:
		return "cuda", false
	case AccelAMF:
		return "d3d11va", false
	default:
		return st.hw.Name, false
	}
}

func (m *Manager) startLiveDecoder(ctx context.Context, r DecoderRequest, u *url.URL) (Decoder, error) {
	st := m.hardware()
	if st.hw.Name == "" || st.hw.Name == AccelNone {
		return m.startRawDecoderFor(st, ctx, r, u, liveDecodeGraph{})
	}
	if r.LiveDecode == nil {
		r.LiveDecode = &LiveDecodeState{}
	}
	dec, accel, err := m.openLiveDecoder(st, ctx, r, u)
	if err != nil {
		return nil, err
	}
	if accel.Name == AccelNone && dec.liveSpeedKey.hardware == nil {
		return dec, nil
	}
	retry := &liveHardwareDecoder{manager: m, hw: st, accel: accel, life: ctx, request: r, input: u}
	retry.current.Store(dec)
	return retry, nil
}

func (m *Manager) openLiveDecoder(st *hardwareState, ctx context.Context, r DecoderRequest, u *url.URL) (*continuousDecoder, core.HWAccel, error) {
	state := r.LiveDecode
	state.mu.Lock()
	defer state.mu.Unlock()
	cpu := core.HWAccel{Name: AccelNone}
	trial := state.tryHardware
	state.tryHardware = liveDecodeSpeedKey{}
	var cached liveDecodeSpeedKey
	reason := "This FFmpeg build does not support the graphics hardware for live video input"
	busy := false
	if state.FallbackReason() == "" {
		devices := st.devices()
		formatExcluded := 0
		for _, candidate := range devices {
			route, softwareFormat := liveDecodeAdmission(candidate, r.InputVideo)
			if softwareFormat {
				formatExcluded++
				continue
			}
			key := liveSpeedKey(candidate, r)
			if trial.hardware != nil {
				if key != trial {
					continue
				}
			} else if m.liveDecodeSpeeds.wasSlow(key) {
				cached = key
				break
			}
			if state.failover.failed[routeFor(candidate.hw)] {
				continue
			}
			if route == "" {
				reason = "The graphics hardware is not ready to decode this video format"
				continue
			}
			graph := liveHardwareGraph(candidate.hw, candidate.feat, r, route)
			if len(graph.input) == 0 {
				continue
			}
			dec, err := m.startRawDecoderFor(candidate, ctx, r, u, graph)
			if err == nil {
				dec.liveSpeedKey = key
				if trial.hardware != nil {
					dec.liveTrialExpiry = m.liveDecodeSpeeds.expiry(trial)
				}
				state.failover.emit(m, r.SessionID, st.hw, candidate.hw, "")
				return dec, candidate.hw, nil
			}
			if ctx.Err() != nil {
				return nil, cpu, err
			}
			if errors.Is(err, errHardwareCapacity) || errors.Is(err, errVAAPIUHDDecodeBusy) {
				busy = true
			} else {
				reason = "The graphics hardware video reader could not start"
				state.failover.reject(candidate.hw, reason)
			}
		}
		if trial.hardware != nil {
			return nil, cpu, errLiveHardware
		}
		if state.failover.reason != "" {
			reason = state.failover.reason
		}
		if formatExcluded == len(devices) && formatExcluded > 0 {
			codec := r.InputVideo.Codec
			if state.softwareCodec != codec && m.log != nil {
				m.log.Info(fmt.Sprintf("Live TV decoding on the CPU: %s is not supported by this GPU", codec),
					"session", r.SessionID, "hardware", st.hw.Name, "codec", codec)
			}
			state.softwareCodec = codec
		} else {
			if !busy && cached.hardware == nil {
				m.liveDecodeFallback(r, reason)
			}
			state.failover.emit(m, r.SessionID, st.hw, cpu, "software_decode")
		}
	}
	dec, err := m.startRawDecoderFor(st, ctx, r, u, liveDecodeGraph{})
	if err == nil {
		dec.liveSpeedKey = cached
		if cached.hardware != nil && m.log != nil {
			m.log.Info("Live TV started video on the CPU using a remembered decision",
				"session", r.SessionID, "hardware", cached.hardware.hw.Name, "reason", slowLiveDecodeReason)
		}
	}
	return dec, cpu, err
}

var errLiveHardware = errors.New("transcode: live hardware decoder or video filter failed")

// Stderr is read by FFmpeg's process waiter. Signal without waiting for any
// socket, frame consumer, log handler, or process exit.
func liveHardwareFault(line string) string {
	l := strings.ToLower(line)
	for _, failure := range []string{"failed setup for format", "no device available for decoder",
		"error creating a mfx session", "device setup failed for decoder", "failed to get hw surface",
		"mfx_err_device_failed", "cuda_error", "failed to sync surface"} {
		if strings.Contains(l, failure) {
			return "The graphics hardware could not decode this video"
		}
	}
	for _, failure := range []string{"impossible to convert between the formats", "error reinitializing filters",
		"failed to transfer data to output frame", "error while filtering", "failed to download frame"} {
		if strings.Contains(l, failure) {
			return "The graphics hardware could not resize or process this video"
		}
	}
	return ""
}

// Before the first picture, reopen the same grant with fresh sockets and
// timestamp queues. After delivery, let Steady splice using its existing
// live-edge reader and source-PTS replay guard.
type liveHardwareDecoder struct {
	manager   *Manager
	hw        *hardwareState
	accel     core.HWAccel
	life      context.Context
	request   DecoderRequest
	input     *url.URL
	current   atomic.Pointer[continuousDecoder]
	mu        sync.Mutex // serializes replacement startup with Close
	closed    bool
	delivered bool // single Next caller
}

func (d *liveHardwareDecoder) Next(ctx context.Context) (RawFrame, error) {
	for {
		dec := d.current.Load()
		frame, err := dec.Next(ctx)
		if err == nil {
			d.delivered = true
			return frame, nil
		}
		if dec.hardwareFault == nil || ctx.Err() != nil || d.life.Err() != nil {
			return frame, err
		}
		var reason string
		switch {
		case errors.Is(err, errLiveHardware):
			reason = dec.faultReason
		case errors.Is(err, ErrInputChanged) && dec.videoStarved.Load():
			reason = "The graphics hardware stopped delivering pictures after the video changed"
		case dec.processExited() && !errors.Is(err, io.EOF):
			reason = "The graphics hardware stopped processing the video"
		default:
			return frame, err
		}
		state := d.request.LiveDecode
		if dec.unsupportedHardwareDecode() {
			d.manager.liveDecodeFallback(d.request, unsupportedDecodeReason)
			// Once frames have been delivered, a channel can change codec.
			// The initial source metadata may no longer describe the failure.
			if !d.delivered {
				for _, candidate := range d.hw.devices() {
					if routeFor(candidate.hw) == routeFor(d.accel) {
						candidate.feat.rememberUnsupportedDecode(d.accel, d.request.InputVideo)
						break
					}
				}
			}
		} else {
			state.mu.Lock()
			state.failover.reject(d.accel, reason)
			state.mu.Unlock()
			if errors.Is(err, errLiveHardware) && dec.faultReason != "" {
				d.manager.RecordHardwareFailure(d.accel)
			}
			coolDownHardwareProcess(dec.proc)
		}
		if d.delivered {
			dec.cancel()
			return frame, ErrInputChanged
		}
		if dec.liveTrialExpiry != 0 {
			return frame, err
		}
		if err := d.replaceDecoder(dec); err != nil {
			return frame, err
		}
	}
}

func (d *liveHardwareDecoder) replaceDecoder(old *continuousDecoder) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return context.Canceled
	}
	if err := old.Close(); err != nil {
		return err
	}
	dec, accel, err := d.manager.openLiveDecoder(d.hw, d.life, d.request, d.input)
	if err != nil {
		return err
	}
	d.accel = accel
	d.current.Store(dec)
	return nil
}

func (d *liveHardwareDecoder) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	return d.current.Load().Close()
}

func (d *liveHardwareDecoder) StarvingErrors() (time.Duration, bool) {
	return d.current.Load().StarvingErrors()
}

func (d *liveHardwareDecoder) Diagnostics() string {
	return d.current.Load().Diagnostics()
}

// RetrySlowLiveVideo requests a CPU replacement for slow hardware or a
// hardware trial when the CPU is struggling with a remembered format.
// The current decoder stays active while the replacement opens.
func (d *liveHardwareDecoder) RetrySlowLiveVideo() (requested, hardwareTrial bool) {
	state := d.request.LiveDecode
	state.mu.Lock()
	defer state.mu.Unlock()
	dec := d.current.Load()
	if dec.hardwareFault == nil {
		if dec.liveSpeedKey.hardware == nil || state.retested {
			return false, false
		}
		state.retested = true
		state.tryHardware = dec.liveSpeedKey
		return true, true
	}
	if !d.manager.liveDecodeFallback(d.request, slowLiveDecodeReason) {
		return false, false
	}
	d.manager.liveDecodeSpeeds.remember(dec.liveSpeedKey)
	return true, false
}

// ConfirmLiveVideoRate retires a negative decision only after trial hardware
// has sustained real-time playback on the programme itself.
func (d *liveHardwareDecoder) ConfirmLiveVideoRate() {
	dec := d.current.Load()
	if dec.liveTrialExpiry != 0 {
		d.manager.liveDecodeSpeeds.forget(dec.liveSpeedKey, dec.liveTrialExpiry)
	}
}
