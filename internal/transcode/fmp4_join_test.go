package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

func testAudioChunks(t *testing.T, ti trackInit, files ...[]byte) []fmp4Chunk {
	t.Helper()
	dir := t.TempDir()
	var out []fmp4Chunk
	for i, b := range files {
		p := filepath.Join(dir, strconv.Itoa(i)+".m4s")
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		c, err := scanChunk(p, ti)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

func TestJoinFragmentsTiming(t *testing.T) {
	ti, err := parseInit(testAudioInit(2, 48000))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		bases     []int64
		wantBase  int64
		durations []uint32
	}{
		{"contiguous", []int64{240000, 242048, 244096}, 240000, []uint32{1024, 1024, 1024, 1024, 1024, 1024}},
		// The sample before a hole lasts until the next fragment starts.
		{"gap", []int64{0, 2148, 4196}, 0, []uint32{1024, 1124, 1024, 1024, 1024, 1024}},
		{"rounding overlap", []int64{0, 2047, 4095}, 0, []uint32{1024, 1023, 1024, 1024, 1024, 1024}},
		// scanChunk clamps priming to zero: no sample may lose its duration.
		{"priming", []int64{-1024, 1024, 3072}, 0, []uint32{1024, 1024, 1024, 1024, 1024, 1024}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var files [][]byte
			for i, base := range tc.bases {
				files = append(files, testChunk(uint32(i+1), base, 1024, 2, []byte(fmt.Sprintf("<media-%d>", i))))
			}
			header, media, err := joinFragments(testAudioChunks(t, ti, files...), ti)
			if err != nil {
				t.Fatal(err)
			}
			b := bytes.Join([][]byte{header, media}, nil)
			boxes, err := readBoxes(b, 0, len(b))
			if err != nil || len(boxes) != 2 || boxes[0].typ != "moof" || boxes[1].typ != "mdat" {
				t.Fatalf("boxes %+v %v", boxes, err)
			}
			if got := string(boxes[1].payload(b)); got != "<media-0><media-1><media-2>" {
				t.Errorf("media %q", got)
			}
			frag, err := parseAudioFragment(b[:boxes[0].end], 0, int64(boxes[1].hdr))
			if err != nil {
				t.Fatal(err)
			}
			var durations []uint32
			for _, s := range frag.samples {
				durations = append(durations, s.dur)
			}
			if frag.base != tc.wantBase || !slices.Equal(durations, tc.durations) {
				t.Errorf("base %d durations %v, want %d %v", frag.base, durations, tc.wantBase, tc.durations)
			}
			if frag.bytes != int64(len(boxes[1].payload(b))) {
				t.Errorf("samples cover %d bytes of %d", frag.bytes, len(boxes[1].payload(b)))
			}
		})
	}
}

func TestJoinFragmentsRefusesUnknownLayouts(t *testing.T) {
	ti, err := parseInit(testAudioInit(2, 48000))
	if err != nil {
		t.Fatal(err)
	}
	moof := func(tfhd []byte, trunFlags uint32, entry ...[]byte) []byte {
		build := func(offset uint32) []byte {
			fields := [][]byte{u32(1)}
			if trunFlags&1 != 0 {
				fields = append(fields, u32(offset))
			}
			trun := mkFullBox("trun", 0, trunFlags, append(fields, entry...)...)
			return mkBox("moof", mkFullBox("mfhd", 0, 0, u32(1)), mkBox("traf", tfhd, mkFullBox("tfdt", 1, 0, u64(0)), trun))
		}
		return append(build(uint32(len(build(0))+8)), mkBox("mdat", []byte("1234"))...)
	}
	plain := mkFullBox("tfhd", 0, 0x020000, u32(1))
	for name, files := range map[string][][]byte{
		"backwards":           {testChunk(1, 480000, 1024, 2, []byte("ab")), testChunk(2, 0, 1024, 2, []byte("cd"))},
		"base data offset":    {moof(mkFullBox("tfhd", 0, 0x1, u32(1), u64(0)), 0x301, u32(1024), u32(4))},
		"composition offsets": {moof(plain, 0xb01, u32(1024), u32(4), u32(0))},
		"unknown sizes":       {moof(plain, 0x101, u32(1024))},
		"missing data offset": {moof(plain, 0x300, u32(1024), u32(4))},
		"unknown duration":    {moof(mkFullBox("tfhd", 0, 0x020008, u32(1), u32(0)), 0x201, u32(4))},
		"unknown tfhd flag":   {moof(mkFullBox("tfhd", 0, 0x030000, u32(1)), 0x301, u32(1024), u32(4))},
		"size mismatch":       {moof(plain, 0x301, u32(1024), u32(3))},
		"truncated run":       {moof(plain, 0x301, u32(1024))},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := joinFragments(testAudioChunks(t, ti, files...), ti); !errors.Is(err, errNotJoinable) {
				t.Fatalf("err = %v, want errNotJoinable", err)
			}
		})
	}
	video := ti
	video.Handler = "vide"
	if _, _, err := joinFragments(testAudioChunks(t, ti, testChunk(1, 0, 1024, 2, []byte("ab"))), video); !errors.Is(err, errNotJoinable) {
		t.Fatalf("video: err = %v, want errNotJoinable", err)
	}
}

func TestJoinFragmentsRejectsTruncatedMedia(t *testing.T) {
	ti, err := parseInit(testAudioInit(2, 48000))
	if err != nil {
		t.Fatal(err)
	}
	b := testChunk(1, 0, 1024, 2, []byte("abcd"))
	chunks := testAudioChunks(t, ti, b)
	if err := os.Truncate(chunks[0].path, int64(len(b)-1)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := joinFragments(chunks, ti); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want unexpected EOF", err)
	}
}

type audioPacket struct {
	pts, dur float64
	hash     string
}

func (e *realEnv) audioPackets(t *testing.T, name string, seg []byte) []audioPacket {
	t.Helper()
	file := e.writeTemp(t, name+".mp4", seg)
	out, err := mediaproc.CommandContext(t.Context(), 2*time.Minute, e.ffprobe, "-v", "error", "-select_streams", "a:0", "-show_data_hash", "md5",
		"-show_entries", "packet=pts_time,duration_time,data_hash", "-of", "csv=p=0", file).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", name, err)
	}
	var packets []audioPacket
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(strings.TrimSpace(line), ",")
		if len(f) < 3 {
			t.Fatalf("ffprobe packet %q", line)
		}
		pts, err1 := strconv.ParseFloat(f[0], 64)
		dur, err2 := strconv.ParseFloat(f[1], 64)
		if err1 != nil || err2 != nil {
			t.Fatalf("ffprobe packet %q", line)
		}
		packets = append(packets, audioPacket{pts, dur, f[2]})
	}
	return packets
}

func fragmentCount(t *testing.T, seg []byte) int {
	t.Helper()
	boxes, err := readBoxes(seg, 0, len(seg))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, b := range boxes {
		if b.typ == "moof" {
			n++
		}
	}
	return n
}

// Joined audio segments hold the packets and times of unjoined ones, with
// video copied or encoded, audio copied or encoded, and after a seek.
func TestIntegrationDASHJoinAudioFragments(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection())
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	for _, codec := range []string{"aac", "eac3"} {
		cmd := mediaproc.CommandContext(ctx, 2*time.Minute, e.ffmpeg,
			"-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24000/1001",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
			"-c:v", "libx264", "-preset", "ultrafast", "-x264-params", "keyint=48:min-keyint=48:scenecut=0",
			"-c:a", codec, "-ac", "2", "-b:a", "192k", "-t", "26", filepath.Join(e.dir, codec+".mkv"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("make fixture: %v: %s", err, out)
		}
	}
	remux := core.Decision{Kind: core.DecisionRemux, Container: ContainerFMP4, VideoCopy: true, AudioCodec: "aac", AudioChannels: 2, AudioStream: 1}
	copied := remux
	copied.AudioCopy, copied.AudioCodec = true, ""
	encoded := core.Decision{Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCodec: "h264", MaxHeight: 180, AudioCodec: "aac", AudioChannels: 2, AudioStream: 1}
	for _, tc := range []struct {
		name, source string
		decision     core.Decision
		offset       time.Duration
		first, last  int
	}{
		{"encoded video", "eac3.mkv", encoded, 0, 0, 4},
		{"encoded video after seek", "eac3.mkv", encoded, 11 * time.Second, 2, 4},
		{"copied video", "eac3.mkv", remux, 0, 0, 3},
		{"copied video after seek", "eac3.mkv", remux, 13 * time.Second, 2, 3},
		{"copied video and audio", "aac.mkv", copied, 0, 0, 3},
		{"copied video and audio after seek", "aac.mkv", copied, 13 * time.Second, 2, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info, err := e.m.Probe(ctx, e.url(tc.source))
			if err != nil {
				t.Fatal(err)
			}
			info.Keyframes = e.keyframeIndex(t, tc.source)
			id := strings.ReplaceAll(tc.name, " ", "-")
			start := func(join bool) core.DASHSession {
				sid := fmt.Sprintf("%s-%v", id, join)
				ds := startDASH(t, e.m, core.HLSRequest{SessionID: sid, InputURL: e.url(tc.source), Info: *info, Decision: tc.decision,
					PMSDASH: true, JoinAudioFragments: join, StartOffset: tc.offset})
				t.Cleanup(func() { e.m.Stop(sid) })
				return ds
			}
			plain, joined := start(false), start(true)
			for n := tc.first; n <= tc.last; n++ {
				was, now := dashGet(t, plain, 1, n), dashGet(t, joined, 1, n)
				if got := fragmentCount(t, was); got < 2 {
					t.Fatalf("segment %d: %d fragments unjoined; the fixture proves nothing", n, got)
				}
				if got := fragmentCount(t, now); got != 1 {
					t.Errorf("segment %d: %d fragments, want 1", n, got)
				}
				a := e.audioPackets(t, fmt.Sprintf("%s-was-%d", id, n), was)
				b := e.audioPackets(t, fmt.Sprintf("%s-now-%d", id, n), now)
				if len(a) != len(b) {
					t.Fatalf("segment %d: %d packets, want %d", n, len(b), len(a))
				}
				for i := range a {
					// One frame of tolerance covers priming at the very start.
					if a[i].hash != b[i].hash || math.Abs(a[i].pts-b[i].pts) > 0.033 || b[i].dur <= 0 {
						t.Fatalf("segment %d packet %d: %+v, want %+v", n, i, b[i], a[i])
					}
					if n > 0 && math.Abs(a[i].pts-b[i].pts) > 0.0015 {
						t.Fatalf("segment %d packet %d moved from %.4f to %.4f", n, i, a[i].pts, b[i].pts)
					}
				}
				// Video is never rewritten.
				if n == tc.first && !bytes.Equal(dashGet(t, plain, 0, n), dashGet(t, joined, 0, n)) && tc.decision.VideoCopy {
					t.Error("copied video segment changed")
				}
			}
		})
	}
}
