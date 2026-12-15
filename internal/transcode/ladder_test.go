package transcode

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestMatroskaNativeRenditionsCannotReplaceActiveEncoderDuringProbes(t *testing.T) {
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{ABRLadder: true})
	req := remuxRequest(t, "native-single-rendition", time.Hour)
	req.Decision.Container = ContainerMatroska
	req.Info.Keyframes = everyKeyframe(req.Info.Duration, DefaultSegmentDuration)
	// Encode primaries still get a ladder; copy/Direct Stream sessions do not.
	enc := req.Decision
	enc.VideoCopy, enc.Kind = false, core.DecisionTranscode
	enc.VideoCodec, enc.BitrateKbps = "h264", 20000
	if len(buildRungs(req.Info, enc, adaptiveSettings{Ladder: true})) < 2 {
		t.Fatal("fixture must otherwise produce multiple qualities")
	}
	s := startSession(t, m, req)
	if rungs := s.Rungs(); len(rungs) != 1 || rungs[0].ID != "base" {
		t.Fatalf("native player can probe speculative encoders: %+v", rungs)
	}
	for _, rung := range []string{"1080p8m", "720p4m", "480p1500k", "360p800k"} {
		rec := httptest.NewRecorder()
		s.ServeRungSegment(rec, mediaRequest(s, httptest.NewRequest("GET", "/header", nil), InitSegment), rung, InitSegment)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("unadvertised rung %s = %d", rung, rec.Code)
		}
	}
	if fr.startCount() != 1 {
		t.Fatalf("header probes restarted encoder %d times", fr.startCount())
	}
	if rec := get(t, s, 0); rec.Code != 200 {
		t.Fatalf("base stream interrupted: %d", rec.Code)
	}
}

func ladderInfo(h, bitrate int) core.MediaInfo {
	return core.MediaInfo{
		Container: "mkv", Duration: 10 * time.Minute, BitrateKbps: bitrate,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264", Width: h * 16 / 9, Height: h, FrameRate: 23.976},
			{Index: 1, Type: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, BitrateKbps: 192},
		},
	}
}

func TestBuildRungsBelowSourceOnly(t *testing.T) {
	adapt := adaptiveSettings{Ladder: true}
	info := ladderInfo(2160, 40000)
	// Video copy without LadderUnderCopy: primary only.
	copyPrimary := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, AudioStream: 1, Container: ContainerMPEGTS}
	if got := buildRungs(info, copyPrimary, adapt); len(got) != 1 || got[0].id != "base" || got[0].height != 2160 {
		t.Fatalf("copy ladder = %+v", got)
	}
	// With LadderUnderCopy: full soft range (legacy abrLadder under copy).
	under := adaptiveSettings{Ladder: true, LadderUnderCopy: true}
	got := buildRungs(info, copyPrimary, under)
	var underIDs []string
	for _, r := range got {
		underIDs = append(underIDs, r.id)
	}
	if strings.Join(underIDs, ",") != "base,1080p8m,720p4m,480p1500k,360p800k" {
		t.Fatalf("under-copy ladder = %v", underIDs)
	}
	for _, r := range got[1:] {
		if r.decision.VideoCopy || r.decision.VideoCodec != "h264" {
			t.Errorf("under-copy soft rung %+v / %+v", r, r.decision)
		}
	}
	// Transcode primary: cheaper rungs below the source.
	primary := core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", MaxHeight: 2160, BitrateKbps: 40000, AudioStream: 1, AudioCodec: "aac", Container: ContainerMPEGTS}
	rungs := buildRungs(info, primary, adapt)
	var ids []string
	for _, r := range rungs {
		ids = append(ids, r.id)
	}
	want := []string{"base", "1080p8m", "720p4m", "480p1500k", "360p800k"}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("rungs = %v", ids)
	}
	if rungs[0].height != 2160 || rungs[1].height != 1080 || rungs[1].decision.BitrateKbps != 8000 || rungs[1].decision.VideoCopy {
		t.Errorf("rungs: %+v / %+v", rungs[0], rungs[1].decision)
	}
	if !strings.HasPrefix(rungs[1].codecs, "avc1.") || !strings.Contains(rungs[1].codecs, "mp4a") {
		t.Errorf("codecs %q", rungs[1].codecs)
	}
	// 720p source: no 1080/720 rungs.
	rungs = buildRungs(ladderInfo(720, 5000), primary, adapt)
	if len(rungs) != 3 || rungs[1].id != "480p1500k" {
		t.Errorf("720p rungs = %+v", rungs)
	}
	// Ladder off: just the primary.
	if got := buildRungs(info, primary, adaptiveSettings{}); len(got) != 1 {
		t.Errorf("ladder off = %d rungs", len(got))
	}
}

func TestSDRHEVCLadderRequiresClientAndHardwareSupport(t *testing.T) {
	req := ladderEncodeRequest(t, "hevc-ladder", time.Minute)
	req.Decision.VideoCodec = "hevc"
	req.Decision.Container = ContainerFMP4
	for _, tc := range []struct {
		name     string
		codecs   []string
		hardware core.HWAccel
		wantHEVC bool
	}{
		{"supported", []string{"h264", "hevc"}, core.HWAccel{Name: AccelVAAPI, Encoders: []string{"hevc_vaapi"}}, true},
		{"unknown client", nil, core.HWAccel{Name: AccelVAAPI, Encoders: []string{"hevc_vaapi"}}, false},
		{"software only", []string{"hevc"}, core.HWAccel{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := (&Manager{}).setTestState(hardwareState{hw: tc.hardware})
			req.LadderVideoCodecs = tc.codecs
			adapt := adaptiveSettings{
				Ladder:        true,
				LadderSDRHEVC: m.useSDRHEVCLadder(req, core.ProtocolHLS, req.Decision),
			}
			rungs := buildRungs(req.Info, req.Decision, adapt)
			if len(rungs) < 2 || rungs[1].decision.VideoCodec != "h264" {
				t.Fatalf("missing original lower H.264 encode: %+v", rungs)
			}
			gotHEVC := len(rungs) > 2 && rungs[2].id == rungs[1].id+"-hevc" && rungs[2].decision.VideoCodec == "hevc"
			if gotHEVC != tc.wantHEVC {
				t.Fatalf("want HEVC alternative %t, got %+v", tc.wantHEVC, rungs)
			}
		})
	}
}

// ladderEncodeRequest is a high-bitrate encode primary so ABR can attach
// cheaper rungs (video-copy sessions no longer get a ladder).
func ladderEncodeRequest(t *testing.T, id string, dur time.Duration) core.HLSRequest {
	t.Helper()
	req := remuxRequest(t, id, dur)
	v := req.Info.Video()
	h, br := 1080, 12000
	if v != nil {
		if v.Height > 0 {
			h = v.Height
		}
		if v.BitrateKbps > 0 {
			br = max(v.BitrateKbps, 12000)
		}
	}
	req.Decision = core.Decision{
		Kind: core.DecisionTranscode, VideoCodec: "h264", MaxHeight: h, BitrateKbps: br,
		AudioStream: 1, AudioCodec: "aac", Container: ContainerMPEGTS,
	}
	return req
}

func ladderEncodeDASHRequest(t *testing.T, id string, dur time.Duration) core.HLSRequest {
	t.Helper()
	req := ladderEncodeRequest(t, id, dur)
	req.Protocol = core.ProtocolDASH
	req.Decision.Container = ContainerFMP4
	return req
}

func TestBuildRungsRespectCap(t *testing.T) {
	adapt := adaptiveSettings{Ladder: true}
	// Primary already transcoded down to a 4000 kbps / 720p cap: rungs at
	// or above it must be omitted.
	info := ladderInfo(2160, 40000)
	primary := core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", MaxHeight: 720, BitrateKbps: 4000, AudioStream: 1, AudioCodec: "aac", Container: ContainerMPEGTS}
	rungs := buildRungs(info, primary, adapt)
	if len(rungs) != 3 {
		t.Fatalf("rungs = %+v", rungs)
	}
	if rungs[1].id != "480p1500k" || rungs[2].id != "360p800k" {
		t.Errorf("capped rungs = %v, %v", rungs[1].id, rungs[2].id)
	}
	if rungs[0].height != 720 || rungs[0].avgKbps != 4000 {
		t.Errorf("base = %+v", rungs[0])
	}
}

func TestLadderSessionLazyRungStart(t *testing.T) {
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{ABRLadder: true})
	s := startSession(t, m, ladderEncodeRequest(t, "lad", 10*time.Minute))
	rungs := s.Rungs()
	if len(rungs) < 3 || rungs[0].ID != "base" {
		t.Fatalf("rungs = %+v", rungs)
	}
	var low core.HLSRung
	for _, r := range rungs {
		if r.ID == "720p4m" {
			low = r
		}
	}
	if low.ID == "" || low.Height != 720 || low.Bandwidth <= 0 || low.Codecs == "" {
		t.Fatalf("720 rung = %+v", low)
	}
	// Metadata is lazy; request the first segment before testing cached
	// older media after a later switch.
	if r := get(t, s, 0); r.Code != 200 {
		t.Fatalf("base segment 0: %d", r.Code)
	}
	// Primary only until a lower rung is requested.
	if r := get(t, s, 3); r.Code != 200 {
		t.Fatalf("base segment 3: %d", r.Code)
	}
	if fr.startCount() != 1 {
		t.Fatalf("starts = %d, want 1", fr.startCount())
	}
	primaryProc := fr.lastProc()
	// Rung playlist shares the timeline numbering.
	rec := httptest.NewRecorder()
	s.ServeRungPlaylist(rec, httptest.NewRequest(http.MethodGet, "/720p4m/index.m3u8", nil), "720p4m")
	if n := strings.Count(rec.Body.String(), "#EXTINF"); n != 150 {
		t.Errorf("rung playlist segments = %d", n)
	}
	// A segment on the lower rung lazily switches the one encoder there.
	rec = httptest.NewRecorder()
	s.ServeRungSegment(rec, mediaRequest(s, httptest.NewRequest(http.MethodGet, "/720p4m/00010.ts", nil), 10), "720p4m", 10)
	if rec.Code != 200 || !strings.HasPrefix(rec.Body.String(), "segment 10") {
		t.Fatalf("rung segment 10: %d %q", rec.Code, rec.Body.String())
	}
	waitFor(t, "previous rung stop after handoff", primaryProc.wasKilled)
	last := fr.lastStart()
	mustContain(t, last, "-start_number 10", "scale_vt=w=1280:h=720")
	mustNotContain(t, last, "-c:v copy")
	if !strings.Contains(argValue(last, "-hls_segment_filename"), "rung-720p4m") {
		t.Errorf("rung segment dir: %v", last)
	}
	// Unknown rung 404s.
	rec = httptest.NewRecorder()
	s.ServeRungSegment(rec, mediaRequest(s, httptest.NewRequest(http.MethodGet, "/x", nil), 0), "nope", 0)
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown rung: %d", rec.Code)
	}
	// Primary segments already on disk are still served without a restart.
	starts := fr.startCount()
	if r := get(t, s, 1); r.Code != 200 {
		t.Fatalf("base segment 1: %d", r.Code)
	}
	if fr.startCount() != starts {
		t.Error("serving a finished base segment restarted the encoder")
	}
}

func TestDASHLadderMPDAndLazyRep(t *testing.T) {
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{ABRLadder: true})
	s := startDASHSession(t, m, ladderEncodeDASHRequest(t, "dlad", 10*time.Minute))
	rec := httptest.NewRecorder()
	s.ServeManifest(rec, httptest.NewRequest(http.MethodGet, "/start.mpd", nil))
	body := rec.Body.String()
	if rec.Code != 200 {
		t.Fatalf("mpd: %d %s", rec.Code, body)
	}
	videoReps := strings.Count(body, "mimeType=\"video/mp4\"")
	if videoReps < 2 {
		t.Fatalf("video representations = %d\n%s", videoReps, body)
	}
	if !strings.Contains(body, "contentType=\"video\"") {
		t.Errorf("video reps are not one AdaptationSet:\n%s", body)
	}
	// Every representation is $Number$-aligned on the session timeline.
	if !strings.Contains(body, "startNumber=\"0\"") {
		t.Errorf("no aligned startNumber:\n%s", body)
	}
	// The extra representation (track 2) serves segments, switching the
	// encoder to that rung's decision.
	rec = httptest.NewRecorder()
	s.ServeMedia(rec, httptest.NewRequest(http.MethodGet, "/2/0.m4s", nil), 2, 0)
	if rec.Code != 200 || rec.Body.Len() == 0 {
		t.Fatalf("rep 2 segment 0: %d", rec.Code)
	}
}

// Rungs are genuine steps down: their class sits visibly below the
// primary's picture height (798p and 800p are the 720p class, 1036p the
// 1080p class), they are fitted into the class's 16:9 box so scope
// pictures shrink by width, and the encoder makes exactly the advertised
// size.
func TestBuildRungsByResolutionClass(t *testing.T) {
	under := adaptiveSettings{Ladder: true, LadderUnderCopy: true}
	copyPrimary := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, AudioStream: 1, Container: ContainerMPEGTS}
	for _, tc := range []struct {
		w, h int
		want string
	}{
		{1920, 798, "base,480p1500k@852x354,360p800k@640x266"},
		{1280, 798, "base,480p1500k@770x480,360p800k@576x360"},
		{1436, 798, "base,480p1500k@852x474,360p800k@636x354"},
		{1920, 800, "base,480p1500k@850x354,360p800k@638x266"},
		{1920, 1036, "base,720p4m@1278x690,480p1500k@852x460,360p800k@638x344"},
		{1920, 1080, "base,720p4m@1280x720,480p1500k@852x480,360p800k@640x360"},
		{3840, 2160, "base,1080p8m@1920x1080,720p4m@1280x720,480p1500k@852x480,360p800k@640x360"},
		{3840, 1600, "base,1080p8m@1920x800,720p4m@1276x532,480p1500k@850x354,360p800k@638x266"},
		{1280, 536, "base,360p800k@640x268"},
		{1280, 720, "base,480p1500k@852x480,360p800k@640x360"},
		{854, 480, "base,360p800k@636x358"},
		{640, 360, "base"},
	} {
		info := ladderInfo(tc.h, 40000)
		info.Streams[0].Width = tc.w
		var got []string
		for _, r := range buildRungs(info, copyPrimary, under) {
			id := r.id
			if r.id != "base" {
				id = fmt.Sprintf("%s@%dx%d", r.id, r.width, r.height)
				if w, h := outputSize(tc.w, tc.h, r.decision.MaxHeight); w != r.width || h != r.height {
					t.Errorf("%dx%d %s: encoder output %dx%d", tc.w, tc.h, r.id, w, h)
				}
			}
			got = append(got, id)
		}
		if strings.Join(got, ",") != tc.want {
			t.Errorf("%dx%d ladder = %v, want %s", tc.w, tc.h, got, tc.want)
		}
	}
}

// A healthy link must never prefer a rung: each rung is at most two thirds
// of the variant above it, and a copied original advertises the peak of
// the bytes it actually sends, not of source audio it drops.
func TestBuildRungsHealthyLinkKeepsOriginal(t *testing.T) {
	under := adaptiveSettings{Ladder: true, LadderUnderCopy: true}
	// A ~5 Mbps 1080p WEB release: a 4 Mbps "720p" rung is no real step down.
	info := ladderInfo(1080, 5000)
	copyPrimary := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, AudioStream: 1, Container: ContainerMPEGTS}
	var ids []string
	for _, r := range buildRungs(info, copyPrimary, under) {
		ids = append(ids, r.id)
	}
	if strings.Join(ids, ",") != "base,480p1500k,360p800k" {
		t.Fatalf("5 Mbps 1080p ladder = %v", ids)
	}
	// EAC3 5.1 at 640 kbps re-encoded to stereo AAC: BANDWIDTH drops the
	// difference instead of advertising the file's peak.
	info.Streams[1] = core.StreamInfo{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000, BitrateKbps: 640}
	d := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCodec: "aac", AudioChannels: 2, AudioStream: 1, Container: ContainerMPEGTS}
	base := buildRungs(info, d, under)[0]
	file := HLSCopyPeakKbps(info, 0)
	if dropped := info.BitrateKbps - base.avgKbps; dropped <= 0 || base.peakKbps != file-dropped {
		t.Fatalf("base peak %d avg %d, file peak %d", base.peakKbps, base.avgKbps, file)
	}
}

// One contract covers the MSE startup invariants: metadata is free, first
// selected rendition starts once, and every rung advertises the same clock.
func TestMSELazyContinuousRenditions(t *testing.T) {
	t.Run("decoder and policy ladder limits", func(t *testing.T) {
		for n, codecs := range [][]string{{}, {"hevc"}, {"h264"}} {
			fr := newFakeRunner()
			m := newTestManager(t, fr, config.Transcode{ABRLadder: true})
			req := ladderEncodeRequest(t, fmt.Sprintf("caps-%d", n), 10*time.Minute)
			req.LazyStart, req.Continuous = true, true
			req.LadderVideoCodecs = codecs
			s := startSession(t, m, req)
			if n < 2 && len(s.Rungs()) != 1 {
				t.Fatal("unapproved encoded rungs", s.Rungs())
			}
			if n == 2 && len(s.Rungs()) < 2 {
				t.Fatal("approved ladder missing")
			}
			if fr.startCount() != 0 {
				t.Fatal("metadata started encoder")
			}
		}
		info := ladderEncodeRequest(t, "geometry", time.Minute).Info
		caps := core.ClientCaps{VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}}
		d := Decide(info, caps, core.DecideOptions{MaxWidth: 1280, MaxHeight: 1080, MaxBitrateKbps: 4000, AudioStream: -1, SubtitleStream: -1}, Policy{})
		for _, r := range buildRungs(info, d, adaptiveSettings{Ladder: true}) {
			if r.width > 1280 || r.height > 1080 || r.avgKbps > 4000 {
				t.Fatalf("rung exceeds caps: %+v", r)
			}
		}
	})
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{ABRLadder: true})
	req := ladderEncodeRequest(t, "mse-lazy", 10*time.Minute)
	req.LazyStart, req.Continuous, req.Diagnostics = true, true, true
	req.Decision.Container = ContainerFMP4
	s := startSession(t, m, req)
	if n := fr.startCount(); n != 0 {
		t.Fatalf("metadata started %d encoders", n)
	}
	var clock string
	for _, rung := range s.Rungs() {
		if rung.OutputCodecs != "" {
			t.Fatal("unproduced output claims verified codecs")
		}
		rec := httptest.NewRecorder()
		s.ServeRungPlaylist(rec, httptest.NewRequest("GET", "/"+rung.ID+"/index.m3u8", nil), rung.ID)
		playlist := rec.Body.String()
		if !strings.Contains(playlist, "#EXT-X-MAP") || strings.Contains(playlist, "#EXT-X-DISCONTINUITY") {
			t.Fatalf("noncontinuous fMP4: %s", playlist)
		}
		var durations []string
		for _, line := range strings.Split(playlist, "\n") {
			if strings.HasPrefix(line, "#EXTINF") {
				durations = append(durations, line)
			}
		}
		got := strings.Join(durations, "\n")
		if clock == "" {
			clock = got
		} else if got != clock {
			t.Fatal("rung segment clocks differ")
		}
	}
	if fr.startCount() != 0 {
		t.Fatal("playlist GET started encoder")
	}
	rungs := s.Rungs()
	chosen := rungs[len(rungs)-1].ID
	rec := httptest.NewRecorder()
	s.ServeRungSegment(rec, mediaRequest(s, httptest.NewRequest("GET", "/"+chosen+"/init.mp4", nil), InitSegment), chosen, InitSegment)
	if rec.Code != 200 || fr.startCount() != 1 {
		t.Fatalf("selected init status=%d starts=%d", rec.Code, fr.startCount())
	}
	if !strings.Contains(argValue(fr.lastStart(), "-hls_segment_filename"), "rung-"+chosen) {
		t.Fatal("initial encoder started on wrong rung")
	}
	// Encoder restart/fallback metadata must come from that run's real init,
	// even when the first init used a different profile or output dimensions.
	evidence := &Session{diagnosticsEnabled: true, container: ContainerFMP4, outputCodecs: map[int]string{}, outputInit: map[int]string{}, outputAudioChannels: map[int]int{}, sessionAdaptation: sessionAdaptation{rungs: []rung{{}}}}
	dir := t.TempDir()
	for n, c := range []struct {
		entry []byte
		codec string
		width int
	}{{avc1Entry(1280, 720, 0x64, 0, 0x28), "avc1.640028", 1280}, {avc1Entry(640, 360, 0x42, 0, 0x1e), "avc1.42001e", 640}} {
		file := filepath.Join(dir, fmt.Sprintf("init-%d.mp4", n))
		if err := os.WriteFile(file, testInit("vide", 90000, 0, c.entry), 0600); err != nil {
			t.Fatal(err)
		}
		evidence.noteOutputCodecsLocked(0, file)
		if evidence.outputCodecs[0] != c.codec || evidence.rungs[0].width != c.width {
			t.Fatalf("unverified/stale output metadata: %s %+v", evidence.outputCodecs[0], evidence.rungs[0])
		}
	}
}
