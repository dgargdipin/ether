package transcode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPreviewDecoderUsesDetectedDevice(t *testing.T) {
	feat := features{
		hwaccels: map[string]bool{"vaapi": true, "qsv": true, "d3d11va": true, "cuda": true},
		filters:  map[string]bool{"hwdownload": true},
	}
	video := &core.StreamInfo{PixelFormat: "yuv420p10le"}
	for _, tc := range []struct {
		name, os, route, download string
		hardware                  core.HWAccel
		want                      string
	}{
		{name: "VAAPI render node", os: "linux", hardware: core.HWAccel{Name: AccelVAAPI, Device: "/dev/dri/renderD129"}, want: "/dev/dri/renderD129"},
		{name: "Linux Quick Sync", os: "linux", hardware: core.HWAccel{Name: AccelQSV, Device: "/dev/dri/renderD129"}, want: "qsv=preview:hw,child_device_type=vaapi,child_device=/dev/dri/renderD129", download: "hwdownload,format=p010le"},
		{name: "Windows Intel", os: "windows", hardware: core.HWAccel{Name: AccelQSV}, want: intelD3D11Device},
		{name: "Windows proven QSV", os: "windows", route: "qsv", hardware: core.HWAccel{Name: AccelQSV}, want: "-hwaccel_output_format", download: "hwdownload,format=p010le"},
		{name: "NVDEC", os: "linux", hardware: core.HWAccel{Name: AccelNVENC}, want: "cuda"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decoder := previewDecoderFor(tc.hardware, feat, tc.route, video, tc.os)
			if !slices.Contains(decoder.init, tc.want) && !slices.Contains(decoder.input, tc.want) || decoder.download != tc.download {
				t.Fatalf("preview was configured with %+v", decoder)
			}
		})
	}
}

func TestSeekPreviewUsesBoundedHTTPRanges(t *testing.T) {
	e := newRealEnv(t)
	help, err := exec.Command(e.ffmpeg, "-hide_banner", "-h", "protocol=http").Output()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(help), "-initial_request_size") || !strings.Contains(string(help), "-request_size") {
		t.Skip("ffmpeg has no bounded HTTP request options")
	}
	e.genAt(t, "320x240", "preview.mp4", 10, "-c:v", "libx264", "-g", "24", "-c:a", "aac")
	files := http.FileServer(http.Dir(e.dir))
	var requested atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start, end int64
		if n, _ := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); n != 2 || end < start || end-start >= 256<<10 {
			http.Error(w, "preview requires a bounded range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		requested.Add(end - start + 1)
		files.ServeHTTP(w, r)
	}))
	defer server.Close()

	thumbs := NewThumbnails(ThumbOptions{
		FFmpeg: e.ffmpeg, OnDemand: true, Logger: testLogger(t),
		PreviewInput: func(_ context.Context, input string) (string, func(), error) {
			return input, func() {}, nil
		},
	})
	defer func() { _ = thumbs.Close() }()
	src := core.TrickplaySource{InputURL: server.URL + "/preview.mp4", Info: core.MediaInfo{Duration: 10 * time.Second}}
	for _, at := range []time.Duration{0, 7 * time.Second} {
		jpegs, err := thumbs.extractPreviews(t.Context(), src, []time.Duration{at})
		if err != nil || len(jpegs) != 1 || !IsJPEG(jpegs[0]) {
			t.Fatalf("preview at %v produced no JPEG: %v", at, err)
		}
	}
	path := filepath.Join(e.dir, "preview.mp4")
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	info, err := ProbeSource(t.Context(), f, stat.Size())
	if err != nil {
		t.Fatal(err)
	}
	packets, err := probeVideoPackets(e.ffprobe, path)
	if err != nil {
		t.Fatal(err)
	}
	var targets []time.Duration
	var want int64
	for _, packet := range packets {
		if packet.key && len(targets) < 3 {
			info.Keyframes = append(info.Keyframes, core.KeyframePoint{Offset: packet.pos, Time: packet.pts, SampleSize: packet.size})
			targets = append(targets, packet.pts)
			want += int64(packet.size)
		}
	}
	targets = append(targets, targets[0]) // Two slots sharing a keyframe read it only once.
	info.KeyframesSource = core.KeyframeIndexMP4STSS
	src.Info = *info
	requested.Store(0)
	jpegs, err := thumbs.extractPreviews(t.Context(), src, targets)
	if err != nil || len(jpegs) != len(targets) {
		t.Fatalf("indexed packet previews: %d JPEGs: %v", len(jpegs), err)
	}
	if got := requested.Load(); got != want {
		t.Fatalf("indexed previews fetched %d bytes, want just the %d sync sample bytes", got, want)
	}
	for i, frame := range jpegs {
		if !IsJPEG(frame) {
			t.Fatalf("indexed preview %d is missing", i)
		}
	}
}

// previewCopyRunner runs commands for real and, after the keyframe copy,
// hashes the first video packet of each copied clip before extractPreviews
// removes them.
type previewCopyRunner struct {
	ExecRunner
	ffprobe string
	mu      sync.Mutex
	copied  map[int]string
}

func (r *previewCopyRunner) Run(ctx context.Context, cmd Command) error {
	err := r.ExecRunner.Run(ctx, cmd)
	for i := 0; i+2 < len(cmd.Args); i++ {
		if cmd.Args[i] != "-f" || cmd.Args[i+1] != "matroska" {
			continue
		}
		name := strings.TrimSuffix(filepath.Base(cmd.Args[i+2]), ".mkv")
		index, convErr := strconv.Atoi(strings.TrimPrefix(name, "keyframe-"))
		if convErr != nil {
			continue
		}
		packets, probeErr := probeVideoPackets(r.ffprobe, cmd.Args[i+2])
		if probeErr == nil && len(packets) > 0 {
			r.mu.Lock()
			r.copied[index] = packets[0].hash
			r.mu.Unlock()
		}
	}
	return err
}

type probedPacket struct {
	pts  time.Duration
	key  bool
	hash string
	pos  int64
	size uint32
}

func probeVideoPackets(ffprobe, path string) ([]probedPacket, error) {
	out, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v:0", "-show_data_hash", "MD5",
		"-show_entries", "packet=pts_time,flags,data_hash,pos,size", "-of", "json", path).Output()
	if err != nil {
		return nil, err
	}
	var doc struct {
		Packets []struct {
			PTS   string `json:"pts_time"`
			Flags string `json:"flags"`
			Hash  string `json:"data_hash"`
			Pos   string `json:"pos"`
			Size  string `json:"size"`
		} `json:"packets"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, err
	}
	var packets []probedPacket
	for _, p := range doc.Packets {
		seconds, _ := strconv.ParseFloat(p.PTS, 64)
		pos, _ := strconv.ParseInt(p.Pos, 10, 64)
		size, _ := strconv.ParseUint(p.Size, 10, 32)
		packets = append(packets, probedPacket{pts: time.Duration(seconds * float64(time.Second)), key: strings.HasPrefix(p.Flags, "K"), hash: p.Hash, pos: pos, size: uint32(size)})
	}
	return packets, nil
}

// A seek preview copies the indexed keyframe at or before its slot. ffmpeg
// moves an input seek 3/23 s earlier when a stream has B-frames, so in
// Matroska a seek to the cue's own time copied the keyframe before it; the
// seek must not land on a later keyframe either, which a fixed offset would
// on intra-only video. The index here is every key packet of the fixture,
// tagged with the source the container index reports for that container;
// TestSeekPreviewFragmentedMP4Index (package playback) uses the production
// index reader on a fragmented MP4.
func TestSeekPreviewCopiesPlannedKeyframe(t *testing.T) {
	e := newRealEnv(t)
	encoders, err := exec.Command(e.ffmpeg, "-hide_banner", "-encoders").Output()
	if err != nil {
		t.Fatal(err)
	}
	gop := []string{"-g", "48", "-keyint_min", "48"}
	x264 := func(bframes string) []string {
		return []string{"-c:v", "libx264", "-preset", "veryfast", "-x264-params", "keyint=48:min-keyint=48:scenecut=0:bframes=" + bframes}
	}
	for _, c := range []struct {
		name    string
		encoder string
		args    []string
		// dropFirst leaves the first keyframe out of the index, so the
		// first indexed keyframe comes after a slot.
		dropFirst bool
		extra     []time.Duration // slots beyond the three every fixture gets
	}{
		{name: "h264-bframes.mkv", encoder: "libx264", args: x264("3")},
		{name: "h264-bframes.mp4", encoder: "libx264", args: x264("3")},
		{name: "h264-no-bframes.mkv", encoder: "libx264", args: x264("0")},
		{name: "hevc-bframes.mkv", encoder: "libx265", args: []string{"-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "keyint=48:min-keyint=48:scenecut=0:bframes=3:log-level=error"}},
		{name: "hevc-bframes.mp4", encoder: "libx265", args: []string{"-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1", "-x265-params", "keyint=48:min-keyint=48:scenecut=0:bframes=3:log-level=error"}},
		{name: "mjpeg-intra.mkv", encoder: "mjpeg", args: []string{"-c:v", "mjpeg", "-pix_fmt", "yuvj420p", "-q:v", "5"}},
		{name: "vp9.webm", encoder: "libvpx-vp9", args: append([]string{"-c:v", "libvpx-vp9", "-deadline", "realtime", "-cpu-used", "8"}, gop...)},
		// Presentation times start at 5 s: index times must be rebased.
		{name: "h264-bframes-start5.mkv", encoder: "libx264", args: append(x264("3"), "-output_ts_offset", "5")},
		// The last keyframe is 125 ms before the end, so 150 ms past it is
		// past the end of the file.
		{name: "h264-bframes-eof.mkv", encoder: "libx264", args: append(x264("3"), "-force_key_frames", "0,2,4,6,8,9.875"), extra: []time.Duration{9900 * time.Millisecond}},
		{name: "h264-bframes-late-cue.mkv", encoder: "libx264", args: x264("3"), dropFirst: true, extra: []time.Duration{500 * time.Millisecond}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if !strings.Contains(string(encoders), " "+c.encoder+" ") {
				t.Skipf("ffmpeg has no %s", c.encoder)
			}
			audio := []string{"-c:a", "aac"}
			if strings.HasSuffix(c.name, ".webm") {
				audio = []string{"-c:a", "libopus"}
			}
			e.genAt(t, "320x240", c.name, 10, append(append([]string{"-map", "0:v", "-map", "1:a"}, c.args...), audio...)...)
			path := filepath.Join(e.dir, c.name)
			packets, err := probeVideoPackets(e.ffprobe, path)
			if err != nil {
				t.Fatal(err)
			}
			var keyframes []core.KeyframePoint
			keyAt := map[string]time.Duration{}
			for _, p := range packets {
				if p.key {
					keyframes = append(keyframes, core.KeyframePoint{Time: p.pts})
					keyAt[p.hash] = p.pts
				}
			}
			if len(keyframes) < 4 {
				t.Fatalf("fixture has %d keyframes", len(keyframes))
			}
			out, err := exec.Command(e.ffprobe, "-v", "error", "-show_entries", "format=start_time", "-of", "csv=p=0", path).Output()
			if err != nil {
				t.Fatal(err)
			}
			startSeconds, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
			if err != nil {
				t.Fatalf("format start time %q: %v", out, err)
			}
			start := time.Duration(startSeconds * float64(time.Second))
			if strings.Contains(c.name, "start5") && start < 4*time.Second {
				t.Fatalf("fixture start time %v, want about 5s", start)
			}
			if last := keyframes[len(keyframes)-1].Time; strings.Contains(c.name, "eof") && last < 9850*time.Millisecond {
				t.Fatalf("fixture's last keyframe at %v, want within 150ms of the end", last)
			}
			// The streams as playback probes them: natively (no reorder
			// delay, so H.264 and HEVC count as reordering), else with
			// ffprobe (MJPEG and VP9 report a delay of zero).
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			st, err := f.Stat()
			if err != nil {
				t.Fatal(err)
			}
			info, err := ProbeSource(context.Background(), f, st.Size())
			f.Close()
			if err != nil {
				probed, err := exec.Command(e.ffprobe, "-v", "error", "-print_format", "json", "-show_format", "-show_streams", path).Output()
				if err != nil {
					t.Fatal(err)
				}
				if info, err = ParseProbe(probed); err != nil {
					t.Fatal(err)
				}
			}
			if reorders := previewInputReorders(*info); reorders != (strings.HasPrefix(c.name, "h264") || strings.HasPrefix(c.name, "hevc")) {
				t.Fatalf("reordering %v for %s", reorders, c.name)
			}
			index, source := keyframes, core.KeyframeIndexMKVCues
			if strings.HasSuffix(c.name, ".mp4") {
				source = core.KeyframeIndexMP4STSS
			}
			if c.dropFirst {
				index = keyframes[1:]
			}
			runner := &previewCopyRunner{ffprobe: e.ffprobe, copied: map[int]string{}}
			thumbs := NewThumbnails(ThumbOptions{Runner: runner, FFmpeg: e.ffmpeg, OnDemand: true, Logger: testLogger(t)})
			t.Cleanup(func() { _ = thumbs.Close() })
			// A slot on a keyframe, one inside a GOP and one in the last GOP.
			targets := append([]time.Duration{keyframes[2].Time - start, keyframes[1].Time - start + time.Second, 9 * time.Second}, c.extra...)
			src := core.TrickplaySource{ReleaseID: c.name, InputURL: e.url(c.name), Info: core.MediaInfo{
				Container: strings.TrimPrefix(filepath.Ext(c.name), "."), Duration: 10 * time.Second,
				Keyframes: index, KeyframesSource: source, FormatStartTime: &start, Streams: info.Streams,
			}}
			jpegs, err := thumbs.extractPreviews(context.Background(), src, targets)
			if err != nil {
				t.Fatalf("extractPreviews: %v", err)
			}
			for i, at := range targets {
				// The keyframe the viewer expects: the last one at or before
				// the slot, indexed or not.
				var want core.KeyframePoint
				for _, k := range keyframes {
					if k.Time <= at+start {
						want = k
					}
				}
				got, ok := keyAt[runner.copied[i]]
				switch {
				case runner.copied[i] == "":
					t.Errorf("slot %v: nothing copied", at)
				case !ok:
					t.Errorf("slot %v: copied a packet that is not a source keyframe", at)
				case got != want.Time:
					t.Errorf("slot %v (start %v): copied the keyframe at %v, want %v", at, start, got, want.Time)
				}
				if i >= len(jpegs) || !IsJPEG(jpegs[i]) {
					t.Errorf("slot %v: no preview image", at)
				}
			}
		})
	}
}

// previewSeek's arithmetic for each index source, without ffmpeg.
func TestPreviewSeekBySource(t *testing.T) {
	ms := func(v int) time.Duration { return time.Duration(v) * time.Millisecond }
	points := func(times ...int) []core.KeyframePoint {
		var out []core.KeyframePoint
		for i, v := range times {
			out = append(out, core.KeyframePoint{Offset: int64(i), Time: ms(v)})
		}
		return out
	}
	for _, c := range []struct {
		name    string
		points  []core.KeyframePoint
		source  core.KeyframeIndexSource
		at      time.Duration
		start   time.Duration
		reorder bool
		want    time.Duration
	}{
		{"cues lead past the shift", points(0, 2000, 4000), core.KeyframeIndexMKVCues, ms(3000), 0, true, ms(2150)},
		{"cues rebased by the start time", points(5000, 7000, 9000), core.KeyframeIndexMKVCues, ms(3000), ms(5000), true, ms(2150)},
		{"cues negative start time", points(-7, 1993, 3993), core.KeyframeIndexMKVCues, ms(2500), ms(-7), true, ms(2150)},
		{"cues intra-only: half the gap", points(0, 40, 80, 120), core.KeyframeIndexMKVCues, ms(50), 0, true, ms(60)},
		{"cues duplicate times keep the cap", points(0, 40, 40, 80, 120), core.KeyframeIndexMKVCues, ms(40), 0, true, ms(60)},
		{"cues last keyframe", points(0, 2000), core.KeyframeIndexMKVCues, ms(9000), 0, true, ms(2150)},
		{"before the first cue", points(1000, 3000), core.KeyframeIndexMKVCues, ms(500), 0, true, ms(500)},
		{"sidx: segment start, no lead", points(0, 2000, 4000), core.KeyframeIndexMP4SIDX, ms(2000), 0, true, ms(2000)},
		{"stss: no lead, rebased", points(1000, 3000), core.KeyframeIndexMP4STSS, ms(2500), ms(1000), true, ms(2000)},
		{"scanned TS points are title time", points(0, 1920, 3840), "", ms(2000), ms(1400), true, ms(1920)},
		{"no index", nil, "", ms(2000), ms(1400), true, ms(2000)},
		{"cues without reordering: no lead", points(0, 2000, 4000), core.KeyframeIndexMKVCues, ms(3000), 0, false, ms(2000)},
		{"cues without reordering, close cues", points(0, 1000, 1125, 2000), core.KeyframeIndexMKVCues, ms(1000), 0, false, ms(1000)},
		{"cues without reordering, rebased", points(5000, 7000), core.KeyframeIndexMKVCues, ms(2500), ms(5000), false, ms(2000)},
		// Known limit: intra-only H.264 or HEVC probed natively counts as
		// reordering (no delay reported), so it gets the capped lead and can
		// copy a frame up to the lead after the cue.
		{"known limit: intra-only with unknown delay, close cues", points(0, 1000, 1125, 2000), core.KeyframeIndexMKVCues, ms(1000), 0, true, ms(1000) + 62500*time.Microsecond},
	} {
		if got := previewSeek(c.points, c.source, c.at, c.start, c.reorder); got != c.want {
			t.Errorf("%s: previewSeek = %v, want %v", c.name, got, c.want)
		}
	}
}

// A reported reorder delay decides; without one (the native probe), a video
// codec that can carry B-frames counts as reordering.
func TestPreviewInputReorders(t *testing.T) {
	delay := func(n int) *int { return &n }
	for _, c := range []struct {
		name    string
		streams []core.StreamInfo
		want    bool
	}{
		{"h264 delay 2", []core.StreamInfo{{Type: "video", Codec: "h264", VideoDelay: delay(2)}}, true},
		{"h264 delay 0", []core.StreamInfo{{Type: "video", Codec: "h264", VideoDelay: delay(0)}}, false},
		{"h264 unknown", []core.StreamInfo{{Type: "video", Codec: "h264"}}, true},
		{"hevc unknown", []core.StreamInfo{{Type: "video", Codec: "HEVC"}}, true},
		{"mjpeg unknown", []core.StreamInfo{{Type: "video", Codec: "mjpeg"}}, false},
		{"vp9 unknown, audio", []core.StreamInfo{{Type: "video", Codec: "vp9"}, {Type: "audio", Codec: "opus"}}, false},
		// Known limit: an all-intra H.264 stream with no reported delay
		// counts as reordering.
		{"known limit: all-intra h264 unknown", []core.StreamInfo{{Type: "video", Codec: "h264", Profile: "High 4:4:4 Intra"}}, true},
		{"mjpeg and h264 delay 1", []core.StreamInfo{{Type: "video", Codec: "mjpeg"}, {Type: "video", Codec: "h264", VideoDelay: delay(1)}}, true},
	} {
		if got := previewInputReorders(core.MediaInfo{Streams: c.streams}); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
