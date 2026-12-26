package transcode

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestAdaptiveHEVCNormalizesInitAndInBandHardwareConstraints(t *testing.T) {
	config := make([]byte, 23)
	config[0], config[1], config[2], config[6], config[12], config[21], config[22] = 1, 2, 0x20, 0xb0, 93, 3, 3
	// Emulation-prevention bytes precede the constraint in both NALs.
	vps := []byte{0x40, 1, 0, 1, 0xff, 0xff, 2, 0x20, 0, 0, 3, 0, 0xb0, 0x80}
	sps := []byte{0x42, 1, 1, 2, 0x20, 0, 0, 3, 0, 0xb0, 0x80}
	pps := []byte{0x44, 1, 0x80}
	for i, nal := range [][]byte{vps, sps, pps} {
		config = append(config, byte(0x80|32+i), 0, 1, 0, byte(len(nal)))
		config = append(config, nal...)
	}
	entry := mkBox("hvc1", make([]byte, 78), mkBox("hvcC", config))
	init := testInit("vide", 90000, 0, entry)
	dir := t.TempDir()
	filename := filepath.Join(dir, "init-1.mp4")
	if err := os.WriteFile(filename, init, 0600); err != nil {
		t.Fatal(err)
	}
	s := &Session{container: ContainerFMP4}
	r := &run{spec: runSpec{Dir: dir, InitName: "init-1.mp4", AdaptiveHLS: true, AdaptiveHEVCLevel: 93,
		InBandHeaders: true, Decision: core.Decision{Container: ContainerFMP4, VideoCodec: "hevc"}}}
	var sample []byte
	for _, nal := range [][]byte{vps, sps, pps, {0x26, 1, 0x80}} {
		sample = append(sample, u32(uint32(len(nal)))...)
		sample = append(sample, nal...)
	}
	// Audio contains the same bytes so a scan outside video samples would
	// change data it should never treat as HEVC.
	moofAt := func(offset int) []byte {
		traf := func(id, start int) []byte {
			return mkBox("traf", mkFullBox("tfhd", 0, 0x20000, u32(uint32(id))),
				mkFullBox("trun", 0, 0x201, u32(1), u32(uint32(start)), u32(uint32(len(sample)))))
		}
		return mkBox("moof", traf(1, offset), traf(2, offset+len(sample)))
	}
	offset := len(moofAt(0)) + 8
	fragment := append(moofAt(offset), mkBox("mdat", sample, sample)...)
	fragmentPath := filepath.Join(dir, "00000.m4s")
	if err := os.WriteFile(fragmentPath, fragment, 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.moveOntoRetainedLocked(r, 0, fragmentPath); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	tracks, err := parseInitTracks(out)
	if err != nil || len(tracks) != 1 || tracks[0].Codecs != "hvc1.2.4.L93.90" {
		t.Fatalf("normalized init: %+v, %v", tracks, err)
	}
	want := bytes.Clone(fragment)
	for _, nal := range [][]byte{vps, sps} {
		index := bytes.Index(init, nal)
		if index < 0 || out[index+len(nal)-2] != 0x90 {
			t.Fatalf("constraint unchanged in parameter set %x", nal)
		}
		index = bytes.Index(sample, nal)
		if index < 0 {
			t.Fatalf("test sample lacks parameter set %x", nal)
		}
		want[offset+index+len(nal)-2] = 0x90
	}
	if _, _, changed := clearHEVCNonPackedAssertion(out); len(out) != len(init) || changed {
		t.Fatal("normalization changed the box size or was not idempotent")
	}
	for range 2 {
		got, err := os.ReadFile(fragmentPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatal("fragment normalization must change only the video VPS and SPS constraint bytes")
		}
		if err := r.shiftFMP4Fragment(fragmentPath); err != nil {
			t.Fatal(err)
		}
	}
}

// A demuxed HLS source whose audio starts after the HLS muxer's first cut
// (a lagging audio playlist, an ad break) makes FFmpeg write the fMP4 init
// before any AAC packet: without the session completing it, the init has no
// AudioSpecificConfig and MSE players refuse it. Every published init must
// carry every track's decoder configuration.
func TestIntegrationLateAudioFMP4InitCarriesAACConfig(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection())
	ff := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), e.ffmpeg, append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)...)
		cmd.Dir = e.dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fixture: %v\n%s", err, out)
		}
	}
	ff("-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24", "-t", "16", "-c:v", "libx264", "-preset", "ultrafast",
		"-g", "48", "-keyint_min", "48", "-sc_threshold", "0", "-an", "-f", "hls", "-hls_time", "2", "-hls_list_size", "0",
		"-hls_segment_filename", filepath.Join(e.dir, "v%03d.ts"), filepath.Join(e.dir, "v.m3u8"))
	// Mono LC 48 kHz, starting 6 s into the video's timeline.
	ff("-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "10", "-c:a", "aac", "-ac", "1",
		"-output_ts_offset", "6", "-f", "hls", "-hls_time", "2", "-hls_list_size", "0",
		"-hls_segment_filename", filepath.Join(e.dir, "a%03d.ts"), filepath.Join(e.dir, "a.m3u8"))
	e.writeTemp(t, "master.m3u8", []byte("#EXTM3U\n"+
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"en\",DEFAULT=YES,AUTOSELECT=YES,URI=\"a.m3u8\"\n"+
		"#EXT-X-STREAM-INF:BANDWIDTH=2000000,CODECS=\"avc1.64001e,mp4a.40.2\",AUDIO=\"aud\"\nv.m3u8\n"))

	ctx := context.Background()
	info, err := e.m.ProbeLive(ctx, e.url("master.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	audio := -1
	for _, st := range info.Streams {
		if st.Type == "audio" {
			audio = st.Index
		}
	}
	if info.Container != "hls" || audio < 0 {
		t.Fatalf("fixture probe: %+v", info)
	}
	hs, err := e.m.StartHLS(ctx, core.HLSRequest{SessionID: "late-audio", LiveInput: true, InputURL: e.url("master.m3u8"), Info: *info,
		Decision: core.Decision{Kind: core.DecisionRemux, Container: ContainerFMP4, VideoCopy: true, AudioCopy: true,
			VideoCodec: "h264", AudioCodec: "aac", AudioStream: audio}})
	if err != nil {
		t.Fatal(err)
	}
	init := fetch(t, hs, InitSegment)
	if err := CheckInitCodecConfig(init); err != nil {
		t.Fatalf("published init: %v", err)
	}
	// The configuration aac_adtstoasc derives: AAC LC, 48 kHz, mono.
	if !bytes.Contains(init, []byte{0x05, 0x80, 0x80, 0x80, 0x02, 0x11, 0x88}) {
		t.Fatalf("init lacks the source's AudioSpecificConfig 1188: % x", init)
	}
	seg := fetch(t, hs, 1)
	ps := e.probeFile(t, e.writeTemp(t, "late.mp4", append(append([]byte{}, init...), seg...)))
	var codecs []string
	for _, s := range ps {
		codecs = append(codecs, s.CodecType+":"+s.CodecName)
	}
	if !slices.Contains(codecs, "audio:aac") || !slices.Contains(codecs, "video:h264") {
		t.Fatalf("init+segment streams %v", codecs)
	}
}
