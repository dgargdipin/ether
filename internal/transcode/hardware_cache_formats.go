package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
)

func dolbyDecodeSampleProfile(variant string) string {
	switch {
	case strings.HasSuffix(variant, ":dv5"):
		return "5"
	case strings.HasSuffix(variant, ":dv81"):
		return "8.1"
	case strings.HasSuffix(variant, ":dv84"):
		return "8.4"
	default:
		return ""
	}
}

func capabilitySampleHeight(height int) int {
	if height > 1080 {
		return 2160
	}
	return 1080
}

func decodeSampleMatchesSizeAndTransfer(size string, width, height int, transfer, variant string) bool {
	if size != fmt.Sprintf("%dx%d", width, height) {
		return false
	}
	switch {
	case strings.HasSuffix(variant, ":hdr"), strings.HasSuffix(variant, ":dv81"):
		return transfer == "smpte2084"
	case strings.HasSuffix(variant, ":hlg"), strings.HasSuffix(variant, ":dv84"):
		return transfer == "arib-std-b67"
	default:
		return true
	}
}

// Attach real RPU metadata to the two synthetic HEVC frames, then have
// FFprobe confirm it can read the metadata before testing the device.
func (c *decodeProbeCache) injectDolbyDecodeMetadata(ctx context.Context, dir, sample, profile string) string {
	cfg, rpu, out := filepath.Join(dir, "dolby.json"), filepath.Join(dir, "rpu.bin"), filepath.Join(dir, "dolby.hevc")
	data := fmt.Appendf(nil, `{"profile":%q,"length":2,"level6":{"max_display_mastering_luminance":1000,"min_display_mastering_luminance":1,"max_content_light_level":1000,"max_frame_average_light_level":400}}`, profile)
	if err := os.WriteFile(cfg, data, 0o600); err != nil {
		return ""
	}
	if err := c.runner.Run(ctx, Command{Path: c.doviTool, Args: []string{"generate", "-j", cfg, "-o", rpu}, Background: true}); err != nil {
		return ""
	}
	if err := c.runner.Run(ctx, Command{Path: c.doviTool, Args: []string{"inject-rpu", "-i", sample, "--rpu-in", rpu, "-o", out}, Background: true}); err != nil {
		return ""
	}
	var facts bytes.Buffer
	args := []string{"-v", "error", "-select_streams", "v:0", "-show_frames", "-show_entries", "frame_side_data=side_data_type", "-of", "json", out}
	if err := c.runner.Run(ctx, Command{Path: c.ffprobe, Args: args, Stdout: &facts, Background: true}); err != nil ||
		!bytes.Contains(facts.Bytes(), []byte("Dolby Vision RPU")) {
		return ""
	}
	return out
}

func (c *decodeProbeCache) loadStoredHardwareVerdicts(ctx context.Context, hw core.HWAccel) {
	c.buildOnce.Do(func() { c.identifyBuildFor(ctx) })
	if c.build == "" || c.deviceIdentity == "" {
		return
	}
	prefix, _ := json.Marshal([]any{capabilityKeyFormat, decodeProbeVersion, c.node, c.deviceIdentity})
	prefix[len(prefix)-1] = ','
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := c.db.QueryContext(ctx, `SELECT source, supported, reason, retry_at, attempts FROM transcode_decode_caps
 WHERE build=? AND substr(source,1,?)=? ORDER BY source LIMIT 128`, c.build, utf8.RuneCount(prefix), string(prefix))
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var source, reason string
		var supported, attempts int
		var unix int64
		if rows.Scan(&source, &supported, &reason, &unix, &attempts) != nil {
			continue
		}
		key, ok := storedHardwareDecodeKey(source)
		if !ok || key.accel != hw.Name || c.storeKey(key) != source || key.operation == "tone-speed" || key.operation == "live-sdr" {
			continue
		}
		retryAt := time.Unix(unix, 0)
		if supported == 0 && !c.now().Before(retryAt) {
			continue
		}
		c.mu.Lock()
		if _, known := c.results[key]; !known && len(c.results) < 128 {
			c.results[key], c.reasons[key] = supported != 0, "stored: "+reason
			if supported == 0 {
				c.retries[key] = capabilityRetry{at: retryAt, attempts: attempts}
			}
		}
		c.mu.Unlock()
	}
}

func storedHardwareDecodeKey(source string) (decodeKey, bool) {
	var parts []json.RawMessage
	if json.Unmarshal([]byte(source), &parts) != nil || len(parts) < 12 {
		return decodeKey{}, false
	}
	var key decodeKey
	for i, dst := range []any{&key.operation, &key.variant, &key.accel, &key.device, &key.codec, &key.profile, &key.pixel, &key.depth} {
		if json.Unmarshal(parts[4+i], dst) != nil {
			return decodeKey{}, false
		}
	}
	return key, true
}

func (m *Manager) prepareCommonHardwareFormats(st, prev *hardwareState, c *decodeProbeCache, force bool) {
	switch st.hw.Name {
	case AccelVAAPI, AccelQSV, AccelNVENC, AccelVideoToolbox, AccelAMF:
	default:
		return
	}
	common := []core.StreamInfo{
		{Codec: "h264", Profile: "high", PixelFormat: "yuv420p", BitDepth: 8},
		{Codec: "h264", Profile: "main", PixelFormat: "yuv420p", BitDepth: 8},
		{Codec: "h264", Profile: "constrained baseline", PixelFormat: "yuv420p", BitDepth: 8},
		{Codec: "h264", Profile: "high 10", PixelFormat: "yuv420p10le", BitDepth: 10},
		{Codec: "hevc", Profile: "main", PixelFormat: "yuv420p", BitDepth: 8},
		main10DecodeSample,
		{Codec: "hevc", Profile: "main 10", PixelFormat: "yuv420p10le", BitDepth: 10, ColorTransfer: "smpte2084"},
		{Codec: "hevc", Profile: "main 10", PixelFormat: "yuv420p10le", BitDepth: 10, ColorTransfer: "arib-std-b67"},
		{Codec: "hevc", Profile: "main 10", PixelFormat: "yuv420p10le", BitDepth: 10, DolbyVision: true, DolbyVisionProfile: 5},
		{Codec: "hevc", Profile: "main 10", PixelFormat: "yuv420p10le", BitDepth: 10, DolbyVision: true, DolbyVisionProfile: 8, DolbyVisionCompatibilityID: 1},
		{Codec: "hevc", Profile: "main 10", PixelFormat: "yuv420p10le", BitDepth: 10, DolbyVision: true, DolbyVisionProfile: 8, DolbyVisionCompatibilityID: 4},
		{Codec: "vp9", Profile: "profile 0", PixelFormat: "yuv420p", BitDepth: 8},
		{Codec: "vp9", Profile: "profile 2", PixelFormat: "yuv420p10le", BitDepth: 10},
		{Codec: "av1", Profile: "main", PixelFormat: "yuv420p", BitDepth: 8},
		{Codec: "av1", Profile: "main", PixelFormat: "yuv420p10le", BitDepth: 10},
		{Codec: "mpeg2video", Profile: "main", PixelFormat: "yuv420p", BitDepth: 8},
	}
	var keys []decodeKey
	for _, size := range [][2]int{{1920, 1080}, {3840, 2160}} {
		for _, v := range common {
			v.Width, v.Height = size[0], size[1]
			keys = append(keys, c.key(st.hw, &v))
		}
	}
	if force && prev != nil {
		if old, ok := prev.feat.decode.(*decodeProbeCache); ok {
			keys = append(keys, old.knownDecodeKeys(st.hw)...)
		}
	}
	c.mu.Lock()
	for _, key := range keys {
		if _, known := c.results[key]; !known || force {
			c.observeLocked(key, nil, force)
		}
	}
	c.mu.Unlock()
	for _, height := range []int{1080, 2160} {
		for _, encoder := range st.hw.Encoders {
			if st.hw.Name == AccelQSV && st.feat.qsvToneMap != nil {
				hw := st.hw
				hw.Encoders = []string{encoder}
				qsvToneMethodAt(st.feat, hw, false, height)
			}
			if st.feat.vaapiToneMap == nil {
				continue
			}
			for _, source := range []string{rangeHDR10, rangeHLG} {
				for _, tenBit := range []bool{false, true} {
					for _, full := range []bool{false, true} {
						st.feat.vaapiToneMap(vaapiToneKey{source: source, encoder: encoder, tenBit: tenBit, full: full, probeHeight: height})
					}
				}
			}
		}
	}
	c.checkObserved()
}

func hardwareBaselineComplete(st *hardwareState) bool {
	for _, device := range st.devices() {
		if c, ok := device.feat.decode.(*decodeProbeCache); ok {
			c.mu.Lock()
			complete := !c.running && len(c.pending) == 0 && len(c.observed) == 0
			c.mu.Unlock()
			if !complete {
				return false
			}
		}
	}
	return true
}
