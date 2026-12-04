package plex

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/sessions"
)

// endingPlayback answers a ranged read like playback does after a permanent
// source failure: it runs the source-ended hook and answers 503.
type endingPlayback struct {
	*fakePlayback
	fail  atomic.Bool
	reads atomic.Int32
}

func (p *endingPlayback) ServeRange(w http.ResponseWriter, r *http.Request, id string) {
	p.reads.Add(1)
	if p.fail.Load() {
		if ended := core.DownloadSourceEnded(r.Context()); ended != nil {
			ended()
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	p.fakePlayback.ServeRange(w, r, id)
}

func kindPartRead(t *testing.T, srv *Server, client, rng string) *httptest.ResponseRecorder {
	t.Helper()
	part := kindMusicTrack().Key.String()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/library/parts/"+part+"/1/file.mkv?download=1", nil)
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	req = req.WithContext(withRequest(req.Context(), &Request{User: &ownerUser, ClientID: client}))
	rctx := chi.NewRouteContext()
	for k, v := range map[string]string{"part": part, "changestamp": "1", "file": "file.mkv"} {
		rctx.URLParams.Add(k, v)
	}
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	srv.handlePart(rec, req)
	return rec
}

func TestRangeFromStartRequiresSingleValidRange(t *testing.T) {
	for _, tc := range []struct {
		rangeHeader string
		want        bool
	}{
		{"", true},
		{"bytes=0-", true},
		{"bytes=0-99", true},
		{"bytes=100-", false},
		{"bytes=-100", false},
		{"bytes=0-99,200-299", false},
		{"bytes=0-invalid", false},
	} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Range", tc.rangeHeader)
		if got := rangeFromStart(req); got != tc.want {
			t.Errorf("rangeFromStart(%q) = %v, want %v", tc.rangeHeader, got, tc.want)
		}
	}
}

// After a download-range session ends on a permanent source failure, a ranged
// retry from the same viewer, client and key gets 409 and never reaches
// playback; a read from byte 0 starts over, and another client is untouched.
func TestKindPartRangedRetryAfterSourceEndedGets409(t *testing.T) {
	data := bytes.Repeat([]byte("kindbytes"), 64)
	pb := &endingPlayback{fakePlayback: newFakePlayback(sampleInfo)}
	kindSrc := func(_ context.Context, _ *core.Viewer, key core.RatingKey) (*core.KindInput, error) {
		title := kindMusicTrack()
		return &core.KindInput{
			Title:    &title,
			SourceID: key.String(),
			Open: func(context.Context) (core.MediaSource, error) {
				return &kindStreamSource{data: data, name: key.String()}, nil
			},
		}, nil
	}
	rt := sessions.NewLocalRuntime(sessions.LocalRuntimeDeps{Playback: pb, KindSource: kindSrc})
	srv := newTestServer(testServerDeps{Experience: newKindExperience(), Deps: Deps{Host: frontend.Host{Sessions: rt}, Playback: pb}})
	defer srv.Close()

	if rec := kindPartRead(t, srv, "plexamp", "bytes=0-"); rec.Code != http.StatusPartialContent && rec.Code != http.StatusOK {
		t.Fatalf("first read = %d", rec.Code)
	}
	pb.fail.Store(true)
	if rec := kindPartRead(t, srv, "plexamp", "bytes=100-"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("failing read = %d, want 503", rec.Code)
	}
	pb.fail.Store(false)
	reads := pb.reads.Load()
	prepared := pb.fakePlayback.prepared
	rec := kindPartRead(t, srv, "plexamp", "bytes=100-")
	if rec.Code != http.StatusConflict || !bytes.Contains(rec.Body.Bytes(), []byte("source changed; restart playback")) {
		t.Fatalf("ranged retry = %d %q, want 409 source changed", rec.Code, rec.Body.String())
	}
	if pb.reads.Load() != reads || pb.fakePlayback.prepared != prepared {
		t.Fatalf("retry reached playback: reads %d->%d prepared %d->%d", reads, pb.reads.Load(), prepared, pb.fakePlayback.prepared)
	}
	if rec := kindPartRead(t, srv, "other-client", "bytes=100-"); rec.Code == http.StatusConflict {
		t.Fatal("another client was refused")
	}
	if rec := kindPartRead(t, srv, "plexamp", "bytes=0-"); rec.Code != http.StatusPartialContent && rec.Code != http.StatusOK {
		t.Fatalf("read from 0 = %d, want a new session", rec.Code)
	}
	if rec := kindPartRead(t, srv, "plexamp", "bytes=100-"); rec.Code == http.StatusConflict {
		t.Fatal("memo outlived the restart from byte 0")
	}
}
