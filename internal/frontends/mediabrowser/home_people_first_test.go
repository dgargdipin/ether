package mediabrowser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// Devices that show a Home already refresh it in the background. Somebody who
// opens Home for the first time meanwhile gets it whole.
func TestFirstHomeDoesNotWaitForRefreshes(t *testing.T) {
	before := runtime.GOMAXPROCS(4) // a smaller server refreshes one at a time
	t.Cleanup(func() { runtime.GOMAXPROCS(before) })
	var images atomic.Uint64
	s := newHomeFolderServer(t, Jellyfin{MachineID: "test"}, frontend.Host{PageFreshness: func() frontend.PageFreshness {
		return frontend.PageFreshness{Images: images.Load()}
	}})
	views := s.ViewsFunc
	var hold atomic.Bool
	refreshing, release := make(chan struct{}, 16), make(chan struct{})
	s.ViewsFunc = func(ctx context.Context, v *frontend.Viewer) ([]frontend.View, error) {
		if hold.Load() {
			refreshing <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return views(ctx, v)
	}
	open := func(device string) (whole bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(frontend.WithHomeResponseBudget(t.Context(), 10*time.Second), 11*time.Second)
		defer cancel()
		r := httptest.NewRequest(http.MethodGet, "/UserViews", nil).WithContext(ctx)
		r.Header.Set("X-Emby-Token", "ada")
		r.Header.Set("X-Emby-Device-Id", device)
		w := httptest.NewRecorder()
		s.inst.Handler().ServeHTTP(w, r)
		if body := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(body, "Trending Films") || !strings.Contains(body, "Movies") {
			t.Errorf("%s: %d %.200s", device, w.Code, body)
		}
		return w.Header().Get("Cache-Control") != "no-store"
	}
	devices := []string{"tv-1", "tv-2", "tv-3", "tv-4"}
	for _, device := range devices {
		for !open(device) && !t.Failed() { // until its last row is there
		}
	}
	images.Add(1) // new pictures: every Home on screen is refreshed
	hold.Store(true)
	for _, device := range devices {
		open(device)
	}
	<-refreshing
	<-refreshing
	select { // a third refresh waits its turn
	case <-refreshing:
		t.Error("three refreshes at once")
	case <-time.After(100 * time.Millisecond):
	}
	hold.Store(false)
	open("tv-new")
	close(release)
}
