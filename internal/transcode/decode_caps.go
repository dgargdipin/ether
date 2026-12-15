package transcode

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/textclip"
)

// decodeCapabilities is independent of encoder support. Unknown means software
// decode, while keeping the selected hardware encoder.
type decodeCapabilities interface {
	supports(core.HWAccel, *core.StreamInfo) bool
	reject(core.HWAccel, *core.StreamInfo)
}

type decodeKey struct {
	accel, device, codec, profile, pixel string
	depth                                int
	operation, variant                   string
}

func sourceDecodeKey(hw core.HWAccel, v *core.StreamInfo) decodeKey {
	device := hw.Device
	if hw.Name == AccelVAAPI && device == "" {
		device = DefaultVAAPIDevice
	}
	return decodeKey{accel: hw.Name, device: device, codec: strings.ToLower(v.Codec), profile: strings.ToLower(v.Profile), pixel: strings.ToLower(v.PixelFormat), depth: v.BitDepth}
}

func (s runSpec) canGPUDecode() bool {
	switch s.Accel.Name {
	case AccelVAAPI, AccelQSV, AccelNVENC, AccelVideoToolbox, AccelAMF:
	default:
		return false
	}
	v := s.Info.Video()
	return !s.SoftwareDecode && v != nil && s.Features.decode != nil && s.Features.decode.supports(s.Accel, v)
}

// gpuDecodeRoute returns the API proven by the per-source decode probe. Older
// test doubles implement only decodeCapabilities, so established accelerators
// retain their canonical route.
func (s runSpec) gpuDecodeRoute(v *core.StreamInfo) string {
	if r, ok := s.Features.decode.(interface {
		route(core.HWAccel, *core.StreamInfo) string
	}); ok {
		if route := r.route(s.Accel, v); route != "" {
			return route
		}
	}
	switch s.Accel.Name {
	case AccelAMF:
		return "d3d11va"
	case AccelNVENC:
		return "cuda"
	default:
		return s.Accel.Name
	}
}

// A cache owns at most one short-lived worker. No work or processes are created
// at startup; supports enqueues unknown keys and returns immediately. Only
// argv construction for tone mapping may wait up to its admission budget.
// Queue and cache are bounded independently of the size of the library.
type decodeProbeCache struct {
	mu                   sync.Mutex
	results              map[decodeKey]bool
	pending              map[decodeKey]chan struct{}
	reasons              map[decodeKey]string
	logged               map[decodeKey]bool
	pendingLogged        map[decodeKey]bool
	db                   *sql.DB
	log                  *slog.Logger
	onChange             func()
	build                string
	buildOnce            sync.Once
	node, etherVersion   string
	goos                 string
	identity             func(context.Context) string
	deviceIdentity       string
	now                  func() time.Time
	probes               map[decodeKey]func() (bool, string)
	retries              map[decodeKey]capabilityRetry
	lastConfirmation     map[decodeKey]time.Time
	toneRevision         uint64
	freshToneRevision    uint64
	force                map[decodeKey]bool
	retestAll            bool
	skipStored           map[decodeKey]bool
	queue                []decodeKey
	running              bool
	ctx                  context.Context
	cancel               context.CancelFunc
	wg                   sync.WaitGroup
	runner               Runner
	ffmpeg, ffprobe, dir string
	encoders             map[string]bool
}

func newDecodeProbeCache(r Runner, ffmpeg, ffprobe, dir string, encoders map[string]bool) *decodeProbeCache {
	ctx, cancel := context.WithCancel(context.Background())
	return &decodeProbeCache{
		results: make(map[decodeKey]bool), pending: make(map[decodeKey]chan struct{}),
		reasons: make(map[decodeKey]string), logged: make(map[decodeKey]bool), pendingLogged: make(map[decodeKey]bool),
		now: time.Now, probes: make(map[decodeKey]func() (bool, string)), retries: make(map[decodeKey]capabilityRetry),
		lastConfirmation: make(map[decodeKey]time.Time), force: make(map[decodeKey]bool),
		ctx: ctx, cancel: cancel, runner: r, ffmpeg: ffmpeg, ffprobe: ffprobe, dir: dir, encoders: encoders,
	}
}

func (c *decodeProbeCache) supports(hw core.HWAccel, v *core.StreamInfo) bool {
	ok, _ := c.request(sourceDecodeKey(hw, v), nil, 0)
	return ok
}

// A validated verdict remains available while a controlled confirmation runs.
func (c *decodeProbeCache) request(k decodeKey, probe func() (bool, string), budget time.Duration) (bool, string) {
	c.mu.Lock()
	ok, known := c.results[k]
	reason := c.reasons[k]
	if !known || (!ok && !c.now().Before(c.retries[k].at)) {
		if c.enqueueLocked(k, false) && probe != nil {
			c.probes[k] = probe
		}
	}
	done := c.pending[k]
	c.mu.Unlock()
	if ok || budget <= 0 || done == nil {
		return ok, reason
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-done:
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.results[k], c.reasons[k]
	case <-timer.C:
		c.mu.Lock()
		if !c.pendingLogged[k] && c.log != nil {
			c.pendingLogged[k] = true
			c.log.Info("hardware capability probe pending", "operation", k.operation, "accel", k.accel, "codec", k.codec)
		}
		c.mu.Unlock()
	case <-c.ctx.Done():
	}
	return false, reason
}

// enqueueLocked starts at most one worker and deduplicates requests per key.
func (c *decodeProbeCache) enqueueLocked(k decodeKey, force bool) bool {
	if c.ctx.Err() != nil || c.pending[k] != nil {
		return false
	}
	if _, known := c.results[k]; !known && (len(c.results)+len(c.pending) >= 128 || len(c.queue) >= 16) {
		return false
	}
	c.force[k] = force
	c.pending[k] = make(chan struct{})
	c.queue = append(c.queue, k)
	if !c.running {
		c.running = true
		c.wg.Add(1)
		go c.work()
	}
	return true
}

func (c *decodeProbeCache) supportsWithin(hw core.HWAccel, v *core.StreamInfo, budget time.Duration) bool {
	ok, _ := c.request(sourceDecodeKey(hw, v), nil, budget)
	return ok
}

func (c *decodeProbeCache) reject(hw core.HWAccel, v *core.StreamInfo) {
	if v == nil {
		return
	}
	k := sourceDecodeKey(hw, v)
	c.mu.Lock()
	defer c.mu.Unlock()
	// The failing playback retries locally. Only a controlled probe can
	// change the verdict shared by other sessions.
	if c.results[k] && !c.now().Before(c.lastConfirmation[k]) && c.enqueueLocked(k, true) {
		c.lastConfirmation[k] = c.now().Add(time.Minute)
	}
}

func (c *decodeProbeCache) retryExpired() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, retry := range c.retries {
		if !c.now().Before(retry.at) {
			c.enqueueLocked(k, true)
		}
	}
}

func (c *decodeProbeCache) knownDecodeKeys(hw core.HWAccel) []decodeKey {
	if c == nil {
		return nil
	}
	device := hw.Device
	if hw.Name == AccelVAAPI && device == "" {
		device = DefaultVAAPIDevice
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var keys []decodeKey
	seen := make(map[decodeKey]bool)
	add := func(k decodeKey) {
		if k.operation == "" && k.accel == hw.Name && k.device == device && !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for k := range c.results {
		add(k)
	}
	for k := range c.pending {
		add(k)
	}
	return keys
}

func (c *decodeProbeCache) enqueueForce(keys ...decodeKey) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range keys {
		c.enqueueLocked(k, true)
	}
}

func (c *decodeProbeCache) useStoredResult(k decodeKey, force bool) bool {
	if force {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.retestAll {
		return true
	}
	if c.skipStored == nil {
		c.skipStored = make(map[decodeKey]bool)
	}
	if c.skipStored[k] {
		return true
	}
	c.skipStored[k] = true
	return false
}

func (c *decodeProbeCache) route(hw core.HWAccel, v *core.StreamInfo) string {
	k := sourceDecodeKey(hw, v)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.results[k] {
		return ""
	}
	reason := c.reasons[k]
	const marker = "hardware decode/download probe passed: "
	if i := strings.Index(reason, marker); i >= 0 {
		return strings.TrimSpace(reason[i+len(marker):])
	}
	switch hw.Name {
	case AccelAMF:
		return "d3d11va"
	case AccelNVENC:
		return "cuda"
	default:
		return hw.Name
	}
}

func (c *decodeProbeCache) close() {
	c.mu.Lock()
	c.cancel()
	c.mu.Unlock()
	c.wg.Wait()
}

func (c *decodeProbeCache) work() {
	defer c.wg.Done()
	for {
		c.mu.Lock()
		if len(c.queue) == 0 || c.ctx.Err() != nil {
			c.running = false
			c.mu.Unlock()
			return
		}
		k := c.queue[0]
		c.queue = c.queue[1:]
		force, probe := c.force[k], c.probes[k]
		c.mu.Unlock()
		c.buildOnce.Do(c.identifyBuild)
		var ok, known bool
		var reason string
		var retry capabilityRetry
		if c.useStoredResult(k, force) {
			ok, reason, retry, known = c.loadResult(k)
		}
		if !known {
			if probe == nil {
				ok, reason = c.probe(k)
			} else {
				ok, reason = probe()
			}
			if c.ctx.Err() == nil {
				c.mu.Lock()
				if previous := c.retries[k]; previous.attempts > retry.attempts {
					retry = previous
				}
				c.mu.Unlock()
				if ok {
					retry = capabilityRetry{}
				} else {
					retry.attempts = min(retry.attempts+1, 8)
					retry.at = c.now().Add(time.Minute << (retry.attempts - 1))
				}
				// A sample that could not be constructed or verified does not
				// establish hardware failure. Retry it in memory.
				if k.operation != "" || ok || strings.HasPrefix(reason, decodeFailurePrefix) {
					c.saveResult(k, ok, reason, retry)
				}
			}
		}
		c.mu.Lock()
		published := c.ctx.Err() == nil
		if published {
			if k.operation != "" && (c.results[k] != ok || (ok && capabilityMethod(c.reasons[k]) != capabilityMethod(reason))) {
				c.toneRevision++
				if _, previouslyKnown := c.results[k]; !known || previouslyKnown {
					c.freshToneRevision++
				}
			}
			c.results[k], c.reasons[k] = ok, reason
			if ok {
				delete(c.retries, k)
			} else {
				c.retries[k] = retry
			}
			c.logResult(k, ok, reason)
		}
		close(c.pending[k])
		delete(c.pending, k)
		delete(c.force, k)
		onChange := c.onChange
		c.mu.Unlock()
		if published && onChange != nil {
			onChange()
		}
	}
}

// Only profiles whose synthetic encoding we can reproduce are admitted. Missing
// profile/pixel facts and unavailable software encoders conservatively stay on
// software decode. In particular, never test 4:2:0 and reuse it for 4:2:2/4:4:4.
func decodeSample(k decodeKey) (encoder, pixel, profile string) {
	depth := k.depth
	if depth == 0 {
		switch k.pixel {
		case "yuv420p", "nv12", "yuvj420p":
			depth = 8
		case "yuv420p10le", "p010le":
			depth = 10
		default:
			return
		}
	}
	if depth == 8 && (k.pixel == "yuv420p" || k.pixel == "nv12" || k.pixel == "yuvj420p") {
		pixel = "yuv420p"
	}
	if depth == 10 && (k.pixel == "yuv420p10le" || k.pixel == "p010le") {
		pixel = "yuv420p10le"
	}
	if pixel == "" {
		return
	}
	switch k.codec {
	case "h264":
		encoder = "libx264"
		switch k.profile {
		case "baseline", "constrained baseline":
			profile = "baseline"
		case "main":
			profile = "main"
		case "high":
			profile = "high"
		case "high 10":
			profile = "high10"
		default:
			return "", "", ""
		}
		if (depth > 8) != (profile == "high10") {
			return "", "", ""
		}
	case "hevc":
		encoder = "libx265"
		if k.profile == "main" && depth == 8 {
			profile = "main"
		} else if k.profile == "main 10" && depth == 10 {
			profile = "main10"
		} else {
			return "", "", ""
		}
	case "vp9":
		encoder = "libvpx-vp9"
		if k.profile == "profile 0" && depth == 8 {
			profile = "0"
		} else if k.profile == "profile 2" && depth == 10 {
			profile = "2"
		} else {
			return "", "", ""
		}
	case "av1":
		if k.profile != "main" {
			return "", "", ""
		}
		encoder = "libaom-av1"
		profile = "0"
	case "mpeg4":
		if depth != 8 {
			return "", "", ""
		}
		encoder = "mpeg4"
		switch k.profile {
		case "simple profile":
			profile = "0"
		case "advanced simple profile":
			profile = "15"
		default:
			return "", "", ""
		}
	case "mpeg2video":
		if depth != 8 {
			return "", "", ""
		}
		encoder = "mpeg2video"
		switch k.profile {
		case "main":
			profile = "4"
		case "simple":
			profile = "5"
		default:
			return "", "", ""
		}
	default:
		return "", "", ""
	}
	return
}

const decodeFailurePrefix = "hardware decode/download probe failed: "

func (c *decodeProbeCache) probe(k decodeKey) (bool, string) {
	enc, pixel, profile := decodeSample(k)
	if k.accel == AccelVAAPI && enc == "libaom-av1" && !c.encoders[enc] {
		enc = "libsvtav1"
	}
	if enc == "" || !c.encoders[enc] {
		return false, "unsupported source profile or missing sample encoder"
	}
	dir, err := os.MkdirTemp(c.dir, "decode-probe-")
	if err != nil {
		return false, "cannot create decode sample directory"
	}
	defer os.RemoveAll(dir)
	sample := filepath.Join(dir, "sample.mkv")
	ctx, cancel := context.WithTimeout(c.ctx, 8*time.Second)
	defer cancel()
	detail := ""
	run := func(args []string) bool {
		var stderr bytes.Buffer
		err := c.runner.Run(ctx, Command{Path: c.ffmpeg, Args: append([]string{"-hide_banner", "-nostdin", "-loglevel", "error", "-xerror", "-abort_on", "empty_output", "-threads", "1", "-filter_threads", "1"}, args...), Stderr: &stderr, Background: true, hardwareProbe: true})
		detail = strings.TrimSpace(stderr.String())
		if len(detail) > 500 {
			detail = textclip.Bytes(detail, 500)
		}
		if err != nil && detail == "" {
			detail = err.Error()
		}
		return err == nil && (contains(args, "libsvtav1") || probeStderrClean(stderr.String()))
	}
	// 256x256 clears every hardware decoder's minimum frame size; NVDEC
	// rejects HEVC narrower than 144 pixels.
	args := []string{"-f", "lavfi", "-i", "color=size=256x256:rate=25,format=" + pixel, "-frames:v", "2", "-an", "-c:v", enc, "-threads", "1", "-pix_fmt", pixel, "-profile:v", profile}
	switch enc {
	case "libx264":
		args = append(args, "-preset", "ultrafast")
		if profile == "main" {
			args = append(args, "-x264-params", "cabac=1")
		}
		if profile == "high" || profile == "high10" {
			args = append(args, "-x264-params", "cabac=1:8x8dct=1")
		}
	case "libx265":
		args = append(args, "-preset", "ultrafast", "-x265-params", "pools=none:frame-threads=1:log-level=error")
	case "libsvtav1":
		args = append(args, "-preset", "12", "-svtav1-params", "lp=1")
	case "libaom-av1":
		args = append(args, "-cpu-used", "8")
	case "libvpx-vp9":
		args = append(args, "-deadline", "realtime", "-cpu-used", "8")
	}
	if !run(append(args, "-y", sample)) {
		return false, "sample encoding failed: " + detail
	}
	// Verify what the software encoder actually emitted; -profile is often a
	// ceiling (x264 can emit Baseline when asked for High).
	var facts bytes.Buffer
	if err := c.runner.Run(ctx, Command{Path: c.ffprobe, Args: []string{"-v", "error", "-select_streams", "v:0", "-show_entries", "stream=codec_name,profile,pix_fmt", "-of", "json", sample}, Stdout: &facts, Background: true}); err != nil {
		return false, "sample encode or profile verification failed"
	}
	var generated struct {
		Streams []struct {
			Codec   string `json:"codec_name"`
			Profile string `json:"profile"`
			Pixel   string `json:"pix_fmt"`
		} `json:"streams"`
	}
	if json.Unmarshal(facts.Bytes(), &generated) != nil || len(generated.Streams) != 1 {
		return false, "sample encode or profile verification failed"
	}
	actual := generated.Streams[0]
	expectedProfile := k.profile
	if expectedProfile == "baseline" {
		expectedProfile = "constrained baseline"
	}
	if actual.Codec != k.codec || strings.ToLower(actual.Profile) != expectedProfile || actual.Pixel != pixel {
		return false, "sample encode or profile verification failed"
	}
	accel, frame := k.accel, k.accel
	switch k.accel {
	case AccelNVENC:
		accel, frame = "cuda", "cuda"
	case AccelVideoToolbox:
		frame = "videotoolbox_vld"
	case AccelVAAPI, AccelQSV:
	case AccelAMF:
		// Prefer D3D11 surfaces because the AMF encoder and Jellyfin's D3D11
		// VPP filters can consume them without a download. DXVA2 remains a
		// useful decode-only route when that codec/profile is rejected by
		// D3D11VA; filtering then deliberately stays in software.
		for _, route := range []struct{ accel, frame string }{{"d3d11va", "d3d11"}, {"dxva2", "dxva2_vld"}} {
			probeArgs := []string{"-hwaccel", route.accel, "-hwaccel_output_format", route.frame}
			if k.device != "" {
				probeArgs = append(probeArgs, "-hwaccel_device", k.device)
			}
			download := "nv12"
			if pixel == "yuv420p10le" {
				download = "p010le"
			}
			probeArgs = append(probeArgs, "-i", sample, "-frames:v", "2", "-an", "-vf", "hwdownload,format="+download, "-f", "null", "-")
			if run(probeArgs) {
				return true, "hardware decode/download probe passed: " + route.accel
			}
		}
		return false, decodeFailurePrefix + detail
	default:
		return false, "sample encode or profile verification failed"
	}
	args = []string{"-hwaccel", accel, "-hwaccel_output_format", frame}
	if k.device != "" {
		if k.accel == AccelQSV {
			args = append([]string{"-qsv_device", k.device}, args...)
		} else {
			args = append(args, "-hwaccel_device", k.device)
		}
	}
	download := hwDownloadFormat(k)
	// hwdownload requires actual hardware frames: a successful software fallback
	// into the null muxer alone would otherwise falsely report support.
	args = append(args, "-i", sample, "-frames:v", "2", "-an", "-vf", "hwdownload,format="+download, "-f", "null", "-")
	if run(args) {
		return true, "hardware decode/download probe passed"
	}
	if k.accel == AccelQSV && c.goos == "windows" && k.device == "" {
		// Some Windows Intel drivers decode into QSV surfaces but cannot
		// download them. Try the same adapter's D3D11 decoder and download
		// before declining hardware decode for software-filter graphs.
		args = []string{"-init_hw_device", intelD3D11Device, "-hwaccel", "d3d11va", "-hwaccel_device", "dx",
			"-hwaccel_output_format", "d3d11", "-i", sample, "-frames:v", "2", "-an", "-vf", "hwdownload,format=" + download, "-f", "null", "-"}
		if run(args) {
			return true, "hardware decode/download probe passed: d3d11va"
		}
	}
	return false, decodeFailurePrefix + detail
}

// hwDownloadFormat is the system-memory format the decode probe downloads
// a source's hardware frames to.
func hwDownloadFormat(k decodeKey) string {
	if _, pixel, _ := decodeSample(k); pixel == "yuv420p10le" {
		return "p010le"
	}
	if k.depth > 8 || k.pixel == "yuv420p10le" || k.pixel == "p010le" {
		return "p010le"
	}
	return "nv12"
}

func decodeInitFailure(stderr string, spec runSpec) bool {
	if spec.SoftwareDecode || !spec.usesHardwarePipeline() {
		return false
	}
	l := strings.ToLower(stderr)
	for _, marker := range []string{"no support for codec", "failed setup for format", "impossible to convert between the formats", "failed to initialise vaapi", "failed to initialize vaapi", "hardware accelerator failed to decode", "failed to get number of decode surfaces"} {
		if strings.Contains(l, marker) {
			return true
		}
	}
	return false
}

// probeStderrClean reports whether a probe's stderr holds no FFmpeg error.
// libva prints "libva info: …" banner lines to stderr whatever FFmpeg's log
// level, so on Intel and AMD Linux hosts every VAAPI and QSV probe would
// otherwise read as failed and decoding would fall back to the CPU.
func probeStderrClean(stderr string) bool {
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "libva info:") {
			continue
		}
		return false
	}
	return true
}
