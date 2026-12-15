package playback

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// previewHashRunner runs commands for real and hashes the first video packet
// of every keyframe the seek preview copies, before the clips are removed.
type previewHashRunner struct {
	transcode.ExecRunner
	ffprobe string
	mu      sync.Mutex
	copied  []string
}

func (r *previewHashRunner) Run(ctx context.Context, cmd transcode.Command) error {
	err := r.ExecRunner.Run(ctx, cmd)
	for i := 0; i+2 < len(cmd.Args); i++ {
		if cmd.Args[i] != "-f" || cmd.Args[i+1] != "matroska" || !strings.HasPrefix(filepath.Base(cmd.Args[i+2]), "keyframe-") {
			continue
		}
		packets, probeErr := previewPackets(r.ffprobe, cmd.Args[i+2])
		r.mu.Lock()
		if probeErr == nil && len(packets) > 0 {
			r.copied = append(r.copied, packets[0].hash)
		} else {
			r.copied = append(r.copied, "")
		}
		r.mu.Unlock()
	}
	return err
}

func (r *previewHashRunner) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.copied...)
}

type previewPacket struct {
	pts  time.Duration
	hash string
}

func previewPackets(ffprobe, path string) ([]previewPacket, error) {
	out, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v:0", "-show_data_hash", "MD5",
		"-show_entries", "packet=pts_time,data_hash", "-of", "json", path).Output()
	if err != nil {
		return nil, err
	}
	var doc struct {
		Packets []struct {
			PTS  string `json:"pts_time"`
			Hash string `json:"data_hash"`
		} `json:"packets"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, err
	}
	var packets []previewPacket
	for _, p := range doc.Packets {
		seconds, _ := strconv.ParseFloat(p.PTS, 64)
		packets = append(packets, previewPacket{pts: time.Duration(seconds * float64(time.Second)).Round(time.Millisecond), hash: p.Hash})
	}
	return packets, nil
}

// Seek previews driven by the production container index reader: every
// slot must copy the frame at the last indexed point at or before it.
//
// A fragmented MP4's segment index lists segments, not keyframes: on
// intra-only video every frame is a keyframe, so a preview must copy the
// frame at the indexed time, not one a little past it. Intra-only Matroska
// keeps one cue per cluster, so adjacent cues can be 125 ms apart; with no
// frame reordering ffmpeg does not shift the seek, and seeking past the cue
// would copy a later frame.
func TestSeekPreviewProductionIndex(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (-short)")
	}
	ffmpeg, err1 := exec.LookPath("ffmpeg")
	ffprobe, err2 := exec.LookPath("ffprobe")
	if err1 != nil || err2 != nil {
		t.Skip("ffmpeg/ffprobe not installed")
	}
	for _, c := range []struct {
		name   string
		source core.KeyframeIndexSource
		args   []string
	}{
		{"fragmented.mp4", core.KeyframeIndexMP4SIDX, []string{"-c:v", "libx264", "-preset", "veryfast", "-g", "1",
			"-movflags", "+empty_moov+default_base_moof+global_sidx", "-frag_duration", "2000000"}},
		{"mjpeg.mkv", core.KeyframeIndexMKVCues, []string{"-c:v", "mjpeg", "-q:v", "8"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), c.name)
			gen := append([]string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y",
				"-f", "lavfi", "-i", "testsrc2=size=64x48:rate=24", "-t", "6"}, c.args...)
			if out, err := exec.Command(ffmpeg, append(gen, path)...).CombinedOutput(); err != nil {
				t.Fatalf("generate %s: %v: %s", c.name, err, out)
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			st, err := f.Stat()
			if err != nil {
				t.Fatal(err)
			}
			points, source := containerIndexWithSource(context.Background(), f, st.Size())
			if source != c.source || len(points) < 3 {
				t.Fatalf("index source %q with %d points, want %q", source, len(points), c.source)
			}
			// As playback probes: natively, else with ffprobe.
			info, err := transcode.ProbeSource(context.Background(), f, st.Size())
			if err != nil {
				probed, err := exec.Command(ffprobe, "-v", "error", "-print_format", "json", "-show_format", "-show_streams", path).Output()
				if err != nil {
					t.Fatal(err)
				}
				if info, err = transcode.ParseProbe(probed); err != nil {
					t.Fatal(err)
				}
			}
			packets, err := previewPackets(ffprobe, path)
			if err != nil {
				t.Fatal(err)
			}
			hashAt := map[time.Duration]string{}
			for _, pk := range packets {
				if _, seen := hashAt[pk.pts]; !seen {
					hashAt[pk.pts] = pk.hash
				}
			}
			const slots = 5 // 0 to 4 s
			var want []string
			for slot := range slots {
				at := time.Duration(slot) * time.Second
				var key time.Duration = -1
				for _, p := range points {
					if p.Time <= at {
						key = p.Time.Round(time.Millisecond)
					}
				}
				hash, ok := hashAt[key]
				if !ok {
					t.Fatalf("slot %v: no source packet at the indexed point %v", at, key)
				}
				want = append(want, hash)
			}

			runner := &previewHashRunner{ffprobe: ffprobe}
			thumbs := transcode.NewThumbnails(transcode.ThumbOptions{Runner: runner, FFmpeg: ffmpeg, OnDemand: true, Interval: time.Second,
				Logger: slog.New(slog.DiscardHandler)})
			t.Cleanup(func() { _ = thumbs.Close() })
			info.Keyframes, info.KeyframesSource = keyframesOf(points), source
			thumbs.RequestTrickplay(context.Background(), core.TrickplaySource{ReleaseID: c.name, InputURL: path,
				Request: &core.TrickplayRequest{Start: 0, Slots: slots}, Info: *info})
			deadline := time.Now().Add(60 * time.Second)
			for len(runner.snapshot()) < slots && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			copied := runner.snapshot()
			if len(copied) != slots {
				t.Fatalf("copied %d keyframes, want %d", len(copied), slots)
			}
			// Each slot's indexed frame, copied once per slot.
			if !slices.Equal(copied, want) {
				t.Errorf("copied frames %v, want the indexed frames %v (slot by slot)", framesAt(packets, copied), framesAt(packets, want))
			}
		})
	}
}

// framesAt names each hash by the first source packet that has it.
func framesAt(packets []previewPacket, hashes []string) []string {
	var out []string
	for _, h := range hashes {
		name := "not a source packet"
		for _, pk := range packets {
			if pk.hash == h {
				name = pk.pts.String()
				break
			}
		}
		out = append(out, name)
	}
	return out
}
