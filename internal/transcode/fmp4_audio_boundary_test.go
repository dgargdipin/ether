package transcode

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

// A browser retains the first init while a later encoder replaces the next
// fragment. Packet checks must include audio at the preceding cut, not merely
// the new fragment's first timestamp: otherwise B-frame interleaving can leave
// an audible hole even though both video boundaries are correct.
func TestIntegrationFMP4EncodedRestartAudioBoundary(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection())
	e.gen(t, "audio-boundary.mkv", 16, "-c:v", "libx264", "-threads", "2", "-preset", "veryfast", "-g", "48", "-bf", "3", "-c:a", "aac", "-ac", "2")
	info, err := e.m.Probe(t.Context(), e.url("audio-boundary.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	hs, err := e.m.StartHLS(t.Context(), core.HLSRequest{SessionID: "audio-boundary", InputURL: e.url("audio-boundary.mkv"), Info: *info, Decision: core.Decision{Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCodec: "h264", MaxHeight: 360, BitrateKbps: 800, AudioCopy: true, AudioStream: 1}, SegmentDuration: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer hs.Close()
	init := fetch(t, hs, InitSegment)
	_ = fetch(t, hs, 0)
	before := fetch(t, hs, 1)
	s := hs.(*Session)
	s.mu.Lock()
	for n := range s.done[0] {
		if n >= 2 {
			delete(s.done[0], n)
		}
	}
	err = s.startRunLocked(2, false)
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	after := fetch(t, hs, 2)
	span := func(name string, seg []byte) (float64, float64) {
		t.Helper()
		p := filepath.Join(e.dir, name+".mp4")
		if err := os.WriteFile(p, append(append([]byte(nil), init...), seg...), 0600); err != nil {
			t.Fatal(err)
		}
		out, err := mediaproc.CommandContext(t.Context(), 2*time.Minute, e.ffprobe, "-v", "error", "-select_streams", "a:0", "-show_entries", "packet=pts_time,duration_time", "-of", "json", p).Output()
		if err != nil {
			t.Fatal(err)
		}
		var d struct {
			Packets []struct {
				PTS string `json:"pts_time"`
				Dur string `json:"duration_time"`
			} `json:"packets"`
		}
		if err := json.Unmarshal(out, &d); err != nil {
			t.Fatal(err)
		}
		if len(d.Packets) == 0 {
			t.Fatal("no audio packets")
		}
		first, last := math.Inf(1), math.Inf(-1)
		for _, p := range d.Packets {
			pts, err := strconv.ParseFloat(p.PTS, 64)
			if err != nil {
				t.Fatal(err)
			}
			dur, err := strconv.ParseFloat(p.Dur, 64)
			if err != nil {
				t.Fatal(err)
			}
			first = math.Min(first, pts)
			last = math.Max(last, pts+dur)
		}
		return first, last
	}
	_, end := span("before", before)
	start, _ := span("after", after)
	if gap := start - end; gap > 0.025 || math.Abs(start-4) > 0.05 {
		t.Fatalf("audio boundary %.6f -> %.6f, gap %.6f", end, start, gap)
	}
	t.Logf("audio boundary %.6f -> %.6f", end, start)
}

func TestIntegrationFMP4CopiedDolbyRestart(t *testing.T) {
	for _, mode := range []string{"software", AccelVideoToolbox} {
		t.Run(mode, func(t *testing.T) {
			for _, codec := range []string{"ac3", "eac3"} {
				for _, fast := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/fast-start-%t", codec, fast), func(t *testing.T) {
						testFMP4CopiedDolbyRestart(t, mode, codec, fast)
					})
				}
			}
		})
	}
}

// Exercise the encoder and platform reported in #1485. An encoder fallback
// during the restart must fail the test even if its audio stays continuous.
func TestIntegrationQSVHEVCFMP4RestartKeepsAudioContinuous(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires Windows Quick Sync")
	}
	for _, fast := range []bool{false, true} {
		t.Run(fmt.Sprintf("fast-start-%t", fast), func(t *testing.T) {
			for _, codec := range []string{"ac3", "eac3"} {
				t.Run(codec, func(t *testing.T) {
					testFMP4CopiedDolbyRestart(t, AccelQSV, codec, fast)
				})
			}
		})
	}
}

func testFMP4CopiedDolbyRestart(t *testing.T, mode, codec string, fast bool) {
	t.Helper()
	opts := []Option{WithBuffering(4*time.Second, 0, 0)}
	wantEncoder := "libx265"
	switch mode {
	case AccelVideoToolbox:
		if runtime.GOOS != "darwin" {
			t.Skip("requires VideoToolbox")
		}
		wantEncoder = "hevc_videotoolbox"
	case AccelQSV:
		wantEncoder = "hevc_qsv"
	default:
		opts = append(opts, WithoutHWDetection())
	}
	e := newRealEnv(t, opts...)
	if mode != "software" {
		if hw := e.m.HWAccel(); hw.Name != mode || !contains(hw.Encoders, wantEncoder) {
			t.Skipf("requires %s as the selected hardware HEVC encoder", wantEncoder)
		}
	}
	e.m.mu.Lock()
	e.m.cfg.FastStart = fast
	e.m.cfg.FastStartSegments = 2
	e.m.cfg.FastStartSegment = config.Duration(2 * time.Second)
	e.m.mu.Unlock()
	const name = "dolby-restart.mkv"
	e.gen(t, name, 28, "-c:v", "libx265", "-preset", "ultrafast", "-r", "24000/1001",
		"-x265-params", "pools=1:frame-threads=1:log-level=error:keyint=48:min-keyint=48:scenecut=0",
		"-c:a", codec, "-b:a", "384k", "-ac", "2")
	info, err := e.m.Probe(t.Context(), e.url(name))
	if err != nil {
		t.Fatal(err)
	}
	hs, err := e.m.StartHLS(t.Context(), core.HLSRequest{
		SessionID: "dolby-restart", InputURL: e.url(name), Info: *info,
		Decision: core.Decision{Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCodec: "hevc",
			MaxHeight: 180, BitrateKbps: 1000, AudioCopy: true, AudioCodec: codec, AudioStream: 1, SubtitleStream: -1},
		SegmentDuration: 4 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hs.Close()
	s := hs.(*Session)
	s.mu.Lock()
	ramp := s.plan != nil && (s.plan.rampSegs > 0 || s.plan.shortOpening)
	s.mu.Unlock()
	if ramp != fast {
		t.Fatalf("fast-start plan = %t, want %t", ramp, fast)
	}
	init := fetch(t, hs, InitSegment)
	fetch(t, hs, 0)
	starts := planStarts(t, hs, 0)
	const mid = 5
	if len(starts) <= mid+1 {
		t.Fatalf("missing restart segment: %v", starts)
	}
	// Walk the playlist before forcing the restart. Jumping directly to the
	// preceding fragment can make the scheduler seek during the reference run.
	for n := 1; n < mid-1; n++ {
		fetch(t, hs, n)
	}
	previous := fetch(t, hs, mid-1)
	original := fetch(t, hs, mid)
	span := func(name string, seg []byte) (float64, float64) {
		return e.audioPacketSpan(t, append(append([]byte(nil), init...), seg...), name+".mp4")
	}
	videoCut := func(name string, seg []byte) float64 {
		t.Helper()
		file := e.writeTemp(t, name+".mp4", append(append([]byte(nil), init...), seg...))
		packets := e.packets(t, file, "v:0")
		if len(packets) == 0 || !packets[0].key {
			t.Fatalf("%s: fragment did not start at a video keyframe", name)
		}
		// An open GOP can have leading pictures whose PTS precedes the cut.
		return packets[0].pts
	}
	_, previousEnd := span("previous", previous)
	beforeAudio, _ := span("original-audio", original)
	beforeVideo := videoCut("original-video", original)

	s.mu.Lock()
	for n := range s.done[0] {
		if n >= mid {
			delete(s.done[0], n)
		}
	}
	err = s.startRunLocked(mid, false)
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	restarted := fetch(t, hs, mid)
	s.mu.Lock()
	encoder, _ := s.cur.spec.videoEncoder()
	copied := s.cur.spec.Decision.AudioCopy
	s.mu.Unlock()
	if encoder != wantEncoder || !copied {
		t.Fatalf("restart used %s (copy audio: %t), want %s with copied audio", encoder, copied, wantEncoder)
	}
	afterAudio, _ := span("restarted-audio", restarted)
	afterVideo := videoCut("restarted-video", restarted)
	t.Logf("%s segment %d at %.3fs: A/V offset %.3f -> %.3fms; audio shift %.3fms; video shift %.3fms; audio gap %.3f -> %.3fms",
		encoder, mid, starts[mid], (beforeAudio-beforeVideo)*1000, (afterAudio-afterVideo)*1000,
		(afterAudio-beforeAudio)*1000, (afterVideo-beforeVideo)*1000, (beforeAudio-previousEnd)*1000, (afterAudio-previousEnd)*1000)
	if math.Abs(afterVideo-beforeVideo) > 0.001 {
		t.Error("video clock changed at restart")
	}
	if math.Abs(afterAudio-beforeAudio) > 0.001 || math.Abs(afterAudio-previousEnd) > 0.001 {
		t.Error("copied audio is discontinuous at restart")
	}
}
