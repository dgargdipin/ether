package livetv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// TestOwnedRelayFirstSegmentMediaStartsAtWindowStart is the invariant an MSE
// player relies on: the media time of every segment an owned relay publishes
// is its playlist position, the plan's windowStartSeconds for the first one.
// The fixture's audio rendition claims the video's program date-time but its
// media starts one segment later, so ffmpeg's first cut has no audio and the
// relay drops it; the segment published first then began 2 s into the media.
func TestOwnedRelayFirstSegmentMediaStartsAtWindowStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the relay writes its init segment after the playlist on Windows runners")
	}
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	ffprobePath, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not available")
	}
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command(ffmpegPath, append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg %v: %v\n%s", args, err, out)
		}
	}
	cmaf := func(prefix string) []string {
		return []string{"-f", "hls", "-hls_time", "2", "-hls_list_size", "0", "-hls_segment_type", "fmp4",
			"-hls_fmp4_init_filename", prefix + "_init.mp4", "-hls_segment_filename", filepath.Join(dir, prefix+"_%03d.m4s"), filepath.Join(dir, prefix+".m3u8")}
	}
	run(append([]string{"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30:duration=16",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "60", "-keyint_min", "60", "-sc_threshold", "0", "-pix_fmt", "yuv420p"}, cmaf("v")...)...)
	run(append([]string{"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=14",
		"-af", "asetpts=PTS+2.0/TB", "-c:a", "aac", "-b:a", "96k"}, cmaf("a")...)...)

	t0 := time.Date(2026, 11, 24, 13, 0, 0, 0, time.UTC)
	media := func(prefix string, count int) string {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:100\n")
		fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"/%s_init.mp4\"\n", prefix)
		for i := range count {
			// Both renditions claim the same wall clock, as the provider's did.
			fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:2.000,\n/%s_%03d.m4s\n", t0.Add(time.Duration(2*i)*time.Second).Format("2006-01-02T15:04:05.000Z"), prefix, i)
		}
		return b.String()
	}
	master := "#EXTM3U\n#EXT-X-VERSION:7\n" +
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Main",DEFAULT=YES,AUTOSELECT=YES,URI="/audio.m3u8"` + "\n" +
		`#EXT-X-STREAM-INF:BANDWIDTH=1500000,RESOLUTION=320x180,CODECS="avc1.42c015,mp4a.40.2",AUDIO="aud"` + "\n/video.m3u8\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			_, _ = io.WriteString(w, master)
		case "/video.m3u8":
			_, _ = io.WriteString(w, media("v", 7))
		case "/audio.m3u8":
			_, _ = io.WriteString(w, media("a", 6))
		default:
			b, err := os.ReadFile(filepath.Join(dir, filepath.Base(r.URL.Path)))
			if err != nil {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(b)
		}
	}))
	defer up.Close()

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&syncWriter{mu: &logMu, w: &logBuf}, nil))
	tm, err := transcode.New(config.Transcode{FFmpegPath: ffmpegPath, FFprobePath: ffprobePath, TempDir: filepath.Join(t.TempDir(), "hls")},
		slog.New(slog.NewTextHandler(io.Discard, nil)), transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	defer tm.Close()
	s := testService(t, Options{HTTPClient: up.Client(), Transcoder: tm, Logger: logger})
	u := &core.User{ID: 1, Username: "viewer", StreamLimit: 2}
	caps := core.ClientCaps{Product: "Vela", Protocol: "vela", Platform: "web", ClientID: "vela-origin-test",
		VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, HLSContainers: []string{"fmp4"}, MaxHeight: 1080}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	info, err := s.TuneDirectStream(ctx, u, DirectStream{ID: "directory:origin", Title: "Origin", URL: up.URL + "/master.m3u8"}, caps, "sess-origin")
	if err != nil {
		t.Fatalf("TuneDirectStream: %v", err)
	}
	defer func() { _ = s.Stop(context.Background(), info.ID, u) }()
	rec := httptest.NewRecorder()
	s.ServePlaylist(rec, httptest.NewRequest(http.MethodGet, "/index.m3u8", nil).WithContext(ctx), info.ID, u)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "#EXT-X-MAP") {
		t.Fatalf("playlist status=%d body=%q", rec.Code, rec.Body.String())
	}

	window, err := s.LiveWindow(ctx, info.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	tl := s.sessions[info.ID].owned.tl
	s.mu.Unlock()
	tl.mu.Lock()
	segs := append([]*ownedSegment(nil), tl.window...)
	tl.mu.Unlock()
	if len(segs) == 0 || segs[0].seq != window.Anchor.MediaSequence {
		t.Fatalf("window does not open on the anchor's segment %d", window.Anchor.MediaSequence)
	}
	// Whether ffmpeg's first cut is the unaligned one depends on its HLS
	// demuxer: the pinned 8.1 build cuts 2 s of video with no audio, which the
	// relay drops; 9.x aligns the renditions itself. Either way the segment the
	// relay published first must open with both tracks together.
	if init, ok := tl.resource(segs[0].mapRes); ok {
		if a := fmp4OpeningAVAlignment(init.data, segs[0].data); !a.known || !a.hasVideo || !a.hasAudio || !a.videoKeyOpen || a.skew > openingAVSkewLimit {
			logMu.Lock()
			logs := logBuf.String()
			logMu.Unlock()
			t.Fatalf("relay published an unaligned opening segment %+v; logs:\n%s", a, logs)
		}
	}
	for i, seg := range segs {
		init, ok := tl.resource(seg.mapRes)
		if !ok {
			t.Fatalf("segment %d: init %q missing", seg.seq, seg.mapRes)
		}
		start, ok := mp4SegmentStartSeconds(init.data, seg.data)
		if !ok {
			t.Fatalf("segment %d has no decode time", seg.seq)
		}
		want := seg.start.Seconds()
		if i == 0 {
			want = window.Anchor.WindowStartSeconds
		}
		if math.Abs(start-want) > 0.05 {
			t.Fatalf("segment %d starts its media at %.3fs, its playlist position is %.3fs", seg.seq, start, want)
		}
	}
}

// fileRelayOrigin feeds real FFmpeg cuts to the owned relay one update at a time.
type fileRelayOrigin struct {
	dir      string
	playlist []byte
}

func (o *fileRelayOrigin) media(context.Context) ([]byte, *url.URL, error) {
	return o.playlist, nil, nil
}

func (o *fileRelayOrigin) get(_ context.Context, uri string, _, _ int64) ([]byte, error) {
	return os.ReadFile(filepath.Join(o.dir, filepath.Base(uri)))
}

func (*fileRelayOrigin) label() string { return "FFmpeg copy fixture" }

// fixtureCopySession supplies completed copy cuts through the same interface
// the live replacement encoder uses for its retained muxer.
type fixtureCopySession struct {
	core.HLSSession
	origin *fileRelayOrigin
}

func (*fixtureCopySession) Close() error { return nil }

func (f *fixtureCopySession) ServePlaylist(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write(f.origin.playlist)
}

func (f *fixtureCopySession) ServeSegment(w http.ResponseWriter, r *http.Request, _ int) {
	data, err := f.origin.get(r.Context(), r.URL.Path, 0, 0)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write(data)
}

func TestOwnedRelayLongGOPCopyTarget(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(t.Context(), ffmpeg, append([]string{"-hide_banner", "-loglevel", "error"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg: %v\n%s", err, out)
		}
	}
	source := filepath.Join(dir, "source.ts")
	run("-f", "lavfi", "-i", "testsrc2=size=160x90:rate=10:duration=14",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "100", "-sc_threshold", "0",
		"-force_key_frames", "0,2,4,6,10", "-f", "mpegts", source)
	manifest := filepath.Join(dir, "copy.m3u8")
	run("-i", source, "-c", "copy", "-f", "hls", "-hls_time", "2", "-hls_list_size", "0", "-hls_flags", "omit_endlist", "-hls_segment_filename", filepath.Join(dir, "%05d.ts"), manifest)
	full, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	opening, _, ok := strings.Cut(string(full), "#EXTINF:4.")
	if !ok {
		t.Fatalf("fixture has no long copy cut:\n%s", full)
	}
	// The producer first sees three 2 s cuts, followed by indivisible 4 s
	// cuts. Feed the actual upstream TS bytes to the same scanner used by
	// the relay's input tap so the opening can use the buffered cadence.
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	ts := newTSSplicer()
	ts.feed(data, nil, 0)

	for _, tc := range []struct {
		name         string
		cadence      time.Duration
		wantTarget   int
		wantLongCuts int
	}{
		{"measured cadence", ts.cadence(), 4, 2},
		{"unexpected cadence change", 0, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			s := &Service{o: Options{Logger: log, Now: time.Now}}
			ss := &session{ctx: t.Context(), info: SessionInfo{ID: "long-gop"}}
			g := &inputGrant{ctx: t.Context()}
			g.snap.Store(&healthSnap{h: UpstreamHealth{Kind: "ts", copyCadence: tc.cadence}})
			s.inputRelay.health.Store(ss, g)
			info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}
			dec := core.Decision{Container: transcode.ContainerMPEGTS, VideoCopy: true}
			p := s.newRelayProducer(ss, info, core.ClientCaps{}, dec, 2*time.Second)
			clock := time.Unix(1_000_000, 0)
			p.tl.now = func() time.Time { return clock }
			p.tl.slates = nil
			origin := &fileRelayOrigin{dir: dir, playlist: []byte(opening)}
			p.ingest.origin = origin
			if progress, err := p.ingest.step(t.Context()); err != nil || !progress {
				t.Fatalf("opening ingest made progress=%v, error=%v", progress, err)
			}
			target, segs := parseOwned(t, []byte(renderOwnedPlaylist(p.tl)))
			if target != tc.wantTarget || len(segs) != browserOpeningSegments {
				t.Fatalf("opening playlist target=%d cuts=%d, want target=%d cuts=%d", target, len(segs), tc.wantTarget, browserOpeningSegments)
			}
			origin.playlist = full
			progress, err := p.ingest.step(t.Context())
			var overlong *overlongRelayCut
			if tc.wantLongCuts == 0 {
				if progress || !errors.As(err, &overlong) || overlong.segment.msn != 3 {
					t.Fatalf("expected whole cut 3 to trigger the fallback, progress=%v error=%v", progress, err)
				}
				if p.ingest.gapNext || p.ingest.lastMSN != 2 {
					t.Fatal("copy ingest skipped over the cut reserved for the fallback")
				}
				input := &relayCopyInput{opening: overlong}
				w := httptest.NewRecorder()
				input.serve(w, httptest.NewRequest(http.MethodGet, "/index.m3u8", nil), "index.m3u8")
				_, queued := parseOwned(t, w.Body.Bytes())
				if len(queued) != 2 || queued[0].seq != 3 || queued[0].dur != 4 || queued[1].dur != 4 {
					t.Fatalf("fallback should start at the complete rejected cut and keep the following cut:\n%s", w.Body.String())
				}
				w = httptest.NewRecorder()
				input.serve(w, httptest.NewRequest(http.MethodGet, "/"+overlong.segment.uri, nil), overlong.segment.uri)
				if w.Code != http.StatusOK || len(w.Body.Bytes()) == 0 || !bytes.Equal(w.Body.Bytes(), overlong.data) {
					t.Fatal("fallback lost the rejected cut's media bytes")
				}
				verifyRelayCopyFallback(t, ffmpeg, s, p, ss, g, origin, overlong)

			} else if err != nil || !progress {
				t.Fatalf("measured cadence must stay in copy mode, progress=%v error=%v", progress, err)
			}
			for until := clock.Add(10 * time.Second); clock.Before(until); {
				clock = clock.Add(ownedTick)
				p.tl.mu.Lock()
				p.tl.tickLocked(clock)
				p.tl.mu.Unlock()
			}

			nextTarget, segs := parseOwned(t, []byte(renderOwnedPlaylist(p.tl)))
			if nextTarget != target {
				t.Fatalf("target changed from %d to %d", target, nextTarget)
			}
			longCuts := 0
			for _, seg := range segs {
				if math.Round(seg.dur) > float64(target) {
					t.Errorf("published EXTINF %.3f exceeds target %d", seg.dur, target)
				}
				if seg.dur == 4 {
					longCuts++
				}
			}
			if longCuts != tc.wantLongCuts {
				t.Errorf("published %d long copy cuts, want %d", longCuts, tc.wantLongCuts)
			}
		})
	}
}

func verifyRelayCopyFallback(t *testing.T, ffmpeg string, s *Service, p *relayProducer, ss *session, g *inputGrant, origin *fileRelayOrigin, cut *overlongRelayCut) {
	t.Helper()
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not available")
	}
	tm, err := transcode.New(config.Transcode{FFmpegPath: ffmpeg, FFprobePath: ffprobe, TempDir: t.TempDir()}, p.log, transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	defer tm.Close()
	s.setTranscoder(tm)
	srv := httptest.NewServer(http.HandlerFunc(s.serveInputRelay))
	defer srv.Close()
	g.token, g.resources = "cut-fixture", map[string]*relayResource{"0": {name: "input.ts"}}
	s.inputRelay.host = strings.TrimPrefix(srv.URL, "http://")
	s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
	s.inputRelay.grants = map[[32]byte]*inputGrant{tokenKey(g.token): g}
	p.caps = core.ClientCaps{VideoCodecs: []string{"h264"}, HLSContainers: []string{"mpegts"}}
	origin.playlist = append(append([]byte(nil), origin.playlist...), "#EXT-X-ENDLIST\n"...)
	// The finite fixture lets the new encoder complete all cuts.
	cut.playlist.ended = true
	p.hls, p.cancel = &fixtureCopySession{origin: origin}, func() {}
	p.ingest.origin = &localRelayOrigin{hls: p.hls, name: "copy-fixture"}
	defer p.close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if !p.reencodeFromCut(ctx, cut) {
		t.Fatal("could not start the replacement encoder")
	}
	const wantCut = time.Second
	if !p.escalated || p.dec.VideoCopy || p.cut != wantCut {
		t.Fatalf("expected a re-encode with a fixed %v GOP, got escalated=%v videoCopy=%v cut=%v", wantCut, p.escalated, p.dec.VideoCopy, p.cut)
	}
	for sleepCtx(ctx, 50*time.Millisecond) {
		body, _, err := p.ingest.origin.media(ctx)
		if err != nil {
			t.Fatal(err)
		}
		m, ok := parseMediaPlaylist(body, nil)
		if !ok || !m.ended {
			continue
		}
		var duration time.Duration
		for _, seg := range m.segments {
			if seg.dur != wantCut {
				t.Fatalf("fallback cut %d lasts %v, want %v", seg.msn, seg.dur, wantCut)
			}
			duration += seg.dur
		}
		if len(m.segments) != 8 || duration != 8*time.Second {
			t.Fatalf("fallback produced %d cuts totaling %v, want eight cuts totaling eight seconds", len(m.segments), duration)
		}
		return
	}
	t.Fatal("replacement encoder did not finish the fixture")
}
