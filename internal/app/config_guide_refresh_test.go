package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestConfigPatchWhileLiveGuideRebuilds(t *testing.T) {
	settings, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	catalog := &blockedGuideCatalog{started: make(chan struct{}, 1), release: make(chan struct{})}
	svc, err := livetv.New(livetv.Options{DB: store.OpenTest(t), Catalog: catalog})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	a := &App{cfg: settings}
	a.subscribeLiveTVConfig(svc)
	_, err = svc.SaveChannel(t.Context(), livetv.Channel{
		ID: "test", Name: "Test", Number: "1", Kind: "virtual", Enabled: true,
		Epoch: time.Now().UTC(),
		Items: []livetv.Item{{Key: core.MovieKey(1), Title: "Movie", DurationMS: 3600000}},
	})
	if err != nil {
		t.Fatal(err)
	}
	guide := svc.Handler()
	for deadline := time.Now().Add(5 * time.Second); ; {
		rec := httptest.NewRecorder()
		guide.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/guide?channels=test", nil))
		if rec.Code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("guide did not warm: %d %s", rec.Code, rec.Body)
		}
		time.Sleep(10 * time.Millisecond)
	}

	var requests sync.WaitGroup
	defer func() {
		close(catalog.release)
		requests.Wait()
	}()
	catalog.block.Store(true)
	handler := admin.NewHandler(admin.Deps{
		Config: settings, IsOwnerToken: func(_ context.Context, token string) bool { return token == "fixture-owner" },
	})
	patch := func(section, body string) <-chan *httptest.ResponseRecorder {
		result := make(chan *httptest.ResponseRecorder, 1)
		requests.Go(func() {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPatch, "/ether/api/config/"+section, strings.NewReader(body))
			req.Header.Set("X-Ether-Admin-Token", "fixture-owner")
			req.Header.Set("X-Ether-Request", "1")
			req.Header.Set("Content-Type", "application/json")
			handler.ServeHTTP(rec, req)
			result <- rec
		})
		return result
	}
	assertSaved := func(section string, result <-chan *httptest.ResponseRecorder) {
		t.Helper()
		select {
		case rec := <-result:
			if rec.Code != http.StatusOK {
				t.Fatalf("%s PATCH returned %d: %s", section, rec.Code, rec.Body)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s PATCH waited for the blocked Live TV guide rebuild", section)
		}
	}

	first := patch("transcode", `{"remoteUploadBudgetKbps":1000}`)
	select {
	case <-catalog.started:
	case <-time.After(5 * time.Second):
		t.Fatal("config save never triggered a guide rebuild")
	}
	if got := settings.Read().Transcode.RemoteUploadBudgetKbps; got != 1000 {
		t.Fatalf("saved upload budget = %d, want 1000", got)
	}
	assertSaved("transcode", first)
	for _, section := range []string{"server", "plex", "quality", "clients", "livetv"} {
		assertSaved(section, patch(section, `{}`))
	}
}

type blockedGuideCatalog struct {
	core.Catalog
	block   atomic.Bool
	started chan struct{}
	release chan struct{}
}

func (c *blockedGuideCatalog) Get(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	if c.block.Load() {
		select {
		case c.started <- struct{}{}:
		default:
		}
		select {
		case <-c.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &core.Title{Key: key, Type: core.TypeMovie, Title: "Movie"}, nil
}
