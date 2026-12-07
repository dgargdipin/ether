package stream

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
)

// TestCompositeRendersVideoAtDeviceSizes encodes a real 1080p clip under the
// transparent 1920x1080 BD-J canvas at phone and tablet output sizes. Scaling
// the canvas to a size that is not exactly 16:9 used to give the overlay a
// non-square sample aspect, the overlay filter then produced an odd-width frame
// that libx264 refused, and the encoder fell back to overlay-only output: every
// iPad frame was black. The clip's video starts 0.18s after its audio, like a
// disc clip, so the first part must also stay within PART-TARGET.
func TestCompositeRendersVideoAtDeviceSizes(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	dir := t.TempDir()
	out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error",
		"-itsoffset", "0.18", "-f", "lavfi", "-i", "testsrc2=s=1920x1080:r=24000/1001:d=4",
		"-f", "lavfi", "-i", "sine=f=440:d=4",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "24",
		"-c:a", "ac3", "-f", "mpegts", filepath.Join(dir, "clip.m2ts")).CombinedOutput()
	if err != nil {
		t.Fatalf("generate clip: %v: %s", err, out)
	}
	clips := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer clips.Close()

	for _, vp := range []disc.Viewport{
		{Width: 1366, Height: 1024}, // iPad landscape
		{Width: 1024, Height: 1366}, // iPad portrait
		{Width: 844, Height: 390},   // phone landscape
		{Width: 390, Height: 844},   // phone portrait
	} {
		w, h := negotiateStreamSize(vp)
		t.Run(fmt.Sprintf("%dx%d", vp.Width, vp.Height), func(t *testing.T) {
			canvas := NewCanvas(defaultCanvasWidth, defaultCanvasHeight)
			buf := newLiveHLSBuffer(250*time.Millisecond, 2, 12)
			defer buf.Close()
			enc := newEncoderPipeline(ctx, encoderConfig{
				FFmpegPath: ffmpeg, HWAccel: "none", OutWidth: w, OutHeight: h,
				FPS: 24, PartDuration: 250 * time.Millisecond,
			}, canvas, buf, newLatencyTracker())
			defer enc.Close()
			if err := enc.SetVideo(videoSpec{URL: clips.URL + "/clip.m2ts"}); err != nil {
				t.Fatal(err)
			}
			if err := enc.Start(); err != nil {
				t.Fatal(err)
			}
			readyCtx, readyCancel := context.WithTimeout(ctx, 20*time.Second)
			defer readyCancel()
			if err := buf.WaitReady(readyCtx); err != nil {
				t.Fatalf("stream never became ready: %v", err)
			}

			buf.mu.Lock()
			init := buf.inits[buf.segments[0].InitVersion]
			var media []byte
			for _, seg := range buf.segments {
				if seg.InitVersion != buf.segments[0].InitVersion {
					break
				}
				media = append(media, seg.Data...)
				for _, p := range seg.Parts {
					if p.Duration > buf.partTarget {
						t.Errorf("part %d-%d is %v, over the %v PART-TARGET", p.MSN, p.Index, p.Duration, buf.partTarget)
					}
				}
			}
			buf.mu.Unlock()

			dec := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error",
				"-i", "pipe:0", "-vf", "select='not(mod(n\\,12))'", "-fps_mode", "passthrough",
				"-f", "rawvideo", "-pix_fmt", "gray", "pipe:1")
			dec.Stdin = bytes.NewReader(append(init, media...))
			var stderr bytes.Buffer
			dec.Stderr = &stderr
			luma, err := dec.Output()
			if err != nil {
				t.Fatalf("decode output: %v: %s", err, stderr.String())
			}
			frame := w * h
			if len(luma) < frame || len(luma)%frame != 0 {
				t.Fatalf("decoded %d bytes, want whole %dx%d frames (encoder fell back to another size?)", len(luma), w, h)
			}
			for i := 0; i < len(luma)/frame; i++ {
				var sum int
				for _, y := range luma[i*frame : (i+1)*frame] {
					sum += int(y)
				}
				if mean := sum / frame; mean < 40 {
					t.Fatalf("sampled frame %d at %dx%d has mean luma %d: black instead of the clip", i, w, h, mean)
				}
			}
		})
	}
}

// initTrack describes one track of an fMP4 init segment.
type initTrack struct {
	ID         uint32
	Handler    string
	Codec      string
	Timescale  uint32
	Channels   uint16
	SampleRate uint32
}

func parseInitTracks(t *testing.T, init []byte) []initTrack {
	t.Helper()
	moov, ok := findChildBox(init, "moov")
	if !ok {
		t.Fatal("init has no moov")
	}
	child := func(b []byte, path ...string) []byte {
		for _, typ := range path {
			bx, ok := findChildBox(b, typ)
			if !ok {
				t.Fatalf("init missing %s", typ)
			}
			b = b[bx.start+bx.hdr : bx.end]
		}
		return b
	}
	var tracks []initTrack
	moovBody := init[moov.start+moov.hdr : moov.end]
	for _, bx := range scanBoxes(moovBody) {
		if bx.typ != "trak" {
			continue
		}
		trak := moovBody[bx.start+bx.hdr : bx.end]
		var tr initTrack
		tkhd := child(trak, "tkhd")
		if tkhd[0] == 1 {
			tr.ID = binary.BigEndian.Uint32(tkhd[20:24])
		} else {
			tr.ID = binary.BigEndian.Uint32(tkhd[12:16])
		}
		mdhd := child(trak, "mdia", "mdhd")
		if mdhd[0] == 1 {
			tr.Timescale = binary.BigEndian.Uint32(mdhd[20:24])
		} else {
			tr.Timescale = binary.BigEndian.Uint32(mdhd[12:16])
		}
		tr.Handler = string(child(trak, "mdia", "hdlr")[8:12])
		stsd := child(trak, "mdia", "minf", "stbl", "stsd")
		if n := binary.BigEndian.Uint32(stsd[4:8]); n != 1 {
			t.Fatalf("track %d has %d sample entries", tr.ID, n)
		}
		tr.Codec = string(stsd[12:16])
		if tr.Handler == "soun" {
			entry := stsd[16:]
			tr.Channels = binary.BigEndian.Uint16(entry[16:18])
			tr.SampleRate = binary.BigEndian.Uint32(entry[24:28]) >> 16
		}
		tracks = append(tracks, tr)
	}
	return tracks
}

// TestEveryEncoderRunHasOneVideoAndOneStereoAudioTrack encodes the three kinds
// of BD-J menu run: overlay only, a clip with audio and a clip without audio.
// Each run starts behind a discontinuity with a new init segment, and AVPlayer
// rejects fMP4 whose track set changes across discontinuities, so every init
// must hold the same single H.264 track and single AAC stereo track (Zootopia 2
// opened on a video-only init, then switched to video + audio).
func TestEveryEncoderRunHasOneVideoAndOneStereoAudioTrack(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	gen := func(withAudio bool) []byte {
		args := []string{"-hide_banner", "-loglevel", "error",
			"-itsoffset", "0.18", "-f", "lavfi", "-i", "testsrc2=s=640x360:r=24000/1001:d=4"}
		if withAudio {
			args = append(args, "-f", "lavfi", "-i", "sine=f=440:d=4", "-c:a", "ac3")
		}
		args = append(args, "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "24",
			"-f", "mpegts", "-mpegts_m2ts_mode", "1", "pipe:1")
		out, err := exec.CommandContext(ctx, ffmpeg, args...).Output()
		if err != nil {
			t.Fatalf("generate clip (audio=%v): %v", withAudio, err)
		}
		return out
	}
	mpls := func(clip string) []byte {
		return buildTestMPLS([]struct {
			clip string
			secs float64
		}{{clip: clip, secs: 4}})
	}
	src := &memSource{files: map[string][]byte{
		"BDMV/PLAYLIST/00001.mpls": mpls("00001"),
		"BDMV/STREAM/00001.m2ts":   gen(true),
		"BDMV/PLAYLIST/00002.mpls": mpls("00002"),
		"BDMV/STREAM/00002.m2ts":   gen(false),
	}}

	var want []initTrack
	for _, tc := range []struct {
		name     string
		playlist int // 0 = overlay only
		audio    bool
	}{
		{name: "overlay only"},
		{name: "clip with audio", playlist: 1, audio: true},
		{name: "clip without audio", playlist: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var v videoSpec
			if tc.playlist > 0 {
				info, err := ProbePlaylist(ctx, src, tc.playlist)
				if err != nil {
					t.Fatal(err)
				}
				feeder, err := startPlaylistFeeder(ctx, src, info, true)
				if err != nil {
					t.Fatal(err)
				}
				defer feeder.Close()
				v = feeder.Video()
				if v.Audio != tc.audio {
					t.Fatalf("feeder found audio = %v, want %v", v.Audio, tc.audio)
				}
			}

			canvas := NewCanvas(defaultCanvasWidth, defaultCanvasHeight)
			buf := newLiveHLSBuffer(250*time.Millisecond, 2, 12)
			defer buf.Close()
			enc := newEncoderPipeline(ctx, encoderConfig{
				FFmpegPath: ffmpeg, HWAccel: "none", OutWidth: 640, OutHeight: 360,
				FPS: 24, PartDuration: 250 * time.Millisecond,
			}, canvas, buf, newLatencyTracker())
			defer enc.Close()
			if err := enc.SetVideo(v); err != nil {
				t.Fatal(err)
			}
			if err := enc.Start(); err != nil {
				t.Fatal(err)
			}
			readyCtx, readyCancel := context.WithTimeout(ctx, 20*time.Second)
			defer readyCancel()
			if err := buf.WaitReady(readyCtx); err != nil {
				t.Fatalf("stream never became ready: %v (encoder error: %v)", err, enc.LastError())
			}

			buf.mu.Lock()
			initVer := buf.segments[0].InitVersion
			init := buf.inits[initVer]
			var media []byte
			for _, seg := range buf.segments {
				if seg.InitVersion != initVer {
					break
				}
				media = append(media, seg.Data...)
				for _, p := range seg.Parts {
					if p.Duration > buf.partTarget {
						t.Errorf("part %d-%d is %v, over the %v PART-TARGET", p.MSN, p.Index, p.Duration, buf.partTarget)
					}
					// Audio must arrive with its video, not seconds later.
					if n := fragmentTracks(p.Data); n != 2 {
						t.Errorf("part %d-%d carries %d tracks, want video and audio", p.MSN, p.Index, n)
					}
				}
			}
			buf.mu.Unlock()
			if initVer != 1 {
				t.Fatalf("run restarted (init %d): the first encoder run failed", initVer)
			}

			tracks := parseInitTracks(t, init)
			if len(tracks) != 2 || tracks[0].Handler != "vide" || tracks[0].Codec != "avc1" ||
				tracks[1].Handler != "soun" || tracks[1].Codec != "mp4a" ||
				tracks[1].Channels != 2 || tracks[1].SampleRate != 48000 {
				t.Fatalf("init tracks = %+v, want one avc1 video track then one 2-channel 48 kHz mp4a track", tracks)
			}
			if want == nil {
				want = tracks
			} else if !slices.Equal(tracks, want) {
				t.Fatalf("init tracks = %+v, want %+v as in the overlay-only run", tracks, want)
			}

			// The clip's own audio is mapped when it has some; otherwise the
			// track is silence.
			dec := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error",
				"-i", "pipe:0", "-map", "0:a", "-f", "s16le", "-ac", "1", "pipe:1")
			dec.Stdin = bytes.NewReader(append(slices.Clone(init), media...))
			var stderr bytes.Buffer
			dec.Stderr = &stderr
			pcm, err := dec.Output()
			if err != nil {
				t.Fatalf("decode audio: %v: %s", err, stderr.String())
			}
			if len(pcm) < 2*48000/2 {
				t.Fatalf("decoded %d bytes of audio, want at least 0.5 s", len(pcm))
			}
			var peak int
			for i := 0; i+1 < len(pcm); i += 2 {
				peak = max(peak, abs(int(int16(binary.LittleEndian.Uint16(pcm[i:])))))
			}
			if heard := peak > 1000; heard != tc.audio {
				t.Fatalf("audio peak %d: clip audio heard = %v, want %v", peak, heard, tc.audio)
			}
		})
	}
}

// fragmentTracks counts the track fragments (traf) in a moof+mdat fragment.
func fragmentTracks(frag []byte) int {
	moof, ok := findChildBox(frag, "moof")
	if !ok {
		return 0
	}
	n := 0
	for _, bx := range scanBoxes(frag[moof.start+moof.hdr : moof.end]) {
		if bx.typ == "traf" {
			n++
		}
	}
	return n
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func TestWarmSamePlaylistPopupRendersPausedFeature(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	// The first second is black. The cursor is on white, followed by black
	// again, so decoding two seconds distinguishes a seek and a held frame.
	clip, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=black:s=320x180:r=24:d=5,drawbox=color=white:t=fill:enable='between(t,1,2)'",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "24", "-mpegts_copyts", "1",
		"-mpegts_m2ts_mode", "1", "-f", "mpegts", "pipe:1").Output()
	if err != nil {
		t.Fatalf("generate clip: %v", err)
	}
	source := &memSource{files: map[string][]byte{
		"BDMV/PLAYLIST/00000.mpls": buildTestMPLS([]struct {
			clip string
			secs float64
		}{{"00001", 4}}),
		"BDMV/STREAM/00001.m2ts": clip,
	}}
	fake := &warmMenuFake{popupDraws: true}
	s, err := NewSession(disc.Disc{
		Format: disc.BDJ, Context: ctx, Source: source,
		Playback: func(context.Context, disc.PlaybackTarget) (disc.PlaybackPlan, error) {
			return disc.PlaybackPlan{"sessionId": "feature"}, nil
		},
	}, fake, WithEncoderDisabled(true), WithPlaySwitchDebounce(0))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	fake.popupFeed = s
	s.encoder = newEncoderPipeline(ctx, encoderConfig{
		FFmpegPath: ffmpeg, HWAccel: "none", OutWidth: 320, OutHeight: 180,
		FPS: 24, PartDuration: 250 * time.Millisecond, BitrateKbps: 500,
	}, s.canvas, s.hls, s.metrics)

	for _, ev := range []MediaEvent{
		{Kind: MediaEventPlaylist, Playlist: -1},
		{Kind: MediaEventPlaylist, Playlist: 0, MainFeature: true, PopupAvailable: true},
	} {
		if err := s.PushMediaEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	if state, err := s.Advance(ctx); err != nil || state.Mode != disc.Play {
		t.Fatalf("handoff state = %s, error = %v", state.Mode, err)
	}
	if err := s.PushMediaEvent(ctx, MediaEvent{Kind: MediaEventTime, Playlist: 0, PositionSeconds: 0.5}); err != nil {
		t.Fatal(err)
	}
	state, err := s.HandleInput(ctx, disc.DiscInput{Action: "key", Key: "back"})
	if err != nil || state.Mode != disc.Stream || !s.canvas.Visible() {
		t.Fatalf("popup state = %s, visible = %t, error = %v", state.Mode, s.canvas.Visible(), err)
	}
	s.encoder.mu.Lock()
	video := s.encoder.video
	s.encoder.mu.Unlock()
	if video.URL == "" || !video.Still || video.StillPTS != 1.5 {
		t.Fatalf("popup compositor source = %+v", video)
	}

	// Read four completed half-second segments from the real compositor.
	s.hls.mu.Lock()
	for len(s.hls.segments) < 4 {
		published := s.hls.notifyCh
		s.hls.mu.Unlock()
		select {
		case <-published:
		case <-ctx.Done():
			t.Fatalf("popup compositor did not publish four segments: %v", s.encoder.LastError())
		}
		s.hls.mu.Lock()
	}
	media := bytes.Clone(s.hls.inits[s.hls.segments[0].InitVersion])
	for _, seg := range s.hls.segments[:4] {
		media = append(media, seg.Data...)
	}
	s.hls.mu.Unlock()
	decode := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error",
		"-i", "pipe:0", "-vf", "crop=1:1:160:40:exact=1", "-pix_fmt", "gray", "-f", "rawvideo", "pipe:1")
	decode.Stdin = bytes.NewReader(media)
	luma, err := decode.Output()
	if err != nil {
		t.Fatalf("decode popup: %v", err)
	}
	if len(luma) < 36 {
		t.Fatalf("decoded %d frames, want at least 36", len(luma))
	}
	for i, y := range luma {
		if y < 220 {
			t.Fatalf("frame %d: luma %d, want feature frame held at the cursor", i, y)
		}
	}
}
