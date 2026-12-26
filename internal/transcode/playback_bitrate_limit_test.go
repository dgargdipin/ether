package transcode

import (
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPlaybackBitrateLimitAcrossFrontends(t *testing.T) {
	info := core.MediaInfo{Container: "mp4", BitrateKbps: 8000, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080, BitrateKbps: 7500},
		{Index: 1, Type: "audio", Codec: "aac", Channels: 2, BitrateKbps: 256},
	}}
	for _, protocol := range []string{"plex", "jellyfin", "emby", "vela"} {
		t.Run(protocol, func(t *testing.T) {
			caps := core.ClientCaps{Protocol: core.Protocol(protocol), MaxBitrateKbps: 8000}
			opts := allow()
			opts.AudioStream = 1
			policy := Policy{RemoteMaxBitrateKbps: 2000}
			original := Decide(info, caps, opts, policy)
			if original.Kind != core.DecisionDirectPlay || original.BitrateLimit != (core.PlaybackBitrateLimit{Kbps: 8000, Source: core.PlaybackBitrateCapabilities}) {
				t.Fatalf("source at the cap should direct play: %+v", original)
			}
			opts.MaxBitrateKbps = 4000
			converted := Decide(info, caps, opts, policy)
			wantLimit := core.PlaybackBitrateLimit{Kbps: 4000, Source: core.PlaybackBitrateRequest, RejectsOriginal: true}
			if converted.Kind != core.DecisionTranscode || converted.VideoCopy || converted.AudioStream != 1 || converted.BitrateLimit != wantLimit {
				t.Fatalf("client cap should convert video and keep the requested track: %+v", converted)
			}
			const reason = "bitrate 8000 kbps exceeds 4000 kbps limit"
			if !strings.Contains(converted.Reason, reason) {
				t.Fatalf("missing bitrate reason: %s", converted.Reason)
			}
			if rejected := OriginalPlaybackBudgetRejection(info, caps, opts, policy.RemoteMaxBitrateKbps); !slices.Contains(rejected, reason) {
				t.Fatalf("original-file check disagrees: %v", rejected)
			}

			caps.Remote = true
			wantLimit.Kbps, wantLimit.Source = 2000, core.PlaybackBitrateRemote
			if got := Decide(info, caps, opts, policy).BitrateLimit; got != wantLimit {
				t.Fatalf("remote limit = %+v, want %+v", got, wantLimit)
			}
			caps.UploadBudgetCapKbps = 2000
			wantLimit.Source = core.PlaybackBitrateUploadBudget
			if got := Decide(info, caps, opts, policy).BitrateLimit; got != wantLimit {
				t.Fatalf("upload limit = %+v, want %+v", got, wantLimit)
			}
		})
	}
}
