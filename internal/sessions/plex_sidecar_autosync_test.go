package sessions

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestOpenPreparedPlexSidecarWithTokenOnly(t *testing.T) {
	ctx := t.Context()
	item := core.MovieKey(77)
	viewer := &core.Viewer{ID: 5}
	const wire = core.PreparedSubtitleURLPrefix + "dutch"
	play := &core.PlaySession{ID: "current", UserID: viewer.ID, ClientID: "fire-tv", Key: item, ViewerState: "buffering"}
	pb := &fakePlayback{sessions: map[string]*core.PlaySession{
		play.ID:      play,
		"other-copy": {ID: "other-copy", UserID: viewer.ID, ClientID: "another-tv", Key: item},
		"prepared":   {ID: "prepared", UserID: viewer.ID, ClientID: "prepared-tv", Key: item, PreparedOnly: true},
	}}
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	defer events.Close()
	matches := func(ps *core.PlaySession, id string) bool {
		return id == wire && ps.ID != "other-copy"
	}
	b, err := NewBroker(BrokerDeps{
		SurfacePolicy: testSessionPolicy, Playback: pb, Transcoder: fakeBrokerTranscoder{},
		Progress: &fakeProgress{}, ActiveViewer: active, Events: events,
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: key}, nil
		},
		CanPlay:                 func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit:            func(*core.Viewer) int { return 0 },
		OnTimeline:              func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		MatchesPreparedSubtitle: matches,
		OpenPreparedSubtitle: func(_ context.Context, ps *core.PlaySession, id, format string) (io.ReadCloser, string, error) {
			if !matches(ps, id) {
				return nil, "", core.ErrNotFound
			}
			return io.NopCloser(strings.NewReader("Nederlandse tekst")), format, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	access := frontend.SessionAccess{Viewer: viewer, Protocol: "plex"}
	first, err := b.BindStream(ctx, access, StreamBinding{Key: item, PartID: 8, Info: core.StreamInfo{
		Type: "subtitle", Codec: "srt", Language: "nl", External: true, ExternalURL: wire + ".queue",
	}})
	if err != nil {
		t.Fatal(err)
	}
	decision, err := b.BindStream(ctx, access, StreamBinding{Key: item, PartID: 9, Info: core.StreamInfo{
		Type: "subtitle", Codec: "srt", Language: "nl", External: true, ExternalURL: wire + ".decision",
	}})
	if err != nil || first != decision {
		t.Fatalf("stream ID changed from %d to %d: %v", first, decision, err)
	}
	reader, _, err := b.OpenSidecar(ctx, access, auth.Acceptance{}, first)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(reader)
	reader.Close()
	if err != nil || string(body) != "Nederlandse tekst" {
		t.Fatalf("token-only sidecar = %q, %v", body, err)
	}

	for _, tc := range []struct {
		name   string
		access frontend.SessionAccess
	}{
		{"wrong device", frontend.SessionAccess{Viewer: viewer, Protocol: "plex", Device: core.Device{ID: "another-tv"}}},
		{"wrong viewer", frontend.SessionAccess{Viewer: &core.Viewer{ID: viewer.ID + 1}, Protocol: "plex"}},
		{"ambiguous source", access},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "ambiguous source" {
				pb.mu.Lock()
				pb.sessions["second-match"] = &core.PlaySession{ID: "second-match", UserID: viewer.ID, ClientID: "other", Key: item}
				pb.mu.Unlock()
			}
			if _, _, err := b.OpenSidecar(ctx, tc.access, auth.Acceptance{}, first); !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("sidecar read returned %v, want not found", err)
			}
		})
	}
}

func TestOpenSidecarResolvesActivePlaybackSourceForSharedWireID(t *testing.T) {
	ctx := context.Background()
	pb := &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	defer events.Close()

	var fromSource string
	b, err := NewBroker(BrokerDeps{
		SurfacePolicy: testSessionPolicy,
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: k}, nil
		},
		Playback:     pb,
		Transcoder:   fakeBrokerTranscoder{},
		Progress:     &fakeProgress{},
		ActiveViewer: active,
		CanPlay:      func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 },
		OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Events:       events,
		OpenSubtitle: func(id, format string) (io.ReadCloser, string, error) {
			return io.NopCloser(strings.NewReader("default:" + id)), format, nil
		},
		OpenSubtitleFrom: func(id, format, source string) (io.ReadCloser, string, error) {
			fromSource = source
			return io.NopCloser(strings.NewReader("aligned:" + source)), format, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	item := core.MovieKey(77)
	viewer := &core.Viewer{ID: 5}
	device := core.Device{ID: "plex-tv"}
	access := frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: "plex"}

	// Shared library metadata wire ID has no SessionID attached.
	wireID, err := b.BindStream(ctx, access, StreamBinding{
		Key:   item,
		Index: 4,
		Info: core.StreamInfo{
			Index:       4,
			Type:        "subtitle",
			Codec:       "srt",
			Language:    "en",
			External:    true,
			ExternalURL: "ether-subtitle:aligned-1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// A PreparedOnly reservation must not be treated as active playback.
	pb.mu.Lock()
	pb.sessions["prep-1"] = &core.PlaySession{
		ID:           "prep-1",
		UserID:       viewer.ID,
		ClientID:     device.ID,
		Key:          item,
		PreparedOnly: true,
		Resolution:   &core.Resolution{Release: core.Release{ID: "rel-prepared"}},
	}
	pb.mu.Unlock()

	rc, _, err := b.OpenSidecar(ctx, access, auth.Acceptance{}, wireID)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(rc)
	_ = rc.Close()
	if fromSource != "" || string(body) != "default:ether-subtitle:aligned-1" {
		t.Fatalf("PreparedOnly leaked into OpenSidecar: source=%q body=%q", fromSource, string(body))
	}

	// Once playback is active, OpenSidecar passes the active release's source key.
	pb.mu.Lock()
	pb.sessions["play-1"] = &core.PlaySession{
		ID:           "play-1",
		UserID:       viewer.ID,
		ClientID:     device.ID,
		Key:          item,
		PreparedOnly: false,
		Resolution:   &core.Resolution{Release: core.Release{ID: "rel-active"}},
	}
	pb.mu.Unlock()

	rc, _, err = b.OpenSidecar(ctx, access, auth.Acceptance{}, wireID)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(rc)
	_ = rc.Close()
	if fromSource != "rel-active" || string(body) != "aligned:rel-active" {
		t.Fatalf("active playback source not used: source=%q body=%q", fromSource, string(body))
	}
}
