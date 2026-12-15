package plex

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestAndroidHLSBurnInDTS(t *testing.T) {
	opts := core.DecideOptions{
		Protocol: core.ProtocolHLS, DirectStream: true, BurnSubtitles: true,
		AudioStream: 1, SubtitleStream: 2,
	}
	for _, tc := range []struct {
		name, profile, target, decoders, codec string
		copy                                   bool
	}{
		{name: "target only", profile: "DTS-HD MA", target: "aac,ac3,dca,eac3", codec: "eac3"},
		{name: "AAC fallback", profile: "DTS-HD MA", target: "aac", codec: "aac"},
		{name: "DTS decoder", profile: "DTS-HD MA", target: "aac,dca,eac3", decoders: "aac,dca", codec: "dts", copy: true},
		{name: "DTS core with decoder", profile: "DTS", target: "aac,dca,eac3", decoders: "aac,dca", codec: "dts", copy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
				{Index: 1, Type: "audio", Codec: "dts", Profile: tc.profile, Channels: 6},
				{Index: 2, Type: "subtitle", Codec: "pgs"},
			}}
			pr := Request{
				Product: "Plex for Android (TV)", Platform: "Android",
				ProfileExtra: "add-transcode-target(type=videoProfile&context=all&protocol=hls&container=mkv&videoCodec=h264&audioCodec=" + tc.target + ")",
			}
			if tc.decoders != "" {
				pr.ClientCapabilities = "audioDecoders=" + tc.decoders
			}
			caps := pr.ClientCaps(0)
			caps.TranscodeAudioCodecs = streamingAudioTarget(pr.ProfileExtra, opts.Protocol)
			d := transcode.Decide(info, caps, opts, transcode.Policy{})
			if !d.BurnSubtitles || d.Container != transcode.ContainerMatroska || d.AudioCopy != tc.copy || d.AudioCodec != tc.codec {
				t.Fatalf("HLS burn-in decision = %+v, want audio %s (copy=%v)", d, tc.codec, tc.copy)
			}
			if !d.AudioCopy && d.AudioChannels != 6 {
				t.Fatalf("converted audio has %d channels, want 6", d.AudioChannels)
			}
		})
	}
}
