package playback

import (
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestEventSnapshotPreservesPlaybackSourceKind(t *testing.T) {
	now := time.Now()
	manager := &Manager{now: func() time.Time { return now }}
	var event Event
	unsubscribe := manager.Subscribe(func(ev Event) { event = ev })
	defer unsubscribe()

	s := &session{startedAt: now}
	for _, tc := range []struct {
		name  string
		event string
		err   error
		rel   *core.Release
		want  *string
	}{
		{"usenet", "start", nil, new(core.Release{NZBRef: "credential-bearing reference"}), new(core.PlaybackSourceUsenet)},
		{"torrent failover", "failover", nil, new(core.Release{Protocol: core.ProtocolTorrent}), new(core.PlaybackSourceTorrent)},
		{"error", "error", errors.New("stream stopped"), new(core.Release{Protocol: core.ProtocolTorrent}), new(core.PlaybackSourceTorrent)},
		{"local failover", "failover", nil, new(core.Release{Protocol: "local"}), new("")},
		{"http failover", "failover", nil, new(core.Release{Protocol: core.ProtocolHTTP}), new("")},
		{"missing on stop", "stop", nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.cur = nil
			if tc.rel != nil {
				s.cur = &generation{
					res: &core.Resolution{Release: *tc.rel},
					src: &fakeSource{rel: mkv("Movie.1080p", 128<<10, time.Minute)},
				}
			}
			manager.emitEvent(tc.event, s, tc.err)
			snapshot := event.Session
			if event.Kind != tc.event || snapshot == nil {
				t.Fatalf("received %+v, expected a %s snapshot", event, tc.event)
			}
			if snapshot.Source != nil || snapshot.Resolution != nil {
				t.Fatal("playback event kept the live source or resolution")
			}
			display := snapshot.PlaybackSource
			if tc.want == nil {
				if display != nil {
					t.Fatalf("event without a resolved source included a display: %+v", display)
				}
				return
			}
			if display == nil || display.SourceKind == nil || *display.SourceKind != *tc.want {
				t.Fatalf("playback source display = %+v, want explicit source kind %q", display, *tc.want)
			}
		})
	}
}
