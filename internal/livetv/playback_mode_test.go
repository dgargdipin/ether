package livetv

import (
	"context"
	"testing"
)

func TestCopyFirstTuneInheritsPreferredSourceAndHonorsOverrides(t *testing.T) {
	s := testService(t, Options{})
	ctx := context.WithValue(t.Context(), exportSourcesKey{}, map[string]authEntry{
		"primary": {playbackMode: PlaybackCopyFirst},
		"backup":  {playbackMode: PlaybackAutomatic},
	})
	channel := Channel{
		ID: "channel", Kind: "iptv", SourceID: "backup",
		StreamSources: []StreamSource{
			{ID: "primary", URL: "http://127.0.0.1:1/primary", AuthSourceID: "primary", Enabled: true, Priority: 1},
			{ID: "backup", URL: "http://127.0.0.1:1/backup", AuthSourceID: "backup", Enabled: true, Priority: 2},
		},
	}
	if !s.copyFirstAtTune(ctx, channel) {
		t.Fatal("channel did not inherit Copy-first from its preferred input")
	}
	channel.PlaybackMode = PlaybackAutomatic
	if s.copyFirstAtTune(ctx, channel) {
		t.Fatal("channel's Automatic override was ignored")
	}
	channel.StreamSources[0].Enabled = false
	channel.PlaybackMode = PlaybackCopyFirst
	if !s.copyFirstAtTune(ctx, channel) {
		t.Fatal("channel's Copy-first override was ignored")
	}
	channel.Transcode = true
	if s.copyFirstAtTune(ctx, channel) {
		t.Fatal("Copy-first overrode explicit transcoding")
	}
	channel.Transcode = false
	channel.Stability = stabilityRockSolid
	if s.copyFirstAtTune(ctx, channel) {
		t.Fatal("Copy-first overrode rock-solid stability")
	}
}
