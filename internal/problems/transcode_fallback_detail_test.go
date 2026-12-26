package problems

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/events"
)

func TestRTXSeekCompatibilityFallbackDoesNotOpenProblem(t *testing.T) {
	const seekReason = "RTX Video: fractional-rate seek trimming disables native keyframe scheduling; ordinary transcoder required"
	for _, tc := range []struct {
		name, from, to, reason string
		wantProblem            bool
	}{
		{"fractional-rate seek", "nvenc-ngx-vsr", "ffmpeg", seekReason, false},
		{"native run failed", "nvenc-ngx-vsr", "ffmpeg", "native VSR run failed before producing segments", true},
		{"different accelerator", "nvenc", "ffmpeg", seekReason, true},
		{"different destination", "nvenc-ngx-vsr", "libx264", seekReason, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := envelope(t, events.EventPlaybackTranscodeFallback, time.Time{}, events.PlaybackTranscodeFallbackPayload{
				SessionID:   "session-1",
				FromHWAccel: tc.from,
				ToEncoder:   tc.to,
				Reason:      tc.reason,
			})
			o, ok := rules[ev.Type].build(ev, decode(ev))
			if ok != tc.wantProblem {
				t.Fatalf("fallback produced a problem = %v, want %v", ok, tc.wantProblem)
			}
			if ok && (o.Type != TypeTranscodeFallback || o.Detail["reason"] != tc.reason || len(o.Correlate) == 0 || o.Correlate[0] != "session-1") {
				t.Fatalf("fallback problem lost diagnostics: %+v", o)
			}
		})
	}
}

// A fallback carries the complete redacted command; the 300-byte detail clip
// cut it before the encoder arguments in a support bundle.
func TestTranscodeFallbackKeepsFullCommand(t *testing.T) {
	args := strings.Repeat("-format_whitelist matroska,webm ", 60) + "-c:v h264_qsv -forced_idr 1"
	o, ok := rules[events.EventPlaybackTranscodeFallback].build(events.Envelope{}, payload{
		"fromHWAccel": "qsv", "toEncoder": "libx264", "reason": "hardware encoder could not convert this video",
		"sourceVideo": "hevc Main 10, 10-bit, HDR10, 3840x2160", "ffmpegArgs": args,
		"ffmpegError": "[h264_qsv @ 0x1] Error during encoding: device failed (-17) for http://10.0.0.5/x",
	})
	if !ok || !strings.HasSuffix(o.Detail["ffmpegArgs"], "-c:v h264_qsv -forced_idr 1") || o.Detail["sourceVideo"] == "" ||
		!strings.Contains(o.Detail["ffmpegError"], "device failed (-17)") || strings.Contains(o.Detail["ffmpegError"], "10.0.0.5") {
		t.Fatalf("%v %+v", ok, o.Detail)
	}
}
