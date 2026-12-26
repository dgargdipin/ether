package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const vaapiDeinterlace = "deinterlace_vaapi=rate=frame:mode=default"

func vaapiRateMode(s runSpec, enc string, tenBit bool) string {
	key := enc
	if enc == "hevc_vaapi" && tenBit {
		if !s.AdaptiveHLS {
			return vaapiMain10RC(s.Accel, s.Rate.Quality)
		}
		key = vaapiMain10
		if s.Accel.VAAPIBitrateRC[key] == "" {
			return "CQP" // No bitrate-controlled Main10 mode was qualified.
		}
	}
	bitrate := s.Accel.VAAPIBitrateRC[key]
	if bitrate == "" {
		bitrate = "VBR"
	}
	constrainedAVC := enc == "h264_vaapi" && s.Decision.StartupAVC && s.Decision.H264Level > 0
	if s.AdaptiveHLS || !s.Rate.Quality || constrainedAVC {
		return bitrate
	}
	quality := s.Accel.VAAPIQualityRC[key]
	if quality == "" {
		return "QVBR"
	}
	if quality == "CQP" && s.requiresHLSPeak() {
		return bitrate
	}
	return quality
}

// A driver can accept the VPP call and still leave the fields combed.
// Admit the filter only when it removes combing from a known interlaced
// moving picture, allowing idet's initial classification to settle.
func (d hwDetector) probeVAAPIDeinterlace(ctx context.Context, device string) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	const key = "lavfi.idet.multiple.current_frame"
	var stdout bytes.Buffer
	err := d.runner.Run(ctx, Command{Path: d.ffmpeg, Stdout: &stdout, Args: []string{
		"-hide_banner", "-nostdin", "-loglevel", "error", "-xerror", "-vaapi_device", device,
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=60,tinterlace=mode=interleave_top,format=nv12",
		"-vf", "hwupload," + vaapiDeinterlace + ",hwdownload,format=nv12,idet,metadata=mode=print:key=" + key + ":file=-",
		"-frames:v", "32", "-f", "null", "-",
	}})
	if err != nil {
		return false
	}
	frames, progressive := strings.Count(stdout.String(), key), strings.Count(stdout.String(), key+"=progressive")
	return frames > 0 && progressive*4 >= frames*3
}

type vaapiToneMethod string

const (
	vaapiToneVPP          vaapiToneMethod = "vaapi"
	vaapiToneOpenCL       vaapiToneMethod = "opencl"
	vaapiToneVulkan       vaapiToneMethod = "vulkan"
	vaapiToneVulkanVPP    vaapiToneMethod = "vulkan-vpp"
	vaapiToneVulkanDirect vaapiToneMethod = "vulkan-direct"
)

type vaapiToneKey struct {
	source, encoder string
	tenBit, full    bool
	probeHeight     int
}

func (m vaapiToneMethod) usesVulkan() bool {
	return m == vaapiToneVulkan || m == vaapiToneVulkanVPP || m == vaapiToneVulkanDirect
}

// FFmpeg names the first VAAPI device opened with -vaapi_device vaapi0.
const (
	vaapiDeviceName   = "vaapi0"
	vaapiVulkanDevice = "vulkan=vk@" + vaapiDeviceName
	vaapiOpenCLDevice = "opencl=ocl@" + vaapiDeviceName
	vaapiVulkanImport = "hwmap=derive_device=vulkan:mode=read+direct"
)

// Main and private encoders can open the same render node. Share device-loss
// state across them for the lifetime of the Ether process.
var vaapiVulkanDevices sync.Map // canonical render node -> *vaapiVulkanState

type vaapiVulkanState struct {
	device string
	log    *slog.Logger
	lost   atomic.Bool
}

func vaapiVulkanStateFor(hw core.HWAccel, log *slog.Logger) *vaapiVulkanState {
	device := vaapiDevice(hw)
	if canonical, err := filepath.EvalSymlinks(device); err == nil {
		device = canonical
	}
	state, _ := vaapiVulkanDevices.LoadOrStore(device, &vaapiVulkanState{device: device, log: log})
	return state.(*vaapiVulkanState)
}

func (s *vaapiVulkanState) unavailable() bool {
	return s != nil && s.lost.Load()
}

func vaapiVulkanDeviceLost(line string) bool {
	line = strings.ToLower(line)
	return strings.Contains(line, "vk_error_device_lost") ||
		(strings.Contains(line, "radv/amdgpu:") && strings.Contains(line, "context is lost"))
}

func (s *vaapiVulkanState) watch(args []string, stderr io.Writer) io.Writer {
	if s == nil || !slices.Contains(args, vaapiVulkanDevice) {
		return stderr
	}
	return io.MultiWriter(stderr, &lineWriter{fn: func(line string) {
		if vaapiVulkanDeviceLost(line) && s.lost.CompareAndSwap(false, true) {
			s.log.Warn("VAAPI Vulkan tone mapping disabled until restart after device loss", "device", s.device)
		}
	}})
}

func vaapiScale(w, h int, pixel string) string {
	return fmt.Sprintf("scale_vaapi=w=%d:h=%d:format=%s", w, h, pixel)
}

// Main10 has no implicit rate-control default. Either preference can use
// the other probe result when its own result is missing.
func vaapiMain10RC(hw core.HWAccel, quality bool) string {
	preferred, alternate := hw.VAAPIBitrateRC[vaapiMain10], hw.VAAPIQualityRC[vaapiMain10]
	if quality {
		preferred, alternate = alternate, preferred
	}
	if preferred != "" {
		return preferred
	}
	return alternate
}

func vaapiDevice(hw core.HWAccel) string {
	if hw.Device != "" {
		return hw.Device
	}
	return DefaultVAAPIDevice
}

// Choose the output before delivery publishes its codec and dynamic range.
func (m *Manager) vaapiHDRFallback(st *hardwareState, info core.MediaInfo, caps core.ClientCaps, opts core.DecideOptions, pol Policy, hdr core.Decision) (core.Decision, bool) {
	v := info.Video()
	if st.hw.Name != AccelVAAPI || caps.Download || hdr.Kind != core.DecisionTranscode || !hdr.EncodesVideo(info) ||
		hdr.ToneMap || hdr.VideoCodec != "hevc" || v == nil || !keepsHDR(v) {
		return core.Decision{}, false
	}
	devices := st.devices()
	for _, device := range devices {
		spec := runSpec{Info: info, Decision: hdr, Accel: device.hw, Features: device.feat}
		if _, hardware := spec.videoEncoder(); hardware {
			return core.Decision{}, false
		}
	}
	for _, codec := range []string{"hevc", "h264"} {
		if len(caps.VideoCodecs) != 0 && !caps.SupportsVideo(codec) {
			continue
		}
		sdr := decide(info, caps, opts, pol, codec)
		for _, device := range devices {
			if device.hw.Name != AccelVAAPI {
				continue
			}
			spec := runSpec{Info: info, Decision: sdr, Accel: device.hw, Features: device.feat}
			if !sdr.ToneMap || !spec.usesHW() {
				continue
			}
			m.guardDecode(&spec, "")
			method := spec.vaapiToneMethod(v, planPicture(spec, v, codec))
			if method == "" {
				continue
			}
			spec.vaapiToneDecision = &VAAPIToneDecision{Route: "gpu", method: method}
			plan := planVideo(spec, v)
			if plan.err == nil && hardwareToneGraph(plan) {
				if key, ok := vaapiToneKeyForState(device, spec); ok {
					if measured, ok := device.vaapiSpeed.measured(key); ok && measured.chooseRoute(key.output, false, 0, 0, true).Route != "gpu" {
						continue
					}
				}
				return sdr, true
			}
		}
	}
	return core.Decision{}, false
}

func (s runSpec) vaapiToneMethod(v *core.StreamInfo, pic picturePlan) vaapiToneMethod {
	if s.vaapiToneDecision != nil {
		method := s.vaapiToneDecision.method
		if (method.usesVulkan() && s.Features.vaapiVulkan.unavailable()) ||
			(method == vaapiToneOpenCL && !s.Features.canOpenCLToneMap()) {
			return ""
		}
		return method
	}
	if !s.Decision.VAAPISDRFallback && s.Features.vaapiMeasured && vaapiCPUToneFilter(s.Features, pic.tenBit) != "" {
		return ""
	}
	if s.Features.vaapiToneMap == nil || s.Accel.NoGPUTonemap {
		return ""
	}
	codec := s.Decision.VideoCodec
	if codec == "" {
		codec = "h264"
	}
	key := vaapiToneKey{source: encodedRange(v), encoder: codec + "_vaapi", tenBit: pic.tenBit, full: pictureOf(v).full}
	if cache, ok := s.Features.decode.(*decodeProbeCache); ok && cache.nonblocking && v != nil {
		key.probeHeight = max(v.Height, v.Width*9/16)
	}
	return s.Features.vaapiToneMap(key)
}

func vaapiVulkanDirectCandidate(f features, hw core.HWAccel) bool {
	// The Radeon copy path avoids importing radeonsi DRM modifiers into RADV
	// and mapping Vulkan output back into VAAPI, which can reset the AMD
	// compute ring. Require a positively identified Intel render node before
	// attempting the direct interop probe.
	return !hw.NoGPUScale && f.hwaccels["vulkan"] && f.hasFilter("libplacebo") &&
		f.hasFilter("hwmap") && f.hasFilter("scale_vaapi") && f.drmGraphics(hw).Vendor == "intel"
}

func vaapiToneGraph(method vaapiToneMethod, device string, w, h int, decode, tenBit, softwareOut bool) (input, chain []string, upload string) {
	if method == vaapiToneVulkanDirect && (!decode || softwareOut) {
		// Preserve the copied graph for software decode and filters that need
		// a software canvas, including the first retry after decoder failure.
		method = vaapiToneVulkanVPP
	}
	pixel := "nv12"
	if tenBit {
		pixel = "p010le"
	}
	input = []string{"-vaapi_device", device}
	upload = "hwupload"
	switch method {
	case vaapiToneVulkan, vaapiToneVulkanVPP, vaapiToneVulkanDirect:
		input = append(input, "-init_hw_device", vaapiVulkanDevice, "-filter_hw_device", "vk")
		upload = "hwupload=derive_device=vaapi"
	case vaapiToneOpenCL:
		input = append(input, "-init_hw_device", vaapiOpenCLDevice, "-filter_hw_device", vaapiDeviceName)
	default:
		input = append(input, "-filter_hw_device", vaapiDeviceName)
	}
	if decode {
		input = append(input, "-hwaccel", "vaapi", "-hwaccel_device", vaapiDeviceName, "-hwaccel_output_format", "vaapi")
	} else if method != vaapiToneVulkan {
		chain = append(chain, "format=p010le", upload)
	}
	switch method {
	case vaapiToneVulkanDirect:
		chain = append(chain,
			vaapiVulkanImport, "format=vulkan",
			"libplacebo=format="+pixel+":tonemapping=hable:color_primaries=bt709:color_trc=bt709:colorspace=bt709:range=tv",
			"hwmap=derive_device=vaapi:mode=read+direct", "format=vaapi", vaapiScale(w, h, pixel))
	case vaapiToneVPP:
		chain = append(chain, vaapiScale(w, h, "p010le"), "tonemap_vaapi=format="+pixel+":t=bt709:m=bt709:p=bt709")
	case vaapiToneOpenCL:
		chain = append(chain, vaapiScale(w, h, "p010le"), "hwmap=derive_device=opencl",
			"tonemap_opencl=tonemap=hable:desat=0:format=nv12:t=bt709:m=bt709:p=bt709",
			"hwmap=derive_device=vaapi:reverse=1:extra_hw_frames=16", "format=vaapi")
	case vaapiToneVulkan, vaapiToneVulkanVPP:
		if method == vaapiToneVulkanVPP {
			chain = append(chain, vaapiScale(w, h, "p010le"))
		}
		if decode || method == vaapiToneVulkanVPP {
			chain = append(chain, "hwdownload", "format=p010le")
		}
		chain = append(chain, fmt.Sprintf("libplacebo=w=%d:h=%d:format=%s:tonemapping=hable:color_primaries=bt709:color_trc=bt709:colorspace=bt709:range=tv", w, h, pixel), "format="+pixel)
		if !softwareOut {
			chain = append(chain, upload)
		}
		return input, chain, upload
	}
	if softwareOut {
		chain = append(chain, "hwdownload", "format="+pixel)
	}
	return input, chain, upload
}

// Register a fixed set of demand-only probes for this manager's device and
// FFmpeg build. Concurrent sessions requesting the same conversion share it.
func newVAAPIToneMapper(cache *decodeProbeCache, d hwDetector, f features, hw core.HWAccel, ffprobe, dir string) func(vaapiToneKey) vaapiToneMethod {
	keys := map[vaapiToneKey]bool{}
	if hw.Name == AccelVAAPI && !hw.NoGPUTonemap && f.hasEncoder("libx265") && f.hwaccels["vaapi"] {
		for _, source := range []string{rangeHDR10, rangeHLG} {
			for _, encoder := range hw.Encoders {
				for _, tenBit := range []bool{false, true} {
					if tenBit && (encoder != "hevc_vaapi" || vaapiMain10RC(hw, false) == "") {
						continue
					}
					for _, full := range []bool{false, true} {
						key := vaapiToneKey{source: source, encoder: encoder, tenBit: tenBit, full: full}
						if len(vaapiToneCandidates(f, hw, key)) > 0 {
							keys[key] = true
						}
					}
				}
			}
		}
	}
	if len(keys) == 0 {
		return nil
	}
	return func(key vaapiToneKey) vaapiToneMethod {
		shape := key.probeHeight
		key.probeHeight = 0
		if !keys[key] {
			return ""
		}
		candidates := vaapiToneCandidates(f, hw, key)
		if slices.Contains(candidates, vaapiToneOpenCL) && !f.canOpenCLToneMap() {
			candidates = vaapiToneCandidates(f, hw, key)
		}
		if len(candidates) == 0 {
			return ""
		}
		variant := fmt.Sprintf("%t:%t:%v", key.tenBit, key.full, candidates)
		if f.drmGraphics(hw).main10Unsafe() {
			variant += ":software-upload"
		}
		legacy := decodeKey{operation: "hdr-to-sdr", accel: AccelVAAPI, device: vaapiDevice(hw),
			codec: key.encoder, profile: key.source, variant: variant}
		capKey := legacy
		if cache.nonblocking {
			key.probeHeight = capabilitySampleHeight(shape)
			capKey.variant += fmt.Sprintf(":%dp", key.probeHeight)
		}
		ok, reason := cache.requestWithLegacy(capKey, legacy, func(ctx context.Context) (bool, string) {
			method := probeVAAPIToneMap(ctx, d, hw, ffprobe, dir, key, candidates)
			if method == "" {
				return false, "synthetic HDR to SDR encode or BT.709 output validation failed"
			}
			return true, string(method) + ": synthetic HDR to SDR BT.709 probe passed"
		}, 3*time.Second)
		method := vaapiToneMethod(capabilityMethod(reason))
		if !ok || method.usesVulkan() && d.vaapiVulkan.unavailable() {
			return ""
		}
		return method
	}
}

func vaapiToneCandidates(f features, hw core.HWAccel, key vaapiToneKey) []vaapiToneMethod {
	var candidates []vaapiToneMethod
	if !key.full && key.source == rangeHDR10 && !hw.NoGPUScale && f.hasFilter("tonemap_vaapi") {
		candidates = append(candidates, vaapiToneVPP)
	}
	if !key.full && !key.tenBit && !hw.NoGPUScale && f.hasFilter("hwmap") && f.listsOpenCLToneMap() {
		candidates = append(candidates, vaapiToneOpenCL)
	}
	if f.hwaccels["vulkan"] && f.hasFilter("libplacebo") && f.hasFilter("hwdownload") && f.hasFilter("hwupload") {
		if !hw.NoGPUScale {
			if vaapiVulkanDirectCandidate(f, hw) {
				candidates = append(candidates, vaapiToneVulkanDirect)
			}
			candidates = append(candidates, vaapiToneVulkanVPP)
		}
		candidates = append(candidates, vaapiToneVulkan)
	}
	return candidates
}

func probeVAAPIToneMap(ctx context.Context, d hwDetector, hw core.HWAccel, ffprobe, dir string, key vaapiToneKey, candidates []vaapiToneMethod) vaapiToneMethod {
	if d.vaapiVulkan.unavailable() && !slices.ContainsFunc(candidates, func(method vaapiToneMethod) bool {
		return !method.usesVulkan()
	}) {
		return ""
	}
	tmp, err := os.MkdirTemp(dir, "vaapi-tonemap-")
	if err != nil {
		return ""
	}
	defer os.RemoveAll(tmp)
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	sample, out := filepath.Join(tmp, "hdr.mkv"), filepath.Join(tmp, "sdr.mkv")
	inputW, inputH, outputW, outputH, fps := 320, 240, 160, 120, 30.0
	if key.probeHeight != 0 {
		inputW, inputH = key.probeHeight*16/9, key.probeHeight
		outputW, outputH, fps = inputW, inputH, 2
	}
	src := vaapiHDRSample(key, inputW, inputH, 1, fps)
	prefix := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-xerror", "-abort_on", "empty_output"}
	args := append(append([]string{}, prefix...), "-f", "lavfi", "-i", src, "-c:v", "libx265", "-preset", "ultrafast",
		"-x265-params", "pools=none:frame-threads=1:log-level=error"+vaapiHDRMetadata(key.source), sample)
	if err := d.testRun(ctx, args); err != nil {
		d.log.Debug("VAAPI HDR probe sample failed", "err", err)
		return ""
	}
	codec := strings.TrimSuffix(key.encoder, "_vaapi")
	spec := runSpec{Accel: hw, Rate: rateControl{TargetKbps: 1000}}
	pic := picturePlan{w: outputW, h: outputH, tenBit: key.tenBit}
	encode := planEncodeArgs(spec, pic, key.encoder, codec, true)
	wantPixel := "yuv420p"
	if key.tenBit {
		wantPixel = "yuv420p10le"
	}
	for _, method := range candidates {
		if method.usesVulkan() && d.vaapiVulkan.unavailable() {
			continue
		}
		// Qualify the upload path used when the AMD Main10 decode guard
		// requires software decoding for the actual source.
		decode := !amdVAAPIMain10Unsafe(vaapiDevice(hw))
		input, chain, _ := vaapiToneGraph(method, vaapiDevice(hw), pic.w, pic.h, decode, key.tenBit, false)
		args = append(append([]string{}, prefix...), input...)
		args = append(args, "-i", sample, "-vf", strings.Join(chain, ","), "-an")
		args = append(args, encode...)
		args = append(args, "-y", out)
		if err := d.testRun(ctx, args); err != nil {
			if errors.Is(err, errCalibrationDeferred) {
				return ""
			}
			d.log.Debug("VAAPI HDR probe failed", "device", hw.Device, "method", method, "err", err)
			continue
		}
		var stdout bytes.Buffer
		err := d.runner.Run(ctx, Command{Path: ffprobe, Args: []string{"-v", "error", "-select_streams", "v:0",
			"-show_entries", "stream=pix_fmt,color_range,color_space,color_transfer,color_primaries", "-of", "csv=p=0", out}, Stdout: &stdout})
		if err == nil && strings.HasPrefix(strings.TrimSpace(stdout.String())+",", wantPixel+",tv,bt709,bt709,bt709,") {
			d.log.Debug("VAAPI HDR probe passed", "device", hw.Device, "method", method, "source", key.source, "encoder", key.encoder, "tenBit", key.tenBit)
			return method
		}
	}
	return ""
}

func vaapiHDRSample(key vaapiToneKey, w, h, seconds int, fps float64) string {
	transfer, rng := "smpte2084", "tv"
	if key.source == rangeHLG {
		transfer = "arib-std-b67"
	}
	if key.full {
		rng = "pc"
	}
	return fmt.Sprintf("testsrc2=size=%dx%d:rate=%g:duration=%d,format=yuv420p10le,setparams=range=%s:color_primaries=bt2020:colorspace=bt2020nc:color_trc=%s", w, h, fps, seconds, rng, transfer)
}

func vaapiHDRMetadata(source string) string {
	if source == rangeHLG {
		return ""
	}
	return ":hdr10=1:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,50):max-cll=1000,400"
}
