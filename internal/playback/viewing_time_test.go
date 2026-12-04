package playback

import (
	"testing"
	"time"
)

// History's viewing time and completion come from the viewer's own reports
// for the session: the playhead's advance while playing, never a pause, and
// a seek counts the wall-clock time between its reports.
func TestPlaybackProgressMeasuresViewingTime(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Minute)}, []string{"A"})
	ps := h.prepare(owner, movieKey, "tv")
	report := func(after, pos time.Duration, state string) {
		h.clock.Advance(after)
		h.m.PlaybackProgress(owner.ID, "tv", movieKey, pos, state)
	}
	report(0, 0, "playing")
	report(10*time.Second, 10*time.Second, "playing")
	report(10*time.Second, 20*time.Second, "paused")
	report(5*time.Minute, 20*time.Second, "playing") // the pause is not viewing
	report(10*time.Second, 30*time.Second, "playing")
	report(10*time.Second, 85*time.Minute, "playing") // a seek: its 10 s count
	report(10*time.Second, 85*time.Minute+10*time.Second, "stopped")

	got, ok := h.m.Session(ps.ID)
	if !ok {
		t.Fatal("session ended")
	}
	if want := 50 * time.Second; got.Watched != want {
		t.Fatalf("watched %v, want %v", got.Watched, want)
	}
	if want := 85 * time.Minute; got.PlayedTo != want {
		t.Fatalf("played to %v, want %v", got.PlayedTo, want)
	}
}

// A report matching several of the viewer's sessions for the title is one
// interval of viewing: it is credited to the newest session serving media,
// not to each of them.
func TestViewingSessionCreditsOne(t *testing.T) {
	base := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	serving := &session{startedAt: base}
	newer := &session{startedAt: base.Add(time.Minute)}
	warm := &session{startedAt: base.Add(2 * time.Minute), preparedOnly: true}
	closed := &session{startedAt: base.Add(3 * time.Minute), closed: true}
	if got := viewingSession([]*session{serving, warm, newer, closed}); got != newer {
		t.Fatalf("credited %+v, want the newest serving session", got)
	}
	if got := viewingSession([]*session{warm, closed}); got != warm {
		t.Fatal("a preparation the viewer reports on was not credited")
	}
	for _, s := range []*session{serving, newer} {
		s.viewing.observe(base, 0, "playing", s == newer)
		s.viewing.observe(base.Add(10*time.Second), 10*time.Second, "playing", s == newer)
	}
	if serving.viewing.watched != 0 || newer.viewing.watched != 10*time.Second {
		t.Fatalf("watched %v + %v, want 10 s once", serving.viewing.watched, newer.viewing.watched)
	}
}
