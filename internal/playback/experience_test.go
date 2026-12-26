package playback

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPausedOpenAtResumeDoesNotFailOnClose(t *testing.T) {
	for _, tc := range []struct {
		name       string
		reports    []string
		bytes      int64
		media      bool
		pausedOpen bool
		failure    string
	}{
		{name: "paused tab", bytes: 34 << 20, pausedOpen: true, reports: []string{"buffering", "paused", "paused", "stopped"}},
		{name: "buffering without picture", bytes: 1024, reports: []string{"buffering"}, failure: core.AppStoppedWaiting},
		{name: "stopped after delivery without a playing report", bytes: 30 << 20, media: true, reports: []string{"buffering", "stopped"}},
		{name: "stopped after a large header read", bytes: 5 << 20, reports: []string{"buffering", "stopped"}, failure: core.AppStoppedWaiting},
		{name: "resume then stall", reports: []string{"paused", "buffering", "stopped"}, failure: core.AppStoppedWaiting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Hour)}, []string{"A"})
			ps := h.prepare(owner, movieKey, "plex-web")
			s := h.m.lookup(ps.ID)
			h.m.NotePlayRequest(ps.ID, h.clock.Now())
			s.mediaBytes.Store(tc.bytes)
			if tc.media {
				s.noteStartupMedia(s.current(), h.clock.Now())
			}
			for _, state := range tc.reports {
				h.clock.Advance(time.Second)
				h.m.PlaybackSessionProgress(ps.ID, 44*time.Minute, state)
			}
			h.m.Stop(ps.ID)
			exp := s.snapshot(h.clock.Now()).Experience
			if exp == nil || exp.Pictured || exp.PausedOpen != tc.pausedOpen || exp.StartFailure != tc.failure {
				t.Fatalf("experience %+v, want no picture and failure %q", exp, tc.failure)
			}
		})
	}
}

func TestStartupDeliveryUsesWrittenSourceOffsets(t *testing.T) {
	for _, tc := range []struct {
		name                string
		start, length       int64
		pictured, delivered bool
	}{
		{name: "large opening header", length: 128 << 10},
		{name: "tail index", start: 240 << 10, length: 16 << 10},
		{name: "first media byte", start: 128<<10 - 1, length: 2, delivered: true},
		{name: "short playback with a picture", length: 1024, pictured: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("A", 256<<10, time.Hour)}, []string{"A"})
			ps := h.prepare(owner, movieKey, "plex-web")
			s := h.m.lookup(ps.ID)
			g := s.current()
			g.mu.Lock()
			g.info.StartupMedia = core.MediaByteSpan{Start: 128 << 10, End: 240 << 10}
			g.info.Estimated = false
			g.mu.Unlock()

			h.m.NotePlayRequest(ps.ID, h.clock.Now())
			if err := h.m.streamClientRange(t.Context(), io.Discard, s, g, tc.start, tc.length, false, false, nil); err != nil {
				t.Fatal(err)
			}
			if tc.pictured {
				h.m.PlaybackSessionProgress(ps.ID, time.Second, "playing")
			}
			h.m.NotePlayerFailure(ps.ID)
			snap := s.snapshot(h.clock.Now())
			if snap.StartupMediaDelivered() != tc.delivered || snap.Experience == nil ||
				snap.Experience.Pictured != tc.pictured ||
				(snap.Experience.StartFailure != "") != (!tc.delivered && !tc.pictured) {
				t.Fatalf("startup delivery %v, experience %+v", snap.StartupMediaDelivered(), snap.Experience)
			}
		})
	}
}

// TestExperienceAccountsStartAndBufferingFromTimelines pins the start-time
// and buffering accounting Activity › Experience reports: Plex from its
// explicit states, Jellyfin/Emby/Silo inferred from positions, startup
// excluded, seeks and pauses never read as stalls.
func TestExperienceAccountsStartAndBufferingFromTimelines(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Hour)}, []string{"A"})
	exp := func(id string) core.PlayExperience {
		t.Helper()
		ps, ok := h.m.Session(id)
		if !ok || ps.Experience == nil {
			t.Fatalf("session %s has no experience", id)
		}
		return *ps.Experience
	}

	// Plex: the decision is the play request; buffering before the first
	// "playing" is startup.
	plex := h.prepare(owner, movieKey, "plex-tv")
	step := func(client string, key core.RatingKey, d time.Duration, pos time.Duration, state string) {
		h.clock.Advance(d)
		h.m.PlaybackProgress(owner.ID, client, key, pos, state)
	}
	step("plex-tv", movieKey, time.Second, 0, "buffering")
	step("plex-tv", movieKey, 2*time.Second, 0, "playing")
	if e := exp(plex.ID); !e.Pictured || e.StartTime != 3*time.Second || e.BufferEvents != 0 || e.Buffering != 0 {
		t.Fatalf("plex start %+v", e)
	}
	step("plex-tv", movieKey, 10*time.Second, 10*time.Second, "playing")
	step("plex-tv", movieKey, 2*time.Second, 12*time.Second, "buffering")
	step("plex-tv", movieKey, 4*time.Second, 12*time.Second, "playing") // 4 s stall
	step("plex-tv", movieKey, time.Second, 13*time.Second, "buffering") // a 1 s blip
	step("plex-tv", movieKey, time.Second, 13*time.Second, "paused")    // under the floor: not a stall
	step("plex-tv", movieKey, time.Second, 13*time.Second, "buffering") // still open, only 2 s so far
	h.clock.Advance(2 * time.Second)
	if e := exp(plex.ID); e.StartTime != 3*time.Second || e.BufferEvents != 1 || e.Buffering != 4*time.Second {
		t.Fatalf("plex buffering %+v", e)
	}
	step("plex-tv", movieKey, 0, 13*time.Second, "playing")
	// A seek: the player rebuffers at the new position. Not a stall.
	step("plex-tv", movieKey, time.Second, 600*time.Second, "buffering")
	step("plex-tv", movieKey, 6*time.Second, 600*time.Second, "playing")
	if e := exp(plex.ID); e.BufferEvents != 1 || e.Buffering != 4*time.Second {
		t.Fatalf("plex seek counted as a stall %+v", e)
	}
	step("plex-tv", movieKey, time.Hour, 600*time.Second, "buffering") // a vanished client is capped
	step("plex-tv", movieKey, time.Hour, 600*time.Second, "stopped")
	if e := exp(plex.ID); e.BufferEvents != 2 || e.Buffering != 4*time.Second+bufferingCap {
		t.Fatalf("plex capped stall %+v", e)
	}

	// Jellyfin: the plan arrived before the source opened; the earliest
	// play request wins. Positions prove the picture and the stalls.
	caps := defaultCaps("jf")
	caps.Protocol = "jellyfin"
	caps.InferBuffering = true
	jf, err := h.m.Prepare(context.Background(), owner, movie2, caps)
	if err != nil {
		t.Fatal(err)
	}
	h.m.NotePlayRequest(jf.ID, h.clock.Now().Add(-2*time.Second))
	step("jf", movie2, time.Second, 0, "playing")                // start report: baseline
	step("jf", movie2, 10*time.Second, 8*time.Second, "playing") // picture 8 s before this report
	if e := exp(jf.ID); !e.Pictured || e.StartTime != 5*time.Second {
		t.Fatalf("jellyfin start %+v", e)
	}
	step("jf", movie2, 10*time.Second, 18*time.Second, "playing") // smooth
	step("jf", movie2, 10*time.Second, 22*time.Second, "playing") // 6 s stall, recovered
	step("jf", movie2, 10*time.Second, 22*time.Second, "playing") // 10 s stall, ongoing
	step("jf", movie2, 10*time.Second, 22*time.Second, "playing") // same stall continues
	step("jf", movie2, 10*time.Second, 30*time.Second, "playing") // 2 s tail: below the minimum
	step("jf", movie2, 10*time.Second, 5*time.Second, "playing")  // seek back
	step("jf", movie2, 5*time.Second, 300*time.Second, "playing") // seek forward
	step("jf", movie2, 10*time.Second, 300*time.Second, "paused")
	step("jf", movie2, time.Minute, 300*time.Second, "playing") // resumed: new baseline
	step("jf", movie2, 10*time.Second, 310*time.Second, "playing")
	if e := exp(jf.ID); e.BufferEvents != 2 || e.Buffering != 26*time.Second || e.StartTime != 5*time.Second {
		t.Fatalf("jellyfin buffering %+v", e)
	}

	// Startup failure reports arriving after a confirmed picture preserve the start.
	h.m.NoteFailedStart(plex.ID, "stalled")
	if e := exp(plex.ID); !e.Pictured || e.StartTime != 3*time.Second || e.StartFailure != "" {
		t.Fatalf("confirmed start %+v", e)
	}

	failed := h.prepare(owner, movieKey, "failed-start-client")
	h.m.NoteFailedStart(failed.ID, "stalled")
	if e := exp(failed.ID); e.Pictured || e.StartTime >= 0 || e.StartFailure != "stalled" {
		t.Fatalf("failed start %+v", e)
	}
}

func TestPlexStartTimeExcludesPrePicturePauses(t *testing.T) {
	request := time.Unix(100, 0)
	var e experienceState
	e.noteRequest(request)
	e.observe(request.Add(2*time.Second), true, 0, "paused")
	e.observe(request.Add(time.Minute), true, 0, "paused")
	e.observe(request.Add(20*time.Minute), true, 0, "buffering")
	picture := request.Add(20*time.Minute + 3*time.Second)
	e.observe(picture, true, 0, "playing")
	got := e.snapshot(picture)
	if !got.Pictured || got.PicturedAt != picture || got.StartTime != 5*time.Second || got.BufferEvents != 0 {
		t.Fatalf("start experience = %+v", got)
	}
}

func TestPlexStartTimeDatesFirstPictureFromPlaybackAdvance(t *testing.T) {
	request := time.Unix(100, 0)
	const sec = time.Second
	const resume = 44 * time.Minute
	type report struct {
		at, pos time.Duration
		state   string
	}
	for _, tc := range []struct {
		name          string
		offset        time.Duration
		before        []report
		elapsed, pos  time.Duration
		picture, wait time.Duration
		paused        time.Duration
	}{
		{name: "Plex Web report after nine seconds of playback", elapsed: 15240 * time.Millisecond, pos: 9 * sec, picture: 6240 * time.Millisecond, wait: 6240 * time.Millisecond},
		{name: "resume", offset: resume, elapsed: 15 * sec, pos: resume + 9*sec, picture: 6 * sec, wait: 6 * sec},
		{name: "first picture at the resume position", offset: resume, elapsed: 15 * sec, pos: resume, picture: 15 * sec, wait: 15 * sec},
		{name: "reset below the resume position", offset: resume, elapsed: 15 * sec, pos: 9 * sec, picture: 15 * sec, wait: 15 * sec},
		{name: "seek exceeds wall time and slack", elapsed: 15 * sec, pos: 17*sec + time.Millisecond, picture: 15 * sec, wait: 15 * sec},
		{name: "position within slack cannot predate the request", elapsed: 15 * sec, pos: 17 * sec},
		{name: "silence exceeds the evidence window", elapsed: stallMaxInterval + sec, pos: 9 * sec, picture: stallMaxInterval + sec, wait: stallMaxInterval + sec},
		{name: "advance after buffering", before: []report{{4 * sec, 0, "buffering"}}, elapsed: 15 * sec, pos: 9 * sec, picture: 6 * sec, wait: 6 * sec},
		{name: "advance cannot cross a buffering report", before: []report{{10 * sec, 0, "buffering"}}, elapsed: 15 * sec, pos: 9 * sec, picture: 15 * sec, wait: 15 * sec},
		{name: "seek before playing", before: []report{{5 * sec, 4 * sec, "buffering"}}, elapsed: 15 * sec, pos: 9 * sec, picture: 15 * sec, wait: 15 * sec},
		{name: "seek then reset before playing", before: []report{{4 * sec, 3 * sec, "buffering"}, {5 * sec, 0, "buffering"}}, elapsed: 15 * sec, pos: 9 * sec, picture: 15 * sec, wait: 15 * sec},
		{name: "open pause ends at inferred picture", before: []report{{2 * sec, 0, "paused"}}, elapsed: 15 * sec, pos: 9 * sec, picture: 6 * sec, wait: 2 * sec, paused: 4 * sec},
		{name: "closed pause stays excluded once", before: []report{{2 * sec, 0, "paused"}, {5 * sec, 0, "buffering"}}, elapsed: 15 * sec, pos: 9 * sec, picture: 6 * sec, wait: 3 * sec, paused: 3 * sec},
		{name: "report before recorded request", before: []report{{-sec, 0, "playing"}}, elapsed: 15 * sec, pos: 9 * sec, picture: 6 * sec, wait: 6 * sec},
		{name: "unknown origin", offset: -1, elapsed: 15 * sec, pos: 9 * sec, picture: 15 * sec, wait: 15 * sec},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var e experienceState
			e.noteRequest(request)
			e.notePlexStartOffset(tc.offset)
			for _, r := range tc.before {
				e.observe(request.Add(r.at), true, r.pos, r.state)
			}
			now := request.Add(tc.elapsed)
			e.observe(now, true, tc.pos, "playing")
			got := e.snapshot(now)
			if !got.Pictured || !got.PicturedAt.Equal(request.Add(tc.picture)) ||
				got.StartTime != tc.wait || got.StartPaused != tc.paused || got.BufferEvents != 0 || got.Buffering != 0 || got.PausedOpen {
				t.Fatalf("experience = %+v, want picture at %v with startup %v and pause %v", got, request.Add(tc.picture), tc.wait, tc.paused)
			}
		})
	}
}

func TestPlexPlayingWithoutRequestKeepsReportTime(t *testing.T) {
	now := time.Unix(100, 0)
	var e experienceState
	e.notePlexStartOffset(0)
	e.observe(now, true, 9*time.Second, "playing")
	got := e.snapshot(now)
	if !got.Pictured || !got.PicturedAt.Equal(now) || got.StartTime != -1 {
		t.Fatalf("experience = %+v, want picture at the report with no start duration", got)
	}
}

func TestPlexEncoderOffsetChangeBeforePlayingDisablesBackdating(t *testing.T) {
	request := time.Unix(100, 0)
	var e experienceState
	e.noteRequest(request)
	e.notePlexStartOffset(0)
	e.notePlexStartOffset(4 * time.Second)
	now := request.Add(15 * time.Second)
	e.observe(now, true, 9*time.Second, "playing")
	got := e.snapshot(now)
	if !got.Pictured || !got.PicturedAt.Equal(now) || got.StartTime != 15*time.Second {
		t.Fatalf("experience = %+v, want picture at the report after a change of offset", got)
	}
}

func TestStartupStallRequiresPlayingReportsAtTheStartingPosition(t *testing.T) {
	at := time.Unix(1000, 0)
	var e experienceState
	e.observe(at, true, 0, "playing")
	if e.snapshot(at.Add(time.Second)).StartupStalled || e.snapshot(at.Add(10*time.Second)).StartupStalled {
		t.Fatal("elapsed wall time without playing reports marked a stall")
	}
	for i := 1; i <= 3; i++ {
		e.observe(at.Add(time.Duration(i)*time.Second), true, 0, "playing")
	}
	if !e.snapshot(at.Add(3 * time.Second)).StartupStalled {
		t.Fatal("three seconds of playing reports at the start did not mark a stall")
	}
	var advancing experienceState
	advancing.observe(at, true, 10*time.Minute, "playing")
	advancing.observe(at.Add(time.Second), true, 10*time.Minute+time.Second, "playing")
	advancing.observe(at.Add(5*time.Second), true, 10*time.Minute+time.Second, "playing")
	if advancing.snapshot(at.Add(5 * time.Second)).StartupStalled {
		t.Fatal("a play that had advanced was marked as a startup stall")
	}
}

// A position-only client (Jellyfin, Emby, Silo) paused before its first
// picture, for example an iPhone app sent to the background while loading,
// sits paused for half an hour and then plays. The pause is the viewer's:
// the start is the seconds spent loading, not a 33-minute start.
func TestPositionStartTimeExcludesPrePicturePauses(t *testing.T) {
	request := time.Unix(100, 0)
	var e experienceState
	e.noteRequest(request)
	e.observe(request.Add(2*time.Second), false, 0, "playing")
	e.observe(request.Add(5*time.Second), false, 0, "paused")
	e.observe(request.Add(30*time.Minute), false, 0, "paused")
	e.observe(request.Add(33*time.Minute), false, 0, "playing")
	report := request.Add(33*time.Minute + 10*time.Second)
	e.observe(report, false, 8*time.Second, "playing")
	got := e.snapshot(report)
	if !got.Pictured || got.PicturedAt != request.Add(33*time.Minute+2*time.Second) || got.StartTime != 7*time.Second {
		t.Fatalf("start experience = %+v, want a 7 s start", got)
	}
}

// A viewer stops a start before any picture and presses Play again on the
// same title: the session is reused, but the start counts from the new Play.
func TestNewPlayOnReusedSessionMeasuresItsOwnStart(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Hour)}, []string{"A"})
	first := h.prepare(owner, movieKey, "plex-tv")
	h.clock.Advance(time.Second)
	h.m.PlaybackProgress(owner.ID, "plex-tv", movieKey, 0, "buffering")
	h.clock.Advance(20 * time.Second)
	h.m.PlaybackProgress(owner.ID, "plex-tv", movieKey, 0, "stopped")
	h.clock.Advance(30 * time.Second)
	replay := h.clock.Now()
	second := h.prepare(owner, movieKey, "plex-tv")
	if second.ID != first.ID {
		t.Fatalf("new Play opened session %s, want the stopped session %s reused", second.ID, first.ID)
	}
	h.clock.Advance(3 * time.Second)
	h.m.PlaybackProgress(owner.ID, "plex-tv", movieKey, 0, "playing")
	ps, ok := h.m.Session(second.ID)
	if !ok || ps.Experience == nil {
		t.Fatal("session has no experience")
	}
	if e := ps.Experience; !e.Pictured || e.StartTime != 3*time.Second || !e.RequestedAt.Equal(replay) || !e.NewPlayAt.Equal(replay) {
		t.Fatalf("start experience = %+v, want 3 s from the new Play at %v", e, replay)
	}
}
