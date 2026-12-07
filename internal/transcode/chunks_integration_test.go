package transcode

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

// Keyframe-planned copy sessions: every segment the playlist advertises
// must be exactly the media ffmpeg produced for it, on the first run and
// after a mid-session restart. Fixtures have sparse (10s) and uneven
// (2.5s against 4s segments) keyframes, where ffmpeg's own segmenter cuts
// elsewhere (15 segments of 5,5,2.5,... or 7 segments for 60s).

// keyframeIndex reads a file's video keyframes the way the container index
// would list them.
func (e *realEnv) keyframeIndex(t *testing.T, name string) []core.KeyframePoint {
	t.Helper()
	out, err := mediaproc.CommandContext(t.Context(), 2*time.Minute, e.ffprobe, "-v", "error", "-select_streams", "v:0", "-show_entries",
		"packet=pts_time,pos,flags", "-of", "csv=p=0", filepath.Join(e.dir, name)).Output()
	if err != nil {
		t.Fatalf("ffprobe keyframes: %v", err)
	}
	var kfs []core.KeyframePoint
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, ",")
		if len(f) < 3 || !strings.HasPrefix(f[2], "K") {
			continue
		}
		pts, err1 := strconv.ParseFloat(f[0], 64)
		pos, err2 := strconv.ParseInt(f[1], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		kfs = append(kfs, core.KeyframePoint{Offset: pos, Time: time.Duration(pts * float64(time.Second))})
	}
	if len(kfs) < 2 {
		t.Fatalf("keyframe index of %s: %v", name, kfs)
	}
	return kfs
}

// planStarts is the media start of every playlist segment (and the end of
// the last one), from the served playlist's #EXTINF durations.
func planStarts(t *testing.T, s core.HLSSession, base time.Duration) []float64 {
	t.Helper()
	rec := httptest.NewRecorder()
	s.ServePlaylist(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	at := base.Seconds()
	starts := []float64{at}
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if v, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			d, err := strconv.ParseFloat(strings.TrimSuffix(v, ","), 64)
			if err != nil {
				t.Fatalf("playlist line %q", line)
			}
			at += d
			starts = append(starts, at)
		}
	}
	return starts
}

// videoSpan is the media time of a served segment's first video frame and
// the end of its last one.
func (e *realEnv) videoSpan(t *testing.T, container string, init, seg []byte, name string) (float64, float64) {
	t.Helper()
	first, end, _ := e.videoSpanKey(t, container, init, seg, name)
	return first, end
}

// videoSpanKey is videoSpan plus whether the segment's first video packet
// is a keyframe.
func (e *realEnv) videoSpanKey(t *testing.T, container string, init, seg []byte, name string) (float64, float64, bool) {
	t.Helper()
	file := e.writeTemp(t, name+"."+segmentExt(container), append(append([]byte(nil), init...), seg...))
	out, err := mediaproc.CommandContext(t.Context(), 2*time.Minute, e.ffprobe, "-v", "error", "-select_streams", "v:0", "-show_entries",
		"packet=pts_time,duration_time,flags", "-of", "csv=p=0", file).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", name, err)
	}
	first, last := math.Inf(1), math.Inf(-1)
	key := false
	for i, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, ",")
		if i == 0 && len(f) > 2 {
			key = strings.HasPrefix(f[2], "K")
		}
		pts, err := strconv.ParseFloat(f[0], 64)
		if err != nil {
			continue
		}
		dur := 1.0 / 24
		if len(f) > 1 {
			if d, err := strconv.ParseFloat(f[1], 64); err == nil && d > 0 {
				dur = d
			}
		}
		first = math.Min(first, pts)
		last = math.Max(last, pts+dur)
	}
	if math.IsInf(first, 0) {
		t.Fatalf("%s has no video", name)
	}
	shift := 0.0
	switch container {
	case ContainerMPEGTS:
		shift = tsMuxDelay.Seconds()
	case ContainerMatroska:
		shift = matroskaOrigin.Seconds()
	}
	return first - shift, last - shift, key
}

// joinedMonotonic decodes a joined Matroska or fMP4 stream and requires its
// video frames to never go backwards.
func (e *realEnv) joinedMonotonic(t *testing.T, file string) {
	t.Helper()
	cmd := mediaproc.CommandContext(t.Context(), 2*time.Minute, e.ffprobe, "-v", "error", "-select_streams", "v:0", "-show_entries", "frame=best_effort_timestamp_time", "-of", "csv=p=0", file)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil || stderr.Len() > 0 {
		t.Fatalf("joined stream: %v %s", err, stderr.String())
	}
	last := -1.0
	for _, line := range strings.Fields(string(out)) {
		at, err := strconv.ParseFloat(strings.TrimSuffix(line, ","), 64)
		if err != nil {
			continue
		}
		if at < last {
			t.Fatalf("joined stream runs backwards: %.3f -> %.3f", last, at)
		}
		last = at
	}
}

// decodesAlone requires a segment (with its init segment) to start on a
// keyframe and decode without errors, as a player's fresh decoder must
// after a seek.
func (e *realEnv) decodesAlone(t *testing.T, container string, init, seg []byte, name string) {
	t.Helper()
	if _, _, key := e.videoSpanKey(t, container, init, seg, name+"-key"); !key {
		t.Errorf("%s does not start on a keyframe", name)
	}
	// ffprobe decodes every frame for -show_frames and reports decode
	// errors (e.g. "non-existing PPS referenced" mid-GOP) on stderr.
	file := e.writeTemp(t, name+"-decode."+segmentExt(container), append(append([]byte(nil), init...), seg...))
	cmd := mediaproc.CommandContext(t.Context(), 2*time.Minute, e.ffprobe, "-v", "error", "-select_streams", "v:0", "-show_entries", "frame=key_frame", "-of", "csv=p=0", file)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	frames := strings.Fields(string(out))
	if err != nil || stderr.Len() > 0 || len(frames) == 0 || strings.TrimSuffix(frames[0], ",") != "1" {
		t.Errorf("%s does not decode on its own from a keyframe: %v %d frames (first %q) %s", name, err, len(frames), firstOf(frames), stderr.String())
	}
}

func firstOf(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

// checkSegments fetches segments from..to-1 and requires each to hold
// exactly its playlist span.
func (e *realEnv) checkSegments(t *testing.T, hs core.HLSSession, container string, starts []float64, from, to int, label string) {
	t.Helper()
	e.checkSegmentsWith(t, hs, container, nil, starts, from, to, label)
}

// checkSegmentsWith checks segments against a fixed init segment (the one
// a player fetched first) when init is set.
func (e *realEnv) checkSegmentsWith(t *testing.T, hs core.HLSSession, container string, init0 []byte, starts []float64, from, to int, label string) {
	t.Helper()
	const tol = 0.1 // start_at_zero shifts by the audio priming (21ms)
	for n := from; n < to; n++ {
		seg := fetch(t, hs, n)
		init := init0
		if init == nil && hasInitSegment(container) {
			init = fetch(t, hs, InitSegment)
		}
		first, end := e.videoSpan(t, container, init, seg, fmt.Sprintf("%s-%d", label, n))
		if n == from {
			// The first segment a player fetches after a seek or restart.
			e.decodesAlone(t, container, init, seg, fmt.Sprintf("%s-%d", label, n))
		}
		wantEnd := starts[n+1]
		if n == len(starts)-2 {
			wantEnd = math.Min(wantEnd, end) // the source may end a frame early
		}
		if n > 0 && (math.Abs(first-starts[n]) > tol || math.Abs(end-wantEnd) > tol) {
			t.Errorf("%s segment %d holds video %.3f-%.3f, playlist says %.3f-%.3f", label, n, first, end, starts[n], starts[n+1])
		}
		if n == 0 && (first > starts[0]+tol || math.Abs(end-wantEnd) > tol) {
			t.Errorf("%s segment 0 holds video %.3f-%.3f, playlist says %.3f-%.3f", label, first, end, starts[0], starts[1])
		}
	}
}

func TestIntegrationKeyframePlannedCopySegmentsMatchPlaylist(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection(), WithBuffering(4*time.Second, 0, 0))
	for _, fx := range []struct {
		name string
		gop  int // frames at 24 fps
	}{{"sparse-10s.mkv", 240}, {"uneven-2500ms.mkv", 60}} {
		g := strconv.Itoa(fx.gop)
		e.gen(t, fx.name, 60, "-c:v", "libx264", "-preset", "ultrafast", "-g", g, "-keyint_min", g, "-sc_threshold", "0", "-c:a", "aac")
	}
	for _, fx := range []string{"sparse-10s.mkv", "uneven-2500ms.mkv"} {
		info, err := e.m.Probe(t.Context(), e.url(fx))
		if err != nil {
			t.Fatal(err)
		}
		info.Keyframes = e.keyframeIndex(t, fx)
		for _, container := range []string{ContainerMPEGTS, ContainerFMP4, ContainerMatroska} {
			label := strings.TrimSuffix(fx, ".mkv") + "-" + container
			t.Run(label, func(t *testing.T) {
				d := core.Decision{Kind: core.DecisionRemux, Container: container, VideoCopy: true, AudioCopy: true, AudioStream: 1}
				hs, err := e.m.StartHLS(context.Background(), core.HLSRequest{SessionID: label, InputURL: e.url(fx), Info: *info, Decision: d})
				if err != nil {
					t.Fatal(err)
				}
				defer hs.Close()
				s := hs.(*Session)
				if !s.plan.Keyframed() {
					t.Fatal("plan not built from the keyframe index")
				}
				starts := planStarts(t, hs, 0)
				total := len(starts) - 1
				// Players fetch the init segment once (one EXT-X-MAP): every
				// later run's segments must decode at their media time
				// against it.
				var init0 []byte
				if hasInitSegment(container) {
					init0 = fetch(t, hs, InitSegment)
				}
				for n, at := range starts[1 : len(starts)-1] {
					onKey := false
					for _, k := range info.Keyframes {
						onKey = onKey || math.Abs(k.Time.Seconds()-at) < 0.002
					}
					if !onKey {
						t.Fatalf("boundary %d at %.3f is not a keyframe", n+1, at)
					}
				}
				t.Logf("plan: %d segments %v", total, starts)
				// First run, in order.
				e.checkSegments(t, hs, container, starts, 0, total, label+"-first")
				s.mu.Lock()
				for n := range s.done[0] {
					if n >= total {
						t.Errorf("segment %d produced past the playlist's %d", n, total)
					}
				}
				s.mu.Unlock()

				// A mid-session restart (seek, failover): discard from the
				// middle and restart ffmpeg there, as serveSegment does for a
				// request behind or far ahead of the encoder.
				mid := total / 2
				s.mu.Lock()
				for n := range s.done[0] {
					if n >= mid-1 {
						delete(s.done[0], n)
					}
				}
				err = s.startRunLocked(mid, false)
				s.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				e.checkSegmentsWith(t, hs, container, init0, starts, mid, total, label+"-restart")
				// Behind the restart point: another restart.
				e.checkSegmentsWith(t, hs, container, init0, starts, mid-1, mid, label+"-behind")

				// Failover to the same release from inside a segment.
				at := time.Duration((starts[1] + 0.5) * float64(time.Second))
				if err := hs.SwapInput(context.Background(), e.url(fx), *info, at); err != nil {
					t.Fatal(err)
				}
				e.checkSegmentsWith(t, hs, container, init0, starts, 1, total, label+"-swap")
			})
		}
	}
}

func TestIntegrationKeyframePlannedCopyAtStartOffset(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection(), WithBuffering(4*time.Second, 0, 0))
	e.gen(t, "offset.mkv", 40, "-c:v", "libx264", "-preset", "ultrafast", "-g", "60", "-keyint_min", "60", "-sc_threshold", "0", "-c:a", "aac")
	info, err := e.m.Probe(t.Context(), e.url("offset.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	info.Keyframes = e.keyframeIndex(t, "offset.mkv")
	d := core.Decision{Kind: core.DecisionRemux, Container: ContainerMPEGTS, VideoCopy: true, AudioCopy: true, AudioStream: 1}
	base := 11 * time.Second // not a keyframe: the copy starts at 10s
	hs, err := e.m.StartHLS(context.Background(), core.HLSRequest{SessionID: "offset", InputURL: e.url("offset.mkv"),
		Info: *info, Decision: d, StartOffset: base})
	if err != nil {
		t.Fatal(err)
	}
	defer hs.Close()
	starts := planStarts(t, hs, base)
	e.checkSegments(t, hs, ContainerMPEGTS, starts, 0, len(starts)-1, "offset")
	seg0 := fetch(t, hs, 0)
	if !bytes.HasPrefix(seg0, []byte{0x47}) {
		t.Fatal("segment 0 is not MPEG-TS")
	}
}

// Encoded runs on a keyframe plan (the fast-start ramp of a TS copy, a
// governor clamp, a ladder rung, a failover that must re-encode) force
// their keyframes at the plan's boundaries and are regrouped the same way.
func TestIntegrationKeyframePlannedEncodedRuns(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection(), WithBuffering(4*time.Second, 0, 0))
	e.gen(t, "kf-360.mkv", 40, "-c:v", "libx264", "-preset", "ultrafast", "-g", "60", "-keyint_min", "60", "-sc_threshold", "0", "-c:a", "aac")
	e.gen(t, "kf-480.mkv", 40, "-vf", "scale=854:480", "-c:v", "libx264", "-preset", "ultrafast", "-g", "240", "-keyint_min", "240", "-sc_threshold", "0", "-c:a", "aac")
	probe := func(name string) core.MediaInfo {
		info, err := e.m.Probe(t.Context(), e.url(name))
		if err != nil {
			t.Fatal(err)
		}
		info.Keyframes = e.keyframeIndex(t, name)
		return *info
	}
	small, big := probe("kf-360.mkv"), probe("kf-480.mkv")
	copyTS := core.Decision{Kind: core.DecisionRemux, Container: ContainerMPEGTS, VideoCopy: true, AudioCopy: true, AudioStream: 1}
	start := func(t *testing.T, id, name string, info core.MediaInfo) (*Session, []float64) {
		t.Helper()
		hs, err := e.m.StartHLS(context.Background(), core.HLSRequest{SessionID: id, InputURL: e.url(name), Info: info, Decision: copyTS})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = hs.Close() })
		return hs.(*Session), planStarts(t, hs, 0)
	}

	t.Run("fast-start ramp", func(t *testing.T) {
		e.m.UpdateConfig(fastStartConfig())
		defer e.m.UpdateConfig(config.Transcode{})
		for _, fx := range []struct {
			name string
			info core.MediaInfo
		}{{"kf-360.mkv", small}, {"kf-480.mkv", big}} {
			s, starts := start(t, "ramp-"+fx.name, fx.name, fx.info)
			if sw := s.plan.SwitchSeg; sw < 2 || s.plan.ModeAt(sw-1) != ModeFastStart || s.plan.ModeAt(sw) != ModeCopy {
				t.Fatalf("plan: switch %d modes %v %v", s.plan.SwitchSeg, s.plan.ModeAt(0), s.plan.ModeAt(2))
			}
			e.checkSegments(t, s, ContainerMPEGTS, starts, 0, len(starts)-1, "ramp-"+fx.name)
		}
	})

	t.Run("governor clamp", func(t *testing.T) {
		s, starts := start(t, "clamp", "kf-360.mkv", small)
		_ = fetch(t, s, 0)
		s.mu.Lock()
		s.plan.SetClamp(2, 600)
		s.playlist = nil
		for n := range s.done[0] {
			if n >= 1 {
				delete(s.done[0], n)
			}
		}
		err := s.startRunLocked(1, false)
		s.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		e.checkSegments(t, s, ContainerMPEGTS, starts, 1, len(starts)-1, "clamp")
	})

	t.Run("ladder rung", func(t *testing.T) {
		cfg := config.Transcode{ABRLadder: true, ABRLadderUnderCopy: true}
		e.m.UpdateConfig(cfg)
		defer e.m.UpdateConfig(config.Transcode{})
		s, starts := start(t, "rung", "kf-480.mkv", big)
		if len(s.rungs) < 2 {
			t.Skipf("no ladder rung below the 480p fixture: %d", len(s.rungs))
		}
		id := s.rungs[len(s.rungs)-1].id
		for n := 0; n < len(starts)-1; n++ {
			rec := httptest.NewRecorder()
			s.ServeRungSegment(rec, mediaRequest(s, httptest.NewRequest(http.MethodGet, "/", nil), n), id, n)
			if rec.Code != 200 {
				t.Fatalf("rung segment %d: %d %s", n, rec.Code, rec.Body.String())
			}
			first, end := e.videoSpan(t, ContainerMPEGTS, nil, rec.Body.Bytes(), fmt.Sprintf("rung-%d", n))
			if (n > 0 && math.Abs(first-starts[n]) > 0.1) || math.Abs(end-math.Min(starts[n+1], end)) > 0.1 || end < starts[n+1]-0.1 {
				t.Errorf("rung segment %d holds video %.3f-%.3f, playlist says %.3f-%.3f", n, first, end, starts[n], starts[n+1])
			}
		}
	})

	t.Run("failover re-encodes", func(t *testing.T) {
		s, starts := start(t, "swap-encode", "kf-360.mkv", small)
		_ = fetch(t, s, 0)
		// A taller release cannot be copied into this stream: the rest of
		// the session is a transcode on the 360p source's keyframe plan.
		at := time.Duration(starts[2]*float64(time.Second)) + time.Second
		if err := s.SwapInput(context.Background(), e.url("kf-480.mkv"), big, at); err != nil {
			t.Fatal(err)
		}
		if d := s.Decision(); d.VideoCopy {
			t.Fatalf("decision after swap still copies: %+v", d)
		}
		e.checkSegments(t, s, ContainerMPEGTS, starts, 2, len(starts)-1, "swap-encode")
	})
}

// Without a keyframe index a restarted fMP4 run's fragments must still
// carry media decode times: the player keeps the first run's init segment
// (one EXT-X-MAP), so run-relative times would place them at the start.
func TestIntegrationFMP4RestartKeepsMediaTime(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection(), WithBuffering(4*time.Second, 0, 0))
	e.gen(t, "gop1s.mkv", 40, "-c:v", "libx264", "-preset", "ultrafast", "-g", "24", "-keyint_min", "24", "-sc_threshold", "0", "-c:a", "aac")
	info, err := e.m.Probe(t.Context(), e.url("gop1s.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	d := core.Decision{Kind: core.DecisionRemux, Container: ContainerFMP4, VideoCopy: true, AudioCopy: true, AudioStream: 1}
	hs, err := e.m.StartHLS(context.Background(), core.HLSRequest{SessionID: "fmp4-restart", InputURL: e.url("gop1s.mkv"), Info: *info, Decision: d})
	if err != nil {
		t.Fatal(err)
	}
	defer hs.Close()
	s := hs.(*Session)
	init0 := fetch(t, hs, InitSegment)
	_ = fetch(t, hs, 1)
	s.mu.Lock()
	for n := range s.done[0] {
		if n >= 5 {
			delete(s.done[0], n)
		}
	}
	err = s.startRunLocked(5, false)
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	first, _ := e.videoSpan(t, ContainerFMP4, init0, fetch(t, hs, 6), "fmp4-restart-6")
	if math.Abs(first-24) > 1.1 {
		t.Errorf("segment 6 of a restarted run decodes at %.3f against the first init, want ~24", first)
	}
}

// An index that stops early (callers cap stored indexes) leaves nominal
// boundaries past its end: segments there follow the source's real
// keyframes, so they may differ from #EXTINF by up to a GOP, but every
// advertised segment exists and they join without gaps or overlaps.
func TestIntegrationKeyframePlannedTruncatedIndex(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection(), WithBuffering(4*time.Second, 0, 0))
	e.gen(t, "trunc.mkv", 50, "-c:v", "libx264", "-preset", "ultrafast", "-g", "60", "-keyint_min", "60", "-sc_threshold", "0", "-c:a", "aac")
	info, err := e.m.Probe(t.Context(), e.url("trunc.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	kfs := e.keyframeIndex(t, "trunc.mkv")
	info.Keyframes = kfs[:len(kfs)/3] // up to ~15s
	d := core.Decision{Kind: core.DecisionRemux, Container: ContainerMPEGTS, VideoCopy: true, AudioCopy: true, AudioStream: 1}
	hs, err := e.m.StartHLS(context.Background(), core.HLSRequest{SessionID: "trunc", InputURL: e.url("trunc.mkv"), Info: *info, Decision: d})
	if err != nil {
		t.Fatal(err)
	}
	defer hs.Close()
	starts := planStarts(t, hs, 0)
	prevEnd := 0.0
	for n := 0; n < len(starts)-1; n++ {
		first, end := e.videoSpan(t, ContainerMPEGTS, nil, fetch(t, hs, n), fmt.Sprintf("trunc-%d", n))
		if n > 0 && math.Abs(first-prevEnd) > 0.1 {
			t.Errorf("segment %d starts at %.3f, previous ended %.3f", n, first, prevEnd)
		}
		if math.Abs(first-starts[n]) > 2.6 {
			t.Errorf("segment %d starts at %.3f, playlist %.3f", n, first, starts[n])
		}
		prevEnd = end
	}
	if math.Abs(prevEnd-starts[len(starts)-1]) > 0.1 {
		t.Errorf("last segment ends %.3f, title %.3f", prevEnd, starts[len(starts)-1])
	}
}

// Without a keyframe index the plan is nominal. A copy whose GOPs are
// longer than a segment must still produce every advertised segment, each
// starting on a keyframe at or before its playlist position (inside a long
// GOP, the GOP covering it), on the first run and after restarts.
func TestIntegrationCopyWithoutKeyframeIndex(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection(), WithBuffering(4*time.Second, 0, 0))
	e.gen(t, "noindex-10s.mkv", 60, "-c:v", "libx264", "-preset", "ultrafast", "-g", "240", "-keyint_min", "240", "-sc_threshold", "0", "-c:a", "aac")
	info, err := e.m.Probe(t.Context(), e.url("noindex-10s.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Keyframes) != 0 {
		t.Fatal("probe produced a keyframe index; this test needs none")
	}
	for _, container := range []string{ContainerMPEGTS, ContainerFMP4} {
		t.Run(container, func(t *testing.T) {
			d := core.Decision{Kind: core.DecisionRemux, Container: container, VideoCopy: true, AudioCopy: true, AudioStream: 1}
			hs, err := e.m.StartHLS(context.Background(), core.HLSRequest{SessionID: "noindex-" + container, InputURL: e.url("noindex-10s.mkv"), Info: *info, Decision: d})
			if err != nil {
				t.Fatal(err)
			}
			defer hs.Close()
			s := hs.(*Session)
			starts := planStarts(t, hs, 0)
			total := len(starts) - 1
			if total != 15 {
				t.Fatalf("nominal plan has %d segments, want 15", total)
			}
			var init0 []byte
			if hasInitSegment(container) {
				init0 = fetch(t, hs, InitSegment)
			}
			// Each segment holds the GOPs starting in its range; one inside
			// a GOP longer than a segment repeats that GOP (TS) or is an
			// empty placeholder in order (HLS fMP4, Matroska). Every segment
			// with video starts on a keyframe and decodes alone, and
			// together they cover the title from the first segment fetched
			// without gaps.
			check := func(from, to int, label string) {
				t.Helper()
				covered := -1.0
				for n := from; n < to; n++ {
					seg := fetch(t, hs, n)
					name := fmt.Sprintf("%s-%s-%d", label, container, n)
					if container == ContainerMatroska && len(seg) <= emptyClusterSize {
						continue // an empty placeholder inside a long GOP
					}
					if container == ContainerFMP4 && isEmptyFMP4(seg) {
						continue // an empty placeholder inside a long GOP
					}
					first, end := e.videoSpan(t, container, init0, seg, name)
					// A restart that continues playback starts its first segment
					// at the next GOP when the one before is already published.
					if first < starts[n]-10.1 || first > starts[n+1]+10.1 {
						t.Errorf("%s holds video %.3f-%.3f, playlist says %.3f-%.3f", name, first, end, starts[n], starts[n+1])
					}
					if covered >= 0 && first > covered+0.1 {
						t.Errorf("%s starts at %.3f: gap after %.3f", name, first, covered)
					}
					e.decodesAlone(t, container, init0, seg, name)
					covered = math.Max(covered, end)
				}
				if covered < starts[total]-0.1 {
					t.Errorf("%s segments cover up to %.3f of %.3f", label, covered, starts[total])
				}
			}
			check(0, total, "first")
			if container == ContainerMatroska || container == ContainerFMP4 {
				// Players join the init and successive fragments into one
				// stream: in order, it must decode and never run backwards.
				joined := append([]byte(nil), init0...)
				for n := 0; n < total; n++ {
					joined = append(joined, fetch(t, hs, n)...)
				}
				e.joinedMonotonic(t, e.writeTemp(t, "noindex-joined."+segmentExt(container), joined))
			}
			// Seeks with every segment cached: a fresh client asks for a
			// segment inside a GOP (an alias) or starting one; what it gets
			// must decode on its own from a keyframe.
			for _, n := range []int{8, 3, 9, 12, 1, 14, 6} {
				seg := fetch(t, hs, n)
				name := fmt.Sprintf("seek-%s-%d", container, n)
				e.decodesAlone(t, container, init0, seg, name)
				if retry := fetch(t, hs, n); !bytes.Equal(retry, seg) {
					t.Fatalf("%s retry changed bytes: %d -> %d", name, len(seg), len(retry))
				}
				// A connection interrupted halfway through the seek response
				// resumes the same GOP, even for a cached alias.
				offset := len(seg) / 2
				req := httptest.NewRequest(http.MethodGet, "/segment", nil)
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
				rec := httptest.NewRecorder()
				hs.ServeSegment(rec, mediaRequest(hs, req, n), n)
				if rec.Code != http.StatusPartialContent || !bytes.Equal(rec.Body.Bytes(), seg[offset:]) {
					t.Fatalf("%s range retry: status=%d bytes=%d", name, rec.Code, rec.Body.Len())
				}
				if first, end := e.videoSpan(t, container, init0, seg, name); first < starts[n]-10.1 || first > starts[n+1]+0.1 || end <= starts[n] {
					t.Errorf("%s holds video %.3f-%.3f, playlist says %.3f-%.3f", name, first, end, starts[n], starts[n+1])
				}
			}
			if container == ContainerMatroska || container == ContainerFMP4 {
				_ = fetch(t, hs, 14)
				head := httptest.NewRecorder()
				hs.ServeSegment(head, mediaRequest(hs, httptest.NewRequest(http.MethodHead, "/0."+segmentExt(container), nil), 0), 0)
				if head.Code != http.StatusOK || head.Body.Len() != 0 {
					t.Fatalf("HEAD segment: %d bytes=%d", head.Code, head.Body.Len())
				}
				e.decodesAlone(t, container, init0, fetch(t, hs, 1), "after-head")
				_ = fetch(t, hs, 0)
				init1 := fetch(t, hs, InitSegment)
				e.decodesAlone(t, container, init1, fetch(t, hs, 1), "after-new-init")
			}
			s.mu.Lock()
			for n := range s.done[0] {
				if n >= total {
					t.Errorf("segment %d produced past the playlist's %d", n, total)
				}
			}
			mid := 8 // inside the 40-50s GOP: the restart seeks back to 40s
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
			check(mid, total, "restart")
			// A failover inside a GOP whose start is already published: the
			// new run must not repeat that GOP (joined Matroska and HLS fMP4
			// streams would run backwards).
			if err := hs.SwapInput(context.Background(), e.url("noindex-10s.mkv"), *info, 25*time.Second); err != nil {
				t.Fatal(err)
			}
			check(6, total, "swap")
			if container == ContainerMatroska || container == ContainerFMP4 {
				joined := append([]byte(nil), init0...)
				for n := 0; n < total; n++ {
					joined = append(joined, fetch(t, hs, n)...)
				}
				e.joinedMonotonic(t, e.writeTemp(t, "noindex-swap-joined."+segmentExt(container), joined))
			}
		})
	}
}

// An MPEG-TS source has no keyframe index and its timestamp seek lands
// inside a GOP. A copy started there must still open on the keyframe before
// the start point, mid-title (not a GOP late) and inside the title's last GOP
// (where there is no next keyframe at all).
func TestIntegrationUnindexedTSCopyStartsOnKeyframeBefore(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection(), WithBuffering(4*time.Second, 0, 0))
	e.gen(t, "noindex-4s.ts", 14, "-c:v", "libx264", "-preset", "ultrafast", "-g", "96", "-keyint_min", "96", "-sc_threshold", "0", "-c:a", "aac", "-f", "mpegts")
	info, err := e.m.Probe(t.Context(), e.url("noindex-4s.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Keyframes) != 0 {
		t.Fatal("probe produced a keyframe index; this test needs none")
	}
	for _, c := range []struct {
		at, key time.Duration
	}{{6 * time.Second, 4 * time.Second}, {13 * time.Second, 12 * time.Second}} {
		t.Run(c.at.String(), func(t *testing.T) {
			d := core.Decision{Kind: core.DecisionRemux, Container: ContainerMPEGTS, VideoCopy: true, AudioCopy: true, AudioStream: 1}
			hs, err := e.m.StartHLS(context.Background(), core.HLSRequest{SessionID: "noindex-ts-" + c.at.String(), InputURL: e.url("noindex-4s.ts"), Info: *info, Decision: d, StartOffset: c.at})
			if err != nil {
				t.Fatal(err)
			}
			defer hs.Close()
			name := "start-" + c.at.String()
			seg := fetch(t, hs, 0)
			first, _, key := e.videoSpanKey(t, ContainerMPEGTS, nil, seg, name)
			if !key || math.Abs(first-c.key.Seconds()) > 0.1 {
				t.Fatalf("%s opens on video at %.3f (keyframe %v), want the keyframe at %v", name, first, key, c.key)
			}
			e.decodesAlone(t, ContainerMPEGTS, nil, seg, name)
		})
	}
}

// A TS copy's fast-start ramp is encoded, and the copy can only take over
// at a keyframe. Without a keyframe index that handover is unknown, so the
// session keeps one copy plan: every listed segment is served, and the
// video runs on without a hole, from a start between keyframes and through
// a GOP that outlasts the title's remaining segments.
func TestIntegrationUnindexedTSCopyWithFastStartIsContinuous(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection(), WithBuffering(4*time.Second, 0, 0))
	e.m.UpdateConfig(config.Transcode{FastStart: true, FastStartSegments: 2})
	e.gen(t, "ramp-4s.mkv", 30, "-c:v", "libx264", "-preset", "ultrafast", "-g", "96", "-keyint_min", "96", "-sc_threshold", "0", "-c:a", "ac3")
	e.gen(t, "ramp-onegop.mkv", 10, "-c:v", "libx264", "-preset", "ultrafast", "-g", "1000", "-keyint_min", "1000", "-sc_threshold", "0", "-c:a", "ac3")
	for _, c := range []struct {
		name string
		at   time.Duration
	}{{"ramp-4s.mkv", 10500 * time.Millisecond}, {"ramp-onegop.mkv", 0}} {
		t.Run(c.name, func(t *testing.T) {
			info, err := e.m.Probe(t.Context(), e.url(c.name))
			if err != nil {
				t.Fatal(err)
			}
			if len(info.Keyframes) != 0 {
				t.Fatal("probe produced a keyframe index; this test needs none")
			}
			// Video copied, audio transcoded (as for AC3 to a Plex Web client).
			d := core.Decision{Kind: core.DecisionTranscode, Container: ContainerMPEGTS, VideoCopy: true, AudioCodec: "aac", AudioStream: 1}
			hs, err := e.m.StartHLS(context.Background(), core.HLSRequest{SessionID: "ramp-" + c.name, InputURL: e.url(c.name), Info: *info, Decision: d, StartOffset: c.at})
			if err != nil {
				t.Fatal(err)
			}
			defer hs.Close()
			starts := planStarts(t, hs, c.at)
			covered := -1.0
			for n := 0; n < len(starts)-1; n++ {
				seg := fetch(t, hs, n) // fails the test on anything but 200
				name := fmt.Sprintf("%s-%d", c.name, n)
				first, end := e.videoSpan(t, ContainerMPEGTS, nil, seg, name)
				if covered >= 0 && first > covered+0.1 {
					t.Fatalf("%s starts at %.3f: video %.3f-%.3f skipped", name, first, covered, first)
				}
				covered = math.Max(covered, end)
			}
			if covered < starts[len(starts)-1]-0.2 {
				t.Fatalf("segments cover video up to %.3f of %.3f", covered, starts[len(starts)-1])
			}
		})
	}
}

func TestIntegrationFMP4CopyVideoEncodedEAC3MidTitleRestart(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection(), WithBuffering(2*time.Second, 0, 0))
	// 23.976 fps HEVC with 4 B-frames + 5.1 DTS: keyframes at 3.003s/4.004s
	// have DTS < 4.000s, which previously cut chunk 0 before accurate_seek
	// delivered any decoded audio to eac3 ("Cannot write moov atom before EAC3 packets parsed").
	const fx = "hevc-dts-23976.mkv"
	e.gen(t, fx, 12,
		"-vf", "fps=24000/1001",
		"-c:v", "libx265", "-preset", "ultrafast",
		"-x265-params", "keyint=24:min-keyint=24:scenecut=0:open-gop=0:bframes=4:log-level=error",
		"-c:a", "dca", "-strict", "-2", "-ac", "6", "-b:a", "768k",
	)
	info, err := e.m.Probe(t.Context(), e.url(fx))
	if err != nil {
		t.Fatal(err)
	}
	info.Keyframes = e.keyframeIndex(t, fx)
	d := core.Decision{
		Kind:            core.DecisionTranscode,
		Container:       ContainerFMP4,
		VideoCopy:       true,
		AudioCodec:      "eac3",
		AudioChannels:   6,
		AudioSampleRate: 48000,
		AudioStream:     1,
		SubtitleStream:  -1,
	}

	assertCompleteEAC3Init := func(t *testing.T, initBytes []byte, label string) {
		t.Helper()
		top, err := readBoxes(initBytes, 0, len(initBytes))
		if err != nil {
			t.Fatalf("%s init boxes: %v", label, err)
		}
		hasMoov := false
		for _, b := range top {
			if b.typ == "moov" {
				hasMoov = true
				if !isCompleteFMP4Moov(initBytes[b.start:b.end]) {
					t.Fatalf("%s init moov is incomplete (missing mvex or dec3)", label)
				}
			}
		}
		if !hasMoov {
			t.Fatalf("%s init has no moov", label)
		}
	}

	assertAudioDecodes := func(t *testing.T, initBytes, segBytes []byte, label string) {
		t.Helper()
		file := e.writeTemp(t, label+"-audio.m4s", append(append([]byte(nil), initBytes...), segBytes...))
		var stderr bytes.Buffer
		cmd := mediaproc.CommandContext(t.Context(), 2*time.Minute, e.ffprobe,
			"-v", "error", "-select_streams", "a:0", "-show_entries", "frame=nb_samples", "-of", "csv=p=0", file)
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil || stderr.Len() > 0 || len(strings.Fields(string(out))) == 0 {
			t.Fatalf("%s audio decode failed: err=%v frames=%q stderr=%s", label, err, string(out), stderr.String())
		}
	}

	// 1. Mid-session restart onto the retained initial clock.
	hs, err := e.m.StartHLS(context.Background(), core.HLSRequest{
		SessionID: "eac3-restart",
		InputURL:  e.url(fx),
		Info:      *info,
		Decision:  d,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hs.Close()
	sess := hs.(*Session)
	starts := planStarts(t, hs, 0)
	total := len(starts) - 1
	init0 := fetch(t, hs, InitSegment)
	assertCompleteEAC3Init(t, init0, "initial")
	e.checkSegmentsWith(t, hs, ContainerFMP4, init0, starts, 0, 1, "eac3-first")

	mid := 2 // ~4.0s
	sess.mu.Lock()
	for n := range sess.done[0] {
		if n >= mid-1 {
			delete(sess.done[0], n)
		}
	}
	err = sess.startRunLocked(mid, false)
	sess.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	e.checkSegmentsWith(t, hs, ContainerFMP4, init0, starts, mid, total, "eac3-restart")
	assertAudioDecodes(t, init0, fetch(t, hs, mid), "eac3-restart-seg")

	// 2. Fresh start mid-GOP (StartOffset > 0), where the restarted run's own
	// init is published directly as EXT-X-MAP.
	offset := 2950 * time.Millisecond
	hsOff, err := e.m.StartHLS(context.Background(), core.HLSRequest{
		SessionID:   "eac3-offset",
		InputURL:    e.url(fx),
		Info:        *info,
		Decision:    d,
		StartOffset: offset,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hsOff.Close()
	startsOff := planStarts(t, hsOff, offset)
	initOff := fetch(t, hsOff, InitSegment)
	assertCompleteEAC3Init(t, initOff, "offset")
	e.checkSegmentsWith(t, hsOff, ContainerFMP4, initOff, startsOff, 0, len(startsOff)-1, "eac3-offset")
	assertAudioDecodes(t, initOff, fetch(t, hsOff, 0), "eac3-offset-seg0")
}

func TestIntegrationMatroskaCopyWithoutKeyframeIndex(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection(), WithBuffering(4*time.Second, 0, 0), withCopySample(100))
	e.m.UpdateConfig(config.Transcode{FastStart: true})
	const fixture = "mkv-varying-gops.mkv"
	e.gen(t, fixture, 50, "-c:v", "libx264", "-preset", "ultrafast", "-bf", "3", "-g", "1000",
		"-sc_threshold", "0", "-force_key_frames", "0,8,13,22,30,39,48", "-c:a", "eac3", "-ac", "6", "-live", "1")
	info, err := e.m.Probe(t.Context(), e.url(fixture))
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Keyframes) != 0 {
		t.Fatal("fixture must reach StartHLS without an index")
	}
	// The live Matroska muxer omits both Cues and duration. Supply the
	// duration as a library probe could, while leaving the file uncued.
	info.Duration = 50 * time.Second
	d := core.Decision{Kind: core.DecisionTranscode, Container: ContainerMatroska,
		VideoCopy: true, AudioCodec: "ac3", AudioChannels: 6, AudioStream: 1, AndroidMatroskaHLS: true}
	hs, err := e.m.StartHLS(t.Context(), core.HLSRequest{SessionID: "measured-mkv", InputURL: e.url(fixture), Info: *info, Decision: d})
	if err != nil {
		t.Fatal(err)
	}
	defer hs.Close()
	s := hs.(*Session)
	rec := httptest.NewRecorder()
	hs.ServePlaylist(rec, httptest.NewRequest(http.MethodGet, "/index.m3u8", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "#EXT-X-PLAYLIST-TYPE:EVENT") ||
		!strings.Contains(rec.Body.String(), "#EXT-X-ALLOW-CACHE:NO") || strings.Count(rec.Body.String(), "#EXT-X-MAP") != 1 {
		t.Fatalf("measured Android playlist: %d\n%s", rec.Code, rec.Body.String())
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	s.mu.Lock()
	for s.endSeg < 0 && s.failErr == nil {
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		s.mu.Lock()
	}
	runErr := s.failErr
	s.mu.Unlock()
	if runErr != nil {
		t.Fatal(runErr)
	}
	starts := planStarts(t, hs, 0)
	want := []float64{0, 8, 13, 22, 30, 39, 48, 50}
	if len(starts) != len(want) {
		t.Fatalf("playlist boundaries %v, want %v", starts, want)
	}
	complete := httptest.NewRecorder()
	hs.ServePlaylist(complete, httptest.NewRequest(http.MethodGet, "/index.m3u8", nil))
	if !strings.HasPrefix(complete.Body.String(), strings.TrimSuffix(rec.Body.String(), "#EXT-X-ENDLIST\n")) ||
		!strings.HasSuffix(complete.Body.String(), "#EXT-X-ENDLIST\n") {
		t.Fatalf("published playlist changed or never ended:\n%s\n%s", rec.Body.String(), complete.Body.String())
	}
	init := fetch(t, hs, InitSegment)
	probed := e.probeFile(t, e.writeTemp(t, "measured-audio.mkv", append(bytes.Clone(init), fetch(t, hs, 0)...)))
	if len(probed) != 2 || probed[0].CodecName != "h264" || probed[1].CodecName != "ac3" || probed[1].Channels != 6 {
		t.Fatalf("unexpected output streams: %+v", probed)
	}
	for n := range len(want) - 1 {
		seg := fetch(t, hs, n)
		first, end, key := e.videoSpanKey(t, ContainerMatroska, init, seg, fmt.Sprintf("measured-%d", n))
		t.Logf("segment %d EXTINF %.3f video %.3f–%.3f bytes %d", n, starts[n+1]-starts[n], first, end, len(seg))
		if !key || math.Abs(first-starts[n]) > .005 || math.Abs(end-starts[n+1]) > .005 || math.Abs(starts[n]-want[n]) > .005 {
			t.Errorf("segment %d video %.3f–%.3f key=%v, playlist %.3f–%.3f", n, first, end, key, starts[n], starts[n+1])
		}
	}
	// Force a cache miss on an advertised boundary and require the same
	// keyframe after the encoder seeks there.
	const n = 4
	s.mu.Lock()
	delete(s.done[0], n)
	s.mu.Unlock()
	seg := fetch(t, hs, n)
	first, end, key := e.videoSpanKey(t, ContainerMatroska, init, seg, "measured-seek")
	t.Logf("seek segment %d video %.3f–%.3f bytes %d", n, first, end, len(seg))
	if !key || math.Abs(first-starts[n]) > .005 || math.Abs(end-starts[n+1]) > .005 {
		t.Fatalf("seek returned video %.3f–%.3f key=%v, want %.3f–%.3f", first, end, key, starts[n], starts[n+1])
	}
}
