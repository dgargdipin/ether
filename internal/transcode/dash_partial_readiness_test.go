package transcode

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// A far-ahead DASH request must wait for its own track, not whichever
// representation happens to have published the same segment number.
func TestDASHPartialSegmentUnblocksPausedEncoder(t *testing.T) {
	cases := []struct {
		name       string
		requested  int
		published  []int
		older      string
		wantPaused bool
	}{
		{name: "neither-track-published", requested: 0},
		{name: "audio-published-video-missing", requested: 0, published: []int{1}},
		{name: "video-published-audio-missing", requested: 1, published: []int{0}},
		{name: "inactive-rung-published", requested: 0, published: []int{2}},
		{name: "published-probe-does-not-move-playhead", requested: 0, published: []int{0, 1}, wantPaused: true},
		{name: "older-published-delivery-does-not-block", requested: 0, published: []int{1}, older: "delivery"},
		{name: "older-missing-track-must-still-block", requested: 0, published: []int{1}, older: "wait", wantPaused: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, p := partialPausedDASHSession(t)
			for _, track := range tc.published {
				s.done[track][26] = true
			}
			if tc.older != "" {
				s.done[1][22] = true
				if tc.older == "delivery" {
					s.done[0][22] = true
				}
				s.beginFetchLocked(0, 22)
				// Model an older outstanding request with the original paused playhead.
				s.hasFetchHead = false
			}
			s.mu.Lock()
			s.beginFetchLocked(tc.requested, 26)
			s.throttleLocked()
			got, paused := s.encoderPlayheadLocked(), p.isPaused()
			s.mu.Unlock()
			want := 26
			if tc.wantPaused {
				want = 0
			}
			if got != want || paused != tc.wantPaused {
				t.Fatalf("requested track %d segment 26: playhead=%d paused=%v; want playhead=%d paused=%v", tc.requested, got, paused, want, tc.wantPaused)
			}
		})
	}
}

func partialPausedDASHSession(t *testing.T) (*Session, *fakeProc) {
	t.Helper()
	p := &fakeProc{done: make(chan struct{}), kill: make(chan struct{})}
	if err := p.Pause(); err != nil {
		t.Fatal(err)
	}
	s := &Session{
		proto:  core.ProtocolDASH,
		m:      &Manager{opts: options{maxAhead: 120 * time.Second, restartAhead: 12 * time.Second}},
		segDur: 6 * time.Second, total: 440,
		info:            core.MediaInfo{Duration: 44 * time.Minute},
		log:             slog.New(slog.DiscardHandler),
		sessionEncoding: sessionEncoding{resumeAt: -1},
		sessionDelivery: sessionDelivery{done: []map[int]bool{{25: true}, {25: true}, {}}, lastReq: 0, changed: make(chan struct{})},
	}
	s.cur = &run{proc: p, paused: true, pausedDone: 25, pausedLead: 26, hasPausedLead: true,
		startSeg: 0, maxDone: 25, produced: 26, leadDone: 26, hasLead: true}
	return s, p
}

// A resumed copy can retain one track from its earlier run beyond the
// current run's publication cap. Requesting the missing companion must
// release throttling, even though another track has that segment on disk.
func TestDASHMissingTrackHTTPRecovery(t *testing.T) {
	fr := newFakeRunner()
	fr.segDelay = time.Millisecond
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(12*time.Second, 120*time.Second, 3*time.Minute))
	s := startDASHSession(t, m, dashRequest(t, "dash-partial-http", time.Hour))
	if rec := media(t, s, 0, 0); rec.Code != http.StatusOK {
		t.Fatalf("initial video: %d", rec.Code)
	}
	var n int
	waitFor(t, "parked DASH encoder with missing video beyond publication cap", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		r := s.cur
		if r == nil || !r.paused {
			return false
		}
		p := r.proc.(*fakeProc)
		parked, _ := p.isParked()
		n = s.lastReq + s.aheadLimit() + 2
		return parked && n >= r.next() && n <= r.next()+s.restartLimit() &&
			!s.segmentPublishedLocked(0, n) && s.segmentPublishedLocked(s.audioTrackLocked(), r.maxDone)
	})
	s.mu.Lock()
	audio := s.audioTrackLocked()
	b, err := os.ReadFile(s.trackSegPath(audio, s.cur.maxDone))
	if err == nil {
		err = os.WriteFile(s.trackSegPath(audio, n), b, 0600)
	}
	if err == nil {
		s.done[audio][n] = true
	}
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/missing-video", nil).WithContext(ctx)
	s.ServeMedia(rec, req, 0, n)
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("missing video %d with audio published: HTTP %d, %d bytes", n, rec.Code, rec.Body.Len())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastReq < n {
		t.Fatalf("playhead=%d, want >=%d", s.lastReq, n)
	}
	if len(s.inflight) != 0 {
		t.Fatal("HTTP request leaked fetch bookkeeping")
	}
}

func TestDASHFetchCleanupKeepsOtherTrackWaits(t *testing.T) {
	s, _ := partialPausedDASHSession(t)
	s.done[1][26] = true
	s.beginFetchLocked(0, 26)
	s.beginFetchLocked(0, 26)
	s.beginFetchLocked(1, 26)
	s.endFetchLocked(0, 26)
	if !s.fetchWaitsLocked(26) || s.inflight[26] != 2 {
		t.Fatal("finishing one duplicate lost the remaining video wait")
	}
	s.endFetchLocked(0, 26)
	if s.fetchWaitsLocked(26) || s.inflight[26] != 1 {
		t.Fatal("published audio delivery was treated as a missing video wait")
	}
	s.endFetchLocked(1, 26)
	if len(s.inflight) != 0 || len(s.inflightTracks) != 0 {
		t.Fatal("finished requests retained fetch bookkeeping")
	}
}

func TestDASHOlderMissingTrackCancellationReleasesPlayhead(t *testing.T) {
	s, p := partialPausedDASHSession(t)
	s.done[1][22], s.done[1][26] = true, true
	s.inflight = map[int]int{22: 1}
	s.inflightTracks = map[int]map[int]int{22: {0: 1}}
	s.beginFetchLocked(0, 26)
	s.throttleLocked()
	if s.encoderPlayheadLocked() != 0 || !p.isPaused() {
		t.Fatal("abandoned the older missing video")
	}
	s.endFetchLocked(0, 22)
	s.throttleLocked()
	if s.encoderPlayheadLocked() != 26 || p.isPaused() {
		t.Fatal("cancelled older fetch still blocked recovery")
	}
}
