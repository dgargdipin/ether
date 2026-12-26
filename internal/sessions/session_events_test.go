package sessions

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestSessionEventOmitsGrantAndCredentials(t *testing.T) {
	s := frontend.Session{ID: "session", ViewerID: 3, Protocol: "jellyfin", MediaPath: "/grant-secret", Device: core.Device{ID: "phone", Client: "account-secret", DeviceName: "TV"}}
	e := sessionEvent("SessionStarted", s, nil)
	if e.Session == nil || e.Session.MediaPath != "" || e.Session.Device.Client != "" || e.Session.Device.ID != "phone" || e.Session.Device.DeviceName != "TV" || e.Session.Protocol != "jellyfin" {
		t.Fatalf("unsafe lifecycle event: %+v", e.Session)
	}
	if s.MediaPath == "" || s.Device.Client == "" {
		t.Fatal("event mutation changed original session")
	}
}

func TestVelaPlaybackEventIdentifiesLibraryLiveTune(t *testing.T) {
	s := &brokerSession{
		public:     frontend.Session{ID: "public-session", Protocol: "vela"},
		playID:     "direct-tune-id",
		live:       true,
		directLive: &frontend.DirectLiveTarget{ItemID: "library-item"},
	}
	event := activePlaybackEvent("SessionUpdated", s, &frontend.Timeline{State: "playing"})
	if event.Session.Channel != "library-item" || event.PlaybackID != "direct-tune-id" || s.public.Channel != "" {
		t.Fatalf("Library Live event did not identify its tune independently: %+v", event)
	}
}

func TestSessionLifecycleEventsFitClusterEnvelope(t *testing.T) {
	metadata := frontend.Session{
		ID:              "session",
		ViewerID:        3,
		Protocol:        "vela",
		Item:            core.MovieKey(42),
		ClientSessionID: "player-session",
		Device:          core.Device{ID: "tv", DeviceName: "Living room TV", Product: "Vela", Version: "1.0"},
		StartedAt:       time.Unix(1_700_000_000, 0).UTC(),
		PlayMethod:      "DirectStream",
	}
	live := metadata
	live.MediaPath = "/grant-secret"
	live.Device.Client = "account-secret"
	live.Media = &core.MediaInfo{
		Container:      "mkv",
		Duration:       2 * time.Hour,
		ChaptersProbed: true,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264"},
			{Index: 1, Type: "audio", Codec: "aac"},
		},
	}
	for i := range 38 {
		live.Media.Streams = append(live.Media.Streams, core.StreamInfo{
			Index: i + 2, Type: "subtitle", Codec: "subrip", CodecLongName: "SubRip subtitle",
			Language: "eng", Title: fmt.Sprintf("Subtitle track %d - full dialogue and accessibility captions", i+1),
		})
	}
	for i := range 20 {
		live.Media.Chapters = append(live.Media.Chapters, core.Chapter{
			ID: int64(i + 1), Title: fmt.Sprintf("Chapter %d", i+1),
			Start: time.Duration(i) * 6 * time.Minute, End: time.Duration(i+1) * 6 * time.Minute,
		})
	}
	codecProfile := `{"Type":"Video","Codec":"h264","Conditions":[{"Condition":"LessThanEqual","Property":"Width","Value":"1920","IsRequired":true}]}`
	live.Capabilities = &frontend.SessionCapabilities{
		PlayableMediaTypes: []string{"Video"},
		SupportedCommands:  []string{"Play", "Pause", "Stop"},
		DeviceProfile:      json.RawMessage(`{"CodecProfiles":[` + strings.Repeat(codecProfile+",", 127) + codecProfile + `]}`),
	}
	wantLive := cloneSession(live)

	audio, subtitle := 1, 39
	timeline := frontend.Timeline{
		State: "playing", Position: 26 * time.Minute, Duration: live.Media.Duration,
		Sequence: 12, PlaybackID: "playback", AudioStreamIndex: &audio, SubtitleStreamIndex: &subtitle,
	}
	observed := timeline
	observed.ThroughputBps = 10_000_000

	for _, tc := range []struct {
		kind  string
		input *frontend.Timeline
		want  *frontend.Timeline
	}{
		{kind: "SessionUpdated", input: &observed, want: &timeline},
		{kind: "SessionStopped"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			// Solo uses the production cluster envelope encoder without a database.
			node := clusterbus.FromCluster(cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "session-node"}}, nil))
			bus := NewEventBus(node, nil)
			t.Cleanup(bus.Close)
			var wire []byte
			t.Cleanup(node.Subscribe(eventTopic, func(payload []byte) { wire = payload }))
			if err := bus.Publish(t.Context(), sessionEvent(tc.kind, live, tc.input)); err != nil {
				t.Fatalf("publish lifecycle event: %v", err)
			}
			if len(wire) == 0 || len(wire) > clusterbus.MaxPayload {
				t.Fatalf("cluster payload is %d bytes, limit %d", len(wire), clusterbus.MaxPayload)
			}

			_, payload := clusterbus.Untag(wire)
			var got frontend.Event
			if err := json.Unmarshal(payload, &got); err != nil {
				t.Fatal(err)
			}
			want := frontend.Event{
				Type: tc.kind, ViewerID: metadata.ViewerID, Item: metadata.Item,
				SessionID: metadata.ID, Session: &metadata, Timeline: tc.want,
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("unexpected lifecycle payload: %s", payload)
			}
			if !reflect.DeepEqual(live, wantLive) {
				t.Fatal("event changed the live session")
			}
			if observed.ThroughputBps != 10_000_000 {
				t.Fatal("event changed the original throughput observation")
			}
		})
	}
}
