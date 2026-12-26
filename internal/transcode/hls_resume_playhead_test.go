package transcode

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const hlsResumeSegment = 394

type cancelOnEncoderResume struct {
	*fakeProc
	cancel context.CancelFunc
}

func (p cancelOnEncoderResume) Resume() error {
	p.cancel()
	return p.fakeProc.Resume()
}

func pausedHLSSeekRun(t *testing.T) (*Session, *fakeProc) {
	t.Helper()
	proc := &fakeProc{}
	if err := proc.Pause(); err != nil {
		t.Fatal(err)
	}
	s := &Session{
		proto:        core.ProtocolHLS,
		container:    ContainerMPEGTS,
		m:            &Manager{opts: defaultOptions()},
		log:          slog.New(slog.DiscardHandler),
		segDur:       4 * time.Second,
		total:        900,
		sessionInput: sessionInput{info: core.MediaInfo{Duration: time.Hour}},
		sessionEncoding: sessionEncoding{
			endSeg: -1,
			cur:    &run{startSeg: hlsResumeSegment, maxDone: -1, proc: proc, paused: true},
		},
		sessionDelivery: sessionDelivery{
			done:    []map[int]bool{{1: true, 2: true}},
			changed: make(chan struct{}),
			lastReq: 1,
			reqSeq:  2,
		},
	}
	s.beginFetchLocked(0, 1)
	s.beginFetchLocked(0, 2)
	return s, proc
}

func TestCancelledHLSSeekKeepsRequestedPlayhead(t *testing.T) {
	s, proc := pausedHLSSeekRun(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.cur.proc = cancelOnEncoderResume{fakeProc: proc, cancel: cancel}
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/segment", nil)
	s.serveSegment(rec, req, 0, hlsResumeSegment)
	if ctx.Err() != context.Canceled || rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("publication wait ended with status %d and context error %v", rec.Code, ctx.Err())
	}
	s.confirmPlayheadLocked(2, 2, true)
	if got := s.encoderPlayheadLocked(); got != hlsResumeSegment {
		t.Fatalf("playhead = %d after cancellation and late delivery, want %d", got, hlsResumeSegment)
	}
	if s.ResumeHLSStart() {
		t.Fatal("start retry reused an opening before publication")
	}
	s.done[0][hlsResumeSegment] = true
	if !s.ResumeHLSStart() {
		t.Fatal("start retry could not reuse the running seek's published opening")
	}
}

func TestHLSStartRetryResumesAtPublishedRunStart(t *testing.T) {
	s, proc := pausedHLSSeekRun(t)
	s.cur.maxDone, s.cur.pausedDone, s.cur.produced = hlsResumeSegment, hlsResumeSegment, 1
	s.done[0][hlsResumeSegment] = true
	if !s.ResumeHLSStart() || proc.isPaused() || s.encoderPlayheadLocked() != hlsResumeSegment {
		t.Fatal("start retry did not resume the published opening at the run start")
	}
	s.cur.maxDone += s.aheadLimit() + 1
	s.throttleLocked()
	if !proc.isPaused() {
		t.Fatal("resumed run did not pause after filling its lead")
	}
}
