package core

import (
	"testing"
	"time"
)

func TestEvaluateSessionLiveness(t *testing.T) {
	t0 := time.Date(2026, 11, 20, 22, 0, 0, 0, time.UTC)

	t.Run("direct play window and idle transition", func(t *testing.T) {
		in := SessionLivenessInput{
			StartedAt:   t0,
			OpenedAt:    t0,
			LastMediaAt: t0.Add(5 * time.Second),
			MediaBytes:  64 * 1024,
		}
		got := EvaluateSessionLiveness(in, t0.Add(5*time.Second+PlayingEvidenceWindowDirect))
		if got.State != SessionLivenessPlaying || !got.Active() || !got.Visible() || !got.CountsForLimit() || got.Expired {
			t.Fatalf("at direct window edge: %+v", got)
		}
		got = EvaluateSessionLiveness(in, t0.Add(5*time.Second+PlayingEvidenceWindowDirect+time.Second))
		if got.State != SessionLivenessIdle || got.Active() || got.Visible() || got.CountsForLimit() || got.Expired {
			t.Fatalf("past direct window: %+v", got)
		}
		got = EvaluateSessionLiveness(in, t0.Add(5*time.Second+AbandonedSessionTimeout+time.Second))
		if !got.Expired || got.Active() || got.Visible() {
			t.Fatalf("past idle timeout: %+v", got)
		}
	})

	t.Run("hls segment window", func(t *testing.T) {
		in := SessionLivenessInput{
			StartedAt:   t0,
			OpenedAt:    t0,
			IsHLS:       true,
			LastMediaAt: t0.Add(2 * time.Second),
			MediaBytes:  1,
		}
		if got := EvaluateSessionLiveness(in, t0.Add(2*time.Second+PlayingEvidenceWindowHLS)); !got.Active() || got.State != SessionLivenessPlaying {
			t.Fatalf("at HLS window edge: %+v", got)
		}
		if got := EvaluateSessionLiveness(in, t0.Add(2*time.Second+PlayingEvidenceWindowHLS+time.Second)); got.Active() || got.Visible() || got.State != SessionLivenessIdle {
			t.Fatalf("past HLS window: %+v", got)
		}
	})

	t.Run("live tv window", func(t *testing.T) {
		in := SessionLivenessInput{
			StartedAt:   t0,
			OpenedAt:    t0,
			IsLive:      true,
			LastMediaAt: t0.Add(time.Second),
			MediaBytes:  4096,
		}
		if got := EvaluateSessionLiveness(in, t0.Add(time.Second+PlayingEvidenceWindowLive)); !got.Active() {
			t.Fatalf("at live window edge: %+v", got)
		}
		if got := EvaluateSessionLiveness(in, t0.Add(time.Second+PlayingEvidenceWindowLive+time.Second)); got.Active() || got.Visible() {
			t.Fatalf("past live window: %+v", got)
		}
	})

	t.Run("long in-flight read never expires", func(t *testing.T) {
		in := SessionLivenessInput{
			StartedAt:   t0,
			OpenedAt:    t0,
			ActiveReads: 1,
		}
		got := EvaluateSessionLiveness(in, t0.Add(time.Hour))
		if got.State != SessionLivenessPlaying || !got.Active() || !got.Visible() || got.Expired {
			t.Fatalf("in-flight direct read: %+v", got)
		}
	})

	t.Run("never received position and no media bytes expires at 2m", func(t *testing.T) {
		in := SessionLivenessInput{
			StartedAt:  t0,
			OpenedAt:   t0,
			LastActive: t0.Add(119 * time.Second), // simulated SSE keepalive
		}
		// Immediately after open: starting (visible, not active for restart/budget).
		if got := EvaluateSessionLiveness(in, t0.Add(5*time.Second)); got.State != SessionLivenessStarting || !got.Visible() || got.Active() || !got.CountsForLimit() {
			t.Fatalf("at 5s starting: %+v", got)
		}
		// Past startup grace: idle, not counting for limits either.
		if got := EvaluateSessionLiveness(in, t0.Add(StartupGraceWindow+time.Second)); got.State != SessionLivenessIdle || got.Visible() || got.Active() || got.CountsForLimit() || got.Expired {
			t.Fatalf("past startup grace: %+v", got)
		}
		// Past 2m: expired despite LastActive keepalive.
		if got := EvaluateSessionLiveness(in, t0.Add(AbandonedSessionTimeout+time.Second)); !got.Expired || got.Visible() || got.Active() {
			t.Fatalf("past abandoned timeout: %+v", got)
		}
	})

	t.Run("explicit paused becomes away at 10m and expires after retention", func(t *testing.T) {
		in := SessionLivenessInput{
			StartedAt:      t0,
			OpenedAt:       t0,
			ViewerState:    "paused",
			PausedAt:       t0.Add(10 * time.Second),
			LastActionAt:   t0.Add(10 * time.Second),
			LastProgressAt: t0.Add(10 * time.Second),
			HasPosition:    true,
			LastMediaAt:    t0.Add(9 * time.Second),
			MediaBytes:     1024 * 1024,
		}
		got := EvaluateSessionLiveness(in, t0.Add(10*time.Second+AwaySessionThreshold-time.Second))
		if got.State != SessionLivenessPaused || !got.Visible() || !got.ConsoleVisible() || got.Active() || got.CountsForLimit() || got.Expired {
			t.Fatalf("just before 10m away threshold: %+v", got)
		}
		got = EvaluateSessionLiveness(in, t0.Add(10*time.Second+AwaySessionThreshold))
		if got.State != SessionLivenessAway || got.Visible() || !got.ConsoleVisible() || got.Active() || got.CountsForLimit() || got.Expired {
			t.Fatalf("at 10m away threshold: %+v", got)
		}
		got = EvaluateSessionLiveness(in, t0.Add(27*time.Minute))
		if got.State != SessionLivenessAway || got.Visible() || !got.ConsoleVisible() || got.Active() || got.CountsForLimit() || got.Expired {
			t.Fatalf("at 27m away: %+v", got)
		}
		// A real viewer seek while paused refreshes LastActionAt and brings it back to paused.
		seeked := in
		seeked.LastActionAt = t0.Add(25 * time.Minute)
		got = EvaluateSessionLiveness(seeked, t0.Add(27*time.Minute))
		if got.State != SessionLivenessPaused || !got.Visible() || !got.ConsoleVisible() || got.Expired {
			t.Fatalf("after viewer seek while paused: %+v", got)
		}
		got = EvaluateSessionLiveness(in, t0.Add(10*time.Second+PausedSessionRetention+time.Second))
		if !got.Expired || got.Visible() || got.ConsoleVisible() || got.Active() || got.CountsForLimit() {
			t.Fatalf("past paused retention: %+v", got)
		}
	})

	t.Run("repeated paused reports do not extend the pause or prevent away", func(t *testing.T) {
		// A Plex app left on its pause screen reports "paused" every 10 s.
		pausedAt := t0.Add(time.Minute)
		in := SessionLivenessInput{
			StartedAt:      t0,
			OpenedAt:       t0,
			ViewerState:    "paused",
			PausedAt:       pausedAt,
			LastActionAt:   pausedAt,
			HasPosition:    true,
			MediaBytes:     1024 * 1024,
			LastMediaAt:    pausedAt,
			IdleTimeout:    2 * time.Minute,
			PauseRetention: 20 * time.Minute,
		}
		at := pausedAt.Add(9 * time.Minute)
		in.LastProgressAt = at.Add(-10 * time.Second)
		if got := EvaluateSessionLiveness(in, at); got.Expired || got.State != SessionLivenessPaused {
			t.Fatalf("9m into the pause: %+v, want paused & alive", got)
		}
		at = pausedAt.Add(19 * time.Minute)
		in.LastProgressAt = at.Add(-10 * time.Second)
		if got := EvaluateSessionLiveness(in, at); got.Expired || got.State != SessionLivenessAway || got.Visible() || !got.ConsoleVisible() {
			t.Fatalf("19m into the pause: %+v, want away & alive", got)
		}
		at = pausedAt.Add(20*time.Minute + time.Second)
		in.LastProgressAt = at.Add(-10 * time.Second)
		if got := EvaluateSessionLiveness(in, at); !got.Expired {
			t.Fatalf("20m into the pause with fresh paused reports: %+v, want expired", got)
		}
		// An in-flight read still keeps the session.
		in.ActiveReads = 1
		if got := EvaluateSessionLiveness(in, at); got.Expired {
			t.Fatalf("paused with an active read: %+v, want alive", got)
		}
	})

	t.Run("custom pause retention (default 0, short, long, sub-idle floor)", func(t *testing.T) {
		base := SessionLivenessInput{
			StartedAt:      t0,
			OpenedAt:       t0,
			ViewerState:    "paused",
			PausedAt:       t0,
			LastActionAt:   t0,
			LastProgressAt: t0,
			HasPosition:    true,
			IdleTimeout:    2 * time.Minute,
		}
		cases := []struct {
			name       string
			retention  time.Duration
			stillAlive time.Duration
			wantState  SessionLivenessState
			mustExpire time.Duration
		}{
			{"default-zero-keeps-30m", 0, 30 * time.Minute, SessionLivenessAway, 30*time.Minute + time.Second},
			{"short-5m", 5 * time.Minute, 5 * time.Minute, SessionLivenessPaused, 5*time.Minute + time.Second},
			{"above-30m-60m", 60 * time.Minute, 35 * time.Minute, SessionLivenessAway, 60*time.Minute + time.Second},
			{"below-idle-floored-to-2m", time.Minute, 2 * time.Minute, SessionLivenessPaused, 2*time.Minute + time.Second},
		}
		for _, tc := range cases {
			in := base
			in.PauseRetention = tc.retention
			if got := EvaluateSessionLiveness(in, t0.Add(tc.stillAlive)); got.Expired || got.State != tc.wantState {
				t.Fatalf("%s at %v: got %+v, want %s & alive", tc.name, tc.stillAlive, got, tc.wantState)
			}
			if got := EvaluateSessionLiveness(in, t0.Add(tc.mustExpire)); !got.Expired {
				t.Fatalf("%s at %v: got %+v, want expired", tc.name, tc.mustExpire, got)
			}
		}
	})

	t.Run("playing timeline keeps session playing without reads", func(t *testing.T) {
		in := SessionLivenessInput{
			StartedAt:      t0,
			OpenedAt:       t0,
			ViewerState:    "playing",
			LastProgressAt: t0.Add(30 * time.Second),
			HasPosition:    true,
		}
		if got := EvaluateSessionLiveness(in, t0.Add(30*time.Second+PlayingEvidenceWindowDirect)); got.State != SessionLivenessPlaying || !got.Active() || !got.Visible() {
			t.Fatalf("recent playing timeline: %+v", got)
		}
		// Silent past window becomes idle (never falsely "paused").
		if got := EvaluateSessionLiveness(in, t0.Add(30*time.Second+PlayingEvidenceWindowDirect+time.Second)); got.State != SessionLivenessIdle || got.Visible() || got.Active() {
			t.Fatalf("silent past playing timeline: %+v", got)
		}
	})
}

func TestViewerReportIsAction(t *testing.T) {
	if ViewerReportIsAction("paused", true, 672*time.Second, "paused", 672*time.Second, false) {
		t.Fatal("periodic paused timeline at same offset must not count as a viewer action")
	}
	if ViewerReportIsAction("paused", true, 672*time.Second, "paused", 673*time.Second, false) {
		t.Fatal("sub-threshold pause jitter must not count as a viewer action")
	}
	if !ViewerReportIsAction("paused", true, 672*time.Second, "paused", 690*time.Second, false) {
		t.Fatal("seek while paused must count as a viewer action")
	}
	if !ViewerReportIsAction("playing", true, 672*time.Second, "paused", 672*time.Second, false) {
		t.Fatal("transition into paused must count as a viewer action")
	}
	if !ViewerReportIsAction("paused", true, 672*time.Second, "playing", 672*time.Second, false) {
		t.Fatal("transition into playing must count as a viewer action")
	}
	if !ViewerReportIsAction("playing", true, 672*time.Second, "playing", 682*time.Second, false) {
		t.Fatal("advancing playback position must count as watching activity")
	}
	if !ViewerReportIsAction("paused", true, 672*time.Second, "paused", 672*time.Second, true) {
		t.Fatal("explicit client command must count as a viewer action")
	}
	if !ViewerReportIsAction("paused", true, 672*time.Second, "stopped", 672*time.Second, false) {
		t.Fatal("stop report must count as a viewer action")
	}
}
