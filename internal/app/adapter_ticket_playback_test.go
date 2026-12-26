package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/plugins/frontendadapter"
)

type ticketTestSource struct {
	fakeUsenetKindSource
	name   string
	failAt int64
}

func (s *ticketTestSource) Name() string { return s.name }

func (s *ticketTestSource) ReadAt(p []byte, off int64) (int, error) {
	if s.failAt > 0 && off+int64(len(p)) > s.failAt {
		n, _ := s.fakeUsenetKindSource.ReadAt(p[:max(0, s.failAt-off)], off)
		return n, core.ErrArticleMissing
	}
	return s.fakeUsenetKindSource.ReadAt(p, off)
}

type ticketTestResolver struct{ stubKindResolver }

func (ticketTestResolver) MarkBad(context.Context, string, string) error { return nil }

func newTicketTestPlayback(t *testing.T, container string) *playback.Manager {
	t.Helper()
	mgr, err := playback.New(playback.Deps{
		Resolver:      ticketTestResolver{},
		Engine:        stubKindEngine{},
		Transcoder:    stubKindTranscoder{},
		Catalog:       stubKindCatalog{},
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		SelectProfile: func(core.ClientCaps, *core.User, string) core.QualityProfile { return core.QualityProfile{} },
		NativeProbe: func(_ context.Context, src core.MediaSource) (*core.MediaInfo, error) {
			return &core.MediaInfo{Container: container, Duration: time.Minute, Size: src.Size(),
				Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1280, Height: 720}}}, nil
		},
	}, config.Config{}, playback.Options{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	return mgr
}

func TestAdapterTicketRangeFailover(t *testing.T) {
	for _, container := range []string{"mpegts", "mkv"} {
		t.Run(container, func(t *testing.T) {
			const size = 188 * 2000
			const failAt = 188 * 900
			ext := ".mkv"
			if container == "mpegts" {
				ext = ".ts"
			}
			mgr := newTicketTestPlayback(t, container)
			a := &App{playback: mgr}
			viewer := &core.Viewer{ID: 1}
			in := core.KindInput{Title: &core.Title{Key: core.PluginKey(1), Type: core.TypeMovie, Title: "Ticket video"}}
			in.OpenCandidate = func(_ context.Context, exclude []string) (core.MediaSource, core.Release, error) {
				for _, id := range []string{"A", "B"} {
					if slices.Contains(exclude, id) {
						continue
					}
					src := &ticketTestSource{name: id + ext, fakeUsenetKindSource: fakeUsenetKindSource{
						releaseID: id, data: bytes.Repeat([]byte(id), size),
					}}
					if id == "A" {
						src.failAt = failAt
					}
					return src, core.Release{ID: id, Protocol: core.ProtocolUsenet}, nil
				}
				return nil, core.Release{}, core.ErrNotAvailable
			}
			issuer := frontendadapter.NewTicketIssuer()
			path, err := issuer.StreamURL(frontendadapter.StreamGrant{ViewerID: viewer.ID, ItemID: "pk:test:video:one", Adapter: "test"})
			if err != nil {
				t.Fatal(err)
			}
			h := frontendadapter.NewMediaHandler(frontendadapter.MediaDeps{
				Tickets: issuer,
				Viewer:  func(context.Context, int64) (*core.Viewer, error) { return viewer, nil },
				Open: func(context.Context, *core.Viewer, string, []string) (*frontend.KindMedia, error) {
					return nil, core.ErrNotAvailable
				},
				PrepareTicket: func(ctx context.Context, v *core.Viewer, grant frontendadapter.StreamGrant, token string, accept []string) (*frontendadapter.PreparedTicket, error) {
					return a.prepareAdapterTicketRange(ctx, v, grant.Adapter, token, -1, accept, in, "")
				},
			})
			rec := httptest.NewRecorder()
			func() {
				// A direct handler call has no net/http transport to catch the abort.
				defer func() {
					if got := recover(); got != http.ErrAbortHandler {
						t.Fatalf("interrupted ticket response returned %v, want ErrAbortHandler", got)
					}
				}()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			}()
			if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), bytes.Repeat([]byte("A"), failAt)) {
				t.Fatalf("want only the source A prefix, status=%d bytes=%d", rec.Code, rec.Body.Len())
			}
			sessions := mgr.Sessions()
			if len(sessions) != 1 {
				t.Fatalf("got %d sessions after failover, want 1", len(sessions))
			}
			if ps := sessions[0]; ps.Resolution == nil || ps.Resolution.Release.ID != "B" || ps.Failovers != 1 || !ps.RequiresRemux {
				t.Fatalf("want source B and a new playback decision after one failover, got %+v", ps)
			}
			retry := httptest.NewRequest(http.MethodGet, path, nil)
			retry.Header.Set("Range", fmt.Sprintf("bytes=%d-", failAt))
			next := httptest.NewRecorder()
			h.ServeHTTP(next, retry)
			if next.Code != http.StatusConflict {
				t.Fatalf("stale ticket range returned %d, want 409", next.Code)
			}
		})
	}
}

func TestAdapterTicketSeekAfterTTL(t *testing.T) {
	const ttl = 300 * time.Millisecond
	mgr := newTicketTestPlayback(t, "mkv")
	a := &App{playback: mgr}
	viewer := &core.Viewer{ID: 1}
	in := core.KindInput{Title: &core.Title{Key: core.PluginKey(1), Type: core.TypeMovie, Title: "Ticket video"}}
	opens := 0
	in.OpenCandidate = func(context.Context, []string) (core.MediaSource, core.Release, error) {
		opens++
		source := &ticketTestSource{name: "A.mkv", fakeUsenetKindSource: fakeUsenetKindSource{
			releaseID: "A", data: bytes.Repeat([]byte("A"), 300000),
		}}
		return source, core.Release{ID: "A", Protocol: core.ProtocolUsenet}, nil
	}
	now := time.Now()
	issuer := frontendadapter.NewTicketIssuerWithClock(func() time.Time { return now })
	issuer.SetTTL(ttl)
	t.Cleanup(mgr.Subscribe(func(ev playback.Event) {
		if ev.Kind == "stop" && ev.Session != nil {
			issuer.PlaybackStopped(ev.Session.ClientID)
		}
	}))
	grant := frontendadapter.StreamGrant{ViewerID: viewer.ID, ItemID: "pk:test:video:one", Adapter: "test"}
	path, err := issuer.StreamURL(grant)
	if err != nil {
		t.Fatal(err)
	}
	unused, err := issuer.StreamURL(grant)
	if err != nil {
		t.Fatal(err)
	}
	handler := frontendadapter.NewMediaHandler(frontendadapter.MediaDeps{
		Tickets: issuer,
		Viewer:  func(context.Context, int64) (*core.Viewer, error) { return viewer, nil },
		Open: func(context.Context, *core.Viewer, string, []string) (*frontend.KindMedia, error) {
			return nil, core.ErrNotAvailable
		},
		PrepareTicket: func(ctx context.Context, v *core.Viewer, grant frontendadapter.StreamGrant, token string, accept []string) (*frontendadapter.PreparedTicket, error) {
			return a.prepareAdapterTicketRange(ctx, v, grant.Adapter, token, -1, accept, in, "")
		},
	})
	request := func(url, byteRange string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, url, nil)
		r.Header.Set("Range", byteRange)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	seek := func(byteRange string) {
		t.Helper()
		w := request(path, byteRange)
		if w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), bytes.Repeat([]byte("A"), 1024)) {
			t.Fatalf("%s returned %d with %d bytes, media error %q", byteRange, w.Code, w.Body.Len(), w.Header().Get("X-Ether-Media-Error"))
		}
	}
	rejected := func(url string) {
		t.Helper()
		w := request(url, "bytes=0-1023")
		if w.Code != http.StatusNotFound || w.Header().Get("X-Ether-Media-Error") != "ticket_invalid" {
			t.Fatalf("expired ticket returned %d: %s", w.Code, w.Body)
		}
	}
	seek("bytes=0-1023")
	now = now.Add(ttl / 2)
	seek("bytes=100000-101023")
	now = now.Add(ttl / 2)
	issuer.Sweep()
	rejected(unused)
	seek("bytes=200000-201023")
	now = now.Add(ttl + time.Millisecond)
	issuer.Sweep()
	seek("bytes=250000-251023")
	if opens != 1 {
		t.Fatalf("opened source %d times, want 1", opens)
	}
	sessions := mgr.Sessions()
	if len(sessions) != 1 {
		t.Fatalf("have %d playback sessions, want 1", len(sessions))
	}
	mgr.Stop(sessions[0].ID)
	rejected(path)
}
