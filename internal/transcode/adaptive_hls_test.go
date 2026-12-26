package transcode

import (
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestAdaptiveHLSCopySwitchClock(t *testing.T) {
	avc := []string{"-c:v", "libx264", "-preset", "veryfast", "-sc_threshold", "0"}
	for _, fixture := range []struct {
		name, codec, audio, videoRange string
		channels                       string
		videoArgs                      []string
	}{
		{"h264-aac-webdl", "h264", "aac", "sdr", "2", avc},
		{"h264-dts-remux", "h264", "dca", "sdr", "6", avc},
		{"hevc-hdr10-truehd-remux", "hevc", "truehd", "hdr10", "6", []string{
			"-c:v", "libx265", "-preset", "ultrafast",
			"-x265-params", "pools=2:frame-threads=1:log-level=error:scenecut=0:open-gop=0:hdr10=1",
		}},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			testAdaptiveHLSCopySwitchClock(t, fixture.codec, fixture.audio, fixture.videoRange, fixture.channels, fixture.videoArgs...)
		})
	}
}

func testAdaptiveHLSCopySwitchClock(t *testing.T, codec, audio, videoRange, channels string, encoderArgs ...string) {
	t.Helper()
	e := newRealEnv(t, WithoutHWDetection())
	filter := "scale=854:480"
	if videoRange == "hdr10" {
		filter += ",format=yuv420p10le,setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc"
	}
	args := append([]string{"-vf", filter, "-threads", "2", "-g", "48", "-c:a", audio, "-ac", channels, "-strict", "experimental"}, encoderArgs...)
	e.gen(t, "abr.mkv", 12, args...)
	info, err := e.m.Probe(t.Context(), e.url("abr.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	info.Keyframes = e.keyframeIndex(t, "abr.mkv")
	containers := []string{ContainerFMP4}
	if codec == "h264" && audio == "aac" {
		containers = append(containers, ContainerMPEGTS)
	}
	for _, container := range containers {
		t.Run(container, func(t *testing.T) {
			d := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, VideoCodec: codec, AudioCopy: true, AudioCodec: info.Streams[1].Codec, AudioStream: 1, SubtitleStream: -1, Container: container}
			caps := core.ClientCaps{VideoCodecs: []string{codec}, AudioCodecs: []string{"aac", d.AudioCodec}, HDRFormats: []string{videoRange}}
			d, shared := AdaptiveAudio(*info, d, caps)
			if !shared || d.AudioCopy || d.AudioCodec != "aac" || !d.VideoCopy {
				t.Fatalf("unexpected shared audio decision: %+v", d)
			}
			variants, limits := AdaptiveQualityVariants(*info, d, caps, 0, 0, 0, e.m.AdaptiveQualitySupport(*info, d))
			var lower core.QualityVariant
			for _, q := range variants {
				if q.Rung.Height == 360 {
					lower = q
					break
				}
			}
			if codec == "h264" {
				lower.Decision.H264Level = 31
			}
			if lower.Rung.ID == "" {
				t.Fatalf("no lower rendition: %+v", limits)
			}
			// Give the source enough headroom to include the 360p rendition.
			info.BitrateKbps = max(info.BitrateKbps, 2500)
			hs, err := e.m.StartHLS(t.Context(), core.HLSRequest{
				InputURL: e.url("abr.mkv"), Info: *info, Decision: d, SegmentDuration: 3 * time.Second,
				Continuous: true, LazyStart: true, AdaptiveHLS: true, QualityRungs: true,
				QualityRungIDs: []string{lower.Rung.ID}, QualityVariants: []core.QualityVariant{lower},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer hs.Close()
			s := hs.(*Session)
			rungs := s.AdaptiveRungs()
			if len(rungs) != 2 || rungs[0].ID != "base" || rungs[1].ID != lower.Rung.ID {
				t.Fatalf("unexpected adaptive ladder (%s): %+v", s.AdaptiveHLSUnavailable(), rungs)
			}
			for _, r := range rungs {
				if r.Codec != codec || r.DynamicRange != videoRange || !strings.HasSuffix(r.Codecs, ",mp4a.40.2") {
					t.Fatalf("unexpected variant declaration: %+v", r)
				}
			}
			s.adaptiveMaxKbps = lower.Rung.Bandwidth / 1000
			if got := s.AdaptiveRungs(); len(got) != 1 || got[0].ID != lower.Rung.ID {
				t.Fatalf("peak cap did not exclude base: %+v", got)
			}
			s.adaptiveMaxKbps--
			if got := s.AdaptiveRungs(); len(got) != 1 || got[0].ID != lower.Rung.ID || got[0].Bandwidth != rungs[1].Bandwidth {
				t.Fatalf("cap below the ladder lost the lowest encode or changed its declared peak: %+v", got)
			}
			w := httptest.NewRecorder()
			s.ServeRungPlaylist(w, httptest.NewRequest(http.MethodGet, "/", nil), lower.Rung.ID)
			if w.Code != http.StatusOK {
				t.Fatalf("above-cap fallback playlist returned %d", w.Code)
			}
			s.adaptiveMaxKbps = 0
			durations := func(id string) []string {
				w := httptest.NewRecorder()
				s.ServeRungPlaylist(w, httptest.NewRequest(http.MethodGet, "/", nil), id)
				var out []string
				for _, line := range strings.Split(w.Body.String(), "\n") {
					if strings.HasPrefix(line, "#EXTINF:") || strings.HasPrefix(line, "#EXT-X-DISCONTINUITY") {
						out = append(out, line)
					}
				}
				return out
			}
			if base, low := durations("base"), durations(lower.Rung.ID); len(base) < 3 || !slices.Equal(base, low) || s.runSeq != 0 {
				t.Fatalf("expected aligned, lazy lists: base=%v low=%v runs=%d", base, low, s.runSeq)
			}
			span := func(id string, n int, name string) (float64, float64, float64, float64) {
				fetch := func(segment int) []byte {
					w := httptest.NewRecorder()
					r := mediaRequest(s, httptest.NewRequest(http.MethodGet, "/", nil), segment)
					s.ServeRungSegment(w, r, id, segment)
					if w.Code != 200 {
						t.Fatalf("rung %s segment %d: %d %s", id, segment, w.Code, w.Body.String())
					}
					return w.Body.Bytes()
				}
				var init []byte
				if container == ContainerFMP4 {
					init = fetch(InitSegment)
				}
				body := fetch(n)
				start, end, key := e.videoSpanKey(t, container, init, body, name)
				if !key {
					t.Fatalf("%s starts without random access", name)
				}
				if name == "lower" {
					streams := e.probeFile(t, filepath.Join(e.dir, name+"."+segmentExt(container)))
					if len(streams) != 2 || streams[1].CodecName != "aac" || streams[1].Channels != info.Streams[1].Channels {
						t.Fatalf("expected AAC with %d channels: %+v", info.Streams[1].Channels, streams)
					}
					if videoRange == "hdr10" && (streams[0].ColorTransfer != "smpte2084" || streams[0].PixelFormat != "yuv420p10le") {
						t.Fatalf("expected 10-bit PQ video: %+v", streams[0])
					}
				}
				audioStart, audioEnd := e.audioPacketSpan(t, append(append([]byte(nil), init...), body...), "audio-"+name+"."+segmentExt(container))
				t.Logf("%s video PTS %.6f..%.6f, audio PTS %.6f..%.6f", name, start, end, audioStart, audioEnd)
				return start, end, audioStart, audioEnd
			}
			_, p1, _, pa1 := span("base", 0, "base-opening")
			b0, b1, ba0, ba1 := span("base", 1, "base-before")
			l0, l1, la0, la1 := span(lower.Rung.ID, 1, "lower")
			u0, u1, ua0, _ := span("base", 2, "base-after")
			// MKV/MP4 edit lists and TS use different time bases. Compare the
			// presentation boundaries within Matroska's millisecond clock quantization.
			if container == ContainerFMP4 {
				for i, verified := range s.AdaptiveRungs() {
					if verified.Codecs != rungs[i].Codecs || verified.OutputCodecs == "" || rungs[i].Codecs != verified.OutputCodecs {
						t.Fatalf("cold and authored codecs differ for %s: %q vs %q", verified.ID, rungs[i].Codecs, verified.OutputCodecs)
					}
				}
				if codec == "h264" {
					s.mu.Lock()
					// Diagnostics for a later run cannot rewrite the original declaration.
					s.outputCodecs[0] = "avc1.640c1f,mp4a.40.2"
					s.mu.Unlock()
					if got := s.AdaptiveRungs()[0].Codecs; got != rungs[0].Codecs {
						t.Fatalf("late encoder diagnostics rewrote CODECS: %q", got)
					}
				}
			}
			// Independently primed AAC can round a cut to adjacent access
			// units. A switch must not introduce drift beyond that rounding.
			const audioTolerance = 1024.0/48000 + .00001
			if math.Abs(pa1-la0) > audioTolerance || math.Abs(ba0-la0) > audioTolerance ||
				math.Abs(ba1-la1) > audioTolerance || math.Abs(la1-ua0) > audioTolerance {
				t.Fatalf("unaligned audio: opening ends %.6f, base %.6f..%.6f lower %.6f..%.6f next %.6f", pa1, ba0, ba1, la0, la1, ua0)
			}
			if math.Abs(p1-l0) > .0011 || math.Abs(b0-l0) > .0011 || math.Abs(b1-l1) > .0011 || math.Abs(l1-u0) > .0011 || u1 <= u0 {
				t.Fatalf("unaligned down/up switch: base %.6f..%.6f lower %.6f..%.6f next %.6f..%.6f", b0, b1, l0, l1, u0, u1)
			}
		})
	}
}

func TestAdaptiveHLSRetiresIdleRendition(t *testing.T) {
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{ABRLadder: true, MaxTranscodes: 1})
	req := ladderEncodeRequest(t, "adaptive-idle", 2*time.Minute)
	req.LazyStart, req.Continuous, req.AdaptiveHLS = true, true, true
	s := startSession(t, m, req)
	req.SessionID = "adaptive-waiting"
	req.Decision.Container = ContainerFMP4
	other := startSession(t, m, req)
	rungs := s.AdaptiveRungs()
	if len(rungs) < 2 || fr.startCount() != 0 {
		t.Fatalf("expected lazy ladder, got %d rungs and %d starts", len(rungs), fr.startCount())
	}
	w := httptest.NewRecorder()
	r := mediaRequest(s, httptest.NewRequest(http.MethodGet, "/", nil), 0)
	s.ServeRungSegment(w, r, rungs[1].ID, 0)
	if w.Code != http.StatusOK {
		t.Fatalf("first rendition fetch: %d", w.Code)
	}
	w = httptest.NewRecorder()
	r = mediaRequest(other, httptest.NewRequest(http.MethodGet, "/", nil), InitSegment)
	r.Header.Set("Range", "bytes=0-")
	other.ServeRungSegment(w, r, other.AdaptiveRungs()[0].ID, InitSegment)
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "5" {
		t.Fatalf("concurrent rendition init = %d, Retry-After = %q", w.Code, w.Header().Get("Retry-After"))
	}
	s.mu.Lock()
	retired := s.cur != nil && s.cur.track == 1 &&
		s.retireIdleAdaptiveRunLocked(s.adaptiveLastRequest.Add(adaptiveRungIdle)) && s.cur == nil && s.resumeAt == -1
	s.mu.Unlock()
	if !retired {
		t.Fatal("idle rendition kept an encoder or scheduled a restart")
	}
}

// A real HTTP byte-range input with a bounded, incomplete packet sample
// simulates playback reaching the encoder before the remote index is ready.
func TestAdaptiveHLSRemoteUnindexedClockAndDownFailover(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection(), withCopySample(64))
	const name = "remote-webdl.mp4"
	e.gen(t, name, 10, "-vf", "scale=1920:1080", "-c:v", "libx264", "-preset", "veryfast", "-g", "48",
		"-sc_threshold", "0", "-c:a", "aac", "-ac", "2", "-movflags", "+faststart")
	info, err := e.m.Probe(t.Context(), e.url(name))
	if err != nil {
		t.Fatal(err)
	}
	info.BitrateKbps = 5000
	d := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, VideoCodec: "h264", AudioCopy: true, AudioCodec: "aac",
		AudioStream: 1, SubtitleStream: -1, Container: ContainerFMP4}
	caps := core.ClientCaps{Remote: true, VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac", "ac3", "eac3"}, MaxHeight: 1080}
	d, ok := AdaptiveAudio(*info, d, caps)
	if !ok {
		t.Fatal("common audio unavailable")
	}
	slow, _ := AdaptiveQualityVariants(*info, d, caps, 1920, 1080, 1100, e.m.AdaptiveQualitySupport(*info, d))
	if len(slow) != 1 || slow[0].Rung.Height != 360 || slow[0].Rung.Bandwidth > 1100000 {
		t.Fatalf("slow link lost the lowest rung: %+v", slow)
	}

	rungs, _ := AdaptiveQualityVariants(*info, d, caps, 1920, 1080, 5000, e.m.AdaptiveQualitySupport(*info, d))
	req := core.HLSRequest{InputURL: e.url(name), Info: *info, Decision: d, AdaptiveHLS: true, AdaptiveEncodeTop: true, AdaptiveMaxKbps: 5000,
		QualityRungs: true, QualityVariants: rungs}
	for _, variant := range rungs {
		req.QualityRungIDs = append(req.QualityRungIDs, variant.Rung.ID)
	}
	hs, err := e.m.StartHLS(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer hs.Close()
	s := hs.(*Session)
	before := s.AdaptiveRungs()
	if len(before) < 3 || before[0].Height != 1080 || before[0].Bandwidth > 5000000 ||
		s.Decision().VideoCopy || s.AdaptiveHLSUnavailable() != "" {
		t.Fatalf("unindexed HTTP input did not produce a safe master: %+v (%s)", before, s.AdaptiveHLSUnavailable())
	}
	if _, err := s.ReduceOutputBitrate(t.Context(), e.url(name), 2500); err != nil {
		t.Fatal(err)
	}
	after := s.AdaptiveRungs()
	if len(after) != 2 || after[0].Bandwidth > 2500000 || after[0].Bandwidth <= after[1].Bandwidth {
		t.Fatalf("down-failover did not retain a capped switching set: %+v", after)
	}
	for _, variant := range after {
		fetch := func(segment int) []byte {
			w := httptest.NewRecorder()
			r := mediaRequest(s, httptest.NewRequest(http.MethodGet, "/", nil), segment)
			s.ServeRungSegment(w, r, variant.ID, segment)
			if w.Code != http.StatusOK {
				t.Fatalf("rung %s segment %d: %d", variant.ID, segment, w.Code)
			}
			return w.Body.Bytes()
		}
		start, end, key := e.videoSpanKey(t, ContainerFMP4, fetch(InitSegment), fetch(0), variant.ID)
		if !key || math.Abs(start) > .0011 || math.Abs(end-.5) > .0011 {
			t.Fatalf("unaligned encoded rung %s: %f..%f key=%v", variant.ID, start, end, key)
		}
	}
}

// The source failover can change the delivery budget without changing the
// playlist generation. A fixed-copy player must still be able to fetch it.
func TestLocalCopyPlaylistSurvivesAdaptiveBitrateCap(t *testing.T) {
	m := newTestManager(t, newFakeRunner(), config.Transcode{})
	req := remuxRequest(t, "fixed-copy", 2*time.Minute)
	req.Decision.Container = ContainerFMP4
	req.AdaptiveHLS, req.LazyStart = true, true
	req.AdaptiveUnavailable = "local_video_copy"
	req.QualityRungs = true
	lower := req.Decision
	lower.Kind, lower.VideoCopy, lower.BitrateKbps = core.DecisionTranscode, false, 800
	req.QualityRungIDs = []string{"lower"}
	req.QualityVariants = []core.QualityVariant{{Rung: core.HLSRung{ID: "lower", Width: 640, Height: 360, Bandwidth: 1000000}, Decision: lower}}
	s := startSession(t, m, req)

	playlist := httptest.NewRecorder()
	s.ServeRungPlaylist(playlist, httptest.NewRequest(http.MethodGet, "/base/index.m3u8", nil), "base")
	name := s.segName(0)
	if playlist.Code != http.StatusOK || !strings.Contains(playlist.Body.String(), name) {
		t.Fatalf("missing opening segment: %d", playlist.Code)
	}
	_, capErr := s.CapAdaptiveBitrate(req.InputURL, 1000)
	w := httptest.NewRecorder()
	s.ServeRungSegment(w, httptest.NewRequest(http.MethodGet, "/base/"+name, nil), "base", 0)
	if w.Code != http.StatusOK {
		t.Fatalf("advertised segment: %d %s (cap error: %v)", w.Code, w.Body.String(), capErr)
	}
	if !errors.Is(capErr, core.ErrNotAvailable) {
		t.Fatalf("fixed copy accepted adaptive cap: %v", capErr)
	}
}

func TestColdSourceAdaptiveOpeningKeepsOneSecondCutsBeforeSteadyGrid(t *testing.T) {
	m := newTestManager(t, newFakeRunner(), config.Transcode{})
	req := remuxRequest(t, "cold-source-opening", 2*time.Minute)
	req.Decision.Container = ContainerFMP4
	req.Decision.Kind, req.Decision.VideoCopy = core.DecisionTranscode, false
	req.Decision.VideoCodec, req.Decision.ColdSourceOpening = "h264", true
	req.AdaptiveHLS, req.Continuous, req.LazyStart = true, true, true
	s := startSession(t, m, req)
	for segment, expected := range []time.Duration{time.Second, time.Second, time.Second, time.Second, DefaultSegmentDuration} {
		if got := s.plan.Dur(segment); got != expected {
			t.Fatalf("segment %d duration = %s, want %s", segment, got, expected)
		}
	}
}

func TestAdaptivePrimeUsesFirstOpeningVariant(t *testing.T) {
	runner := newFakeRunner()
	m := newTestManager(t, runner, config.Transcode{})
	req := remuxRequest(t, "opening-variant", 2*time.Minute)
	req.Decision.Kind, req.Decision.VideoCopy, req.Decision.VideoCodec = core.DecisionTranscode, false, "h264"
	req.Decision.Container = ContainerFMP4
	req.AdaptiveHLS, req.Continuous, req.LazyStart = true, true, true
	s := startSession(t, m, req)

	s.mu.Lock()
	base := s.rungs[0]
	base.width, base.height, base.peakKbps = 1920, 1080, 9000
	lower, higher := base, base
	lower.id, lower.width, lower.height, lower.peakKbps = "720p4m", 1280, 720, 4800
	higher.id, higher.width, higher.height, higher.peakKbps = "720p6m", 1280, 720, 7200
	s.rungs = []rung{base, lower, higher}
	s.mu.Unlock()

	master := AdaptiveOpeningRungs(s.AdaptiveRungs())
	if len(master) != 3 || master[0].ID != "720p6m" || master[0].Bandwidth != 7_200_000 {
		t.Fatalf("opening master ladder = %+v", master)
	}
	s.PrimeOpening()
	s.mu.Lock()
	var primed core.HLSRung
	if s.cur != nil {
		primed = s.rungsLocked()[s.cur.track]
	}
	s.mu.Unlock()
	if runner.startCount() != 1 || primed.ID != master[0].ID || primed.Bandwidth != master[0].Bandwidth {
		t.Fatalf("started %d encoders, primed %+v, first master variant %+v", runner.startCount(), primed, master[0])
	}
}

func TestAdaptiveOpeningDemandKeepsQualityAboveWANFloor(t *testing.T) {
	runner := newFakeRunner()
	m := newTestManager(t, runner, config.Transcode{})
	req := remuxRequest(t, "opening-demand", 2*time.Minute)
	req.Decision.Kind, req.Decision.VideoCopy, req.Decision.VideoCodec = core.DecisionTranscode, false, "h264"
	req.Decision.Container = ContainerFMP4
	req.AdaptiveHLS, req.Continuous, req.LazyStart = true, true, true
	s := startSession(t, m, req)

	s.mu.Lock()
	base := s.rungs[0]
	base.width, base.height, base.peakKbps = 1280, 536, 3100
	lower, floor := base, base
	lower.id, lower.width, lower.height, lower.peakKbps = "480p", 852, 356, 1800
	floor.id, floor.width, floor.height, floor.peakKbps = "240p204k", 422, 176, 300
	s.decision.Reason = lowerQualityForCapacity
	s.rungs = []rung{base, lower, floor}
	s.mu.Unlock()

	rungs := s.AdaptiveRungs()
	if len(rungs) != 3 {
		t.Fatalf("adaptive renditions = %+v", rungs)
	}
	for _, tc := range []struct {
		previous core.HLSRung
		want     string
	}{
		{core.HLSRung{}, "base"},
		{rungs[2], "base"},
		{rungs[1], "480p"},
	} {
		if got := s.PreferAdaptiveOpening(tc.previous, 70_000); got != tc.want {
			t.Fatalf("opening after %q = %q, want %q", tc.previous.ID, got, tc.want)
		}
	}
	if runner.startCount() != 0 {
		t.Fatalf("opening selection started %d encoders", runner.startCount())
	}
}

func TestAdaptiveOpeningKeepsHDRPicture(t *testing.T) {
	for _, dynamicRange := range []string{rangeHDR10, rangeHLG, rangeDV} {
		t.Run(dynamicRange, func(t *testing.T) {
			top := core.HLSRung{ID: "base", Height: 2160, Bandwidth: 40_000_000, Codec: "hevc", DynamicRange: dynamicRange}
			sdr := core.HLSRung{ID: "sdr", Height: 720, Bandwidth: 4_000_000, Codec: "h264", DynamicRange: rangeSDR}
			otherCodec := core.HLSRung{ID: "av1", Height: 720, Bandwidth: 5_000_000, Codec: "av1", DynamicRange: dynamicRange}
			hdr1080 := core.HLSRung{ID: "hdr1080", Height: 1080, Bandwidth: 8_000_000, Codec: top.Codec, DynamicRange: dynamicRange}
			hdr720 := core.HLSRung{ID: "hdr720", Height: 720, Bandwidth: 6_000_000, Codec: top.Codec, DynamicRange: dynamicRange}
			for _, tc := range []struct {
				rungs []core.HLSRung
				want  string
			}{
				{[]core.HLSRung{top, otherCodec, sdr}, top.ID},
				{[]core.HLSRung{top, hdr1080, otherCodec, sdr}, hdr1080.ID},
				{[]core.HLSRung{top, hdr1080, hdr720, otherCodec, sdr}, hdr720.ID},
			} {
				if got := AdaptiveOpeningRungs(tc.rungs)[0].ID; got != tc.want {
					t.Fatalf("opening rendition = %q, want %q", got, tc.want)
				}
			}
		})
	}
}
