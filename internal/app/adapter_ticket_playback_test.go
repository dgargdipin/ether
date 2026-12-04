package app

import (
	"bytes"
	"context"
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

func TestAdapterTicketRangeFailover(t *testing.T) {
	for _, container := range []string{"mpegts", "mkv"} {
		t.Run(container, func(t *testing.T) {
			const size = 188 * 2000
			const failAt = 188 * 900
			ext := ".mkv"
			if container == "mpegts" {
				ext = ".ts"
			}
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
				PrepareTicket: func(ctx context.Context, v *core.Viewer, grant frontendadapter.StreamGrant, token string, accept []string) (http.Handler, error) {
					return a.prepareAdapterTicketRange(ctx, v, grant.Adapter, token, -1, accept, in)
				},
			})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK || !bytes.HasPrefix(rec.Body.Bytes(), bytes.Repeat([]byte("A"), failAt)) {
				t.Fatalf("source A prefix missing, status=%d bytes=%d", rec.Code, rec.Body.Len())
			}
			if container == "mpegts" {
				if !bytes.Equal(rec.Body.Bytes()[failAt:], bytes.Repeat([]byte("B"), size-failAt)) {
					t.Fatalf("source B did not complete the response, bytes=%d", rec.Body.Len())
				}
				return
			}
			if rec.Body.Len() != failAt {
				t.Fatalf("MKV response mixed source bytes, bytes=%d", rec.Body.Len())
			}
			retry := httptest.NewRequest(http.MethodGet, path, nil)
			retry.Header.Set("Range", "bytes=169200-")
			next := httptest.NewRecorder()
			h.ServeHTTP(next, retry)
			if next.Code != http.StatusConflict {
				t.Fatalf("stale MKV range returned %d, want 409", next.Code)
			}
		})
	}
}
