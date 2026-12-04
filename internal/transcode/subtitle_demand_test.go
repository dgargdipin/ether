package transcode

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// withTextSubtitle adds an embedded text track served as an HLS WebVTT
// rendition (ServeTextSubtitleSegment).
func withTextSubtitle(req core.HLSRequest) (core.HLSRequest, int) {
	index := len(req.Info.Streams) + 10
	req.Info.Streams = append(req.Info.Streams, core.StreamInfo{Index: index, Type: "subtitle", Codec: "subrip", Language: "eng"})
	req.TextSubtitleStreams = []int{index}
	req.ReleaseID = "subtitle-demand-release"
	return req, index
}

// subtitleAnswered fetches subtitle segment n as AVPlayer does: it abandons
// the request after `within`.
func subtitleAnswered(s *Session, index, n int, within time.Duration) (int, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	rec := httptest.NewRecorder()
	s.ServeTextSubtitleSegment(rec, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx), index, n)
	return rec.Code, ctx.Err() == nil
}

// AVPlayer buffers subtitle fragments ahead of its video and stalls playback
// when one is not answered within about four seconds. A fragment past the
// paused copy's lead used to wait for video requests to move the playhead,
// and the player stopped requesting video while it waited (Rings of Power,
// subtitles 761/810/860: 499s for minutes, then a reload).
func TestSubtitleRequestResumesThePausedRun(t *testing.T) {
	fr := newFakeRunner()
	fr.segDelay = 5 * time.Millisecond
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(24*time.Second, 2*time.Minute, 3*time.Minute))
	req, index := withTextSubtitle(remuxRequest(t, "subtitle-demand-copy", time.Hour))
	s := startSession(t, m, req)
	if r := get(t, s, 0); r.Code != 200 {
		t.Fatalf("segment 0: %d", r.Code)
	}
	waitFor(t, "copy paused ahead of the player", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.cur != nil && s.cur.paused && s.cur.maxDone > s.aheadLimit()
	})
	s.mu.Lock()
	head, playhead := s.cur.maxDone, s.lastReq
	s.mu.Unlock()

	want := head + 5
	if code, ok := subtitleAnswered(s, index, want, 4*time.Second); !ok || code != 200 {
		t.Fatalf("subtitle %d past the paused head %d: answered=%v code=%d", want, head, ok, code)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastReq != playhead {
		t.Errorf("a subtitle request moved the playhead %d -> %d", playhead, s.lastReq)
	}
	if got := fr.startCount(); got != 1 {
		t.Errorf("ffmpeg starts = %d, want the paused run resumed, not restarted", got)
	}
}

// Where the throttle stops ffmpeg (no SIGSTOP), a subtitle request restarts
// it where it stopped, not at the subtitle's segment.
func TestSubtitleRequestRestartsAThrottleStoppedRun(t *testing.T) {
	fr := newFakeRunner()
	fr.segDelay = time.Millisecond
	fr.noPause = true
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(24*time.Second, 2*time.Minute, 3*time.Minute))
	req, index := withTextSubtitle(remuxRequest(t, "subtitle-demand-stop", time.Hour))
	s := startSession(t, m, req)
	first := fr.lastProc()
	waitFor(t, "throttle stop", first.wasKilled)
	s.mu.Lock()
	resumeAt := s.resumeAt
	s.mu.Unlock()
	if resumeAt < 5 {
		t.Fatalf("resumeAt = %d", resumeAt)
	}
	if code, ok := subtitleAnswered(s, index, resumeAt+2, 4*time.Second); !ok || code != 200 {
		t.Fatalf("subtitle %d past the stopped head: answered=%v code=%d", resumeAt+2, ok, code)
	}
	if got := fr.startCount(); got != 2 {
		t.Fatalf("ffmpeg starts = %d, want one restart", got)
	}
	if got, want := argValue(fr.lastStart(), "-ss"), secs(time.Duration(resumeAt)*4*time.Second); got != want {
		t.Errorf("restarted at %s, want the stopped head %d at %s", got, resumeAt, want)
	}
}

// A transcode keeps only four segments ready. Players fetch subtitles more
// than that ahead of the video they hold, so the subtitle request has to
// carry the encoder past that window.
func TestSubtitleRequestCarriesATranscodePastItsWindow(t *testing.T) {
	fr := newFakeRunner()
	fr.segDelay = 5 * time.Millisecond
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(24*time.Second, 2*time.Minute, 3*time.Minute))
	req, index := withTextSubtitle(transcodeRequest(t, "subtitle-demand-encode"))
	s := startSession(t, m, req)
	if r := get(t, s, 0); r.Code != 200 {
		t.Fatalf("segment 0: %d", r.Code)
	}
	waitFor(t, "transcode paused at its window", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.cur != nil && s.cur.paused
	})
	s.mu.Lock()
	want := s.lastReq + s.aheadLimit() + 8
	s.mu.Unlock()
	if code, ok := subtitleAnswered(s, index, want, 4*time.Second); !ok || code != 200 {
		t.Fatalf("subtitle %d: answered=%v code=%d", want, ok, code)
	}
	// Once that fragment exists the throttle holds the encoder again.
	waitFor(t, "paused after the subtitle window", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.cur != nil && s.cur.paused
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur.maxDone > want+s.aheadLimit()+2 {
		t.Errorf("encoder ran to %d for a subtitle request at %d", s.cur.maxDone, want)
	}
}

// A request for a fragment far past the video (AVPlayer asking for the last
// subtitle of the title) must not remux or encode the rest of the title.
func TestSubtitleRequestPastTheLeadCapDoesNotPullTheEncoder(t *testing.T) {
	fr := newFakeRunner()
	fr.segDelay = 5 * time.Millisecond
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(24*time.Second, 2*time.Minute, 3*time.Minute))
	req, index := withTextSubtitle(remuxRequest(t, "subtitle-demand-cap", time.Hour))
	s := startSession(t, m, req)
	if r := get(t, s, 0); r.Code != 200 {
		t.Fatalf("segment 0: %d", r.Code)
	}
	waitFor(t, "copy paused ahead of the player", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.cur != nil && s.cur.paused && s.cur.maxDone > s.aheadLimit()
	})
	// The collector can publish what ffmpeg wrote just before the pause.
	head := -1
	for settled := 0; settled < 4; time.Sleep(50 * time.Millisecond) {
		s.mu.Lock()
		if s.cur.maxDone == head {
			settled++
		} else {
			head, settled = s.cur.maxDone, 0
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	far := s.lastReq + s.subtitleLeadLimit() + 5
	s.mu.Unlock()
	if _, ok := subtitleAnswered(s, index, far, time.Second); ok {
		t.Fatalf("subtitle %d past the lead cap was answered", far)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur == nil || !s.cur.paused || s.cur.maxDone != head {
		t.Errorf("encoder moved for a subtitle past the cap: head %d, run %v", head, s.cur != nil)
	}
}

// A transcode keeps only a short far-ahead window, but a subtitle request may
// pull it further (subtitleLeadLimit). The segments it pulled are the current
// run's lead: pruning them left the subtitle waiting on a segment that was
// published and deleted in the same poll, and the video fetched it again
// with a restart.
func TestSubtitlePulledTranscodeLeadIsNotPruned(t *testing.T) {
	fr := newFakeRunner()
	fr.segDelay = 2 * time.Millisecond
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(24*time.Second, 2*time.Minute, 3*time.Minute))
	req, index := withTextSubtitle(transcodeRequest(t, "subtitle-demand-prune"))
	s := startSession(t, m, req)
	if r := get(t, s, 0); r.Code != 200 {
		t.Fatalf("segment 0: %d", r.Code)
	}
	waitFor(t, "transcode paused at its window", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.cur != nil && s.cur.paused
	})
	s.mu.Lock()
	far := 2*s.aheadLimit() + 8
	want := s.lastReq + s.subtitleLeadLimit() - 1
	s.mu.Unlock()
	if want <= far*2 {
		t.Fatalf("subtitle %d does not reach past the far-ahead ceiling %d", want, 2*far)
	}
	if code, ok := subtitleAnswered(s, index, want, 4*time.Second); !ok || code != 200 {
		t.Fatalf("subtitle %d: answered=%v code=%d", want, ok, code)
	}
	// Pruning runs as video is delivered.
	if r := get(t, s, 1); r.Code != 200 {
		t.Fatalf("segment 1: %d", r.Code)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.done[0][want] {
		t.Errorf("segment %d the subtitle pulled was pruned", want)
	}
}

// throttleSession is a copy session with a six-segment window (24s at 4s)
// whose current run has published segments 0-9 for track 0 while the player
// is at segment 2, so the run is over its window. The subtitle lead limit is
// twelve segments.
func throttleSession(t *testing.T, tracks int) (*Session, *run, *fakeProc) {
	t.Helper()
	p := &fakeProc{done: make(chan struct{}), kill: make(chan struct{})}
	done := make([]map[int]bool, tracks)
	for i := range done {
		done[i] = map[int]bool{}
	}
	s := &Session{
		m: &Manager{opts: options{
			maxAhead:         24 * time.Second,
			dashBacklogPause: 4 << 10,
			dashBacklogStop:  8 << 10,
		}},
		segDur:          4 * time.Second,
		total:           900,
		info:            core.MediaInfo{Duration: time.Hour},
		log:             slog.New(slog.DiscardHandler),
		sessionEncoding: sessionEncoding{resumeAt: -1},
		sessionDelivery: sessionDelivery{done: done, changed: make(chan struct{})},
	}
	r := &run{seq: 1, proc: p, startSeg: 0, maxDone: 9, produced: 10, leadDone: -1, dashDiskSeg: -1, started: time.Now()}
	for n := 0; n <= 9; n++ {
		s.done[0][n] = true
	}
	s.cur = r
	s.lastReq = 2
	if got := s.aheadLimit(); got != 6 {
		t.Fatalf("aheadLimit = %d, want 6", got)
	}
	return s, r, p
}

func pauseForTest(t *testing.T, r *run, p *fakeProc) {
	t.Helper()
	if err := p.Pause(); err != nil {
		t.Fatal(err)
	}
	r.paused, r.pausedDone = true, r.maxDone
}

// A subtitle request belongs to the video rendition the player is on. A run
// producing another rendition (a probe, or the rendition being replaced)
// keeps its own window, and switching renditions ends the demand.
func TestSubtitleDemandSteersOnlyItsRendition(t *testing.T) {
	s, r, p := throttleSession(t, 2)
	s.wantTrack = 1
	s.subtitleWant, s.subtitleTrack, s.subtitleWantAt = 12, 1, time.Now()
	if got := s.subtitleDemandLocked(1); got != 12 {
		t.Fatalf("demand on the requested rendition = %d, want 12", got)
	}
	if got := s.subtitleDemandLocked(0); got != -1 {
		t.Errorf("demand on another rendition = %d, want none", got)
	}
	if got := s.leadLimitLocked(0); got != s.aheadLimit() {
		t.Errorf("lead limit of another rendition = %d, want the plain window %d", got, s.aheadLimit())
	}
	if got := s.leadLimitLocked(1); got != 10 {
		t.Errorf("lead limit of the requested rendition = %d, want 10 (to the subtitle)", got)
	}

	// The paused run produces rendition 0: the subtitle request made against
	// rendition 1 must not resume it.
	r.track = 0
	pauseForTest(t, r, p)
	s.throttleLocked()
	if !p.isPaused() {
		t.Error("a subtitle request for rendition 1 resumed the rendition 0 run")
	}

	// The player switched back to rendition 0; the old demand is gone.
	s.wantTrack = 0
	if got := s.subtitleDemandLocked(0); got != -1 {
		t.Errorf("demand after a rendition switch = %d, want none", got)
	}
	if got := s.subtitleDemandLocked(1); got != -1 {
		t.Errorf("demand for the rendition the player left = %d, want none", got)
	}
}

func TestSubtitleDemandIgnoresIneligibleActiveRuns(t *testing.T) {
	t.Run("different rendition", func(t *testing.T) {
		s, _, _ := throttleSession(t, 2)
		s.wantTrack = 1
		s.demandSubtitleLocked(12)
		if got := s.subtitleDemandLocked(1); got != -1 {
			t.Errorf("request during a rendition mismatch recorded demand %d", got)
		}
	})
	t.Run("before run start", func(t *testing.T) {
		s, r, _ := throttleSession(t, 1)
		r.startSeg = 13
		s.demandSubtitleLocked(12)
		if got := s.subtitleDemandLocked(0); got != -1 {
			t.Errorf("request before the active run recorded demand %d", got)
		}
	})
}

// A subtitle demand ends once its segment exists, so it neither stretches
// the window nor restarts a stopped run for media already on disk.
func TestSubtitleDemandEndsWhenTheSegmentExists(t *testing.T) {
	s, _, _ := throttleSession(t, 1)
	s.subtitleWant, s.subtitleTrack, s.subtitleWantAt = 8, 0, time.Now()
	if got := s.subtitleDemandLocked(0); got != -1 {
		t.Errorf("demand for published segment 8 = %d, want none", got)
	}
	s.subtitleWant = 11
	if got := s.subtitleDemandLocked(0); got != 11 {
		t.Errorf("demand for missing segment 11 = %d, want 11", got)
	}
}

// The subtitle demand stretches only the lead window. An uncollected chunk
// backlog past its pause limit still pauses the run, and keeps it paused,
// while the subtitle waits.
func TestSubtitleDemandKeepsTheBacklogLimit(t *testing.T) {
	s, r, p := throttleSession(t, 1)
	s.subtitleWant, s.subtitleTrack, s.subtitleWantAt = 12, 0, time.Now()

	// Without a backlog the demand keeps the over-window run going.
	s.throttleLocked()
	if p.isPaused() {
		t.Fatal("run paused while a subtitle waits within the lead limit")
	}

	r.dashBacklogBytes = 5 << 10 // over the 4 KiB pause limit, under the 8 KiB stop
	s.throttleLocked()
	if !p.isPaused() || !r.paused {
		t.Fatal("chunk backlog over its limit did not pause the run while a subtitle waited")
	}
	s.throttleLocked()
	if !p.isPaused() {
		t.Fatal("subtitle demand resumed a run held by its chunk backlog")
	}

	r.dashBacklogBytes = 0
	s.throttleLocked()
	if p.isPaused() {
		t.Error("run stayed paused once its backlog drained while the subtitle still waits")
	}
}

// Where ffmpeg cannot be paused the throttle stops a run once it answered a
// subtitle request. The segments it produced for that request stay on disk
// until the player reaches them: the far-ahead eviction deleted them, and
// the video requests that got there restarted ffmpeg to produce them again.
func TestSubtitlePulledSegmentsSurviveAThrottleStop(t *testing.T) {
	fr := newFakeRunner()
	fr.segDelay = 2 * time.Millisecond
	fr.noPause = true
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(24*time.Second, 2*time.Minute, 3*time.Minute))
	req, index := withTextSubtitle(transcodeRequest(t, "subtitle-demand-nopause"))
	s := startSession(t, m, req)
	if r := get(t, s, 0); r.Code != 200 {
		t.Fatalf("segment 0: %d", r.Code)
	}
	first := fr.lastProc()
	waitFor(t, "throttle stop", first.wasKilled)
	s.mu.Lock()
	far := 2*s.aheadLimit() + 8
	want := s.lastReq + s.subtitleLeadLimit() - 1
	s.mu.Unlock()
	if want <= s.lastReq+far {
		t.Fatalf("subtitle %d does not reach past the far-ahead window %d", want, far)
	}
	if code, ok := subtitleAnswered(s, index, want, 4*time.Second); !ok || code != 200 {
		t.Fatalf("subtitle %d: answered=%v code=%d", want, ok, code)
	}
	second := fr.lastProc()
	if second == first {
		t.Fatal("the subtitle request did not restart the stopped run")
	}
	waitFor(t, "throttle stop after the subtitle", second.wasKilled)
	starts := fr.startCount()
	// Pruning runs as video is delivered.
	if r := get(t, s, 1); r.Code != 200 {
		t.Fatalf("segment 1: %d", r.Code)
	}
	s.mu.Lock()
	for n := s.lastReq + far + 1; n <= want; n++ {
		if !s.done[0][n] {
			t.Errorf("segment %d the subtitle pulled was pruned after the stop", n)
		}
	}
	s.mu.Unlock()
	if got := fr.startCount(); got != starts {
		t.Errorf("ffmpeg starts %d -> %d after a video request inside the kept lead", starts, got)
	}
}
