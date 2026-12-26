package transcode

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func countArg(args []string, flag string) int {
	n := 0
	for _, a := range args {
		if a == flag {
			n++
		}
	}
	return n
}

func TestBuildArgsVODFPSProbeSize(t *testing.T) {
	baseInfo := func(fps float64) core.MediaInfo {
		return core.MediaInfo{
			Container: "matroska",
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, FrameRate: fps},
				{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000},
			},
		}
	}
	decision := core.Decision{
		Kind:           core.DecisionRemux,
		VideoCopy:      true,
		VideoCodec:     "hevc",
		AudioCopy:      true,
		AudioStream:    1,
		SubtitleStream: -1,
		Container:      ContainerMatroska,
	}

	t.Run("VOD with known frame rate emits fpsprobesize 0 after normal probe limits", func(t *testing.T) {
		s := baseSpec(baseInfo(23.976), decision)
		args := buildArgs(s)
		inputArgs := args[:inputIndex(args)]
		mustContain(t, inputArgs, "-probesize 5000000 -analyzeduration 2000000 -fpsprobesize 0")
		if got := countArg(inputArgs, "-fpsprobesize"); got != 1 {
			t.Fatalf("expected 1 -fpsprobesize flag, got %d: %v", got, inputArgs)
		}
	})

	t.Run("unknown frame rate omits fpsprobesize", func(t *testing.T) {
		s := baseSpec(baseInfo(0), decision)
		args := buildArgs(s)
		inputArgs := args[:inputIndex(args)]
		mustContain(t, inputArgs, "-probesize 5000000 -analyzeduration 2000000")
		mustNotContain(t, inputArgs, "-fpsprobesize")
	})

	t.Run("live input omits VOD fpsprobesize", func(t *testing.T) {
		info := baseInfo(29.97)
		info.Container = "mpegts"
		s := baseSpec(info, core.Decision{
			Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, AudioStream: 1, Container: ContainerFMP4,
		})
		s.LiveInput = true
		args := buildArgs(s)
		inputArgs := args[:inputIndex(args)]
		mustNotContain(t, inputArgs, "-fpsprobesize")
	})

	t.Run("BigProbe retry omits fpsprobesize", func(t *testing.T) {
		s := baseSpec(baseInfo(23.976), decision)
		s.BigProbe = true
		args := buildArgs(s)
		inputArgs := args[:inputIndex(args)]
		mustContain(t, inputArgs, "-probesize 50000000 -analyzeduration 10000000")
		mustNotContain(t, inputArgs, "-fpsprobesize")
	})
}

func TestBuildArgsBitmapSubtitleCanvasSizes(t *testing.T) {
	info := core.MediaInfo{
		Container: "matroska",
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, FrameRate: 23.976},
			{Index: 1, Type: "audio", Codec: "truehd", Channels: 8, SampleRate: 48000},
			{Index: 2, Type: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "eng"},
			{Index: 3, Type: "subtitle", Codec: "hdmv_pgs_subtitle", Width: 1280, Height: 720, Language: "fra"},
			{Index: 4, Type: "subtitle", Codec: "dvd_subtitle", Language: "spa"},
			{Index: 5, Type: "subtitle", Codec: "dvb_subtitle", Language: "deu"},
			{Index: 6, Type: "subtitle", Codec: "subrip", Language: "eng"},
			{Index: 7, Type: "subtitle", Codec: "hdmv_pgs_subtitle", External: true, ExternalURL: "http://127.0.0.1/ext.sup"},
		},
	}

	t.Run("unmapped bitmap subtitles receive canvas sizes without duplicating mapped stream", func(t *testing.T) {
		d := core.Decision{
			Kind:           core.DecisionRemux,
			VideoCopy:      true,
			VideoCodec:     "hevc",
			AudioCopy:      false,
			AudioCodec:     "eac3",
			AudioStream:    1,
			SubtitleStream: 3,
			Container:      ContainerMatroska,
		}
		s := baseSpec(info, d)
		s.Protocol = core.ProtocolHLS
		args := buildArgs(s)
		inputArgs := args[:inputIndex(args)]

		if got := argValue(inputArgs, "-canvas_size:2"); got != "1920x1080" {
			t.Errorf("-canvas_size:2 = %q, want 1920x1080", got)
		}
		if got := argValue(inputArgs, "-canvas_size:3"); got != "1280x720" {
			t.Errorf("-canvas_size:3 = %q, want 1280x720", got)
		}
		if got := countArg(inputArgs, "-canvas_size:3"); got != 1 {
			t.Errorf("expected 1 -canvas_size:3 flag, got %d", got)
		}
		if got := argValue(inputArgs, "-canvas_size:4"); got != "720x480" {
			t.Errorf("-canvas_size:4 = %q, want 720x480", got)
		}
		if got := argValue(inputArgs, "-canvas_size:5"); got != "1920x1080" {
			t.Errorf("-canvas_size:5 = %q, want 1920x1080", got)
		}
		mustNotContain(t, inputArgs, "-canvas_size:6", "-canvas_size:7")
		mustContain(t, inputArgs, "-probesize 5000000 -analyzeduration 2000000 -fpsprobesize 0")
	})

	t.Run("mapped PGS with unknown dimensions uses 1920x1080 fallback and normal probe", func(t *testing.T) {
		d := core.Decision{
			Kind:           core.DecisionRemux,
			VideoCopy:      true,
			VideoCodec:     "hevc",
			AudioCopy:      true,
			AudioStream:    1,
			SubtitleStream: 2,
			Container:      ContainerMatroska,
		}
		s := baseSpec(info, d)
		s.Protocol = core.ProtocolHLS
		args := buildArgs(s)
		inputArgs := args[:inputIndex(args)]

		if got := argValue(inputArgs, "-canvas_size:2"); got != "1920x1080" {
			t.Errorf("-canvas_size:2 = %q, want 1920x1080", got)
		}
		if got := countArg(inputArgs, "-canvas_size:2"); got != 1 {
			t.Errorf("expected 1 -canvas_size:2 flag, got %d", got)
		}
		mustContain(t, inputArgs, "-probesize 5000000 -analyzeduration 2000000 -fpsprobesize 0")
	})

	t.Run("BigProbe retry skips fallback canvas sizes and uses 50MB probe", func(t *testing.T) {
		d := core.Decision{
			Kind:           core.DecisionRemux,
			VideoCopy:      true,
			VideoCodec:     "hevc",
			AudioCopy:      true,
			AudioStream:    1,
			SubtitleStream: 2,
			Container:      ContainerMatroska,
		}
		s := baseSpec(info, d)
		s.Protocol = core.ProtocolHLS
		s.BigProbe = true
		args := buildArgs(s)
		inputArgs := args[:inputIndex(args)]

		mustNotContain(t, inputArgs, "-canvas_size:2", "-canvas_size:4", "-canvas_size:5", "-fpsprobesize")
		mustContain(t, inputArgs, "-probesize 50000000 -analyzeduration 10000000")
	})

	t.Run("burned-in PGS with known dimensions emits canvas once and keeps it on BigProbe", func(t *testing.T) {
		d := core.Decision{
			Kind:           core.DecisionTranscode,
			VideoCopy:      false,
			VideoCodec:     "h264",
			MaxHeight:      1080,
			BitrateKbps:    8000,
			AudioCopy:      false,
			AudioCodec:     "aac",
			AudioStream:    1,
			SubtitleStream: 3,
			BurnSubtitles:  true,
			Container:      ContainerFMP4,
		}
		s := baseSpec(info, d)
		s.Protocol = core.ProtocolHLS
		args := buildArgs(s)
		inputArgs := args[:inputIndex(args)]

		if got := argValue(inputArgs, "-canvas_size:3"); got != "1280x720" {
			t.Errorf("-canvas_size:3 = %q, want 1280x720", got)
		}
		if got := countArg(inputArgs, "-canvas_size:3"); got != 1 {
			t.Errorf("expected 1 -canvas_size:3 flag, got %d", got)
		}
		if got := argValue(inputArgs, "-canvas_size:2"); got != "1920x1080" {
			t.Errorf("unselected -canvas_size:2 = %q, want 1920x1080", got)
		}
		mustContain(t, inputArgs, "-probesize 5000000 -analyzeduration 2000000 -fpsprobesize 0")

		s.BigProbe = true
		bigArgs := buildArgs(s)
		bigInput := bigArgs[:inputIndex(bigArgs)]
		if got := argValue(bigInput, "-canvas_size:3"); got != "1280x720" {
			t.Errorf("BigProbe known burned-in -canvas_size:3 = %q, want 1280x720", got)
		}
		mustNotContain(t, bigInput, "-canvas_size:2", "-canvas_size:4", "-canvas_size:5", "-fpsprobesize")
		mustContain(t, bigInput, "-probesize 50000000 -analyzeduration 10000000")
	})

	t.Run("burned-in PGS with unknown dimensions uses 1920x1080 fallback and omits it on BigProbe", func(t *testing.T) {
		d := core.Decision{
			Kind:           core.DecisionTranscode,
			VideoCopy:      false,
			VideoCodec:     "h264",
			MaxHeight:      1080,
			BitrateKbps:    8000,
			AudioCopy:      false,
			AudioCodec:     "aac",
			AudioStream:    1,
			SubtitleStream: 2,
			BurnSubtitles:  true,
			Container:      ContainerFMP4,
		}
		s := baseSpec(info, d)
		s.Protocol = core.ProtocolHLS
		args := buildArgs(s)
		inputArgs := args[:inputIndex(args)]

		if got := argValue(inputArgs, "-canvas_size:2"); got != "1920x1080" {
			t.Errorf("-canvas_size:2 = %q, want 1920x1080", got)
		}
		if got := countArg(inputArgs, "-canvas_size:2"); got != 1 {
			t.Errorf("expected 1 -canvas_size:2 flag, got %d", got)
		}
		mustContain(t, inputArgs, "-probesize 5000000 -analyzeduration 2000000 -fpsprobesize 0")

		s.BigProbe = true
		bigArgs := buildArgs(s)
		bigInput := bigArgs[:inputIndex(bigArgs)]
		mustNotContain(t, bigInput, "-canvas_size:2", "-canvas_size:4", "-canvas_size:5", "-fpsprobesize")
		mustContain(t, bigInput, "-probesize 50000000 -analyzeduration 10000000")
	})

	t.Run("burned-in VobSub with unknown dimensions does not get unmapped fallback and keeps 50MB probe", func(t *testing.T) {
		d := core.Decision{
			Kind:           core.DecisionTranscode,
			VideoCopy:      false,
			VideoCodec:     "h264",
			MaxHeight:      1080,
			BitrateKbps:    8000,
			AudioCopy:      false,
			AudioCodec:     "aac",
			AudioStream:    1,
			SubtitleStream: 4,
			BurnSubtitles:  true,
			Container:      ContainerFMP4,
		}
		s := baseSpec(info, d)
		s.Protocol = core.ProtocolHLS
		args := buildArgs(s)
		inputArgs := args[:inputIndex(args)]

		mustNotContain(t, inputArgs, "-canvas_size:4")
		if got := argValue(inputArgs, "-canvas_size:2"); got != "1920x1080" {
			t.Errorf("unselected -canvas_size:2 = %q, want 1920x1080", got)
		}
		mustContain(t, inputArgs, "-probesize 50000000 -analyzeduration 10000000")
	})
}
