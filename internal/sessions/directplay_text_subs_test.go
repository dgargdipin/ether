package sessions

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// dpSubsPlayback is a fakePlayback that can open its source for indexed reads,
// which is the condition the direct-play text subtitle path depends on.
type dpSubsPlayback struct{ *fakePlayback }

func (p *dpSubsPlayback) SourceReader(string) (io.ReaderAt, int64, func(), bool) {
	return bytes.NewReader(nil), 0, func() {}, true
}

func dpSubsSession(codec string) *core.PlaySession {
	return &core.PlaySession{Info: core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
		{Type: "video", Index: 0, Codec: "h264"},
		{Type: "audio", Index: 1, Codec: "eac3"},
		{Type: "subtitle", Index: 2, Codec: codec},
	}}}
}

func dpSubsExtractor(context.Context, string, int, string, io.Writer) error { return nil }

func TestDirectPlayTextSubtitles(t *testing.T) {
	withReader := func() *Broker {
		return &Broker{deps: BrokerDeps{
			Playback:        &dpSubsPlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 2}},
			ExtractSubtitle: dpSubsExtractor,
		}}
	}
	cases := []struct {
		name     string
		broker   *Broker
		protocol string
		codec    string
		want     bool
	}{
		{"srt over an indexed source", withReader(), "vela", "subrip", true},
		{"webvtt over an indexed source", withReader(), "vela", "webvtt", true},
		{"authored ASS keeps its remux", withReader(), "vela", "ass", false},
		{"image subtitles cannot be read as text", withReader(), "vela", "hdmv_pgs_subtitle", false},
		{"other frontends are untouched", withReader(), "stremio", "subrip", false},
		{"no extraction function", &Broker{deps: BrokerDeps{
			Playback: &dpSubsPlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 2}},
		}}, "vela", "subrip", false},
		{"no indexed source reader", &Broker{deps: BrokerDeps{
			Playback:        &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 2},
			ExtractSubtitle: dpSubsExtractor,
		}}, "vela", "subrip", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.broker.directPlayTextSubtitles(frontend.PlanRequest{Protocol: frontend.Protocol(tc.protocol)}, dpSubsSession(tc.codec), []int{2})
			if got != tc.want {
				t.Fatalf("directPlayTextSubtitles = %v, want %v", got, tc.want)
			}
		})
	}
}
