package transcode

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// An HDR session lists one lazy, tone-mapped SDR rung after its HDR
// variants; the SDR rung stays out of the HDR switching set and pins its
// H.264 level so its CODECS are the encoder's. SDR sessions list none.
func TestSDRFallbackRung(t *testing.T) {
	sdrCaps := core.ClientCaps{VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac"}, ExplicitNoHDR: true}
	support := QualitySupport{HEVC: true, ToneMap: true}
	fallback := func(info core.MediaInfo, d core.Decision) core.QualityVariant {
		t.Helper()
		variants, _ := VelaQualityVariants(info, d, sdrCaps, 1920, 1080, 0, support)
		for _, q := range variants {
			if q.Rung.ID == "1080p8000k-h264-sdr" {
				return q
			}
		}
		t.Fatalf("no 1080p SDR variant in %+v", variants)
		return core.QualityVariant{}
	}
	start := func(id string, info core.MediaInfo, d core.Decision, adaptive bool) *Session {
		t.Helper()
		q := fallback(info, d)
		req := core.HLSRequest{SessionID: id, InputURL: "http://127.0.0.1:1/source/" + id, Info: info, Decision: d,
			LazyStart: true, Continuous: true, QualityRungs: true, AdaptiveHLS: adaptive,
			QualityVariants: []core.QualityVariant{q}, QualityRungIDs: []string{q.Rung.ID}, SDRFallbackRungID: q.Rung.ID}
		fr := newFakeRunner()
		s := startSession(t, newTestManager(t, fr, config.Transcode{ABRLadder: true}), req)
		if fr.startCount() != 0 {
			t.Fatal("listing the SDR rung started an encoder")
		}
		return s
	}

	info := mustParse(t, "mkv_hevc_hdr10.json")
	info.Duration = 10 * time.Minute
	const pgsStream = 9
	info.Streams = append(info.Streams, core.StreamInfo{Index: pgsStream, Type: "subtitle", Codec: "hdmv_pgs_subtitle"})
	a := pickAudio(info, -1)
	copyHDR := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioStream: a.Index, AudioCodec: "aac", Container: ContainerFMP4}
	for _, tc := range []struct {
		name     string
		decision core.Decision
		adaptive bool
	}{
		{"hdr copy", copyHDR, false},
		{"hdr encode", core.Decision{Kind: core.DecisionTranscode, VideoCodec: "hevc", MaxHeight: 2160, BitrateKbps: 24000, AudioStream: a.Index, AudioCodec: "aac", Container: ContainerFMP4, BurnSubtitles: true, SubtitleStream: pgsStream}, true},
	} {
		s := start(strings.ReplaceAll(tc.name, " ", "-"), info, tc.decision, tc.adaptive)
		r, ok := s.SDRFallbackRung()
		if !ok || r.ID != "1080p8000k-h264-sdr" || r.DynamicRange != "sdr" || r.Height != 1080 || r.Bandwidth <= 0 ||
			!strings.HasPrefix(r.Codecs, "avc1.6400") {
			t.Fatalf("%s: SDR fallback = %+v, %v", tc.name, r, ok)
		}
		for _, hdr := range s.AdaptiveRungs() {
			if hdr.DynamicRange == "sdr" {
				t.Fatalf("%s: SDR rung joined the HDR switching set: %+v", tc.name, hdr)
			}
		}
		if tc.adaptive {
			s.mu.Lock()
			selected := s.selectOpeningPrimeLocked()
			run := s.runPlanLocked(s.startupSegment)
			s.mu.Unlock()
			if !selected || s.PrimedOpeningRenditionID() != "base" || !HDROutput(info, run.decision) ||
				!run.decision.BurnSubtitles || run.decision.SubtitleStream != pgsStream {
				t.Fatalf("opening run did not keep HDR and the selected PGS track: selected=%v decision=%+v", selected, run.decision)
			}
		}
	}

	sdr := mustParse(t, "mkv_truehd_atmos.json")
	sdr.Duration = 10 * time.Minute
	if v := sdr.Video(); v == nil || encodedRange(v) != rangeSDR {
		t.Fatal("fixture is not SDR")
	}
	d := core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", MaxHeight: 2160, BitrateKbps: 24000, AudioStream: pickAudio(sdr, -1).Index, AudioCodec: "aac", Container: ContainerFMP4}
	variants, _ := VelaQualityVariants(sdr, d, sdrCaps, 1920, 1080, 0, support)
	if len(variants) == 0 {
		t.Fatal("no SDR variants")
	}
	req := core.HLSRequest{SessionID: "sdr", InputURL: "http://127.0.0.1:1/source/sdr", Info: sdr, Decision: d, LazyStart: true, Continuous: true,
		QualityRungs: true, QualityVariants: variants[:1], QualityRungIDs: []string{variants[0].Rung.ID}, SDRFallbackRungID: variants[0].Rung.ID}
	if r, ok := startSession(t, newTestManager(t, newFakeRunner(), config.Transcode{ABRLadder: true}), req).SDRFallbackRung(); ok {
		t.Fatalf("SDR session listed an SDR fallback: %+v", r)
	}
}

// Encoded HEVC rungs advertise the constraint byte their encoder writes.
func TestAdaptiveHEVCCodecsFollowEncoder(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	v := info.Video()
	for encoder, want := range map[string]string{"hevc_vaapi": ".B0", "hevc_videotoolbox": ".B0", "libx265": ".90"} {
		r := rung{decision: core.Decision{VideoCodec: "hevc"}, width: 3840, height: 2160, peakKbps: 29030, codecs: "hvc1.2.4.L150.90,mp4a.40.2"}
		setAdaptiveRungCodecs(info, &r, v, encoder, false)
		if video, _, _ := strings.Cut(r.codecs, ","); !strings.HasPrefix(video, "hvc1.2.4.L") || !strings.HasSuffix(video, want) {
			t.Fatalf("%s: codecs %q, want constraint %s", encoder, r.codecs, want)
		}
	}
}
