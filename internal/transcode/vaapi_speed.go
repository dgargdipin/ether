package transcode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	vaapiMinimumFactor = 1.2
	vaapiOffloadFactor = 1.5
	vaapiCPUStreams    = 2
	vaapiHighCPU       = 75
	vaapiMinimumHeight = 480
)

type vaapiSpeedKey struct {
	vaapiToneKey
	input, output int
}

type vaapiSpeedResult struct {
	method   vaapiToneMethod
	cpu, gpu float64
}

type VAAPIToneDecision struct {
	Route     string  `json:"route"`
	Output    int     `json:"output"`
	CPU       float64 `json:"cpu,omitempty"`
	GPU       float64 `json:"gpu,omitempty"`
	method    vaapiToneMethod
	key       vaapiSpeedKey
	contended bool
}

type vaapiSpeedEntry struct {
	done   chan struct{}
	result vaapiSpeedResult
}

type vaapiSpeedCache struct {
	m      *Manager
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	wg     sync.WaitGroup
	runs   map[vaapiSpeedKey]*vaapiSpeedEntry
	last   *VAAPIToneDecision
}

func newVAAPISpeedCache(m *Manager) *vaapiSpeedCache {
	ctx, cancel := context.WithCancel(context.Background())
	return &vaapiSpeedCache{m: m, ctx: ctx, cancel: cancel,
		runs: make(map[vaapiSpeedKey]*vaapiSpeedEntry)}
}

func (c *vaapiSpeedCache) close() {
	c.mu.Lock()
	c.cancel()
	c.mu.Unlock()
	c.wg.Wait()
}

func vaapiResolutionClass(w, h int) int {
	switch {
	case w <= 854 && h <= vaapiMinimumHeight:
		return vaapiMinimumHeight
	case w <= 1280 && h <= 720:
		return 720
	case w <= 1920 && h <= 1080:
		return 1080
	default:
		return 2160
	}
}

// measured returns a completed calibration result without blocking or starting
// a benchmark.
func (c *vaapiSpeedCache) measured(key vaapiSpeedKey) (vaapiSpeedResult, bool) {
	c.mu.Lock()
	entry := c.runs[key]
	if entry == nil {
		c.mu.Unlock()
		return vaapiSpeedResult{}, false
	}
	select {
	case <-entry.done:
		res := entry.result
		c.mu.Unlock()
		return res, true
	default:
		c.mu.Unlock()
		return vaapiSpeedResult{}, false
	}
}

// measuredLowerUnavailable reports whether this tone-map resolution class or
// any smaller output class for the same input and encoder has already been
// measured below real-time admission while idle.
func (c *vaapiSpeedCache) measuredLowerUnavailable(key vaapiSpeedKey, vulkanUnavailable bool) (vaapiSpeedResult, bool) {
	for _, out := range []int{vaapiMinimumHeight, 720, 1080, 2160} {
		if out > key.output {
			continue
		}
		candidate := key
		candidate.output = out
		result, ok := c.measured(candidate)
		if !ok {
			continue
		}
		if vulkanUnavailable && (result.method == "" || result.method.usesVulkan()) {
			continue
		}
		if choice := result.choose(out, false, 0, 0); choice.Route == "unavailable" && !choice.contended {
			return result, true
		}
	}
	return vaapiSpeedResult{}, false
}

// A cache belongs to one FFmpeg build and selected render node for the life
// of the manager, just like the capability probe. Serial measurements avoid
// benchmarking routes against other calibration jobs.
func (c *vaapiSpeedCache) demand(key vaapiSpeedKey) (vaapiSpeedResult, <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry := c.runs[key]; entry != nil {
		return entry.result, entry.done
	}
	if c.ctx.Err() != nil {
		return vaapiSpeedResult{}, nil
	}
	entry := &vaapiSpeedEntry{done: make(chan struct{})}
	c.runs[key] = entry
	c.wg.Go(func() {
		defer close(entry.done)
		for {
			ctx, finish := vaapiCalibration.waitIdle(c.ctx)
			if finish == nil {
				return
			}
			result, failure := c.benchmark(ctx, key)
			if !finish() {
				// Preemption is neither a failed benchmark nor a measurement.
				// Retry this same pending entry on the next idle interval.
				continue
			}
			c.mu.Lock()
			entry.result = result
			c.mu.Unlock()
			if failure != nil {
				c.m.log.Warn("VAAPI tone-map calibration failed", "sourceRange", key.source,
					"encoder", key.encoder, "tenBit", key.tenBit, "fullRange", key.full,
					"input", key.input, "output", key.output, "err", failure)
			}
			if key.input == 2160 && key.output == 720 && max(result.cpu, result.gpu) >= vaapiMinimumFactor {
				higher := key
				higher.output = 1080
				c.demand(higher)
			}
			return
		}
	})
	return vaapiSpeedResult{}, entry.done
}

func vaapiCPUToneFilter(f features, tenBit bool) string {
	if !tenBit && f.hasFilter("tonemapx") {
		return "format=yuv420p10le,tonemapx=tonemap=hable:desat=0:t=bt709:m=bt709:p=bt709:format=yuv420p"
	}
	if f.hasFilter("zscale") && f.hasFilter("tonemap") {
		filter, _ := cpuToneMap(f)
		return filter
	}
	return ""
}

func (c *vaapiSpeedCache) benchmark(ctx context.Context, key vaapiSpeedKey) (vaapiSpeedResult, error) {
	m := c.m
	d := hwDetector{runner: m.runner, ffmpeg: m.ffmpeg, log: m.log, background: true, vaapiVulkan: m.feat.vaapiVulkan}
	var method vaapiToneMethod
	if candidates := vaapiToneCandidates(m.feat, m.hw, key.vaapiToneKey); len(candidates) > 0 {
		method = probeVAAPIToneMap(ctx, d, m.hw, m.ffprobe, m.tempDir, key.vaapiToneKey, candidates)
	}
	if err := ctx.Err(); err != nil {
		return vaapiSpeedResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 24*time.Second)
	defer cancel()
	var failure error
	dir, err := os.MkdirTemp(m.tempDir, "vaapi-speed-")
	if err != nil {
		return vaapiSpeedResult{}, fmt.Errorf("create sample directory: %w", err)
	}
	defer os.RemoveAll(dir)
	const seconds = 3
	sample := filepath.Join(dir, "hdr.mkv")
	prefix := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-xerror", "-abort_on", "empty_output"}
	src := vaapiHDRSample(key.vaapiToneKey, key.input*16/9, key.input, seconds)
	args := append(prefix, "-f", "lavfi", "-i", src, "-c:v", "libx265", "-preset", "ultrafast",
		"-x265-params", "pools=4:frame-threads=2:log-level=error"+vaapiHDRMetadata(key.source), sample)
	if err := d.testRun(ctx, args); err != nil {
		return vaapiSpeedResult{}, fmt.Errorf("generate HDR sample: %w", err)
	}

	w, h := (key.output*16+8)/9, key.output
	pic := picturePlan{w: w, h: h, tenBit: key.tenBit}
	spec := runSpec{Accel: m.hw, Rate: rateControl{TargetKbps: 5000}}
	encode := planEncodeArgs(spec, pic, key.encoder, strings.TrimSuffix(key.encoder, "_vaapi"), true)
	measure := func(input []string, chain string, software bool) (float64, error) {
		args := append(append([]string{}, prefix...), input...)
		if software {
			threads := min(4, softwareThreadBudget(w, h, runtime.GOMAXPROCS(0)))
			args = append(args, "-filter_threads", strconv.Itoa(threads))
		}
		args = append(args, "-i", sample, "-vf", chain, "-an")
		args = append(args, encode...)
		routeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		start := time.Now()
		err := d.testRun(routeCtx, append(args, "-f", "null", "-"))
		elapsed := time.Since(start)
		if err == nil || (ctx.Err() == nil && routeCtx.Err() == context.DeadlineExceeded) {
			// On timeout this is an upper bound, already below admission.
			return seconds / elapsed.Seconds(), err
		}
		return 0, err
	}
	pixel := "nv12"
	if key.tenBit {
		pixel = "p010le"
	}
	cpuInput := []string{"-init_hw_device", "vaapi=va:" + m.hw.Device, "-filter_hw_device", "va", "-hwaccel", "vaapi", "-hwaccel_device", "va"}
	cpuFilter := vaapiCPUToneFilter(m.feat, key.tenBit)
	if key.input != key.output {
		scale := fmt.Sprintf("scale=%d:%d", w, h)
		if !key.tenBit && m.feat.hasFilter("tonemapx") && key.input > key.output {
			cpuFilter = scale + "," + cpuFilter
		} else {
			cpuFilter += "," + scale
		}
	}
	cpuChain := cpuFilter + ",format=" + pixel + ",hwupload"
	cpu, err := measure(cpuInput, cpuChain, true)
	if err != nil {
		failure = fmt.Errorf("measure CPU route: %w", err)
	}
	result := vaapiSpeedResult{method: method, cpu: cpu}
	if method != "" && !(method.usesVulkan() && d.vaapiVulkan.unavailable()) {
		input, chain, _ := vaapiToneGraph(method, m.hw.Device, w, h, true, key.tenBit, false)
		gpu, err := measure(input, strings.Join(chain, ","), false)
		if err != nil {
			failure = errors.Join(failure, fmt.Errorf("measure GPU route (%s): %w", method, err))
		}
		result.gpu = gpu
	}
	return result, failure
}

func (r vaapiSpeedResult) choose(output int, cpuBusy bool, activeCPU, activeGPU int) VAAPIToneDecision {
	d := VAAPIToneDecision{Route: "cpu", Output: output, CPU: r.cpu, GPU: r.gpu}
	// The finite frame-copy and memory bandwidth is shared by both
	// paths. Reserve headroom against existing work before admitting more.
	cpu := r.cpu / (1 + 0.18*float64(activeCPU) + 0.55*float64(activeGPU))
	gpu := r.gpu / (1 + 0.40*float64(activeGPU) + 0.20*float64(activeCPU))
	minimum := vaapiMinimumFactor
	if output == vaapiMinimumHeight && !cpuBusy && activeCPU == 0 && activeGPU == 0 {
		// At the lowest rung, admit a single real-time route even if it
		// cannot sustain the headroom required to admit more work.
		minimum = 1
	}
	switch {
	case gpu >= minimum && (gpu > cpu || cpu < minimum || cpuBusy && gpu >= vaapiOffloadFactor):
		d.Route, d.method = "gpu", r.method
	case cpu < minimum && (r.cpu > 0 || r.gpu > 0):
		d.Route = "unavailable"
		d.contended = r.cpu >= vaapiMinimumFactor || r.gpu >= vaapiMinimumFactor
	}
	return d
}

func (m *Manager) vaapiToneKeyFor(s runSpec) (vaapiSpeedKey, bool) {
	if m.vaapiSpeed == nil || s.Accel.Name != AccelVAAPI || s.Accel.NoGPUTonemap || !s.Decision.EncodesVideo(s.Info) {
		return vaapiSpeedKey{}, false
	}
	v := s.Info.Video()
	if v == nil {
		return vaapiSpeedKey{}, false
	}
	encoder, hw := s.videoEncoder()
	if !hw {
		return vaapiSpeedKey{}, false
	}
	pic := planPicture(s, v, strings.TrimSuffix(encoder, "_vaapi"))
	source := encodedRange(v)
	if !pic.tonemap || pic.convert != "" || (source != rangeHDR10 && source != rangeHLG) ||
		vaapiCPUToneFilter(m.feat, pic.tenBit) == "" || pic.w <= 0 || pic.h <= 0 {
		return vaapiSpeedKey{}, false
	}
	return vaapiSpeedKey{
		vaapiToneKey: vaapiToneKey{source: source, encoder: encoder, tenBit: pic.tenBit, full: pictureOf(v).full},
		input:        vaapiResolutionClass(v.Width, v.Height),
		output:       vaapiResolutionClass(pic.w, pic.h),
	}, true
}

// vaapiToneMapCap returns a lower tone-map output height ceiling when the host
// has already measured this VAAPI tone-map resolution class (or a smaller one)
// below real-time admission even when idle, so Manager.Decide steps down
// instead of returning a decision that admitVAAPITone will reject at encoder
// start. Use the same step down for an unproven 4K-to-1080p route.
func (m *Manager) vaapiToneMapCap(info core.MediaInfo, d core.Decision) int {
	s := runSpec{Info: info, Decision: d, Accel: m.hw, Features: m.feat}
	key, ok := m.vaapiToneKeyFor(s)
	if !ok {
		return 0
	}
	vulkanOff := m.feat.vaapiVulkan.unavailable()
	_, unavailable := m.vaapiSpeed.measuredLowerUnavailable(key, vulkanOff)
	if !unavailable && key.input == 2160 && key.output == 1080 {
		// An uncalibrated VAAPI tone-map starts on the CPU. Use the
		// cheaper rung until this source class has a proven 1080p route.
		result, measured := m.vaapiSpeed.measured(key)
		gpu := result.gpu >= vaapiMinimumFactor && (!vulkanOff || !result.method.usesVulkan())
		unavailable = !measured || (result.cpu < vaapiMinimumFactor && !gpu)
	}
	if !unavailable {
		return 0
	}
	var targetW, targetH int
	switch key.output {
	case 2160:
		targetW, targetH = 1920, 1080
	case 1080:
		targetW, targetH = 1280, 720
	case 720:
		targetW, targetH = 854, vaapiMinimumHeight
	default:
		return 0
	}
	dw, dh := displaySize(info.Video())
	if dw > targetW && dh > 0 {
		return min(targetH, even(dh*targetW/dw))
	}
	return targetH
}

// ErrVAAPIToneCapacity indicates that a measured tone-map path can keep up
// on an idle host but cannot sustain real-time output under the current load.
var ErrVAAPIToneCapacity = fmt.Errorf("VAAPI tone-mapping capacity in use: %w", core.ErrStreamLimit)

// checkVAAPITone inspects cached VAAPI tone-map speed measurements and active
// load without starting a calibration or reserving a slot. It rejects routes
// already known to fall below real-time admission.
func (m *Manager) checkVAAPITone(s runSpec) error {
	key, ok := m.vaapiToneKeyFor(s)
	if !ok {
		return nil
	}
	vulkanOff := m.feat.vaapiVulkan.unavailable()
	result, measured := m.vaapiSpeed.measured(key)
	if measured && vulkanOff && (result.method == "" || result.method.usesVulkan()) {
		measured = false
	}
	if !measured {
		if _, lowerUnavailable := m.vaapiSpeed.measuredLowerUnavailable(key, vulkanOff); lowerUnavailable {
			return &GraphError{Message: slowVAAPIToneMapMessage()}
		}
		return nil
	}
	hostBusy := m.opts.cpuLoad != nil && m.opts.cpuLoad() >= vaapiHighCPU
	admission := &vaapiToneAdmission
	device := vaapiDevice(s.Accel)
	admission.Lock()
	choice := result.choose(key.output, hostBusy || admission.cpu >= vaapiCPUStreams, admission.cpu, admission.gpu[device])
	admission.Unlock()
	if choice.Route != "unavailable" {
		return nil
	}
	if choice.contended {
		return ErrVAAPIToneCapacity
	}
	return &GraphError{Message: slowVAAPIToneMapMessage()}
}

func slowVAAPIToneMapMessage() string {
	return "The measured VAAPI tone-mapping paths cannot sustain real-time playback at this resolution."
}

// AdmitDecision checks whether a planned delivery decision can be built and
// admitted in real time by this transcoder without starting a process or
// reserving a slot. Direct play, video copy/remux, and audio-only decisions
// are always admitted here.
func (m *Manager) AdmitDecision(info core.MediaInfo, d core.Decision) error {
	if m == nil || !d.EncodesVideo(info) {
		return nil
	}
	v := info.Video()
	if v != nil && v.DolbyVision && v.DolbyVisionProfile == 5 && !d.VideoCopy && !m.ToneMapsDolbyVisionProfile5() {
		return &GraphError{Message: toneMapUnavailableMessage()}
	}
	spec := runSpec{Info: info, Decision: d, Accel: m.hw, Features: m.feat}
	if err := graphFailure(spec); err != nil {
		return err
	}
	return m.checkVAAPITone(spec)
}

// The main and private transcoders share the same host resources.
var vaapiToneAdmission struct {
	sync.Mutex
	cpu int
	gpu map[string]int
}

func (m *Manager) admitVAAPITone(s *runSpec) func(Process) {
	key, ok := m.vaapiToneKeyFor(*s)
	if !ok {
		return nil
	}
	vulkanOff := m.feat.vaapiVulkan.unavailable()
	if lowerRes, lowerUnavailable := m.vaapiSpeed.measuredLowerUnavailable(key, vulkanOff); lowerUnavailable {
		choice := VAAPIToneDecision{Route: "unavailable", Output: key.output, CPU: lowerRes.cpu, GPU: lowerRes.gpu, key: key}
		s.vaapiToneDecision = &choice
		return nil
	}
	result, _ := m.vaapiSpeed.demand(key)
	if vulkanOff && (result.method == "" || result.method.usesVulkan()) {
		// An old measurement must not re-admit Vulkan or reject the CPU
		// fallback based on the previously available GPU route.
		result = vaapiSpeedResult{}
	}
	hostBusy := m.opts.cpuLoad != nil && m.opts.cpuLoad() >= vaapiHighCPU
	admission := &vaapiToneAdmission
	device := vaapiDevice(s.Accel)
	admission.Lock()
	choice := result.choose(key.output, hostBusy || admission.cpu >= vaapiCPUStreams, admission.cpu, admission.gpu[device])
	choice.key = key
	s.vaapiToneDecision = &choice
	switch choice.Route {
	case "cpu":
		admission.cpu++
	case "gpu":
		if admission.gpu == nil {
			admission.gpu = make(map[string]int)
		}
		admission.gpu[device]++
	default:
		admission.Unlock()
		return nil
	}
	admission.Unlock()
	release := func() {
		admission.Lock()
		if choice.Route == "cpu" {
			admission.cpu--
		} else {
			admission.gpu[device]--
			if admission.gpu[device] == 0 {
				delete(admission.gpu, device)
			}
		}
		admission.Unlock()
	}
	return func(p Process) {
		if p == nil {
			release()
			return
		}
		go func() { <-p.Done(); release() }()
	}
}

func (m *Manager) recordVAAPITone(d *VAAPIToneDecision, log *slog.Logger, once *sync.Once) {
	if d == nil {
		return
	}
	m.vaapiSpeed.mu.Lock()
	m.vaapiSpeed.last = d
	m.vaapiSpeed.mu.Unlock()
	once.Do(func() {
		log.Info("VAAPI tone-map route", "route", d.Route, "gpuMethod", d.method,
			"output", d.Output, "cpuFactor", d.CPU, "gpuFactor", d.GPU,
			"calibrationPending", d.CPU == 0 && d.GPU == 0)
	})
}

func (c *vaapiSpeedCache) withFactors(d VAAPIToneDecision) VAAPIToneDecision {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry := c.runs[d.key]; entry != nil {
		d.CPU, d.GPU = entry.result.cpu, entry.result.gpu
	}
	return d
}

func (m *Manager) VAAPIToneDecision() *VAAPIToneDecision {
	if m.vaapiSpeed == nil {
		return nil
	}
	m.vaapiSpeed.mu.Lock()
	last := m.vaapiSpeed.last
	m.vaapiSpeed.mu.Unlock()
	if last == nil {
		return nil
	}
	decision := m.vaapiSpeed.withFactors(*last)
	return &decision
}
