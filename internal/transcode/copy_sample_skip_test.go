package transcode

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func copySampleSkipInfo(kbps int) core.MediaInfo {
	return core.MediaInfo{
		Container:   "mkv",
		Duration:    2 * time.Hour,
		BitrateKbps: kbps,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, FrameRate: 23.976, BitDepth: 10, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020"},
			{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000},
		},
	}
}

func TestCopySampleCannotFinish(t *testing.T) {
	estimated := copySampleSkipInfo(60000)
	estimated.Estimated = true
	noRate := copySampleSkipInfo(60000)
	noRate.Streams[0].FrameRate = 0
	fieldRate := copySampleSkipInfo(4000)
	fields := 59.94
	fieldRate.Streams[0].ReferenceFrameRate = &fields
	short := copySampleSkipInfo(60000)
	short.Duration = 2 * time.Second
	for _, tc := range []struct {
		name string
		info core.MediaInfo
		at   time.Duration
		want bool
	}{
		// 1024 packets at 23.976 fps span 42.7 s: 320 MB at 60 Mbit/s.
		{"4K remux", copySampleSkipInfo(60000), 0, true},
		{"1080p web", copySampleSkipInfo(8000), 0, true},
		// 42.7 s at 3 Mbit/s is 16 MB: a fast source can still finish it.
		{"low bitrate", copySampleSkipInfo(3000), 0, false},
		{"unknown bitrate", copySampleSkipInfo(0), 0, false},
		{"estimated facts", estimated, 0, false},
		{"unknown frame rate", noRate, 0, false},
		// The highest known rate spans the fewest seconds: 17 s, 8.5 MB.
		{"field rate", fieldRate, 0, false},
		{"short title", short, 0, false},
		{"near the end", copySampleSkipInfo(60000), 2*time.Hour - time.Second, false},
	} {
		if got := copySampleCannotFinish(tc.info, tc.at, copySamplePackets); got != tc.want {
			t.Errorf("%s: copySampleCannotFinish = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The opening packet sample of a high-bitrate title cannot arrive within
// its one-second bound over a remote source; it is skipped with the same
// empty result. A low-bitrate title keeps sampling.
func TestOpeningCopySampleSkippedWhenUnreachable(t *testing.T) {
	decision := core.Decision{
		Kind:            core.DecisionRemux,
		VideoCopy:       true,
		VideoCodec:      "hevc",
		AudioCopy:       true,
		AudioCodec:      "eac3",
		AudioStream:     1,
		AudioChannels:   6,
		AudioSampleRate: 48000,
		SubtitleStream:  -1,
		Container:       ContainerFMP4,
	}
	for _, tc := range []struct {
		name    string
		kbps    int
		sampled bool
	}{
		{"high bitrate skips the sample", 60000, false},
		{"low bitrate still samples", 2000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := newFakeRunner()
			m := newTestManager(t, fr, config.Transcode{})
			hs, err := m.StartHLS(t.Context(), core.HLSRequest{
				SessionID: "copy-sample-skip",
				InputURL:  "http://127.0.0.1:9999/src/s/tok",
				Info:      copySampleSkipInfo(tc.kbps),
				Decision:  decision,
				LazyStart: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer hs.(*Session).Close()
			fr.mu.Lock()
			calls := fr.probeCalls
			fr.mu.Unlock()
			sampled := false
			for _, call := range calls {
				if strings.Contains(strings.Join(call, " "), "-read_intervals +0.000%+#1024") {
					sampled = true
				}
			}
			if sampled != tc.sampled {
				t.Fatalf("opening packet sample ran = %v, want %v; probes %v", sampled, tc.sampled, calls)
			}
		})
	}
}
