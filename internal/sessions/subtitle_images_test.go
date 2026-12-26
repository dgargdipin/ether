package sessions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type imageWindowTestPlayback struct{ *fakeResourcePlayback }

func (imageWindowTestPlayback) ImageSubtitleInput(context.Context, string) (string, func() bool, error) {
	return "", nil, core.ErrNotAvailable
}

type imageWindowTestExtractor struct {
	fakeBrokerTranscoder
	extract func(context.Context) error
}

func (e imageWindowTestExtractor) ImageSubtitleWindow(ctx context.Context, _ string, _ core.StreamInfo, _, _ time.Duration, _ core.MediaInfo, _ func(context.Context) (string, func() bool, error)) (transcode.ImageSubtitleArtifact, error) {
	return transcode.ImageSubtitleArtifact{}, e.extract(ctx)
}

func TestPGSWindowDeadlineAndPendingResponses(t *testing.T) {
	for _, tc := range []struct {
		name       string
		format     string
		delay      time.Duration
		err        error
		wait       bool
		retry      bool
		swapSource bool
		status     int
		retryAfter string
		bodyStatus string
		bodyCode   string
	}{
		{name: "slow PGS", delay: 25 * time.Second, status: http.StatusOK, bodyStatus: "empty"},
		{name: "PGS deadline", wait: true, status: http.StatusAccepted, retryAfter: "1", bodyStatus: "pending", retry: true},
		{name: "VobSub deadline", format: "vobsub", wait: true, status: http.StatusBadGateway, bodyStatus: "error", bodyCode: "subtitle_window_unavailable"},
		{name: "pending", err: transcode.ErrImageSubtitlePending, status: http.StatusAccepted, retryAfter: "1", bodyStatus: "pending"},
		{name: "failure", err: errors.New("source read failed"), status: http.StatusBadGateway, bodyStatus: "error", bodyCode: "subtitle_window_unavailable"},
		{name: "independent read deadline", err: context.DeadlineExceeded, status: http.StatusBadGateway, bodyStatus: "error", bodyCode: "subtitle_window_unavailable"},
		{name: "source switched at deadline", wait: true, swapSource: true, status: http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ps := &core.PlaySession{Source: &revisionSource{Reader: bytes.NewReader(nil), id: "release", name: "video.mkv", size: 1}}
				s := &brokerSession{playID: "play", grant: "grant"}
				s.public.ID = "session"
				p := imageWindowTestPlayback{&fakeResourcePlayback{
					fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{s.playID: ps}},
				}}
				format, budget := tc.format, 20*time.Second
				if format == "" {
					format, budget = "pgs", 45*time.Second
				}
				attempts := 0
				extract := func(ctx context.Context) error {
					if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) != budget {
						t.Fatalf("extraction deadline = %v, want %v from request start", deadline, budget)
					}
					if core.IsSubtitleWindowRead(ctx) != (format == "pgs") || core.IsSubtitleRead(ctx) {
						t.Fatal("extraction did not use the request-scoped window read context")
					}
					attempts++
					if tc.wait && attempts == 1 {
						<-ctx.Done()
						if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
							t.Fatalf("extraction ended with %v, want deadline exceeded", ctx.Err())
						}
						if tc.swapSource {
							p.sessions[s.playID] = &core.PlaySession{Source: &revisionSource{Reader: bytes.NewReader(nil), id: "replacement", name: "video.mkv", size: 1}}
						}
						return ctx.Err()
					}
					time.Sleep(tc.delay)
					if err := ctx.Err(); err != nil {
						return err
					}
					return tc.err
				}
				b := &Broker{deps: BrokerDeps{Playback: p, Transcoder: imageWindowTestExtractor{extract: extract}}}
				track := core.StreamInfo{Index: 3, Type: "subtitle", Codec: format}
				req := httptest.NewRequest(http.MethodGet, imageSubtitleURL(s, ps, track, format)+"&window=0", nil)
				w := httptest.NewRecorder()
				b.serveImageSubtitle(w, req, s, ps, track, format)
				if w.Code != tc.status || w.Header().Get("Retry-After") != tc.retryAfter {
					t.Fatalf("window status = %d, Retry-After = %q, want %d, %q", w.Code, w.Header().Get("Retry-After"), tc.status, tc.retryAfter)
				}
				if tc.swapSource {
					return
				}
				var body struct {
					Status string `json:"status"`
					Code   string `json:"code"`
					Window *int   `json:"window"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if body.Status != tc.bodyStatus || body.Code != tc.bodyCode || body.Window == nil || *body.Window != 0 {
					t.Fatalf("window response = %s, want status %q, code %q and window 0", w.Body, tc.bodyStatus, tc.bodyCode)
				}
				if tc.retry {
					w := httptest.NewRecorder()
					b.serveImageSubtitle(w, req, s, ps, track, format)
					if w.Code != http.StatusOK || w.Header().Get("Retry-After") != "" || attempts != 2 {
						t.Fatalf("retry status = %d, attempts = %d, body = %s", w.Code, attempts, w.Body)
					}
				}
			})
		})
	}
}

func TestPGSWindowClientCancellationStopsExtraction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ps := &core.PlaySession{Source: &revisionSource{Reader: bytes.NewReader(nil), id: "release", name: "video.mkv", size: 1}}
		s := &brokerSession{playID: "play", grant: "grant"}
		s.public.ID = "session"
		p := imageWindowTestPlayback{&fakeResourcePlayback{
			fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{s.playID: ps}},
		}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		extract := func(ctx context.Context) error {
			cancel()
			<-ctx.Done()
			if !errors.Is(ctx.Err(), context.Canceled) {
				t.Fatalf("extraction ended with %v, want request cancellation", ctx.Err())
			}
			return ctx.Err()
		}
		b := &Broker{deps: BrokerDeps{Playback: p, Transcoder: imageWindowTestExtractor{extract: extract}}}
		track := core.StreamInfo{Index: 3, Type: "subtitle", Codec: "pgs"}
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, imageSubtitleURL(s, ps, track, "pgs")+"&window=0", nil)
		w := httptest.NewRecorder()
		b.serveImageSubtitle(w, req, s, ps, track, "pgs")
		if w.Body.Len() != 0 || w.Header().Get("Retry-After") != "" {
			t.Fatalf("canceled request received a response: %s", w.Body)
		}
	})
}
