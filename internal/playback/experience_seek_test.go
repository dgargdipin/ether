package playback

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Some Plex players (seen on a Samsung TV) report "playing" at a new position
// before they load it. That load belongs to the start or the seek and must
// not read as a mid-play stall.
func TestExperienceLoadAtNewPositionIsNotAStall(t *testing.T) {
	const sec = time.Second
	const resume = 209 * sec
	type report struct {
		at, pos time.Duration
		state   string
	}
	for _, tc := range []struct {
		name     string
		reports  []report
		events   int
		buffered time.Duration
		start    time.Duration
	}{
		{name: "resume load is start time", start: 5 * sec, reports: []report{
			{sec, resume, "playing"}, {sec, resume, "buffering"}, {5 * sec, resume, "playing"}, {15 * sec, resume + 10*sec, "playing"}}},
		{name: "stopped during the start load", events: 1, buffered: 4 * sec, start: sec, reports: []report{
			{sec, resume, "playing"}, {sec, resume, "buffering"}, {5 * sec, resume, "stopped"}}},
		{name: "stuck start is still a stall", events: 1, buffered: 30 * sec, start: sec, reports: []report{
			{sec, resume, "playing"}, {sec, resume, "buffering"}, {31 * sec, resume, "playing"}}},
		{name: "stall soon after the start", events: 1, buffered: 4 * sec, start: sec, reports: []report{
			{sec, resume, "playing"}, {4 * sec, resume + 3*sec, "buffering"}, {8 * sec, resume + 3*sec, "playing"}}},
		{name: "jump on the playing report", start: sec, reports: []report{
			{sec, 0, "playing"}, {11 * sec, 10 * sec, "playing"}, {12 * sec, 40 * sec, "playing"},
			{13 * sec, 40 * sec, "buffering"}, {18 * sec, 40 * sec, "playing"}}},
		{name: "scrub while paused", start: sec, reports: []report{
			{sec, 0, "playing"}, {11 * sec, 10 * sec, "paused"}, {71 * sec, 40 * sec, "paused"},
			{72 * sec, 40 * sec, "buffering"}, {77 * sec, 40 * sec, "playing"}}},
		{name: "skip back on the playing report", start: sec, reports: []report{
			{sec, 0, "playing"}, {61 * sec, 60 * sec, "playing"}, {62 * sec, 20 * sec, "playing"},
			{62 * sec, 20 * sec, "buffering"}, {67 * sec, 20 * sec, "playing"}}},
		{name: "jump on a later buffering report", start: sec, reports: []report{
			{sec, 0, "playing"}, {11 * sec, 10 * sec, "buffering"}, {12 * sec, 40 * sec, "buffering"}, {17 * sec, 40 * sec, "playing"}}},
		{name: "skip out of a stall keeps the stall", events: 1, buffered: 5 * sec, start: sec, reports: []report{
			{sec, 0, "playing"}, {11 * sec, 10 * sec, "buffering"}, {16 * sec, 40 * sec, "buffering"}, {22 * sec, 40 * sec, "playing"}}},
		{name: "second load at the same position is a stall", events: 1, buffered: 4 * sec, start: 5 * sec, reports: []report{
			{sec, resume, "playing"}, {sec, resume, "buffering"}, {5 * sec, resume, "playing"},
			{6 * sec, resume, "buffering"}, {10 * sec, resume, "playing"}}},
		{name: "stall after playing on from a seek", events: 1, buffered: 4 * sec, start: sec, reports: []report{
			{sec, 0, "playing"}, {11 * sec, 10 * sec, "playing"}, {12 * sec, 40 * sec, "playing"},
			{17 * sec, 45 * sec, "buffering"}, {21 * sec, 45 * sec, "playing"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := time.Date(2026, time.January, 2, 20, 0, 0, 0, time.UTC)
			e := experienceState{earlyPlaying: true}
			e.noteRequest(request)
			calls := 0
			for _, r := range tc.reports {
				now := request.Add(r.at)
				e.observe(now, true, r.pos, r.state)
				if n := e.stallCount(now); n < calls {
					t.Fatalf("stall count fell from %d to %d at %s", calls, n, r.at)
				} else {
					calls = n
				}
			}
			got := e.snapshot(request.Add(tc.reports[len(tc.reports)-1].at))
			if got.BufferEvents != tc.events || got.Buffering != tc.buffered || got.StartTime != tc.start {
				t.Fatalf("events %d buffering %s start %s, want %d %s %s", got.BufferEvents, got.Buffering, got.StartTime, tc.events, tc.buffered, tc.start)
			}
		})
	}
}

// Vela reports "playing" once it plays, and its quality ladder relies on the
// stall that follows, so only Plex starts are exempt.
func TestExperienceStartLoadIsOnlyPlex(t *testing.T) {
	for _, tc := range []struct {
		protocol core.Protocol
		events   int
	}{{"plex", 0}, {"vela", 1}} {
		h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Hour)}, []string{"A"})
		caps := defaultCaps("tv")
		caps.Protocol = tc.protocol
		ps, err := h.m.Prepare(t.Context(), owner, movieKey, caps)
		if err != nil {
			t.Fatal(err)
		}
		h.m.PlaybackProgress(owner.ID, "tv", movieKey, 209*time.Second, "playing")
		h.m.PlaybackProgress(owner.ID, "tv", movieKey, 209*time.Second, "buffering")
		h.clock.Advance(4 * time.Second)
		h.m.PlaybackProgress(owner.ID, "tv", movieKey, 209*time.Second, "playing")
		got, ok := h.m.Session(ps.ID)
		if !ok || got.Experience == nil || got.Experience.BufferEvents != tc.events {
			t.Fatalf("%s: %+v, want %d buffer events", tc.protocol, got.Experience, tc.events)
		}
	}
}
