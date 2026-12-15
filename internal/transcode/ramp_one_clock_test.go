package transcode

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestFastStartChangesEncoder(t *testing.T) {
	for encoder, want := range map[string]bool{
		"libx264": true, "libx265": true, "h264_nvenc": true, "hevc_nvenc": true,
		"h264_videotoolbox": true, "h264_amf": true,
		"h264_vaapi": false, "hevc_vaapi": false, "h264_qsv": false, "hevc_qsv": false, "av1_qsv": false,
	} {
		if got := fastStartChangesEncoder(encoder); got != want {
			t.Errorf("%s: changes = %v, want %v", encoder, got, want)
		}
	}
	// The claim behind the list: a VA-API or QSV run has the same command
	// with and without FastStart.
	info := mustParse(t, "mkv_truehd_atmos.json")
	info.Duration = 10 * time.Minute
	d := Decide(info, plexWeb, core.DecideOptions{AudioStream: -1, SubtitleStream: -1}, Policy{})
	for _, accel := range []core.HWAccel{
		{Name: AccelVAAPI, Device: DefaultVAAPIDevice, Encoders: []string{"h264_vaapi"}},
		{Name: AccelQSV, Encoders: []string{"h264_qsv"}},
	} {
		spec := runSpec{Input: "http://127.0.0.1:1/source/a", Info: info, Decision: d, Accel: accel, Features: testFeatures(),
			Dir: t.TempDir(), Playlist: "run-1.m3u8", InitName: "init-1.mp4", SegDur: 2 * time.Second, Protocol: core.ProtocolHLS}
		steady := joined(buildArgs(spec))
		spec.FastStart = true
		if ramp := joined(buildArgs(spec)); ramp != steady {
			t.Errorf("%s: fast-start args differ:\n%s\n%s", accel.Name, ramp, steady)
		}
		if !strings.Contains(steady, "-c:v h264_"+accel.Name) {
			t.Errorf("%s: unexpected encoder: %s", accel.Name, steady)
		}
	}
}

// The one-clock opening is the ramp's own boundaries: same count, starts,
// durations, target duration and time-to-segment mapping.
func TestEncodedRampOpeningKeepsRampBoundaries(t *testing.T) {
	steady := 4 * time.Second
	for _, ramp := range []struct {
		segs int
		dur  time.Duration
	}{{2, 2 * time.Second}, {3, time.Second}, {2, 5 * time.Second}, {0, 0}} {
		a := adaptiveSettings{FastStart: true, RampSegs: ramp.segs, RampDur: ramp.dur}
		for _, span := range []time.Duration{10 * time.Minute, time.Hour + 300*time.Millisecond, 9 * time.Second, 8*time.Second + time.Millisecond, 8 * time.Second, 6 * time.Second, 3 * time.Second} {
			want := buildTimeline(span, steady, timelineOptions{steadyMode: ModeTranscode, fastStart: true, rampSegs: ramp.segs, rampDur: ramp.dur})
			cuts := encodedRampOpening(span, steady, a, []string{"h264_vaapi"})
			segs, dur := ramp.segs, ramp.dur
			if segs <= 0 {
				segs = 2
			}
			if dur <= 0 || dur >= steady {
				dur = steady / 2
			}
			if span <= time.Duration(segs)*dur+steady {
				if cuts != nil {
					t.Fatalf("ramp %v span %v: short title got opening cuts %v", ramp, span, cuts)
				}
				continue
			}
			if len(cuts) != segs {
				t.Fatalf("ramp %v span %v: cuts %v", ramp, span, cuts)
			}
			got := buildTimeline(span, steady, timelineOptions{steadyMode: ModeTranscode, opening: cuts})
			if got.Total() != want.Total() || got.TargetDuration() != want.TargetDuration() {
				t.Fatalf("ramp %v span %v: total %d/%d target %v/%v", ramp, span, got.Total(), want.Total(), got.TargetDuration(), want.TargetDuration())
			}
			for n := 0; n < want.Total(); n++ {
				if got.Start(n) != want.Start(n) || got.Dur(n) != want.Dur(n) {
					t.Fatalf("ramp %v span %v seg %d: %v+%v, want %v+%v", ramp, span, n, got.Start(n), got.Dur(n), want.Start(n), want.Dur(n))
				}
				if got.ModeAt(n) != ModeTranscode {
					t.Fatalf("ramp %v span %v seg %d: mode %v, want one encoder mode", ramp, span, n, got.ModeAt(n))
				}
			}
			for at := time.Duration(0); at < span; at += 700 * time.Millisecond {
				if got.IndexAt(at) != want.IndexAt(at) {
					t.Fatalf("ramp %v span %v: IndexAt(%v) = %d, want %d", ramp, span, at, got.IndexAt(at), want.IndexAt(at))
				}
			}
			if got.rampSegs != 0 || got.NextChange(0) != -1 || !got.shortOpening {
				t.Fatalf("ramp %v span %v: one-clock plan still splits runs", ramp, span)
			}
		}
	}
	a := adaptiveSettings{FastStart: true, RampSegs: 2, RampDur: 2 * time.Second}
	for _, encoders := range [][]string{nil, {"libx264"}, {"h264_vaapi", "libx264"}, {"h264_nvenc"}} {
		if cuts := encodedRampOpening(10*time.Minute, steady, a, encoders); cuts != nil {
			t.Errorf("encoders %v: got cuts %v, want the ramp", encoders, cuts)
		}
	}
	if cuts := encodedRampOpening(10*time.Minute, steady, a, []string{"h264_qsv", "hevc_vaapi"}); len(cuts) != 2 {
		t.Errorf("QSV/VA-API ladder kept the ramp: %v", cuts)
	}
}

func oneClockRequest(t *testing.T, id, container string) core.HLSRequest {
	info := mustParse(t, "mkv_truehd_atmos.json")
	info.Duration = 10 * time.Minute
	d := Decide(info, plexWeb, core.DecideOptions{AudioStream: -1, SubtitleStream: -1}, Policy{})
	if !d.EncodesVideo(info) {
		t.Fatalf("want an encoded decision, got %+v", d)
	}
	d.Container = container
	return core.HLSRequest{SessionID: id, InputURL: "http://127.0.0.1:1/source/one", Info: info, Decision: d, MediaGeneration: "0123456789abcdef0123456789abcdef"}
}

func vaapiTestManager(t *testing.T, fr *fakeRunner) *Manager {
	m := newTestManager(t, fr, fastStartConfig(), WithoutHWDetection())
	m.editTestState(func(st *hardwareState) {
		st.hw = core.HWAccel{Name: AccelVAAPI, Device: DefaultVAAPIDevice, Encoders: []string{"h264_vaapi"}}
	})
	return m
}

func TestAMDUHDCopyRampUsesSoftwareDecode(t *testing.T) {
	saved := sysfsDRM
	sysfsDRM = t.TempDir()
	t.Cleanup(func() { sysfsDRM = saved })
	dir := filepath.Join(sysfsDRM, filepath.Base(DefaultVAAPIDevice), "device")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, vendor := range []string{"intel", "amd"} {
		t.Run(vendor, func(t *testing.T) {
			id := map[string]string{"intel": "0x8086", "amd": "0x1002"}[vendor]
			if err := os.WriteFile(filepath.Join(dir, "vendor"), []byte(id), 0o644); err != nil {
				t.Fatal(err)
			}
			fr := newFakeRunner()
			m := vaapiTestManager(t, fr)
			m.editTestState(func(st *hardwareState) {
				st.hw.Encoders = []string{"h264_vaapi", "hevc_vaapi"}
				st.feat.filters = map[string]bool{"scale": true, "scale_vaapi": true, "hwupload": true}
				st.feat.decode = fakeDecodeCapabilities{allow: func(core.HWAccel, *core.StreamInfo) bool { return true }}
			})
			req := remuxRequest(t, "copy-ramp-"+vendor, 10*time.Minute)
			v := req.Info.Video()
			v.Codec, v.Profile, v.PixelFormat = "hevc", "Main 10", "yuv420p10le"
			v.Width, v.Height, v.BitDepth = 3840, 2160, 10
			for at := time.Duration(0); at < req.Info.Duration; at += 4 * time.Second {
				req.Info.Keyframes = append(req.Info.Keyframes, core.KeyframePoint{Offset: int64(at / time.Millisecond), Time: at})
			}
			startSession(t, m, req)
			args := fr.lastStart()
			mustContain(t, args, "-c:v hevc_vaapi", "-force_key_frames 2.000,4.000")
			if hasHardwareDecode(args) != (vendor == "intel") {
				t.Fatalf("%s opening has unexpected decode route: %s", vendor, joined(args))
			}
		})
	}
}

func playlistDurations(t *testing.T, s *Session) []string {
	t.Helper()
	rec := httptest.NewRecorder()
	s.ServePlaylist(rec, httptest.NewRequest(http.MethodGet, "/index.m3u8", nil))
	var out []string
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if strings.HasPrefix(line, "#EXTINF:") || strings.HasPrefix(line, "#EXT-X-TARGETDURATION:") || strings.HasPrefix(line, "#EXT-X-DISCONTINUITY") {
			out = append(out, line)
		}
	}
	return out
}

// A VA-API transcode keeps the fast-start playlist (2s, 2s, then 4s) but one
// ffmpeg run produces the opening and the steady segments: no restart at
// the ramp's end, and none a ramp length after a seek.
func TestVAAPIFastStartRampRunsOnOneEncoderClock(t *testing.T) {
	for _, container := range []string{ContainerFMP4, ContainerMPEGTS} {
		t.Run(container, func(t *testing.T) {
			// Reference: the CPU encoder keeps its ultrafast ramp run.
			cpu := startSession(t, newTestManager(t, newFakeRunner(), fastStartConfig(), WithoutHWDetection()), oneClockRequest(t, "ramp-cpu", container))
			if cpu.plan.rampSegs != 2 || cpu.plan.ModeAt(0) != ModeFastStart {
				t.Fatalf("CPU session lost its ramp: %+v", cpu.plan)
			}
			if cpu.openingNote.plan != openingRamp {
				t.Errorf("CPU opening note = %q", cpu.openingNote.plan)
			}

			fr := newFakeRunner()
			fr.chunkGOP = 2 * time.Second
			s := startSession(t, vaapiTestManager(t, fr), oneClockRequest(t, "ramp-vaapi", container))
			if s.openingNote.plan != openingOneClockRamp || s.openingNote.shortened || s.openingNote.skipped != "video is encoded" {
				t.Errorf("opening note = %+v", s.openingNote)
			}
			// The playlist and the segment-to-time mapping are unchanged.
			want, got := playlistDurations(t, cpu), playlistDurations(t, s)
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Fatalf("playlist durations changed:\n%v\nwant\n%v", got[:min(6, len(got))], want[:min(6, len(want))])
			}
			if got[0] != "#EXT-X-TARGETDURATION:4" || got[1] != "#EXTINF:2.000000," || got[2] != "#EXTINF:2.000000," || got[3] != "#EXTINF:4.000000," {
				t.Fatalf("unexpected opening: %v", got[:4])
			}
			for n := 0; n < cpu.plan.Total(); n++ {
				if s.plan.Start(n) != cpu.plan.Start(n) || s.plan.Dur(n) != cpu.plan.Dur(n) {
					t.Fatalf("segment %d moved: %v+%v, want %v+%v", n, s.plan.Start(n), s.plan.Dur(n), cpu.plan.Start(n), cpu.plan.Dur(n))
				}
			}

			first := fr.starts[0]
			mustContain(t, first, "-c:v h264_vaapi", "-force_key_frames 2.000,4.000,8.000,12.000,")
			mustNotContain(t, first, "ultrafast")
			for n, at := range []string{"t=0.000", "t=2.000", "t=4.000", "t=8.000"} {
				r := get(t, s, n)
				if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), at) {
					t.Fatalf("segment %d: %d, want media from %s", n, r.Code, at)
				}
			}
			if r := get(t, s, 2); !strings.Contains(r.Body.String(), "t=6.000") {
				t.Fatalf("segment 2 lacks its second GOP")
			}
			if got := fr.startCount(); got != 1 {
				t.Fatalf("ffmpeg starts through the opening = %d, want 1", got)
			}

			// A seek keeps the plan: segment 40 starts at 2+2+38*4 = 156s.
			r := get(t, s, 40)
			if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "t=156.000") {
				t.Fatalf("segment 40 after seek: %d %q", r.Code, r.Body.String())
			}
			if got := fr.startCount(); got != 2 {
				t.Fatalf("seek starts = %d, want one more", got)
			}
			seek, err := strconv.ParseFloat(argValue(fr.lastStart(), "-ss"), 64)
			if err != nil || seek > 156 || 156-seek > 3 {
				t.Fatalf("seek input -ss %q, want at or shortly before 156", argValue(fr.lastStart(), "-ss"))
			}
			for n := 41; n <= 44; n++ {
				if r := get(t, s, n); r.Code != http.StatusOK {
					t.Fatalf("segment %d after seek: %d", n, r.Code)
				}
			}
			if got := fr.startCount(); got != 2 {
				t.Fatalf("a seek ramp restarted the VA-API encoder: %d starts", got)
			}
		})
	}
}

// Resume after a one-clock opening rebuilds the same plan and produces the
// requested segment from its authored time.
func TestVAAPIOneClockOpeningResume(t *testing.T) {
	m := vaapiTestManager(t, newFakeRunner())
	initial := startSession(t, m, oneClockRequest(t, "resume-initial", ContainerFMP4))
	fr := newFakeRunner()
	fr.chunkGOP = 2 * time.Second
	req := oneClockRequest(t, "resume-30", ContainerFMP4)
	req.Resume = &core.HLSResume{FirstSegment: 30, Generation: 2}
	resumed := startSession(t, vaapiTestManager(t, fr), req)
	if resumed.plan.Total() != initial.plan.Total() {
		t.Fatalf("total %d, want %d", resumed.plan.Total(), initial.plan.Total())
	}
	for n := 0; n < initial.plan.Total(); n++ {
		if resumed.plan.Start(n) != initial.plan.Start(n) || resumed.plan.Dur(n) != initial.plan.Dur(n) {
			t.Fatalf("segment %d moved on resume", n)
		}
	}
	if a, b := playlistDurations(t, initial), playlistDurations(t, resumed); strings.Join(a, "\n") != strings.Join(b, "\n") {
		t.Fatal("resume changed the playlist durations")
	}
	// Segment 30 starts at 2+2+28*4 = 116s.
	if r := get(t, resumed, 30); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "t=116.000") {
		t.Fatalf("resumed segment 30: %d %q", r.Code, r.Body.String())
	}
	if got := fr.startCount(); got != 1 {
		t.Fatalf("resume starts = %d, want 1", got)
	}
}

// The seek ramp is kept where FastStart changes the encoder, and dropped on
// VA-API, also after a CPU fallback re-enables it.
func TestSeekRampOnlyWhereFastStartChangesEncoder(t *testing.T) {
	m := vaapiTestManager(t, newFakeRunner())
	info := mustParse(t, "mkv_truehd_atmos.json")
	d := Decide(info, plexWeb, core.DecideOptions{AudioStream: -1, SubtitleStream: -1}, Policy{})
	s := &Session{m: m, sessionInput: sessionInput{info: info}}
	if s.fastStartChangesLocked(d) {
		t.Fatal("VA-API run reported a fast-start difference")
	}
	s.forceCPU = true
	if !s.fastStartChangesLocked(d) {
		t.Fatal("CPU fallback lost its ultrafast seek ramp")
	}
	if !(&Session{}).fastStartChangesLocked(d) {
		t.Fatal("a session without a manager must keep the ramp")
	}
}

func TestShortCopyOpeningSkippedReasons(t *testing.T) {
	copyTS := core.Decision{VideoCopy: true, Container: ContainerMPEGTS}
	roku := core.HLSRequest{StartupSegments: 3}
	for _, tc := range []struct {
		req       core.HLSRequest
		d         core.Decision
		fastStart bool
		offset    time.Duration
		want      string
	}{
		{roku, copyTS, false, 0, ""},
		{core.HLSRequest{}, copyTS, false, 0, "client starts on the first segment"},
		{roku, core.Decision{Container: ContainerMPEGTS}, false, 0, "video is encoded"},
		{roku, core.Decision{VideoCopy: true, Container: ContainerFMP4}, false, 0, "container fmp4"},
		{roku, copyTS, true, 0, "encoded TS fast-start ramp"},
		{roku, copyTS, false, time.Minute, "starts mid-title"},
	} {
		if got := shortCopyOpeningSkipped(tc.req, tc.d, tc.fastStart, tc.offset, time.Hour); got != tc.want {
			t.Errorf("%+v %+v: %q, want %q", tc.req.StartupSegments, tc.d, got, tc.want)
		}
	}
}

type fakeIndexedInput func(context.Context) []core.KeyframePoint

func (f fakeIndexedInput) AwaitInputKeyframes(ctx context.Context, _ string) []core.KeyframePoint {
	return f(ctx)
}

// The container index join and the packet sample run together: whichever
// settles the plan first ends the other, within their existing bounds.
func TestCopyIndexRace(t *testing.T) {
	info := mustParse(t, "mkv_truehd_atmos.json")
	info.Duration = 10 * time.Minute
	req := core.HLSRequest{SessionID: "race", InputURL: "http://127.0.0.1:1/source/race", Info: info}
	index := []core.KeyframePoint{{Time: 0, Offset: 100}, {Time: 2 * time.Second, Offset: 9000}}
	probe := func(fr *fakeRunner, fn func(context.Context) error) {
		fr.mu.Lock()
		fr.runFunc = func(ctx context.Context, cmd Command) error {
			if strings.Contains(filepath.Base(cmd.Path), "ffprobe") {
				return fn(ctx)
			}
			return errUnhandled
		}
		fr.mu.Unlock()
	}

	t.Run("index first cancels the sample", func(t *testing.T) {
		fr := newFakeRunner()
		m := newTestManager(t, fr, config.Transcode{})
		canceled := make(chan struct{})
		probe(fr, func(ctx context.Context) error { <-ctx.Done(); close(canceled); return ctx.Err() })
		input := fakeIndexedInput(func(context.Context) []core.KeyframePoint { time.Sleep(20 * time.Millisecond); return index })
		started := time.Now()
		sample, race := m.sampleCopyIndexOrAwait(t.Context(), m.FFprobePath(), req, 0, nil, input)
		if !race.beforeSample || len(race.points) != 2 || len(sample.points) != 0 {
			t.Fatalf("race = %+v sample = %+v", race, sample)
		}
		select {
		case <-canceled:
		default:
			t.Fatal("sample was not canceled")
		}
		if time.Since(started) >= inputKeyframeWait {
			t.Fatal("index join waited out its bound")
		}
	})

	t.Run("sample first ends the join", func(t *testing.T) {
		fr := newFakeRunner()
		m := newTestManager(t, fr, config.Transcode{})
		probe(fr, func(context.Context) error { return errors.New("exit status 1") })
		joinCanceled := make(chan struct{})
		input := fakeIndexedInput(func(ctx context.Context) []core.KeyframePoint { <-ctx.Done(); close(joinCanceled); return nil })
		started := time.Now()
		_, race := m.sampleCopyIndexOrAwait(t.Context(), m.FFprobePath(), req, 0, nil, input)
		if race.beforeSample || len(race.points) != 0 {
			t.Fatalf("race = %+v", race)
		}
		<-joinCanceled
		if time.Since(started) >= inputKeyframeWait {
			t.Fatal("a finished sample waited for the index bound")
		}
	})

	t.Run("index given up keeps the sample", func(t *testing.T) {
		fr := newFakeRunner()
		m := newTestManager(t, fr, config.Transcode{})
		release := make(chan struct{})
		probe(fr, func(context.Context) error { <-release; return errors.New("exit status 1") })
		input := fakeIndexedInput(func(context.Context) []core.KeyframePoint { defer close(release); return nil })
		_, race := m.sampleCopyIndexOrAwait(t.Context(), m.FFprobePath(), req, 0, nil, input)
		if race.beforeSample || len(race.points) != 0 {
			t.Fatalf("race = %+v", race)
		}
	})

	if !copySourceIndexable(info) {
		t.Fatalf("Matroska source %q not indexable", info.Container)
	}
	info.Keyframes = index
	if copySourceIndexable(info) {
		t.Fatal("an indexed source joined the index task again")
	}
	if copySourceIndexable(core.MediaInfo{Container: "mpegts", Streams: info.Streams}) {
		t.Fatal("TS source has no container index task")
	}
	landed := landedInputKeyframes(t.Context(), fakeIndexedInput(func(ctx context.Context) []core.KeyframePoint {
		if ctx.Err() == nil {
			t.Error("landed check waited")
		}
		return index
	}), req.InputURL)
	if len(landed) != 2 {
		t.Fatal("landed index not returned")
	}
}
