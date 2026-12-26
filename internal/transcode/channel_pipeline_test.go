package transcode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type channelPipelineResult struct {
	Input, Source, DecodeRoute, EncodeRoute string
	Codec                                   string
	Width, Height                           int
	Transfer, Primaries, Matrix, Range      string
	Seconds                                 float64 `json:"wallSeconds"`
	Frames, LateFrames                      int
	WorstLateMS                             int64
	Speed                                   float64 `json:"timesRealTime"`
	CPUCores                                float64 `json:"cpuCoresChildren"`
	OutputKbps, Segments                    int
	WorstPublishLagMS                       int64
	Held                                    bool
	Error                                   string `json:",omitempty"`
}

// Opt-in: one real channel chain, decoder to finished segments, on one pinned
// encoder. Build once per system with "go test -c ./internal/transcode".
//
//	ETHER_CHANNEL_INPUT    source file (required)
//	ETHER_CHANNEL_ROUTE    videotoolbox, nvenc, qsv, vaapi or cpu (required)
//	ETHER_CHANNEL_CODEC    h264 or hevc (default hevc)
//	ETHER_CHANNEL_HEIGHT   default 2160
//	ETHER_CHANNEL_SECONDS  default 60
//	ETHER_CHANNEL_UNPACED  1 measures the highest speed instead of holding time
//	ETHER_CHANNEL_OUTPUT   keep the last segment here
//
// ffmpeg and ffprobe come from PATH. One JSON line starts with CHANNEL_RESULT.
func TestChannelPipeline(t *testing.T) {
	input, route := os.Getenv("ETHER_CHANNEL_INPUT"), os.Getenv("ETHER_CHANNEL_ROUTE")
	if input == "" || route == "" {
		t.Skip("opt-in real-hardware measurement")
	}
	setting := func(name, fallback string) string {
		if v := os.Getenv("ETHER_CHANNEL_" + name); v != "" {
			return v
		}
		return fallback
	}
	number := func(name string, fallback int) int {
		n, err := strconv.Atoi(setting(name, strconv.Itoa(fallback)))
		if err != nil || n <= 0 {
			t.Fatalf("ETHER_CHANNEL_%s must be a positive number", name)
		}
		return n
	}
	codec, height, seconds := setting("CODEC", "hevc"), number("HEIGHT", 2160), number("SECONDS", 60)
	paced := os.Getenv("ETHER_CHANNEL_UNPACED") == ""
	res := channelPipelineResult{Input: filepath.Base(input), EncodeRoute: route}
	defer func() {
		line, _ := json.Marshal(res)
		fmt.Printf("CHANNEL_RESULT %s\n", line)
	}()
	fail := func(err error) {
		t.Helper()
		if err != nil {
			res.Error = err.Error()
			t.Fatal(err)
		}
	}
	accel := route
	if route == "cpu" {
		accel = "none"
	}
	m, err := New(config.Transcode{HWAccel: accel, TempDir: t.TempDir()}, testLogger(t))
	fail(err)
	defer m.Close()
	info, err := m.Probe(t.Context(), input)
	fail(err)
	v := info.Video()
	if v == nil {
		fail(fmt.Errorf("no video in %s", input))
	}
	res.Source = fmt.Sprintf("%s %dx%d %s %s", v.Codec, v.Width, v.Height, v.PixelFormat, v.ColorTransfer)
	pixels := "nv12"
	if route == "cpu" {
		pixels = "yuv420p"
	}
	f := RawFormat{Width: height * 16 / 9, Height: height, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: pixels}
	ctx, cancel := context.WithTimeout(t.Context(), time.Duration(seconds)*10*time.Second+time.Minute)
	defer cancel()
	kbps := map[int]int{2160: 25000, 1080: 8000}[height]
	cpuBefore := childCPU()
	dec, err := m.StartDecoder(ctx, DecoderRequest{SessionID: "channel-pipeline", InputURL: input, Format: f, InputVideo: v, Convert: true, SoftwareDecode: route == "cpu"})
	fail(err)
	defer dec.Close()
	res.DecodeRoute = dec.(*continuousDecoder).libraryRoute
	enc, err := m.StartEncoder(ctx, EncoderRequest{SessionID: "channel-pipeline", Source: f, Route: route, SegmentDuration: 2 * time.Second,
		Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: codec, AudioCodec: "aac", MaxHeight: height, BitrateKbps: kbps, AudioChannels: 2, AudioSampleRate: 48000}})
	fail(err)
	defer enc.Close()

	frame, err := dec.Next(ctx)
	fail(err)
	total := seconds * 30
	start := time.Now()
	for n := range total {
		if n > 0 {
			frame, err = dec.Next(ctx)
			fail(err)
		}
		fail(enc.Write(ctx, frame))
		res.Frames++
		if !paced {
			continue
		}
		due := start.Add(time.Duration(n+1) * time.Second / 30)
		if late := time.Since(due); late > 0 {
			res.LateFrames++
			res.WorstLateMS = max(res.WorstLateMS, late.Milliseconds())
		} else {
			time.Sleep(-late)
		}
	}
	// The last whole segment must be finished, not only accepted.
	index := enc.Segments().(*continuousSegmentIndex)
	want := int64(-1)
	for deadline := time.Now().Add(time.Duration(seconds) * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		// Old segments leave the live window, so measure to the newest one.
		if latest, ok := index.Latest(); ok {
			want = latest.Seq
			if latest.Start.Add(latest.Duration).Sub(index.segment(0).Start) >= time.Duration(seconds)*time.Second-2*time.Second {
				break
			}
		}
	}
	wall := time.Since(start)
	res.Seconds, res.Speed = wall.Seconds(), float64(seconds)/wall.Seconds()
	res.Segments = int(want) + 1
	res.OutputKbps = index.PublishedKbps()
	_, worst := index.PublishLag()
	res.WorstPublishLagMS = worst.Milliseconds()
	if want < 0 {
		fail(fmt.Errorf("no finished segment"))
	}
	w := httptest.NewRecorder()
	index.ServeTS(w, httptest.NewRequest("GET", "/", nil), want)
	segment := filepath.Join(setting("OUTPUT", t.TempDir()), "channel-segment.ts")
	fail(os.WriteFile(segment, w.Body.Bytes(), 0o644))
	enc.Close()
	dec.Close()
	m.Close()
	res.CPUCores = (childCPU() - cpuBefore).Seconds() / wall.Seconds()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=codec_name,width,height,color_transfer,color_primaries,color_space,color_range", "-of", "default=nw=1", segment).Output()
	fail(err)
	for line := range strings.SplitSeq(string(out), "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "codec_name":
			res.Codec = value
		case "width":
			res.Width, _ = strconv.Atoi(value)
		case "height":
			res.Height, _ = strconv.Atoi(value)
		case "color_transfer":
			res.Transfer = value
		case "color_primaries":
			res.Primaries = value
		case "color_space":
			res.Matrix = value
		case "color_range":
			res.Range = value
		}
	}
	if res.Codec != codec || res.Height != height {
		fail(fmt.Errorf("asked for %s %dp, got %s %dp", codec, height, res.Codec, res.Height))
	}
	res.Held = paced && res.WorstLateMS < 1000 && res.Speed > 0.95 || !paced && res.Speed >= 1.5
	if !res.Held {
		t.Errorf("the channel did not hold: %+v", res)
	}
}
