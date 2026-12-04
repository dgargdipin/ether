package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

func TestIntegrationMeasuredArchiveHLSMidGOP(t *testing.T) {
	// This portable real-FFmpeg matrix is exercised by the dedicated Linux
	// integration shard and by Windows. The macOS package already took 579s
	// before this matrix was added, leaving too little of Go's 10-minute package
	// budget for four more end-to-end archive scenarios.
	if runtime.GOOS == "darwin" {
		t.Skip("real-FFmpeg archive matrix runs in the integration shard")
	}
	for _, tc := range []struct {
		name     string
		gop      string
		trim     time.Duration
		hls      bool
		openGOP  bool
		captions bool
	}{
		{name: "hls_input", gop: "48", hls: true},
		{name: "ts_input_with_provider_trim", gop: "72", trim: 250 * time.Millisecond},
		{name: "recovery_point_opening", gop: "48", openGOP: true},
		{name: "embedded_captions", gop: "48", captions: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRealEnv(t, WithoutHWDetection())
			encode := []string{"-c:v", "libx264", "-threads", "2", "-preset", "veryfast",
				"-s", "160x90", "-g", tc.gop, "-sc_threshold", "0", "-bf", "2", "-c:a", "aac"}
			if tc.openGOP {
				encode = append(encode, "-x264-params", "open-gop=1", "-forced-idr", "1",
					"-force_key_frames", "5,10,15")
			}
			if tc.captions {
				encode = append(encode, "-bf", "0", "-bsf:v",
					"h264_metadata=sei_user_data=4142434445464748494a4b4c4d4e4f50+ether-caption-fixture")
			}
			e.gen(t, "full.ts", 19, encode...)
			run := func(bin string, args ...string) []byte {
				t.Helper()
				out, err := mediaproc.CommandContext(t.Context(), 30*time.Second, bin, args...).CombinedOutput()
				if err != nil {
					t.Fatalf("%v: %v\n%s", args, err, out)
				}
				return out
			}
			full := filepath.Join(e.dir, "full.ts")
			if tc.captions {
				addArchiveFixtureCaptions(t, full)
			}
			positions := strings.Split(string(run(e.ffprobe, "-v", "error", "-select_streams", "v:0",
				"-show_entries", "packet=pos", "-of", "csv=p=0", full)), "\n")
			// Cut one second into the source at a TS video PES, without its
			// first keyframe or parameter sets.
			cut := positions[25]
			if tc.openGOP {
				keys := string(run(e.ffprobe, "-v", "error", "-select_streams", "v:0",
					"-show_entries", "packet=pos,flags", "-of", "csv=p=0", full))
				// The first keyframe is the encoder's opening IDR.
				// Cut at the next keyframe, which is an open-GOP I picture.
				seen := 0
				for _, line := range strings.Split(keys, "\n") {
					pos, flags, _ := strings.Cut(line, ",")
					if strings.HasPrefix(flags, "K") {
						seen++
						if seen == 2 {
							cut = pos
							break
						}
					}
				}
				if seen < 2 {
					t.Fatal("fixture lacks a second keyframe")
				}
			}
			pos, err := strconv.Atoi(strings.Split(cut, ",")[0])
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(full)
			if err != nil {
				t.Fatal(err)
			}
			const playlist = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:18\n#EXTINF:18.0,\nmid.ts\n#EXT-X-ENDLIST\n"
			allowEOF := make(chan struct{})
			finishInput := sync.OnceFunc(func() { close(allowEOF) })
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/source.m3u8" {
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					_, _ = fmt.Fprint(w, playlist)
					return
				}
				w.Header().Set("Content-Type", "video/mp2t")
				_ = http.NewResponseController(w).Flush()
				_, _ = w.Write(data[pos:])
				_ = http.NewResponseController(w).Flush()
				select {
				case <-allowEOF:
				case <-r.Context().Done():
				}
			}))
			defer upstream.Close()
			defer finishInput()
			url := upstream.URL + "/mid.ts"
			if tc.hls {
				url = upstream.URL + "/source.m3u8"
			}
			warnings := run(e.ffprobe, "-v", "error", "-analyzeduration", "3000000", "-show_entries", "stream=codec_name", url)
			if !tc.openGOP && !bytes.Contains(warnings, []byte("non-existing PPS")) {
				t.Fatal("fixture must begin without H.264 parameter sets")
			}
			if tc.openGOP {
				trace := firstArchiveVideoPacket(t, run, e.ffmpeg, url)
				if !strings.Contains(trace, "key frame") || !strings.Contains(trace, "Recovery Point") ||
					!strings.Contains(trace, "00001 = 1") || strings.Contains(trace, "00101 = 5") {
					t.Fatalf("fixture must start on a recovery-point non-IDR picture:\n%s", trace)
				}
			}
			info, err := e.m.ProbeLive(t.Context(), url)
			if err != nil {
				t.Fatal(err)
			}
			info.Duration, info.Keyframes = 18*time.Second-tc.trim, nil
			s := startSession(t, e.m, core.HLSRequest{
				SessionID: "measured-archive", InputURL: url, Info: *info,
				ArchiveInput: true, MeasuredArchive: true, SegmentDuration: 4 * time.Second,
				Decision: core.Decision{Kind: core.DecisionRemux, Container: ContainerMPEGTS,
					VideoCopy: true, AudioCopy: true, AudioStream: pickAudio(*info, -1).Index},
				OpenArchiveRange: func(_ context.Context, offset time.Duration) (core.ArchiveRangeInput, error) {
					if offset != 0 {
						return core.ArchiveRangeInput{}, fmt.Errorf("unexpected restart at %v", offset)
					}
					return core.ArchiveRangeInput{URL: url, Trim: tc.trim}, nil
				},
			})
			t.Cleanup(func() { _ = s.Close() })
			readPlaylist := func() string {
				t.Helper()
				rec := httptest.NewRecorder()
				s.ServePlaylist(rec, httptest.NewRequest(http.MethodGet, "/start.m3u8", nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("playlist status %d: %s", rec.Code, rec.Body.String())
				}
				return rec.Body.String()
			}
			first := readPlaylist()
			if strings.Contains(first, "#EXT-X-ENDLIST") || !strings.Contains(first, "#EXTINF:") {
				t.Fatalf("archive did not publish its completed prefix before EOF: %s", first)
			}
			finishInput()
			waitFor(t, "archive EOF", s.ArchiveRangeComplete)
			final := readPlaylist()
			_, prefix, _ := strings.Cut(first, "#EXTINF:")
			_, finalEntries, _ := strings.Cut(final, "#EXTINF:")
			if !strings.Contains(final, "#EXT-X-PLAYLIST-TYPE:EVENT\n") ||
				!strings.Contains(final, "#EXT-X-START:TIME-OFFSET=0,PRECISE=YES\n") ||
				!strings.HasSuffix(final, "#EXT-X-ENDLIST\n") || !strings.HasPrefix(finalEntries, prefix) {
				t.Fatalf("archive entries changed or missing EVENT tags:\n%s\n%s", first, final)
			}
			target := func(body string) float64 {
				_, value, _ := strings.Cut(body, "#EXT-X-TARGETDURATION:")
				value, _, _ = strings.Cut(value, "\n")
				n, _ := strconv.Atoi(value)
				return float64(n)
			}
			parsed := parseFFmpegPlaylist([]byte(final))
			if len(parsed.entries) <= len(parseFFmpegPlaylist([]byte(first)).entries) ||
				len(parsed.entries) < 3 || target(first) != target(final) {
				t.Fatalf("incomplete archive or unstable target: %s", final)
			}
			var measuredSpan time.Duration
			for n, entry := range parsed.entries {
				declared := entry.dur.Seconds()
				measuredSpan += entry.dur
				if entry.name != s.segName(n) {
					t.Fatalf("segment %d missing its generation-scoped URI: %s", n, entry.name)
				}
				if declared > target(final) {
					t.Fatalf("segment %d duration %v exceeds target %v", n, declared, target(final))
				}
				out := e.writeTemp(t, fmt.Sprintf("segment-%d.ts", n), fetch(t, s, n))
				run(e.ffmpeg, "-v", "error", "-xerror", "-i", out, "-f", "null", "-")
				packet := firstArchiveVideoPacket(t, run, e.ffmpeg, out)
				sps, pps, idr := strings.Index(packet, "Sequence Parameter Set"),
					strings.Index(packet, "Picture Parameter Set"), strings.Index(packet, "00101 = 5")
				if sps < 0 || pps < sps || idr < pps {
					t.Fatalf("segment %d must start with SPS/PPS and an IDR:\n%s", n, packet)
				}
				if tc.openGOP && n == 0 {
					flags := run(e.ffprobe, "-v", "error", "-select_streams", "v:0",
						"-show_entries", "packet=flags", "-of", "csv=p=0", out)
					if bytes.Count(flags, []byte("K")) < 2 {
						t.Fatal("the recovery-point pictures inside the segment lost their key flags")
					}
				}
				if tc.captions {
					cc := run(e.ffprobe, "-v", "error", "-analyze_frames", "-select_streams", "v:0",
						"-show_entries", "stream=closed_captions", "-of", "json", out)
					var probe struct {
						Streams []struct {
							ClosedCaptions int `json:"closed_captions"`
						}
					}
					if err := json.Unmarshal(cc, &probe); err != nil || len(probe.Streams) != 1 || probe.Streams[0].ClosedCaptions != 1 {
						t.Fatalf("segment %d lost its embedded captions: %q", n, cc)
					}
				}
				b := run(e.ffprobe, "-v", "error", "-show_entries", "packet=codec_type,pts_time,duration_time", "-of", "json", out)
				video, audio, end := archivePacketTimes(t, b)
				if n == 0 && (audio < video || audio > video+0.05) {
					t.Fatalf("first audio PTS %.3f and first video PTS %.3f differ", audio, video)
				}
				real := end - min(video, audio)
				if math.Abs(declared-real) > 0.10 {
					t.Fatalf("segment %d duration %.3fs, measured %.3fs", n, declared, real)
				}
			}
			if !s.HasBufferedPosition(measuredSpan-time.Millisecond) || s.HasBufferedPosition(measuredSpan) {
				t.Fatalf("buffered seek boundary does not follow the %.3fs playlist", measuredSpan.Seconds())
			}
			if rec := get(t, s, len(parsed.entries)); rec.Code != http.StatusNotFound {
				t.Fatalf("unlisted segment status = %d", rec.Code)
			}
		})
	}
}

// h264_metadata supplies a repeatable unregistered user-data slot. Convert it
// to a registered GA94 caption message of the same size in the synthetic TS.
func addArchiveFixtureCaptions(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var payload []byte
	var offsets []int
	for start := 0; start+archiveTSPacketSize <= len(data); start += archiveTSPacketSize {
		packet := data[start : start+archiveTSPacketSize]
		if int(packet[1]&31)<<8|int(packet[2]) != archiveVideoPID || packet[3]&0x10 == 0 {
			continue
		}
		at := 4
		if packet[3]&0x20 != 0 {
			at += 1 + int(packet[4])
		}
		for ; at < len(packet); at++ {
			payload = append(payload, packet[at])
			offsets = append(offsets, start+at)
		}
	}
	slot := []byte("ABCDEFGHIJKLMNOPether-caption-fixture")
	caption := []byte{0xb5, 0, 0x31, 'G', 'A', '9', '4', 3, 0x41, 0xff, 0xfc, 0x94, 0x2c, 0xff}
	replaced := 0
	for from := 2; from < len(payload); {
		i := bytes.Index(payload[from:], slot)
		if i < 0 {
			break
		}
		i += from
		if payload[i-2] != 5 || int(payload[i-1]) < len(slot) {
			t.Fatal("unexpected synthetic SEI header")
		}
		data[offsets[i-2]] = 4
		for j, b := range caption {
			data[offsets[i+j]] = b
		}
		replaced++
		from = i + len(slot)
	}
	if replaced < 3 {
		t.Fatalf("fixture carried only %d caption slots", replaced)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func firstArchiveVideoPacket(t *testing.T, run func(string, ...string) []byte, ffmpeg, input string) string {
	t.Helper()
	trace := string(run(ffmpeg, "-v", "info", "-i", input, "-map", "0:v:0", "-c:v", "copy",
		"-bsf:v", "trace_headers", "-frames:v", "1", "-f", "null", "-"))
	_, packet, found := strings.Cut(trace, "Packet:")
	if !found {
		t.Fatal("no video packet in trace")
	}
	return packet
}

func archivePacketTimes(t *testing.T, data []byte) (video, audio, end float64) {
	t.Helper()
	var probe struct {
		Packets []struct {
			Type     string `json:"codec_type"`
			PTS      string `json:"pts_time"`
			Duration string `json:"duration_time"`
		}
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		t.Fatal(err)
	}
	video, audio = math.Inf(1), math.Inf(1)
	for _, p := range probe.Packets {
		pts, err := strconv.ParseFloat(p.PTS, 64)
		if err != nil {
			t.Fatal(err)
		}
		dur, _ := strconv.ParseFloat(p.Duration, 64)
		switch p.Type {
		case "video":
			video = min(video, pts)
		case "audio":
			audio = min(audio, pts)
		}
		end = max(end, pts+dur)
	}
	if math.IsInf(video, 1) || math.IsInf(audio, 1) {
		t.Fatal("segment must carry both audio and video")
	}
	return video, audio, end
}

// A single SEI NAL can carry both recovery points and registered user data.
// The registered payload here includes an escaped start-code sequence.
func TestArchiveSEIMixedMessages(t *testing.T) {
	original := []byte{
		0, 0, 1, 0x06,
		0x06, 1, 0x84,
		0x04, 5, 0xb5, 0, 0, 3, 1, 0x12,
		0x06, 1, 0x84,
		0x80,
	}
	masked := bytes.Clone(original)
	filter := archiveSEIWriter{from: archiveRecoveryPoint, to: archiveMaskedRecoveryPoint}
	for i := range masked {
		filter.filterByte(&masked[i])
	}
	want := bytes.Clone(original)
	want[4], want[15] = archiveMaskedRecoveryPoint, archiveMaskedRecoveryPoint
	if !bytes.Equal(masked, want) {
		t.Fatalf("masked SEI = % x, want % x", masked, want)
	}
	filter = archiveSEIWriter{from: archiveMaskedRecoveryPoint, to: archiveRecoveryPoint}
	for i := range masked {
		filter.filterByte(&masked[i])
	}
	if !bytes.Equal(masked, original) {
		t.Fatalf("restored SEI = % x, want % x", masked, original)
	}
}
