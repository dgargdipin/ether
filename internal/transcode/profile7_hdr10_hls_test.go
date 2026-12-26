package transcode

import (
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

func profile7HDR10TestPlan() (core.MediaInfo, rung) {
	info := core.MediaInfo{Container: "mkv", Duration: 6 * time.Second, BitrateKbps: 128482, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Profile: "Main 10", Width: 3840, Height: 2160, FrameRate: 24000.0 / 1001,
			BitDepth: 10, ColorTransfer: "smpte2084", ColorSpace: "bt2020nc", ColorPrimaries: "bt2020",
			DolbyVision: true, DolbyVisionProfile: 7, DolbyVisionLevel: 6, DolbyVisionCompatibilityID: 6, CodecString: "dvh1.07.06"},
		{Index: 1, Type: "audio", Codec: "aac", Channels: 2, SampleRate: 48000},
	}}
	d := core.Decision{
		Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCodec: "hevc", MaxHeight: 720, BitrateKbps: 2560,
		AudioStream: 1, AudioCodec: "aac", AudioBitrateKbps: 160, AudioChannels: 2, AudioSampleRate: 48000,
	}
	r := rung{id: "720p2400k-hevc-hdr10", decision: d, width: 1280, height: 720, avgKbps: 2560, peakKbps: peakKbps(2560),
		codecs: rungCodecs(info, d, 720)}
	setAdaptiveRungCodecs(info, &r, info.Video(), "libx265", true)
	return info, r
}

func TestProfile7HDR10UsesFirstPublishedCodec(t *testing.T) {
	info, r := profile7HDR10TestPlan()
	setAdaptiveRungCodecs(info, &r, info.Video(), "hevc_vaapi", true)
	if r.codecs != "hvc1.2.4.L93.90,mp4a.40.2" {
		t.Fatalf("cold HDR10 declaration depends on the hardware route: %s", r.codecs)
	}
	// Model an unexpected encoder constraint to verify first-init refinement.
	setRungVideoCodec(&r, "hvc1.2.4.L93.B0")
	s := &Session{info: info, adaptiveHLS: true, container: ContainerFMP4,
		sessionAdaptation: sessionAdaptation{rungs: []rung{r}},
		outputCodecs:      map[int]string{0: "hvc1.2.4.L93.90,mp4a.40.2"},
	}
	s.noteProfile7HDR10CodecsLocked(0)
	first := s.Rungs()[0]
	if first.Codecs != s.outputCodecs[0] || first.SupplementalCodecs != "" || first.DynamicRange != rangeHDR10 {
		t.Fatalf("HDR10 declaration does not match the first init: %+v", first)
	}
	s.initFiles = []string{"init-1.mp4"}
	s.outputCodecs[0] = "hvc1.2.4.L93.B0,mp4a.40.2"
	s.noteProfile7HDR10CodecsLocked(0)
	if got := s.Rungs()[0].Codecs; got != first.Codecs {
		t.Fatalf("a later init changed CODECS to %q", got)
	}
}

// This probe uses the regular encoder arguments with a local file. To
// exercise actual DV metadata, provide a local copy of the profile 7 MEL
// fixture with the captured track layout through ETHER_DVP7_MEL_FIXTURE.
func TestIntegrationProfile7HDR10Packaging(t *testing.T) {
	if testing.Short() {
		t.Skip("requires FFmpeg and libx265")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("FFmpeg unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	help, err := mediaproc.CommandContext(ctx, 2*time.Minute, ffmpeg, "-hide_banner", "-h", "encoder=libx265").CombinedOutput()
	if err != nil || !strings.Contains(string(help), "Encoder libx265") {
		t.Skip("libx265 unavailable")
	}
	filters, err := mediaproc.CommandContext(ctx, 2*time.Minute, ffmpeg, "-hide_banner", "-bsfs").CombinedOutput()
	if err != nil || !strings.Contains(string(filters), "dovi_rpu") {
		t.Skip("FFmpeg dovi_rpu unavailable")
	}
	dir := t.TempDir()
	input := os.Getenv("ETHER_DVP7_MEL_FIXTURE")
	if input == "" {
		e := &realEnv{ffmpeg: ffmpeg, dir: dir}
		e.genAt(t, "3840x2160", "source.mkv", 6, "-c:v", "libx265", "-preset", "ultrafast", "-pix_fmt", "yuv420p10le",
			"-x265-params", "log-level=error:pools=4:frame-threads=2:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,50):max-cll=1000,400",
			"-c:a", "aac", "-ac", "2")
		input = filepath.Join(dir, "source.mkv")
	} else if _, err := os.Stat(input); err != nil {
		t.Fatal(err)
	}

	info, r := profile7HDR10TestPlan()
	spec := baseSpec(info, r.decision)
	spec.Input, spec.Dir, spec.Playlist, spec.InitName = input, dir, "run-1.m3u8", "init-1.mp4"
	spec.ChunkDir = filepath.Join(dir, "c-1")
	if err := os.Mkdir(spec.ChunkDir, 0700); err != nil {
		t.Fatal(err)
	}
	spec.Start, spec.StartSeg, spec.SegDur = 0, 0, 4*time.Second
	spec.KeyTimes = []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 4 * time.Second}
	spec.AdaptiveHLS, spec.InBandHeaders = true, true
	spec.AdaptiveHEVCLevel = r.hevcLevel
	spec.Features.bsfs = parseBSFs(filters)
	spec.Features.x265DolbyVisionOption = strings.Contains(string(help), "-dolbyvision")
	spec.Rate = rateControl{Quality: true, TargetKbps: 2400, MaxrateKbps: 2400, BufsizeKbps: 545}
	args := buildArgs(spec)
	mustContain(t, args, "-profile:v main10", "-tag:v hvc1", "hevc_metadata=level=93,dovi_rpu=strip=1")
	output := args[len(args)-1]
	args = append(args[:len(args)-1], "-t", "6", output)
	if out, err := mediaproc.CommandContext(ctx, 2*time.Minute, ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("encode: %v\n%s", err, out)
	}
	muxPlaylist, err := os.ReadFile(filepath.Join(dir, spec.Playlist))
	if err != nil {
		t.Fatal(err)
	}
	// FFmpeg can emit an absolute local init path on Windows. Either form
	// must refer to the same file that the muxer was asked to write.
	initPath := filepath.Join(dir, spec.InitName)
	initMap := `#EXT-X-MAP:URI="` + spec.InitName + `"`
	absoluteInitMap := `#EXT-X-MAP:URI="` + initPath + `"`
	if !strings.Contains(string(muxPlaylist), initMap) && !strings.Contains(string(muxPlaylist), absoluteInitMap) {
		t.Fatalf("missing init map:\n%s", muxPlaylist)
	}
	if len(parseFFmpegPlaylist(muxPlaylist).segments) < 2 {
		t.Fatalf("missing media fragments:\n%s", muxPlaylist)
	}

	init, err := os.ReadFile(initPath)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := initSampleEntries(init)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range entries {
		if entry.box.typ != "hvc1" {
			continue
		}
		found = true
		hvcc, ok := entry.child(init, "hvcC")
		if !ok || !hvcCComplete(hvcc.payload(init)) {
			t.Fatal("incomplete hvcC")
		}
		config := hvcc.payload(init)
		sps := hevcProbeConfig(nil, map[byte][]byte{33: hevcConfigSPS(config)})
		if len(sps) < 13 || hevcCodecs(sps) != hevcCodecs(config) || !strings.HasPrefix(hevcCodecs(config), "2.4.L93.") {
			t.Fatalf("SPS and hvcC do not agree on Main10 Main tier level 3.1: hvcC=%s SPS=%x", hevcCodecs(config), sps)
		}
		colr, ok := entry.child(init, "colr")
		if !ok {
			t.Fatal("missing colr")
		}
		color := colr.payload(init)
		if len(color) < 11 || string(color[:4]) != "nclx" || binary.BigEndian.Uint16(color[4:]) != 9 ||
			binary.BigEndian.Uint16(color[6:]) != 16 || binary.BigEndian.Uint16(color[8:]) != 9 {
			t.Fatalf("expected BT.2020/PQ/BT.2020 non-constant luminance nclx, got %x", color)
		}
		for _, box := range []string{"dvcC", "dvvC", "dvwC"} {
			if _, ok := entry.child(init, box); ok {
				t.Fatalf("unexpected Dolby Vision box %s", box)
			}
		}
		for _, box := range []struct {
			typ  string
			size int
		}{{"mdcv", 24}, {"clli", 4}} {
			if b, ok := entry.child(init, box.typ); ok {
				if p := b.payload(init); len(p) != box.size {
					t.Fatalf("malformed %s: %x", box.typ, p)
				}
				t.Logf("%s: %x", box.typ, b.payload(init))
			} else {
				t.Logf("%s box absent", box.typ)
			}
		}
	}
	if !found {
		t.Fatal("no hvc1 video sample entry")
	}
	s := &Session{info: info, adaptiveHLS: true, container: ContainerFMP4,
		sessionAdaptation: sessionAdaptation{rungs: []rung{r}},
		outputCodecs:      map[int]string{}, outputInit: map[int]string{}, outputAudioChannels: map[int]int{}}
	s.noteOutputCodecsLocked(0, filepath.Join(dir, spec.InitName))
	s.noteProfile7HDR10CodecsLocked(0)
	got := s.Rungs()[0]
	if got.Codecs != got.OutputCodecs || !strings.HasSuffix(got.Codecs, ",mp4a.40.2") ||
		got.Width != 1280 || got.Height != 720 || got.DynamicRange != rangeHDR10 || got.SupplementalCodecs != "" {
		t.Fatalf("rendition declaration disagrees with packaged HDR10: %+v", got)
	}
	timeline := buildTimeline(info.Duration, spec.SegDur, timelineOptions{
		opening: []time.Duration{time.Second, time.Second, time.Second, time.Second}, steadyMode: ModeTranscode,
	})
	playlist := string(planPlaylist(timeline, timeline.TargetDuration(), ContainerFMP4,
		func(n int) string { return SegmentName(n, ContainerFMP4) }, s.playlistBoundaryLocked(0), false, true, 0, true))
	if !strings.Contains(playlist, "#EXT-X-VERSION:7\n") ||
		!strings.Contains(playlist, "#EXT-X-INDEPENDENT-SEGMENTS\n") ||
		!strings.Contains(playlist, "#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:1.000000,\n00000.m4s\n") ||
		!strings.HasSuffix(playlist, "#EXT-X-ENDLIST\n") {
		t.Fatalf("incorrect public playlist:\n%s", playlist)
	}
	t.Logf("public media playlist:\n%s", playlist)
}
