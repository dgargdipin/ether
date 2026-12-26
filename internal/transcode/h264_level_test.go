package transcode

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

func TestH264HighLevelUsesFrameRateGeometryAndBuffer(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		width, height        int
		fps                  float64
		peak, pictures, want int
	}{
		{"4k30", 3840, 2160, 30, 12000, 4, 51},
		{"4k60", 3840, 2160, 60, 12000, 4, 52},
		{"1080p30", 1920, 1080, 30, 12000, 4, 40},
		{"1080p60", 1920, 1080, 60, 12000, 4, 42},
		{"720p30", 1280, 720, 30, 12000, 4, 31},
		{"unknown fps", 3840, 2160, 0, 12000, 4, 0},
		{"too many references", 3840, 2160, 30, 12000, 7, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := H264HighLevel(tc.width, tc.height, tc.fps, tc.peak, tc.pictures); got != tc.want {
				t.Fatalf("got level %d, want %d", got, tc.want)
			}
		})
	}
}

// Streamyfin's 4K HEVC fallback exposed that ultrafast x264 can emit
// Constrained Baseline even with -profile:v high. Probe actual output rather
// than trusting the command line or the master-playlist codec string.
func TestH264FastStart4KOutputProfile(t *testing.T) {
	e := newRealEnv(t)
	info := core.MediaInfo{BitrateKbps: 8000, Streams: []core.StreamInfo{{Type: "video", Codec: "hevc", Width: 3840, Height: 2160, FrameRate: 30}}}
	s := runSpec{Info: info, FastStart: true, Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", BitrateKbps: 8000, H264Level: 51, H264FrameRate: 30}}
	args := []string{"-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "color=size=3840x2160:rate=30", "-frames:v", "2"}
	args = append(args, planEncodeArgs(s, picturePlan{w: 3840, h: 2160}, "libx264", "h264", false)...)
	file := filepath.Join(e.dir, "faststart.mp4")
	args = append(args, file)
	if out, err := mediaproc.CommandContext(t.Context(), 2*time.Minute, e.ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("encode: %v: %s", err, out)
	}
	out, err := mediaproc.CommandContext(t.Context(), 2*time.Minute, e.ffprobe, "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=profile,level,width,height", "-of", "json", file).Output()
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Streams []struct {
			Profile string `json:"profile"`
			Level   int    `json:"level"`
			Width   int    `json:"width"`
			Height  int    `json:"height"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Streams) != 1 || result.Streams[0].Profile != "High" || result.Streams[0].Level != 51 || result.Streams[0].Width != 3840 || result.Streams[0].Height != 2160 {
		t.Fatalf("unexpected output %s", out)
	}
	if !strings.Contains(HLSVariantAttributes(info, s.Decision), "avc1.640033") {
		t.Fatal("playlist CODECS does not describe the selected SPS")
	}
	trace, err := mediaproc.CommandContext(t.Context(), 2*time.Minute, e.ffmpeg, "-hide_banner", "-loglevel", "info", "-i", file, "-c", "copy", "-bsf:v", "trace_headers", "-f", "null", "-").CombinedOutput()
	if err != nil {
		t.Fatalf("SPS trace: %v: %s", err, trace)
	}
	for _, flag := range []string{"constraint_set0_flag", "constraint_set1_flag", "constraint_set2_flag", "constraint_set3_flag", "constraint_set4_flag", "constraint_set5_flag"} {
		matched := false
		for _, line := range strings.Split(string(trace), "\n") {
			if line = strings.TrimRight(line, "\r"); strings.Contains(line, flag) && strings.HasSuffix(line, "= 0") {
				matched = true
				break
			}
		}
		if !matched {
			t.Fatalf("SPS constraint flag %s does not match CODECS: %s", flag, trace)
		}
	}
}

// FFmpeg rejects every -refs value, including 1, when an NVENC device lacks
// multiple reference frame support. A Quadro P2000 passes
// the startup probe and then fails each level-limited encode.
func TestNVENCLevelLimitsReferencesWithoutRefsOption(t *testing.T) {
	for _, fast := range []bool{false, true} {
		for _, level := range []int{41, 51} {
			s := runSpec{FastStart: fast, Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", BitrateKbps: 8000, H264Level: level, H264FrameRate: 24}}
			args := planEncodeArgs(s, picturePlan{w: 1920, h: 1080}, "h264_nvenc", "h264", false)
			mustContain(t, args, "-bf 0", "-dpb_size 1")
			mustNotContain(t, args, "-refs", "-b_ref_mode")
		}
	}
	// A B-frame plan with the one-picture buffer must not reference B-frames.
	if n := nvencBFrames([]string{"-bf", "3", "-dpb_size", "1"}); n != 3 {
		t.Fatalf("planned B-frames = %d", n)
	}
	// Plans without a negotiated level keep the encoder's own buffer size.
	s := runSpec{Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", BitrateKbps: 8000}}
	mustNotContain(t, planEncodeArgs(s, picturePlan{w: 1920, h: 1080}, "h264_nvenc", "h264", false), "-dpb_size", "-refs")
}
