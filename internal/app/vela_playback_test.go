package app

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/sessions"
)

func TestVelaPlaybackJoinsCurrentBindingsToVisibleSources(t *testing.T) {
	movie, episode := core.MovieKey(10), core.EpisodeKey(20, 1, 2)
	vela := core.ClientCaps{Protocol: "vela"}
	source := func(id string, item core.RatingKey, state core.SessionLivenessState) *core.PlaySession {
		return &core.PlaySession{ID: id, UserID: 7, Key: item, Client: vela, Liveness: state}
	}
	binding := func(id, source string, item core.RatingKey) sessions.VelaPlaybackBinding {
		return sessions.VelaPlaybackBinding{SessionID: id, SourceID: source, ViewerID: 7, DeviceID: "tv", Item: item}
	}
	m := source("movie", movie, core.SessionLivenessPlaying)
	e := source("episode", episode, core.SessionLivenessPaused)
	l := source("tune", 0, core.SessionLivenessPlaying)
	l.LiveChannel = &core.LiveChannel{ID: "channel"}
	p := source("prepared", movie, core.SessionLivenessPlaying)
	p.PreparedOnly = true
	away := source("away", movie, core.SessionLivenessAway)
	starting := source("starting", movie, core.SessionLivenessStarting)
	foreign := source("foreign", movie, core.SessionLivenessPlaying)
	foreign.UserID = 8
	nonVela := source("native", movie, core.SessionLivenessPlaying)
	nonVela.Client.Protocol = "plex"
	programme := source("input", 0, core.SessionLivenessPlaying)
	programme.LiveChannel, programme.ClientID = l.LiveChannel, "channel-input/channel"
	live := binding("live-session", l.ID, 0)
	live.Channel = "channel"
	newMovie := binding("movie-session", m.ID, movie)
	newMovie.StartedAt = time.Unix(2, 0)
	oldMovie := binding("old-session", m.ID, movie)
	oldMovie.StartedAt = time.Unix(1, 0)
	rows := projectVelaPlayback(&core.Viewer{ID: 7}, time.Now(), []sessions.VelaPlaybackBinding{
		oldMovie, newMovie, binding("episode-session", e.ID, episode), live, live,
		binding("mismatch", l.ID, movie), binding("reserved", p.ID, movie), binding("away", away.ID, movie),
		binding("starting", starting.ID, movie), binding("foreign", foreign.ID, movie),
		binding("native", nonVela.ID, movie), binding("programme", programme.ID, 0),
		binding("missing", "gone", movie),
	}, []*core.PlaySession{m, e, l, p, away, starting, foreign, nonVela, programme})
	want := map[string]*core.PlaySession{"movie-session": m, "episode-session": e, "live-session": l}
	if len(rows) != len(want) {
		t.Fatalf("got %v playback rows, want %v", len(rows), len(want))
	}
	for _, row := range rows {
		if row.DeviceID != "tv" || want[row.SessionID] != row.Playback {
			t.Fatalf("unexpected playback identity: %+v", row)
		}
	}
}

func TestVelaPlaybackPreservesPublicIdentityAcrossGoLive(t *testing.T) {
	now := time.Now()
	base := core.PlaySession{UserID: 7, Client: core.ClientCaps{Protocol: "vela"}, Liveness: core.SessionLivenessPlaying}
	archive := base
	archive.ID, archive.StartedAt = "archive", now.Add(-time.Minute)
	archive.VelaLive = &core.VelaLivePlayback{SessionID: "archive", DeviceID: "tv", Channel: &core.LiveChannel{ID: "channel"}}
	live := base
	live.ID, live.StartedAt = "at-live", now
	live.LiveChannel = archive.VelaLive.Channel
	live.VelaLive = &core.VelaLivePlayback{
		SessionID: "archive", DeviceID: "tv", State: "paused",
		Position: 9 * time.Second, LastAction: now,
	}
	viewer := &core.Viewer{ID: 7}
	rows := projectVelaPlayback(viewer, now, nil, []*core.PlaySession{&archive, &live})
	if len(rows) != 1 || rows[0].SessionID != "archive" || rows[0].Playback.ID != "at-live" ||
		rows[0].Playback.ViewOffset == nil || *rows[0].Playback.ViewOffset != 9000 || !core.SessionPaused(rows[0].Playback) {
		t.Fatalf("unexpected Go Live playback: %+v", rows)
	}
	if core.SessionPaused(&live) || live.ViewOffset != nil {
		t.Fatal("Plex projection wrote to the live accounting snapshot")
	}
	if got := projectVelaPlayback(&core.Viewer{ID: 1, IsOwner: true, Delegated: true}, now, nil, []*core.PlaySession{&live}); len(got) != 0 {
		t.Fatalf("delegated owner received a foreign live session: %+v", got)
	}
	if got := projectVelaPlayback(viewer, now.Add(core.AwaySessionThreshold), nil, []*core.PlaySession{&live}); len(got) != 0 {
		t.Fatalf("away session remained visible: %+v", got)
	}
}
