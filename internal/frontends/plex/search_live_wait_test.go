package plex

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type liveWaitExperience struct {
	frontend.Experience
	done      <-chan struct{}
	calls     atomic.Int64
	collector atomic.Pointer[core.SearchPending]
	unshared  atomic.Bool
}

func (e *liveWaitExperience) PublishedViews(ctx context.Context) ([]frontend.View, error) {
	views, err := e.Experience.PublishedViews(ctx)
	if err != nil {
		return nil, err
	}
	if views == nil {
		views = []frontend.View{{ID: "1", LibraryID: 1, Name: "Movies", Type: frontend.TypeMovie, Native: "movie"}}
	}
	for _, id := range []string{"7", "8", "9"} {
		views = append(views, frontend.View{ID: id, Name: "Live search", Type: frontend.TypeMovie, Native: "movie", KindKey: "remote", PluginID: "remote-" + id})
	}
	return views, nil
}

func (e *liveWaitExperience) LibraryItems(ctx context.Context, viewer *frontend.Viewer, device frontend.Device, id string, q frontend.ItemQuery) (frontend.Page, error) {
	if q.Filter.Query != "" && (id == "7" || id == "8" || id == "9") {
		e.calls.Add(1)
		pending := frontend.SearchPendingFrom(ctx)
		if pending == nil {
			e.unshared.Store(true)
			return frontend.Page{}, nil
		}
		e.collector.CompareAndSwap(nil, pending)
		if e.collector.Load() != pending {
			e.unshared.Store(true)
		}
		select {
		case <-e.done:
		default:
			pending.MarkLive(e.done, time.Now(), nil)
		}
		return frontend.Page{}, nil
	}
	return e.Experience.LibraryItems(ctx, viewer, device, id, q)
}

func TestPlexLiveSearchUsesOneWaitForAllSections(t *testing.T) {
	const liveReadyAfter = 100 * time.Millisecond
	for _, path := range []string{"/search", "/hubs/search", "/hubs/search/voice", "/library/search"} {
		t.Run(path, func(t *testing.T) {
			for _, tc := range []struct {
				name      string
				query     string
				ready     bool
				wantWait  time.Duration
				wantCalls int64
			}{
				{name: "local hit", query: "Alien", wantCalls: 3},
				{name: "live timeout", query: "missing-title", wantWait: frontend.SearchReadBudget, wantCalls: 3},
				{name: "live completion", query: "missing-title", ready: true, wantWait: liveReadyAfter, wantCalls: 6},
			} {
				t.Run(tc.name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						done := make(chan struct{})
						var exp *liveWaitExperience
						f := newFixture(func(d *testServerDeps) {
							exp = &liveWaitExperience{Experience: d.experienceService(), done: done}
							d.Experience = exp
						})
						defer f.srv.Close()

						if tc.ready {
							timer := time.AfterFunc(liveReadyAfter, func() { close(done) })
							defer timer.Stop()
						}
						// All three sections report pending work in the first pass.
						// The fake clock measures the request's shared wait.
						start := time.Now()
						rec := f.get(t, path+"?query="+tc.query, jsonAccept...)
						elapsed := time.Since(start)
						if rec.Code != http.StatusOK || exp.calls.Load() != tc.wantCalls {
							t.Fatalf("status=%d plugin calls=%d, want status=200 and %d calls, body=%s", rec.Code, exp.calls.Load(), tc.wantCalls, rec.Body)
						}
						if exp.unshared.Load() {
							t.Fatal("plugin sections did not share one request collector")
						}
						if tc.wantWait == 0 && !strings.Contains(rec.Body.String(), `"Alien"`) {
							t.Fatalf("local title missing from response: %s", rec.Body)
						}
						if elapsed != tc.wantWait {
							t.Fatalf("fake clock advanced %s, want %s", elapsed, tc.wantWait)
						}
					})
				})
			}
		})
	}
}
