package transcode

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// The HLS master names copied FLAC and Opus by their MP4 sample entry
// ("fLaC", "Opus"), as RFC 6381 and Jellyfin do. tvOS AVPlayer rejects a
// variant whose CODECS lists the bare ffmpeg name "flac" after reading the
// playlists, without fetching the init segment.
func TestHLSVariantAttributesNamesLosslessAndOpusAudioBySampleEntry(t *testing.T) {
	for _, tc := range []struct{ codec, want string }{
		{"flac", "fLaC"},
		{"opus", "Opus"},
		{"alac", "alac"},
	} {
		info := core.MediaInfo{Streams: []core.StreamInfo{
			{Type: "video", Index: 0, Codec: "h264", Profile: "High", Height: 1080, CodecString: "avc1.640029"},
			{Type: "audio", Index: 1, Codec: tc.codec, Channels: 2},
		}}
		dec := core.Decision{VideoCopy: true, AudioCopy: true, Container: ContainerFMP4, AudioStream: 1}
		if attrs := HLSVariantAttributes(info, dec); !strings.Contains(attrs, `CODECS="avc1.640029,`+tc.want+`"`) {
			t.Errorf("%s: %s", tc.codec, attrs)
		}
		// ABR ladder rungs feed the same masters.
		if got := rungCodecs(info, dec, 1080); !strings.HasSuffix(got, ","+tc.want) {
			t.Errorf("%s ladder rung: %s", tc.codec, got)
		}
		// An encoded track is named the same way.
		enc := core.Decision{VideoCopy: true, AudioCodec: tc.codec, Container: ContainerFMP4, AudioStream: 1}
		if attrs := HLSVariantAttributes(info, enc); !strings.Contains(attrs, `,`+tc.want+`"`) {
			t.Errorf("%s encoded: %s", tc.codec, attrs)
		}
	}
	// DASH keeps the MSE spelling browsers expect.
	if got := estimateCodecs("flac", "", 0, 0); got != "flac" {
		t.Fatalf("DASH flac codecs = %q", got)
	}
}
