package localmedia_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestProbeDerivationsAndApplyTo(t *testing.T) {
	info := core.MediaInfo{
		Container: "mkv", Duration: 90 * time.Minute, Estimated: true,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, ColorTransfer: "smpte2084", DolbyVision: true, DolbyVisionProfile: 8},
			{Index: 1, Type: "audio", Codec: "truehd", Profile: "Dolby TrueHD + Dolby Atmos", Language: "eng", Channels: 8, ChannelLayout: "7.1"},
			{Index: 2, Type: "audio", Codec: "dts", Profile: "DTS:X", Language: "jpn"},
			{Index: 3, Type: "subtitle", Codec: "ass", Language: "eng", Title: "Signs and Songs"},
			{Index: 4, Type: "subtitle", Codec: "subrip", Language: "eng", Forced: true},
		},
		Chapters: []core.Chapter{{ID: 1, Title: "Opening", Start: 0, End: time.Minute}},
	}
	p := localmedia.NewProbe(info)
	if !p.Atmos || !p.DTSX {
		t.Fatalf("Atmos=%v DTSX=%v", p.Atmos, p.DTSX)
	}
	if len(p.SignsSongs) != 1 || p.SignsSongs[0] != 3 {
		t.Fatalf("signs/songs = %v", p.SignsSongs)
	}
	if p.HDRKind() != "dolby-vision" || p.Info.Estimated {
		t.Fatalf("hdr=%q estimated=%v", p.HDRKind(), p.Info.Estimated)
	}

	// Name claimed 1080p SDR x264 AC3; the probe wins.
	name := core.ReleaseInfo{Height: 1080, VideoCodec: "h264", AudioCodec: "ac3"}
	p.ApplyTo(&name)
	if name.Height != 2160 || name.VideoCodec != "hevc" || !name.DolbyVision || !name.HDR10 ||
		name.AudioCodec != "truehd" || !name.Atmos || name.Channels != "7.1" || name.Container != "mkv" {
		t.Fatalf("probe did not override name facts: %+v", name)
	}
	if len(name.Languages) != 2 {
		t.Fatalf("languages = %v", name.Languages)
	}

	raw, err := p.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	back, ok := localmedia.ParseProbe(string(raw))
	if !ok || !back.Atmos || back.Info.Duration != 90*time.Minute || len(back.Info.Chapters) != 1 {
		t.Fatalf("round trip = %+v ok=%v", back, ok)
	}
	if _, ok := localmedia.ParseProbe(`{"v":999,"info":{}}`); ok {
		t.Fatal("other-version probe accepted")
	}

	hlg := localmedia.NewProbe(core.MediaInfo{Streams: []core.StreamInfo{
		{Type: "video", Codec: "hevc", ColorTransfer: "arib-std-b67"}}})
	if hlg.HDRKind() != "hlg" {
		t.Fatalf("hlg kind = %q", hlg.HDRKind())
	}
}

// TestProbeFileLavfi probes a tiny generated file with the real
// ffprobe pass. Skipped where ffmpeg/ffprobe are absent.
func TestProbeFileLavfi(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	ffprobe, err := transcode.FindFFprobe("", ffmpeg)
	if err != nil {
		t.Skipf("ffprobe not available: %v", err)
	}
	dir := t.TempDir()
	srt := filepath.Join(dir, "subs.srt")
	if err := os.WriteFile(srt, []byte("1\n00:00:00,500 --> 00:00:01,500\nHello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "fixture.mkv")
	cmd := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=5:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-i", srt,
		"-map", "0:v", "-map", "1:a", "-map", "2:s",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-c:s", "srt",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:0", "title=Atmos test",
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:0", "title=Signs and Songs",
		out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("fixture encode unavailable: %v: %s", err, b)
	}
	info, err := transcode.ProbeFile(context.Background(), ffprobe, out)
	if err != nil {
		t.Fatal(err)
	}
	p := localmedia.NewProbe(*info)
	v := p.Info.Video()
	if v == nil || v.Width != 640 || v.Height != 360 || v.Codec != "h264" {
		t.Fatalf("video = %+v", v)
	}
	if p.Info.Duration < time.Second || p.Info.Duration > 3*time.Second {
		t.Fatalf("duration = %v", p.Info.Duration)
	}
	if !p.Atmos {
		t.Fatalf("title-marked Atmos not detected: %+v", p.Info.Streams)
	}
	if len(p.SignsSongs) != 1 {
		t.Fatalf("signs/songs = %v (streams %+v)", p.SignsSongs, p.Info.Streams)
	}
}
