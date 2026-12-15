package transcode

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("transcode", 3, `CREATE TABLE transcode_live_sdr (
 identity TEXT PRIMARY KEY, factor DOUBLE PRECISION NOT NULL, hardware_scale INTEGER NOT NULL);`)
	store.Register("transcode", 4, `
 ALTER TABLE transcode_live_sdr ADD COLUMN gpu_factor DOUBLE PRECISION NOT NULL DEFAULT 0;
 ALTER TABLE transcode_live_sdr ADD COLUMN gpu_method TEXT NOT NULL DEFAULT '';`)
}

var liveSDRKey = vaapiSpeedKey{
	vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "h264_vaapi"},
	input:        2160, output: 1080, fps: 50,
}

// PrepareLiveSDR follows the lifetime of a configured Live TV lineup.
// Playback admission only reads the in-memory result.
func (m *Manager) PrepareLiveSDR(ctx context.Context) {
	m.mu.Lock()
	m.liveSDRCtx = ctx
	m.mu.Unlock()
	for _, device := range m.hardware().devices() {
		m.prepareLiveSDR(device, ctx)
	}
}

func (m *Manager) prepareLiveSDR(st *hardwareState, ctx context.Context) {
	if ctx == nil || ctx.Err() != nil || m.opts.decodeDB == nil || m.videoEncodeBlocked() ||
		st.hw.Name != AccelVAAPI || st.vaapiSpeed == nil || st.hw.NoGPUScale ||
		!st.feat.hasFilter("tonemapx") || !st.feat.hasFilter("scale_vaapi") ||
		!slices.Contains(st.hw.Encoders, liveSDRKey.encoder) {
		return
	}
	c := st.vaapiSpeed
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil || c.liveSDR != nil && c.liveSDRScope.Err() == nil {
		return
	}
	entry := &vaapiSpeedEntry{done: make(chan struct{})}
	c.liveSDR, c.liveSDRScope = entry, ctx
	c.wg.Go(func() {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(c.ctx, cancel)
		defer stop()
		identity := m.liveSDRIdentity(ctx, st)
		var result vaapiSpeedResult
		var known bool
		if identity != "" {
			result, known = c.prepareLiveSDRForIdentity(ctx, identity)
		}
		c.mu.Lock()
		entry.result = result
		if c.liveSDR == entry && !known {
			c.liveSDR = nil
		}
		close(entry.done)
		c.mu.Unlock()
	})
}

func (m *Manager) liveSDRIdentity(ctx context.Context, st *hardwareState) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	device := vaapiDevice(st.hw)
	gpu, err := filepath.EvalSymlinks(filepath.Join(sysfsDRM, filepath.Base(device), "device"))
	kernel, kernelErr := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil || kernelErr != nil {
		return ""
	}
	driver := capabilityVAAPIDriver(ctx, m.runner, st.ffmpeg, device)
	build := capabilityBinaryHash(st.ffmpeg)
	if driver == "" || build == "" {
		return ""
	}
	host, _ := os.Hostname()
	parts := []string{"uhd50-hdr10-h264-1080p-v3", m.opts.capabilityNode, host, gpu,
		qsvDeviceDriverFingerprint(device), driver, strings.TrimSpace(string(kernel)), st.version, build}
	data, _ := json.Marshal(parts)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (c *vaapiSpeedCache) probeLiveSDRVulkan(ctx context.Context) (vaapiToneMethod, error) {
	st := c.state()
	candidates := vaapiToneCandidates(st.feat, st.hw, liveSDRKey.vaapiToneKey)
	candidates = slices.DeleteFunc(candidates, func(method vaapiToneMethod) bool { return !method.usesVulkan() })
	if len(candidates) == 0 || st.feat.vaapiVulkan.unavailable() {
		return "", nil
	}
	commands := &calibrationCommands{load: hardwareLoad{width: 160, height: 120}, device: st.hw.Device}
	d := hwDetector{runner: c.m.runner, ffmpeg: st.ffmpeg, log: c.m.log, background: true, vaapiVulkan: st.feat.vaapiVulkan, calibration: commands}
	method := probeVAAPIToneMap(ctx, d, st.hw, st.ffprobe, c.m.tempDir, liveSDRKey.vaapiToneKey, candidates)
	if commands.deferred {
		return "", errCalibrationDeferred
	}
	return method, nil
}

func (c *vaapiSpeedCache) prepareLiveSDRForIdentity(ctx context.Context, identity string) (vaapiSpeedResult, bool) {
	m := c.m
	load := func(ctx context.Context) (vaapiSpeedResult, error) {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		result := vaapiSpeedResult{revision: c.state().toneCapabilityRevision(), liveSDR: true}
		var scale int
		err := m.opts.decodeDB.QueryRowContext(ctx, `SELECT factor, hardware_scale, gpu_factor, gpu_method FROM transcode_live_sdr WHERE identity=?`, identity).
			Scan(&result.cpu, &scale, &result.gpu, &result.method)
		result.cpuScale = scale != 0
		return result, err
	}
	for ctx.Err() == nil {
		result, err := load(ctx)
		switch {
		case err == nil:
			m.log.Info("Loaded 1080p SDR broadcast calibration", "cpuFactor", result.cpu, "gpuFactor", result.gpu, "gpuMethod", result.method)
			return result, true
		case !errors.Is(err, sql.ErrNoRows):
			m.log.Warn("Read 1080p SDR broadcast calibration", "err", err)
			return vaapiSpeedResult{}, false
		}
		idle, finish := vaapiCalibration.waitIdle(ctx)
		if finish == nil {
			break
		}
		probe, cancel := context.WithTimeout(idle, 20*time.Second)
		method, measureErr := c.probeLiveSDRVulkan(probe)
		if measureErr == nil {
			result, measureErr = c.benchmarkRoutes(probe, liveSDRKey, method, c.state().toneCapabilityRevision(), true)
		}
		cancel()
		if !finish() {
			continue // A viewer preempted the probe. Retry on the next idle interval.
		}
		if errors.Is(measureErr, errCalibrationDeferred) {
			waitCalibrationRetry(ctx)
			continue
		}
		if measureErr != nil {
			m.log.Warn("1080p SDR broadcast calibration route failed", "err", measureErr)
		}
		if result.incomplete {
			return vaapiSpeedResult{}, false
		}
		scale := 0
		if result.cpuScale {
			scale = 1
		}
		write, stop := context.WithTimeout(ctx, 2*time.Second)
		_, err = m.opts.decodeDB.ExecContext(write, `INSERT INTO transcode_live_sdr(identity, factor, hardware_scale, gpu_factor, gpu_method)
			VALUES(?,?,?,?,?) ON CONFLICT(identity) DO NOTHING`, identity, result.cpu, scale, result.gpu, result.method)
		stop()
		if err != nil {
			m.log.Warn("Store 1080p SDR broadcast calibration", "err", err)
			return vaapiSpeedResult{}, false
		}
		m.log.Info("Measured 1080p SDR broadcast calibration", "cpuFactor", result.cpu, "gpuFactor", result.gpu, "gpuMethod", result.method)
		return result, true
	}
	return vaapiSpeedResult{}, false
}
