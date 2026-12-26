package transcode

import (
	"math"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func testFeatures() features {
	return features{
		decode:        fakeDecodeCapabilities{allow: func(_ core.HWAccel, v *core.StreamInfo) bool { return !(v.Codec == "h264" && v.BitDepth > 8) }},
		scaleVTFormat: true,
		encoders:      parseEncoders([]byte(sampleEncoders)),
		filters:       parseFilters([]byte(sampleFilters)),
		hwaccels:      map[string]bool{"videotoolbox": true},
	}
}

func baseSpec(info core.MediaInfo, d core.Decision) runSpec {
	return runSpec{
		Input:    "http://127.0.0.1:32400/ether/source/1",
		Info:     info,
		Decision: d,
		Start:    200 * time.Second,
		SegDur:   4 * time.Second,
		StartSeg: 50,
		Dir:      "/tmp/sess",
		Playlist: "run-3.m3u8",
		InitName: "init-3.mp4",
		Accel:    core.HWAccel{Name: AccelNone},
		Features: testFeatures(),
	}
}

func TestAdaptiveH264UsesUnconstrainedHighDeclaration(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	d := core.Decision{Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCodec: "h264",
		MaxHeight: 720, H264Level: 31, ToneMap: true}
	s := baseSpec(info, d)
	s.AdaptiveHLS = true
	s.Features.bsfs = map[string]bool{"h264_metadata": true}
	mustContain(t, buildArgs(s), "-bsf:v h264_metadata=zero_new_constraint_set_flags=1")
	if got := HLSVariantAttributes(info, d); !strings.Contains(got, `CODECS="avc1.64001f`) {
		t.Fatalf("unexpected High declaration: %s", got)
	}
}

func TestVBVReservoirArgs(t *testing.T) {
	info := mustParse(t, "mkv_truehd_atmos.json")
	d := Decide(info, appleTV, allow(), Policy{})
	d.Kind = core.DecisionTranscode
	d.VideoCopy = false
	d.VideoCodec = "h264"
	s := baseSpec(info, d)
	s.Rate = rateControl{Quality: true, MaxrateKbps: 2400, BufsizeKbps: 19200, TargetKbps: 1800}
	args := buildArgs(s)
	mustContain(t, args, "-crf 18", "-maxrate 2400k", "-bufsize 19200k")
	mustNotContain(t, args, "-b:v 1800k")
}

func TestVBVHardwareQualityModes(t *testing.T) {
	info := mustParse(t, "mkv_truehd_atmos.json")
	d := Decide(info, appleTV, allow(), Policy{})
	d.Kind, d.VideoCopy, d.VideoCodec = core.DecisionTranscode, false, "h264"
	for _, tc := range []struct {
		accel string
		want  []string
	}{
		{AccelNVENC, []string{"-rc vbr", "-cq 21", "-maxrate 2400k", "-bufsize 19200k"}},
		{AccelVideoToolbox, []string{"-q:v 65", "-maxrate 2400k", "-bufsize 19200k"}},
		{AccelQSV, []string{"-global_quality 23", "-maxrate 2400k", "-bufsize 19200k"}},
		{AccelVAAPI, []string{"-rc_mode QVBR", "-global_quality 23", "-b:v 1800k", "-maxrate 2400k", "-bufsize 19200k"}},
	} {
		t.Run(tc.accel, func(t *testing.T) {
			s := baseSpec(info, d)
			s.Accel = core.HWAccel{Name: tc.accel, Encoders: []string{"h264_" + tc.accel}}
			s.Rate = rateControl{Quality: true, MaxrateKbps: 2400, BufsizeKbps: 19200, TargetKbps: 1800}
			mustContain(t, buildArgs(s), tc.want...)
		})
	}
}

func joined(args []string) string { return strings.Join(args, " ") }

func mustContain(t *testing.T, args []string, parts ...string) {
	t.Helper()
	s := joined(args)
	for _, p := range parts {
		if !strings.Contains(s, p) {
			t.Errorf("args missing %q\n%s", p, s)
		}
	}
}

func mustNotContain(t *testing.T, args []string, parts ...string) {
	t.Helper()
	s := joined(args)
	for _, p := range parts {
		if strings.Contains(s, p) {
			t.Errorf("args unexpectedly contain %q\n%s", p, s)
		}
	}
}

// inputIndex returns the position of "-i".
func inputIndex(args []string) int {
	for i, a := range args {
		if a == "-i" {
			return i
		}
	}
	return -1
}

func TestVideoEncoderHEVCRequiresCompatibleEncoder(t *testing.T) {
	spec := runSpec{
		Info:     core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "hevc"}}},
		Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "hevc"},
		Features: features{encoders: map[string]bool{"libx264": true}},
	}
	if err := graphFailure(spec); err == nil {
		t.Fatal("HEVC graph accepted without an HEVC encoder")
	}
	spec.Features.encoders["libx265"] = true
	if err := graphFailure(spec); err != nil {
		t.Fatalf("HEVC graph rejected with libx265: %v", err)
	}
}

func TestBuildArgsRemuxTS(t *testing.T) {
	info := mustParse(t, "mkv_truehd_atmos.json")
	d := Decide(info, appleTV, allow(), Policy{})
	args := buildArgs(baseSpec(info, d))
	mustContain(t, args,
		"-reconnect 1", "-rw_timeout",
		"-start_at_zero -copyts -ss 200.000 -i http://127.0.0.1:32400/ether/source/1",
		"-map 0:0 -map 0:1",
		"-c:v copy",
		"-c:a eac3 -ac 6 -ar 48000 -b:a 640k",
		"-f hls -hls_time 4.000 -hls_list_size 0 -hls_playlist_type event -hls_flags temp_file -start_number 50",
		"-hls_segment_type mpegts",
		"-hls_segment_filename "+filepath.Join("/tmp/sess", "%05d.ts"),
		"-fflags +genpts",
		"-progress pipe:1",
	)
	mustNotContain(t, args, "-force_key_frames", "libx264", "-hwaccel", "hvc1", "-filter_complex")
	if args[len(args)-1] != filepath.Join("/tmp/sess", "run-3.m3u8") {
		t.Errorf("playlist must be last: %v", args[len(args)-1])
	}
	// -ss must be an input option.
	if i := inputIndex(args); i < 0 || argValue(args[:i], "-ss") != "200.000" {
		t.Errorf("-ss not before -i: %s", joined(args))
	}
}

func TestBuildArgsRemuxHEVCfMP4(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	d := Decide(info, iOS, allow(), Policy{})
	s := baseSpec(info, d)
	s.Start, s.StartSeg = 0, 0
	args := buildArgs(s)
	mustContain(t, args, "-c:v copy -tag:v hvc1", "-c:a copy", "-hls_segment_type fmp4 -hls_fmp4_init_filename "+func() string {
		if runtime.GOOS == "windows" {
			return filepath.Join(s.Dir, s.InitName)
		}
		return s.InitName
	}(),
		filepath.Join("/tmp/sess", "%05d.m4s"), "-start_number 0")
	mustNotContain(t, args, "-ss ")
}

func TestLiveTSCopyInputProbe(t *testing.T) {
	for _, tc := range []struct {
		name                string
		width, height, kbps int
		opening, bigProbe   bool
		bytes, duration     string
	}{
		{"1080p opening", 1920, 1080, 8000, true, false, "524288", "500000"},
		{"1080p high bitrate", 1920, 1080, 25000, true, false, "6250000", "2000000"},
		{"UHD unknown bitrate", 3840, 2160, 0, true, false, "10000000", "2000000"},
		{"UHD ordinary relay", 3840, 2160, 60000, false, false, "15000000", "2000000"},
		{"UHD large bitrate", 3840, 2160, 300000, true, false, "50000000", "2000000"},
		{"UHD retry", 3840, 2160, 0, false, true, "50000000", "10000000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := core.MediaInfo{Container: "mpegts", BitrateKbps: tc.kbps, Streams: []core.StreamInfo{
				{Type: "video", Codec: "hevc", Width: tc.width, Height: tc.height},
				{Type: "audio", Index: 1, Codec: "aac", Channels: 2, SampleRate: 48000},
			}}
			s := baseSpec(info, core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, AudioStream: 1, Container: ContainerFMP4})
			s.Start, s.StartSeg = 0, 0
			s.LiveInput, s.LiveKeyframeOpening, s.BigProbe = true, tc.opening, tc.bigProbe
			args := buildArgs(s)
			inputArgs := args[:inputIndex(args)]
			if size, duration := argValue(inputArgs, "-probesize"), argValue(inputArgs, "-analyzeduration"); size != tc.bytes || duration != tc.duration {
				t.Errorf("probe = %s bytes, %s µs, want %s bytes, %s µs", size, duration, tc.bytes, tc.duration)
			}
		})
	}
}

func TestBuildArgsRemuxDolbyVisionKeepsConfig(t *testing.T) {
	info := mustParse(t, "mkv_dv_p8.json")
	d := Decide(info, iOS, allow(), Policy{})
	if d.Kind != core.DecisionRemux {
		t.Fatalf("decision %+v", d)
	}
	mustContain(t, buildArgs(baseSpec(info, d)), "-strict unofficial", "-tag:v hvc1")
}

func TestBuildArgsTranscodeCPUToneMap(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	d := Decide(info, plexWeb, allow(), Policy{})
	args := buildArgs(baseSpec(info, d))
	graph := argValue(args, "-filter_complex")
	for _, want := range []string{"[0:0]", "zscale=t=linear:npl=100", "tonemap=tonemap=hable", "scale=1920:1080", "format=yuv420p", "[vout]"} {
		if !strings.Contains(graph, want) {
			t.Errorf("graph %q missing %q", graph, want)
		}
	}
	// tone-map before scale
	if strings.Index(graph, "tonemap") > strings.Index(graph, "scale=1920") {
		t.Errorf("tone-map should precede scaling: %s", graph)
	}
	mustContain(t, args, "-map [vout]", "-c:v libx264", "-preset veryfast", "-force_key_frames expr:gte(t,n_forced*4.000)",
		"-color_trc bt709", "-c:a aac -ac 6", "-hls_segment_type mpegts")
	mustNotContain(t, args, "-hwaccel", "-fflags +genpts")
	vb := argValue(args, "-maxrate")
	if vb == "" || vb == "0k" {
		t.Errorf("no maxrate: %s", joined(args))
	}
}

func TestBuildArgsToneMapWithoutZscale(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	d := Decide(info, plexWeb, allow(), Policy{})
	s := baseSpec(info, d)
	s.Features.filters = map[string]bool{"scale": true, "overlay": true, "colorspace": true}
	if err := graphFailure(s); err == nil || !strings.Contains(err.Error(), "tone-map") {
		t.Fatalf("graphFailure = %v", err)
	}
	if strings.Contains(strings.Join(buildArgs(s), " "), "zscale") {
		t.Fatal("missing zscale still emitted zscale")
	}
	s.Features.filters["libplacebo"] = true
	graph := argValue(buildArgs(s), "-filter_complex")
	if strings.Contains(graph, "zscale") || !strings.Contains(graph, "libplacebo=tonemapping=hable") {
		t.Fatalf("libplacebo graph %q", graph)
	}
	delete(s.Features.filters, "libplacebo")
	s.Features.filters["tonemap_opencl"] = true
	s.Features.hwaccels["opencl"] = true
	s.Features.openCL = &openCLProbe{check: func() bool { return true }}
	graph = argValue(buildArgs(s), "-filter_complex")
	if strings.Contains(graph, "zscale") || !strings.Contains(graph, "tonemap_opencl=tonemap=hable") {
		t.Fatalf("opencl graph %q", graph)
	}
}

func TestBuildArgsVideoToolbox(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	d := Decide(info, plexWeb, allow(), Policy{})
	s := baseSpec(info, d)
	s.Accel = core.HWAccel{Name: AccelVideoToolbox, Encoders: []string{"h264_videotoolbox", "hevc_videotoolbox"}}
	if !s.usesHW() {
		t.Fatal("usesHW false")
	}
	args := buildArgs(s)
	mustContain(t, args, "-hwaccel videotoolbox -hwaccel_output_format videotoolbox_vld", "-c:v h264_videotoolbox", "-b:v",
		"scale_vt=w=1920:h=1080:color_matrix=bt709:color_primaries=bt709:color_transfer=bt709")
	mustNotContain(t, args, "zscale", "libx264", "-color_trc")
	// SDR scaling also keeps frames on the device.
	mp4 := mustParse(t, "mp4_h264_aac.json")
	o := allow()
	o.MaxHeight = 720
	d = Decide(mp4, appleTV, o, Policy{})
	s = baseSpec(mp4, d)
	s.Accel = core.HWAccel{Name: AccelVideoToolbox, Encoders: []string{"h264_videotoolbox"}}
	args = buildArgs(s)
	mustContain(t, args, "-hwaccel videotoolbox -hwaccel_output_format videotoolbox_vld", "scale_vt=w=1280:h=720:format=nv12", "-c:v h264_videotoolbox")
}

func TestBuildArgsVAAPI(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	d := Decide(info, plexWeb, allow(), Policy{})
	s := baseSpec(info, d)
	s.Accel = core.HWAccel{Name: AccelVAAPI, Encoders: []string{"h264_vaapi"}, Device: "/dev/dri/renderD129"}
	s.Features.vaapiToneMap = func(vaapiToneKey) vaapiToneMethod { return vaapiToneVPP }
	args := buildArgs(s)
	mustContain(t, args, "-vaapi_device /dev/dri/renderD129 -filter_hw_device vaapi0 -hwaccel vaapi -hwaccel_device vaapi0 -hwaccel_output_format vaapi",
		"scale_vaapi=w=1920:h=1080:format=p010le,tonemap_vaapi=format=nv12:t=bt709:m=bt709:p=bt709", "-c:v h264_vaapi", "-rc_mode VBR")
	s.Features.filters["tonemapx"] = true
	s.vaapiToneDecision = &VAAPIToneDecision{Route: "cpu", cpuScale: true}
	args = buildArgs(s)
	mustContain(t, args, "-hwaccel_output_format vaapi",
		"scale_vaapi=w=1920:h=1080:format=p010le,hwdownload,format=p010le,format=yuv420p10le,tonemapx=",
		"format=nv12,hwupload", "-c:v h264_vaapi")
	mustNotContain(t, args, "scale=1920:1080", "tonemap_vaapi=")
	// Bitmap burn scales on the GPU, overlays in software and uploads again.
	pgs := mustParse(t, "mkv_pgs.json")
	o := allow()
	o.SubtitleStream = 2
	d = Decide(pgs, appleTV, o, Policy{})
	s = baseSpec(pgs, d)
	s.Accel = core.HWAccel{Name: AccelVAAPI, Encoders: []string{"h264_vaapi"}, Device: "/dev/dri/renderD128"}
	s.Features.filters["scale_vaapi"] = true
	args = buildArgs(s)
	mustContain(t, args, "-vaapi_device /dev/dri/renderD128 -filter_hw_device vaapi0 -hwaccel vaapi -hwaccel_device vaapi0 -hwaccel_output_format vaapi", "[0:0]scale_vaapi=w=1920:h=800:format=nv12,hwdownload,format=nv12[base];[0:2]scale=1920:800[sub];[base][sub]overlay=eof_action=pass,format=nv12,hwupload[vout]", "-c:v h264_vaapi")
	mustNotContain(t, args, "-color_primaries", "-color_trc", "-colorspace")
}

func TestBuildArgsNVENCAndQSV(t *testing.T) {
	mp4 := mustParse(t, "mp4_h264_aac.json")
	o := allow()
	o.DirectPlay, o.DirectStream = false, false
	d := Decide(mp4, appleTV, o, Policy{})
	s := baseSpec(mp4, d)
	s.Accel = core.HWAccel{Name: AccelNVENC, Encoders: []string{"h264_nvenc"}}
	mustContain(t, buildArgs(s), "-hwaccel cuda", "-c:v h264_nvenc", "-forced-idr 1", "-rc vbr")
	s.Accel = core.HWAccel{Name: AccelQSV, Encoders: []string{"h264_qsv"}}
	mustContain(t, buildArgs(s), "-c:v h264_qsv", "format=nv12", "-b:v")
	// HEVC requested but only an h264 hw encoder: hevc goes to libx265.
	d.VideoCodec = "hevc"
	s.Decision = d
	if s.usesHW() {
		t.Error("hevc should not use the h264-only QSV encoder")
	}
	mustContain(t, buildArgs(s), "-c:v libx265", "-tag:v hvc1")
}

func TestBuildArgsKeepHDR(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	d := Decide(info, withRemote(appleTV), allow(), Policy{RemoteMaxBitrateKbps: 8000, HEVCEncoder: true})
	if d.VideoCodec != "hevc" || d.ToneMap {
		t.Fatalf("decision %+v", d)
	}
	args := buildArgs(baseSpec(info, d))
	mustContain(t, args, "-c:v libx265", "hdr10-opt=1", "transfer=smpte2084", "-color_trc smpte2084", "format=yuv420p10le",
		"-tag:v hvc1", "-hls_segment_type fmp4")
	mustNotContain(t, args, "tonemap")
}

func TestBuildArgsBurnPGS(t *testing.T) {
	pgs := mustParse(t, "mkv_pgs.json")
	o := allow()
	o.SubtitleStream = 2
	d := Decide(pgs, appleTV, o, Policy{})
	s := baseSpec(pgs, d)
	// baseSpec resumes video at 200s, with earlier input for copied AAC.
	// Preserve the title clock for both overlay inputs, trimming the picture
	// to its authored boundary before combining it with the subtitle.
	graph := argValue(buildArgs(s), "-filter_complex")
	want := "[0:0]trim=start=200.000[base];[0:2]scale=1920:800[sub];[base][sub]overlay=eof_action=pass,format=yuv420p[vout]"
	if graph != want {
		t.Errorf("graph\n got %s\nwant %s", graph, want)
	}
	// A Matroska run's -ss restarts the picture at 0, so both overlay
	// inputs drop the title clock before the muxer adds it back.
	s.Decision.Container = ContainerMatroska
	graph = argValue(buildArgs(s), "-filter_complex")
	want = "[0:0]null,setpts=PTS-STARTPTS[base];[0:2]setpts=PTS-STARTPTS,scale=1920:800[sub];[base][sub]overlay=eof_action=pass,format=yuv420p[vout]"
	if graph != want {
		t.Errorf("matroska graph\n got %s\nwant %s", graph, want)
	}
}

func TestBuildArgsTextBurnKeepsSeekClock(t *testing.T) {
	pgs := mustParse(t, "mkv_pgs.json")
	d := core.Decision{Kind: core.DecisionTranscode, Container: ContainerMatroska, VideoCodec: "h264", MaxHeight: 1080, BitrateKbps: 4000, AudioStream: 1, AudioCopy: true, SubtitleStream: 5, BurnSubtitles: true}
	s := baseSpec(pgs, d)
	s.Start = 0
	graph := argValue(buildArgs(s), "-filter_complex")
	if !strings.Contains(graph, "subtitles=filename=") || strings.Contains(graph, "setpts=") {
		t.Fatalf("start-at-0 graph should burn without shifting PTS: %s", graph)
	}
	s.Start = 420 * time.Second
	graph = argValue(buildArgs(s), "-filter_complex")
	if !strings.Contains(graph, "setpts=PTS+420.000/TB,subtitles=filename=") || !strings.Contains(graph, ",setpts=PTS-STARTPTS,") {
		t.Fatalf("seeked burn graph: %s", graph)
	}
}

func TestBuildArgsMatroskaTextTrackSeeksWithTheVideo(t *testing.T) {
	info := mustParse(t, "mkv_pgs.json")
	d := core.Decision{Kind: core.DecisionTranscode, Container: ContainerMatroska, VideoCodec: "h264", MaxHeight: 1080, BitrateKbps: 4000, AudioStream: 1, AudioCopy: true, SubtitleStream: 5}
	args := buildArgs(baseSpec(info, d))
	mustContain(t, args, "-ss 200.000 -i http://127.0.0.1:32400/ether/source/1", "-map 0:5", "-c:s copy")
	mustNotContain(t, args, "-sn")
	if strings.Count(joined(args), "-ss ") != 1 {
		t.Fatalf("embedded text uses the video input's seek, args:\n%s", joined(args))
	}

	for i := range info.Streams {
		if info.Streams[i].Index == 5 {
			info.Streams[i].External = true
			info.Streams[i].ExternalURL = stagedSubtitlePath("/tmp/sess", 5)
			info.Streams[i].Codec = "srt"
		}
	}
	extSpec := baseSpec(info, d)
	extSpec.SubtitleDir = extSpec.Dir
	ext := buildArgs(extSpec)
	mustContain(t, ext, "-ss 200.000 -i http://127.0.0.1:32400/ether/source/1", "-ss 200.000 -i "+stagedSubtitlePath("/tmp/sess", 5), "-map 1:0", "-c:s copy")
	mustNotContain(t, ext, "-sn")

	ts := d
	ts.Container = ContainerMPEGTS
	mpegts := buildArgs(baseSpec(info, ts))
	mustContain(t, mpegts, "-sn")
	mustNotContain(t, mpegts, stagedSubtitlePath("/tmp/sess", 5))
}

func TestBuildArgsTextSubtitleStaysSidecar(t *testing.T) {
	pgs := mustParse(t, "mkv_pgs.json")
	o := allow()
	o.SubtitleStream = 5
	o.BurnSubtitles = true
	d := Decide(pgs, appleTV, o, Policy{})
	if d.BurnSubtitles || !d.VideoCopy {
		t.Fatalf("text caused transcode: %+v", d)
	}
	if graph := argValue(buildArgs(baseSpec(pgs, d)), "-filter_complex"); graph != "" {
		t.Fatalf("unexpected graph %q", graph)
	}
}

func TestEscapeFilterValue(t *testing.T) {
	got := escapeFilterValue(`a:b'c,d[e]`)
	want := `a\\:b\\\'c\,d\[e\]` // per ffmpeg-filters "Notes on filtergraph escaping"
	if got != want {
		t.Errorf("got %s want %s", got, want)
	}
}

func TestOutputSize(t *testing.T) {
	cases := []struct{ w, h, max, ww, wh int }{
		{3840, 2160, 1080, 1920, 1080},
		{3840, 1608, 1080, 2578, 1080},
		{1920, 1080, 0, 1920, 1080},
		{1920, 1080, 2160, 1920, 1080},
		{1921, 1081, 720, 1278, 720},
		{0, 0, 720, 1280, 720},
	}
	for _, c := range cases {
		w, h := outputSize(c.w, c.h, c.max)
		if w != c.ww || h != c.wh {
			t.Errorf("outputSize(%d,%d,%d) = %dx%d, want %dx%d", c.w, c.h, c.max, w, h, c.ww, c.wh)
		}
	}
}

func TestSubtitleArgs(t *testing.T) {
	args := subtitleArgs("http://h/x", 4)
	mustContain(t, args, "-i http://h/x?background=1 -map 0:4 -c:s webvtt -f webvtt pipe:1")
	if got := subtitleArgs("fixture.mkv", 1); strings.Contains(strings.Join(got, " "), "background=1") {
		t.Fatal("local files must not grow a loopback query")
	}
}

func TestVideoBitrate(t *testing.T) {
	mp4 := mustParse(t, "mp4_h264_aac.json")
	d := core.Decision{Kind: core.DecisionTranscode, AudioStream: 1, AudioCopy: true, BitrateKbps: 4192, VideoCodec: "h264", MaxHeight: 720}
	if got := videoBitrate(mp4, d); got != 4000 {
		t.Errorf("videoBitrate = %d", got)
	}
}

func TestFMP4CopiedAudioPreloadScope(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	for _, tc := range []struct {
		name, container, accel string
		fps                    float64
		copyVideo, copyAudio   bool
		want                   string
	}{
		{"24fps", ContainerFMP4, AccelNone, 24, false, true, "83334"},
		{"60fps", ContainerFMP4, AccelNone, 60, false, true, "33334"},
		{"unknown fps", ContainerFMP4, AccelNone, 0, false, true, ""},
		{"copy", ContainerFMP4, AccelNone, 24, true, true, ""},
		{"encode audio", ContainerFMP4, AccelNone, 24, false, false, ""},
		{"ts", ContainerMPEGTS, AccelNone, 24, false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := baseSpec(info, core.Decision{Kind: core.DecisionTranscode, Container: tc.container, VideoCodec: "h264", VideoCopy: tc.copyVideo, AudioCopy: tc.copyAudio})
			s.Info.Streams = append([]core.StreamInfo(nil), info.Streams...)
			for i := range s.Info.Streams {
				if s.Info.Streams[i].Type == "video" {
					s.Info.Streams[i].FrameRate = tc.fps
				}
			}
			if got := argValue(buildArgs(s), "-audio_preload"); got != tc.want {
				t.Fatalf("preload=%q want=%q", got, tc.want)
			}
		})
	}
}

func TestRestartedTSMarksTransportCounterReset(t *testing.T) {
	for _, container := range []string{ContainerMPEGTS, ContainerFMP4, ContainerMatroska} {
		for _, protocol := range []string{core.ProtocolHLS, core.ProtocolDASH} {
			for _, start := range []time.Duration{0, 8 * time.Second} {
				for _, rtx := range []bool{false, true} {
					s := runSpec{Decision: core.Decision{Container: container, VideoCopy: true, AudioStream: -1}, Protocol: protocol, Start: start, RTXTimeline: rtx}
					args := buildArgs(s)
					got := strings.Contains(argValue(args, "-hls_segment_options"), "mpegts_flags=+initial_discontinuity")
					want := container == ContainerMPEGTS && protocol == core.ProtocolHLS && start > 0
					if got != want {
						t.Fatalf("container=%s protocol=%s start=%s rtx=%v: reset marker=%v want=%v", container, protocol, start, rtx, got, want)
					}
					if want && rtx && !strings.Contains(argValue(args, "-hls_segment_options"), "mpegts_copyts=1:avoid_negative_ts=disabled") {
						t.Fatal("reset marker discarded RTX clock options")
					}
				}
			}
		}
	}
}

// Issue 13: with GPU scaling unavailable, VAAPI sessions decode, tone-map
// and scale in software and upload frames to the hardware encoder.
func TestBuildArgsVAAPIWithoutGPUScale(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	d := Decide(info, plexWeb, allow(), Policy{})
	s := baseSpec(info, d)
	s.Accel = core.HWAccel{Name: AccelVAAPI, Encoders: []string{"h264_vaapi"}, Device: "/dev/dri/renderD128", NoGPUScale: true}
	args := buildArgs(s)
	mustContain(t, args, "-vaapi_device /dev/dri/renderD128 -filter_hw_device vaapi0", "format=nv12,hwupload", "-c:v h264_vaapi")
	mustNotContain(t, args, "-init_hw_device", "scale_vaapi", "tonemap_vaapi", "-hwaccel_output_format vaapi")
}

func TestBuildArgsVAAPIRCModesAndNoGPUTonemap(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	d := Decide(info, plexWeb, allow(), Policy{})
	audioKbps := decisionAudioKbps(info, d)
	d.BitrateKbps = 4000 + audioKbps
	d.MaxHeight = 720

	// CQP-only driver: both VBV quality and explicit-bitrate runs use CQP with
	// a bitrate-scaled QP instead of failing on -rc_mode QVBR / VBR.
	s := baseSpec(info, d)
	s.Accel = core.HWAccel{
		Name:           AccelVAAPI,
		Encoders:       []string{"h264_vaapi"},
		Device:         "/dev/dri/renderD128",
		NoGPUScale:     true,
		VAAPIQualityRC: map[string]string{"h264_vaapi": "CQP"},
		VAAPIBitrateRC: map[string]string{"h264_vaapi": "CQP"},
	}
	s.Rate = rateControl{Quality: true, MaxrateKbps: 4000, BufsizeKbps: 32000, TargetKbps: 3600}
	qArgs := buildArgs(s)
	mustContain(t, qArgs, "-c:v h264_vaapi", "-rc_mode CQP", "-global_quality 23")
	mustNotContain(t, qArgs, "-rc_mode QVBR", "-rc_mode VBR", "-b:v", "-maxrate")

	s.Rate = rateControl{}
	bArgs := buildArgs(s)
	mustContain(t, bArgs, "-c:v h264_vaapi", "-rc_mode CQP", "-global_quality 22")

	// Tighter bitrate budget scales CQP upward so bandwidth-limited rungs stay bounded.
	sLow := s
	sLow.Decision.BitrateKbps = 1500 + audioKbps
	lowArgs := buildArgs(sLow)
	mustContain(t, lowArgs, "-c:v h264_vaapi", "-rc_mode CQP", "-global_quality 30")
	mustNotContain(t, bArgs, "-rc_mode QVBR", "-rc_mode VBR", "-b:v", "-maxrate")

	// NoGPUTonemap: GPU scaler works, but HDR tone-mapping falls back to CPU
	// zscale/tonemap + hwupload instead of failing in tonemap_vaapi.
	sTonemap := baseSpec(info, d)
	sTonemap.Accel = core.HWAccel{
		Name:         AccelVAAPI,
		Encoders:     []string{"h264_vaapi"},
		Device:       "/dev/dri/renderD128",
		NoGPUTonemap: true,
	}
	sTonemap.Features.vaapiToneMap = func(vaapiToneKey) vaapiToneMethod { return vaapiToneVPP }
	tmArgs := buildArgs(sTonemap)
	mustContain(t, tmArgs, "-vaapi_device /dev/dri/renderD128", "tonemap=tonemap=hable", "hwupload", "-c:v h264_vaapi")
	mustNotContain(t, tmArgs, "tonemap_vaapi", "scale_vaapi")
}

// The ramp encoder and its mux clock form one contract: ramp packets have no
// reorder delay, while their decode clock matches the subsequent steady run.
// Check the last emitted option, since a later level constraint can override it.
func TestX264RampFramePlanClock(t *testing.T) {
	info := mustParse(t, "mkv_truehd_atmos.json")
	lastValue := func(args []string, flag string) string {
		value := ""
		for i := 0; i+1 < len(args); i++ {
			if args[i] == flag {
				value = args[i+1]
			}
		}
		return value
	}
	for _, container := range []string{ContainerMPEGTS, ContainerFMP4} {
		for _, level := range []int{0, 30, 51} {
			for _, fast := range []bool{false, true} {
				for _, start := range []time.Duration{0, 2 * time.Second, 4 * time.Second} {
					s := baseSpec(info, core.Decision{VideoCodec: "h264", AudioCopy: true, Container: container, H264Level: level, H264FrameRate: 24})
					s.FastStart, s.RampClock, s.AuthoredTimeline = fast, true, true
					s.Start, s.Protocol = start, core.ProtocolHLS
					wantBF, steadyDelay, wantPreset, wantPyramid := 3, 2, "veryfast", "normal"
					if level > 0 {
						wantBF, steadyDelay, wantPyramid = 2, 1, "none"
					}
					wantReorder := steadyDelay
					if fast {
						wantBF, wantReorder, wantPreset, wantPyramid = 0, 0, "ultrafast", "none"
					}
					preset, bf, pyramid, reorder := x264FramePlan(s)
					if preset != wantPreset || bf != wantBF || pyramid != wantPyramid || reorder != wantReorder {
						t.Fatalf("level=%d fast=%v: plan=%s,%d,%s,%d", level, fast, preset, bf, pyramid, reorder)
					}
					args := buildArgs(s)
					if lastValue(args, "-bf") != strconv.Itoa(wantBF) || lastValue(args, "-preset") != wantPreset {
						t.Fatalf("level=%d fast=%v: encoder plan overridden: %v", level, fast, args)
					}
					if level > 0 {
						mustContain(t, args, "-level:v "+strconv.Itoa(level/10)+"."+strconv.Itoa(level%10), "-profile:v high", "-r 24", "-refs 3", "8x8dct=1:b-pyramid="+wantPyramid)
					}
					lead := time.Duration(math.Round(float64(steadyDelay) / hlsOutputFPS(s) * float64(time.Second)))
					clock := lastValue(args, "-bsf:v")
					if fast {
						wantClock := "setts=pts=PTS:dts=DTS-" + strconv.FormatFloat(lead.Seconds(), 'f', 9, 64) + "/TB"
						if hlsFastStartClock(s) != lead || !strings.Contains(clock, wantClock) {
							t.Fatalf("level=%d start=%s: ramp clock=%q, want %q", level, start, clock, wantClock)
						}
					} else if hlsFastStartClock(s) != 0 || strings.Contains(clock, "setts=") {
						t.Fatalf("steady encode received ramp clock: %q", clock)
					}
					if fast || start > 0 {
						if lastValue(args, "-output_ts_offset") != strconv.FormatFloat(lead.Seconds(), 'f', 9, 64) {
							t.Fatalf("level=%d fast=%v start=%s: mux origin disagrees with steady clock: %v", level, fast, start, args)
						}
					}
				}
			}
		}
	}
}

// The timestamp clock must come from the emitted NVENC plan, including the
// zero-reorder level contract; has_b_frames is not the muxer's delay in frames.
func TestNVENCFramePlanClock(t *testing.T) {
	info := mustParse(t, "mkv_truehd_atmos.json")
	for _, level := range []int{0, 41} {
		for _, fast := range []bool{false, true} {
			s := baseSpec(info, core.Decision{VideoCodec: "h264", AudioCopy: true, Container: ContainerMPEGTS, H264Level: level})
			s.Accel = core.HWAccel{Name: AccelNVENC, Encoders: []string{"h264_nvenc"}}
			s.FastStart = fast
			preset, bf, reorder := nvencFramePlan(s)
			wantPreset, wantBF := "p4", 3
			if fast {
				wantPreset = "p1"
			}
			if level > 0 {
				wantBF = 0
			}
			if preset != wantPreset || bf != wantBF || reorder != wantBF {
				t.Fatalf("level=%d fast=%v: plan=%s,%d,%d", level, fast, preset, bf, reorder)
			}
			mustContain(t, buildArgs(s), "-bf "+strconv.Itoa(wantBF), "-preset "+wantPreset)
			options := argValue(buildArgs(s), "-hls_segment_options")
			if strings.Contains(options, "avoid_negative_ts=disabled") != (wantBF == 0) {
				t.Fatalf("bf=%d: child TS clock options=%q", wantBF, options)
			}
			wantLead := time.Duration(math.Round(float64(wantBF) / hlsOutputFPS(s) * float64(time.Second)))
			if got := hlsRestartLead(s); got != wantLead {
				t.Fatalf("restart lead=%s, want %s", got, wantLead)
			}
			mustContain(t, buildArgs(s), "-ss "+secs(max(0, s.Start-wantLead).Truncate(time.Millisecond)))
			if wantLead > 0 {
				mustContain(t, buildArgs(s), "trim=start="+secs(s.Start))
			} else {
				mustNotContain(t, buildArgs(s), "trim=start=")
			}
			s.Decision.Container = ContainerFMP4
			cut, ok := hlsFMP4AudioCut(s)
			if !ok || math.Abs(cut-hlsGridVideoStart(s, hlsOutputFPS(s))) > 0.0000011 {
				t.Fatalf("fMP4 audio cut=%f, ok=%v", cut, ok)
			}
		}
	}
}

// TestHardwareForcedIDR keeps IDR options specific to the encoder syntax.
func TestHardwareForcedIDR(t *testing.T) {
	for _, enc := range []string{"h264_qsv", "hevc_qsv", "av1_qsv", "h264_nvenc", "hevc_nvenc", "h264_vaapi", "hevc_vaapi", "h264_videotoolbox", "hevc_videotoolbox"} {
		t.Run(enc, func(t *testing.T) {
			args := planEncodeArgs(runSpec{}, picturePlan{w: 1920, h: 1080}, enc, strings.Split(enc, "_")[0], false)
			switch enc {
			case "h264_qsv", "hevc_qsv":
				mustContain(t, args, "-forced_idr 1")
			case "h264_nvenc", "hevc_nvenc":
				mustContain(t, args, "-forced-idr 1")
			case "h264_videotoolbox", "hevc_videotoolbox":
				mustContain(t, args, "-flags +cgop")
				mustNotContain(t, args, "-forced_idr", "-forced-idr")
			default:
				mustNotContain(t, args, "-forced_idr", "-forced-idr")
			}
		})
	}
}

// Segmented AAC needs a sample clock even when the decoder already supplies
// the encoder's format/rate, so FFmpeg would otherwise skip its resampler.
func TestFMP4EncodedAudioSampleClockArgs(t *testing.T) {
	info := core.MediaInfo{Container: "mkv", Duration: time.Hour, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, FrameRate: 24},
		{Index: 1, Type: "audio", Codec: "dts", Channels: 6, SampleRate: 48000},
	}}
	d := core.Decision{Container: ContainerFMP4, VideoCodec: "h264", AudioCodec: "aac", AudioStream: 1, AudioChannels: 2, AudioSampleRate: 48000, SubtitleStream: -1}
	for _, tc := range []struct {
		name   string
		change func(*runSpec)
		want   bool
	}{
		{"hardware-seek", func(s *runSpec) {}, true},
		{"initial", func(s *runSpec) { s.Start = 0 }, true},
		{"resample", func(s *runSpec) { s.Decision.AudioSampleRate = 44100 }, true},
		{"copy-video", func(s *runSpec) { s.Decision.VideoCopy = true }, true},
		{"dash", func(s *runSpec) { s.Protocol = core.ProtocolDASH }, true},
		{"warmed-preroll", func(s *runSpec) { s.Accel.Name = AccelNone }, false},
		{"copy-audio", func(s *runSpec) { s.Decision.AudioCopy = true }, false},
		{"opus", func(s *runSpec) { s.Decision.AudioCodec = "opus" }, false},
		{"ts", func(s *runSpec) { s.Decision.Container = ContainerMPEGTS }, false},
		{"http", func(s *runSpec) { s.Protocol = core.ProtocolHTTP }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := baseSpec(info, d)
			s.Protocol = core.ProtocolHLS
			s.Start = 1390500 * time.Millisecond
			s.Accel = core.HWAccel{Name: AccelVideoToolbox, Encoders: []string{"h264_videotoolbox"}}
			tc.change(&s)
			args := buildArgs(s)
			if tc.want {
				mustContain(t, args, "aresample="+strconv.Itoa(decisionAudioRate(s.Decision))+":async=1")
				mustNotContain(t, args, "first_pts=", "asetpts=PTS-STARTPTS")
			} else {
				mustNotContain(t, args, ":async=1")
			}
			if tc.name == "warmed-preroll" {
				mustContain(t, args, "asettb=1/48000,asetpts=N+")
			}
		})
	}
}

func TestFMP4CopyDelayedMoovAudioSeekArgs(t *testing.T) {
	info := core.MediaInfo{Container: "mkv", Duration: time.Hour, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, FrameRate: 24000.0 / 1001.0},
		{Index: 1, Type: "audio", Codec: "dts", Channels: 6, SampleRate: 48000},
	}}
	d := core.Decision{
		Kind:            core.DecisionTranscode,
		Container:       ContainerFMP4,
		VideoCopy:       true,
		AudioCodec:      "eac3",
		AudioStream:     1,
		AudioChannels:   6,
		AudioSampleRate: 48000,
		SubtitleStream:  -1,
	}
	for _, tc := range []struct {
		name   string
		change func(*runSpec)
		want   string
	}{
		{"eac3-restart", func(*runSpec) {}, "-start_at_zero -copyts -noaccurate_seek -ss 200.000 -i"},
		{"ac3-restart", func(s *runSpec) { s.Decision.AudioCodec = "ac3" }, "-start_at_zero -copyts -noaccurate_seek -ss 200.000 -i"},
		{"seek-from", func(s *runSpec) { s.HasSeekFrom, s.SeekFrom = true, 196*time.Second }, "-start_at_zero -copyts -noaccurate_seek -ss 196.000 -i"},
		{"initial", func(s *runSpec) { s.Start, s.StartSeg = 0, 0 }, ""},
		{"aac", func(s *runSpec) { s.Decision.AudioCodec = "aac" }, ""},
		{"copy-audio", func(s *runSpec) { s.Decision.AudioCopy = true }, ""},
		{"encode-video", func(s *runSpec) {
			s.Decision.VideoCopy = false
			s.Decision.VideoCodec = "hevc"
			s.Accel = core.HWAccel{Name: AccelVideoToolbox, Encoders: []string{"hevc_videotoolbox"}}
		}, ""},
		{"mpegts", func(s *runSpec) { s.Decision.Container = ContainerMPEGTS }, ""},
		{"dash", func(s *runSpec) { s.Protocol = core.ProtocolDASH }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := baseSpec(info, d)
			spec.Protocol = core.ProtocolHLS
			tc.change(&spec)
			args := buildArgs(spec)
			inIdx := inputIndex(args)
			if inIdx < 0 {
				t.Fatalf("no -i in args: %v", args)
			}
			if tc.want != "" {
				mustContain(t, args[:inIdx+1], tc.want)
			} else {
				mustNotContain(t, args[:inIdx+1], "-noaccurate_seek")
			}
		})
	}
}

func TestAdaptiveFMP4CopyFiltersPrerollBeforeMuxing(t *testing.T) {
	info := core.MediaInfo{Container: "mkv", Duration: 16 * time.Second, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080, FrameRate: 24},
		{Index: 1, Type: "audio", Codec: "truehd", Channels: 6, SampleRate: 48000},
	}}
	d := core.Decision{Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCopy: true,
		AudioStream: 1, AudioChannels: 2, AudioSampleRate: 48000, SubtitleStream: -1}
	for _, codec := range []string{"eac3", "ac3", "aac"} {
		t.Run(codec, func(t *testing.T) {
			spec := baseSpec(info, d)
			spec.Decision.AudioCodec = codec
			spec.Protocol = core.ProtocolHLS
			spec.Start, spec.StartSeg = 14*time.Second, 4
			spec.CopyOrigin, spec.AdaptiveHLS, spec.AdaptiveCopyAligned = true, true, true
			args := buildArgs(spec)
			mustContain(t, args, "-ss 14.001", "-c:v copy", "-c:a "+codec+" -ac 2 -ar 48000",
				"-bsf:v noise=amount=0:drop='lt(pts*tb,13.999000000)'", "-af atrim=start=14.000000000")
			spec.AdaptiveCopyAligned = false
			mustNotContain(t, buildArgs(spec), "-bsf:v noise=")
		})
	}
}

// An MPEG-TS seek lands after the keyframe opening the target's GOP, so an
// encoded run seeks a GOP early and trims both streams at Start. Copies and
// runs that already seek early keep their own seeks.
func TestMPEGTSEncodeSeeksBeforeTheKeyframe(t *testing.T) {
	info := core.MediaInfo{Container: "mpegts", Duration: 2 * time.Hour, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, FrameRate: 24000.0 / 1001.0},
		{Index: 2, Type: "audio", Codec: "pcm_bluray", Channels: 6, SampleRate: 48000},
	}}
	d := core.Decision{Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCodec: "h264", MaxHeight: 720,
		AudioCodec: "aac", AudioStream: 2, AudioChannels: 2, AudioSampleRate: 48000, SubtitleStream: -1}
	vaapi := core.HWAccel{Name: AccelVAAPI, Encoders: []string{"h264_vaapi"}, Device: "/dev/dri/renderD128"}
	for _, tc := range []struct {
		name         string
		change       func(*runSpec)
		seek         string
		trim, absent []string
	}{
		{"chapter", func(*runSpec) {}, "-start_at_zero -copyts -noaccurate_seek -ss 3223.958 -i",
			[]string{"trim=start=3225.958333333,", "atrim=start=3225.958333333"}, nil},
		{"near-zero", func(s *runSpec) { s.Start = 1500 * time.Millisecond }, "-noaccurate_seek -ss 0.000 -i",
			[]string{"trim=start=1.500000000,"}, nil},
		{"copied-audio", func(s *runSpec) { s.Decision.AudioCopy, s.Decision.AudioCodec = true, "" }, "-noaccurate_seek -ss 3223.958 -i",
			[]string{"trim=start=3225.958333333,", "drop='lt(pts*tb,3225.958)'"}, []string{"atrim"}},
		{"matroska", func(s *runSpec) { s.Info.Container = "mkv" }, "-copyts -ss 3225.958 -i", nil, []string{"-noaccurate_seek", "trim=start"}},
		{"video-copy", func(s *runSpec) { s.Decision.VideoCopy = true }, "-ss 3225.958 -i", nil, []string{"-noaccurate_seek", "trim=start"}},
		{"title-start", func(s *runSpec) { s.Start, s.StartSeg = 0, 0 }, "", nil, []string{"-noaccurate_seek", "trim=start", "-ss"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := baseSpec(info, d)
			s.Protocol = core.ProtocolHLS
			s.Accel = vaapi
			s.Start = 3225958333333 * time.Nanosecond
			tc.change(&s)
			args := buildArgs(s)
			in := inputIndex(args)
			if tc.seek != "" {
				mustContain(t, args[:in+1], tc.seek)
			}
			mustContain(t, args, tc.trim...)
			mustNotContain(t, args, tc.absent...)
		})
	}
}

// A copy of an unindexed MPEG input starts on a keyframe only when the
// timestamp seek lands before that keyframe's packet, i.e. below its decode
// time, not just below its presentation time.
func TestMPEGTSCopySeeksBelowTheKeyframeDecodeTime(t *testing.T) {
	listing := []byte("packet,639.797000,639.588000,___\npacket,640.005333,639.797000,K__\npacket,639.880000,639.838000,___\npacket,640.297000,640.255000,___\nformat,600.000000\n")
	if at, ok := lastKeyframeAtOrBefore(listing, 40300*time.Millisecond); !ok || at != 39796*time.Millisecond {
		t.Fatalf("seek %v, %v", at, ok)
	}
	if lead := copyKeyframeDecodeLead(listing, copyKeyframeTimes(listing)[0]); lead < 208*time.Millisecond || lead > 209*time.Millisecond {
		t.Fatalf("lead %v", lead)
	}
	// A listing without decode times keeps the presentation-time seek.
	if at, ok := lastKeyframeAtOrBefore([]byte("packet,640.005333,K__\nformat,600.000000\n"), 41*time.Second); !ok || at != 40004*time.Millisecond {
		t.Fatalf("seek without dts %v, %v", at, ok)
	}
	info := core.MediaInfo{Container: "mpegts", Duration: time.Hour, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, FrameRate: 24000.0 / 1001.0},
		{Index: 1, Type: "audio", Codec: "ac3", Channels: 6, SampleRate: 48000},
	}}
	s := baseSpec(info, core.Decision{Kind: core.DecisionRemux, Container: ContainerFMP4, VideoCopy: true, AudioCopy: true, AudioStream: 1, SubtitleStream: -1})
	s.Protocol, s.CopyOrigin, s.Start, s.CopyOriginLead = core.ProtocolHLS, true, 40005333*time.Microsecond, 208333*time.Microsecond
	args := buildArgs(s)
	mustContain(t, args[:inputIndex(args)+1], "-noaccurate_seek -ss 39.796 -i")
}

// The lab's Blu-ray chapter run: HDR10 HEVC MPEG-TS through the VAAPI
// decode, Vulkan tone map and VAAPI encode, cut into chunks with keyframes
// forced at the plan's absolute boundaries. Seeking at Start opened the first
// chunk a GOP late and the 0.5 s opening segments after it were served as
// empty fragments. The chunked run must seek early and trim at Start before
// the hardware chain, without moving its forced keyframes.
func TestChunkedMPEGTSToneMapSeeksBeforeTheKeyframe(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	info.Container = "mpegts"
	d := core.Decision{Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCodec: "h264", MaxHeight: 720, ToneMap: true,
		AudioCodec: "aac", AudioStream: 1, AudioChannels: 2, AudioSampleRate: 48000, SubtitleStream: -1}
	s := baseSpec(info, d)
	s.Protocol = core.ProtocolHLS
	s.Accel = core.HWAccel{Name: AccelVAAPI, Encoders: []string{"h264_vaapi"}, Device: "/dev/dri/renderD128"}
	s.Features.hwaccels = map[string]bool{"vaapi": true, "vulkan": true}
	s.Features.filters = map[string]bool{"scale": true, "format": true, "hwdownload": true, "hwupload": true, "scale_vaapi": true, "libplacebo": true, "trim": true, "atrim": true}
	s.Features.vaapiToneMap = func(vaapiToneKey) vaapiToneMethod { return vaapiToneVulkanVPP }
	s.Start, s.StartSeg = 3225958333333*time.Nanosecond, 0
	s.ChunkDir, s.ChunkCut = "/tmp/sess/c-1", 500*time.Millisecond
	for _, k := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 6 * time.Second} {
		s.KeyTimes = append(s.KeyTimes, s.Start+k)
	}
	args := buildArgs(s)
	in := inputIndex(args)
	mustContain(t, args[:in+1], "-hwaccel_output_format vaapi -start_at_zero -copyts -noaccurate_seek -ss 3223.958 -i")
	if g := filterGraph(args); !strings.HasPrefix(g, "[0:0]trim=start=3225.958333333,scale_vaapi=") || !strings.Contains(g, "libplacebo=") {
		t.Errorf("graph does not trim at Start ahead of the tone map: %s", g)
	}
	mustContain(t, args, "atrim=start=3225.958333333", "-force_key_frames 3226.458,3226.958,3227.958,3231.958 ", "-hls_time 0.250")

	// A run that restarts inside a GOP (a rung switch at segment 4) too.
	s.Start, s.StartSeg, s.KeyTimes = 3231958333333*time.Nanosecond, 4, []time.Duration{3235958333333 * time.Nanosecond}
	args = buildArgs(s)
	mustContain(t, args[:inputIndex(args)+1], "-noaccurate_seek -ss 3229.958 -i")
	mustContain(t, args, "[0:0]trim=start=3231.958333333,", "atrim=start=3231.958333333", "-force_key_frames 3235.958 ")
}

func TestVAAPIDirectVulkanHDR10Args(t *testing.T) {
	info := mustParse(t, "mkv_hevc_hdr10.json")
	d := core.Decision{Kind: core.DecisionTranscode, Container: ContainerFMP4, VideoCodec: "h264",
		MaxHeight: 720, ToneMap: true, AudioCodec: "aac", AudioStream: 1, AudioChannels: 2, SubtitleStream: -1}
	s := baseSpec(info, d)
	s.Start, s.StartSeg, s.Protocol = 0, 0, core.ProtocolHLS
	s.Accel = core.HWAccel{Name: AccelVAAPI, Device: DefaultVAAPIDevice, Encoders: []string{"h264_vaapi"}}
	s.Features.filters["tonemapx"] = true
	s.vaapiToneDecision = &VAAPIToneDecision{Route: "gpu", method: vaapiToneVulkanVPP}
	s.SoftwareDecode = true
	before := buildArgs(s)
	mustNotContain(t, before, "-hwaccel ", "hwmap=")
	mustContain(t, before, "format=p010le,hwupload=derive_device=vaapi,scale_vaapi=w=1280:h=720:format=p010le,hwdownload,format=p010le,"+
		"libplacebo=w=1280:h=720:format=nv12:tonemapping=hable:color_primaries=bt709:color_trc=bt709:colorspace=bt709:range=tv,format=nv12,hwupload=derive_device=vaapi",
		"-c:v h264_vaapi")

	s.vaapiToneDecision.method = vaapiToneVulkanDirect
	s.SoftwareDecode = false
	after := buildArgs(s)
	t.Logf("before argv = %q\nafter argv = %q", before, after)
	mustContain(t, after, "-hwaccel vaapi -hwaccel_device vaapi0 -hwaccel_output_format vaapi",
		"hwmap=derive_device=vulkan:mode=read+direct,format=vulkan,"+
			"libplacebo=format=nv12:tonemapping=hable:color_primaries=bt709:color_trc=bt709:colorspace=bt709:range=tv,"+
			"hwmap=derive_device=vaapi:mode=read+direct,format=vaapi,scale_vaapi=w=1280:h=720:format=nv12",
		"-c:v h264_vaapi")
	mustNotContain(t, after, "hwdownload", "hwupload")
	const mapFailure = "[Parsed_hwmap_0 @ 0x1] Failed to map frame: -22."
	if !hardwareInitCheckFor(after).vaapiMapFailed(mapFailure) || hardwareInitCheckFor(before).vaapiMapFailed(mapFailure) {
		t.Fatal("frame mapping failure must only trigger a retry on the direct graph")
	}

	s.SoftwareDecode = true
	if retry := joined(buildArgs(s)); retry != joined(before) {
		t.Fatalf("software decode retry must use the copied Vulkan graph, got %s", retry)
	}

	s.vaapiToneDecision = &VAAPIToneDecision{Route: "cpu"}
	cpu := buildArgs(s)
	mustContain(t, cpu, "tonemapx=", "-c:v h264_vaapi")
	mustNotContain(t, cpu, "libplacebo=", "hwmap=", "-hwaccel ")
}

func TestColdSourceLowResolutionX265KeepsHDRWithNoLookahead(t *testing.T) {
	info := mustParse(t, "mkv_truehd_atmos.json")
	info.Streams[0].ColorTransfer = "smpte2084"
	info.Streams[0].BitDepth = 10
	d := Decide(info, appleTV, allow(), Policy{})
	d.Kind, d.VideoCodec, d.VideoCopy, d.MaxHeight, d.ToneMap = core.DecisionTranscode, "hevc", false, 360, false
	s := baseSpec(info, d)
	s.AdaptiveHLS, s.LowLatencyHEVC = true, true
	args := buildArgs(s)
	mustContain(t, args, "-c:v libx265", "-preset ultrafast", "-tune zerolatency",
		"open-gop=0:high-tier=0:bframes=0:rc-lookahead=0", "hdr10-opt=1")
	mustNotContain(t, args, "bframes=4")
	s.LowLatencyHEVC = false
	mustContain(t, buildArgs(s), "-preset veryfast", "bframes=4:b-pyramid=1")
}

func TestLiveHTTPMatroskaAndAudioSyncArgs(t *testing.T) {
	httpArgs := httpMuxArgs(runSpec{
		LiveInput: true,
		Protocol:  core.ProtocolHTTP,
		Decision:  core.Decision{Container: "mkv"},
	})
	joinedHTTP := strings.Join(httpArgs, " ")
	for _, want := range []string{"-avoid_negative_ts make_zero", "-f matroska", "-live 1"} {
		if !strings.Contains(joinedHTTP, want) {
			t.Fatalf("live HTTP Matroska args missing %q: %v", want, httpArgs)
		}
	}

	vodArgs := httpMuxArgs(runSpec{
		LiveInput: false,
		Protocol:  core.ProtocolHTTP,
		Decision:  core.Decision{Container: "mkv"},
	})
	if strings.Contains(strings.Join(vodArgs, " "), "-live 1") {
		t.Fatalf("non-live HTTP Matroska unexpectedly set -live 1: %v", vodArgs)
	}

	liveAAC := buildArgs(runSpec{
		LiveInput: true,
		Input:     "http://127.0.0.1/stream.ts",
		Info: core.MediaInfo{
			Container: "mpegts",
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160},
				{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000},
			},
		},
		Decision: core.Decision{
			Kind: core.DecisionTranscode, Container: ContainerMPEGTS,
			VideoCopy: false, VideoCodec: "h264", MaxHeight: 1080,
			AudioCopy: false, AudioCodec: "aac", AudioStream: 1, SubtitleStream: -1,
		},
	})
	if !strings.Contains(strings.Join(liveAAC, " "), "aresample=48000:async=1") {
		t.Fatalf("live MPEG-TS AAC transcode missing async audio sync filter: %v", liveAAC)
	}
}
