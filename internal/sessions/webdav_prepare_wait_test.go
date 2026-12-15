package sessions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// slowSurfacePlayback is a surface source whose shared preparation is held
// until release is closed. A bounded caller gives up with ErrPrepareSlow while
// the flight keeps running; joiners share its single result.
type slowSurfacePlayback struct {
	*fakePlayback
	release chan struct{}
	entered chan struct{}

	mu      sync.Mutex
	done    chan struct{}
	ps      *core.PlaySession
	err     error
	flights int
	bounded []time.Duration
}

func (f *slowSurfacePlayback) flight(u *core.User, key core.RatingKey, c core.ClientCaps, release string, exact bool) chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.done == nil {
		f.flights++
		f.done = make(chan struct{})
		if f.entered != nil {
			close(f.entered)
		}
		go func(done chan struct{}) {
			<-f.release
			ps, err := f.fakePlayback.PrepareSurface(context.Background(), u, key, c, release, exact)
			f.mu.Lock()
			f.ps, f.err = ps, err
			f.mu.Unlock()
			close(done)
		}(f.done)
	}
	return f.done
}

func (f *slowSurfacePlayback) result() (*core.PlaySession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ps, f.err
}

func (f *slowSurfacePlayback) PrepareSurface(ctx context.Context, u *core.User, key core.RatingKey, c core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	<-f.flight(u, key, c, release, exact)
	return f.result()
}

func (f *slowSurfacePlayback) PrepareSurfaceWithin(ctx context.Context, wait time.Duration, u *core.User, key core.RatingKey, c core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	f.mu.Lock()
	f.bounded = append(f.bounded, wait)
	f.mu.Unlock()
	done := f.flight(u, key, c, release, exact)
	select {
	case <-done:
		return f.result()
	default:
		return nil, core.ErrPrepareSlow
	}
}

func (f *slowSurfacePlayback) boundedWaits() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Duration(nil), f.bounded...)
}

func (f *slowSurfacePlayback) flightDone() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.done == nil {
		return false
	}
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

func newSlowSurfaceLazy(t *testing.T, protocol frontend.Protocol, pb *slowSurfacePlayback) frontend.LazyStreams {
	t.Helper()
	db := store.OpenTest(t)
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	t.Cleanup(func() { events.Close() })
	lookup := func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key}, nil
	}
	broker, err := NewBroker(BrokerDeps{
		SurfacePolicy: testSessionPolicy,
		Now:           time.Now,
		Events:        events,
		Playback:      pb,
		Transcoder:    fakeBrokerTranscoder{},
		Progress:      &fakeProgress{},
		ActiveViewer:  active,
		CanPlay:       func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit:  func(*core.Viewer) int { return 0 },
		OnTimeline:    func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup:        lookup,
		MediaLookup:   lookup,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { broker.Close(context.Background()) })
	var grants LazyGrants = fakeWebDAVGrants{}
	if protocol == "stremio" {
		grants = &fakeLazyGrants{}
	}
	lazy, err := NewLazyStreams(db, broker, protocol, grants, time.Hour, func(*http.Request) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	return lazy
}

func servePrepareRead(lazy frontend.LazyStreams, req frontend.PlanRequest) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	lazy.(frontend.AuthenticatedLazyStreams).ServeAuthenticated(w, httptest.NewRequest(http.MethodGet, "/movie", nil), "account-credential-secret", req)
	return w
}

// A cold WebDAV read answers 503 at the bound instead of holding the request
// until rclone's header timeout, and the flight keeps warming for the retry.
func TestWebDAVReadAnswersPreparingWhileFlightRuns(t *testing.T) {
	pb := &slowSurfacePlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 10}, release: make(chan struct{})}
	lazy := newSlowSurfaceLazy(t, "webdav", pb)
	req := prepareWaitWebDAVRequest()
	w := servePrepareRead(lazy, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%q, want 503", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After=%q, want 1", got)
	}
	if got := w.Header().Get("X-Ether-Media-Error"); got != "preparation_pending" {
		t.Fatalf("X-Ether-Media-Error=%q, want preparation_pending", got)
	}
	if pb.flightDone() {
		t.Fatal("the flight finished before it was released; it must keep running after the bound")
	}

	// Release the flight: it completes without cancellation, and the retry
	// reuses its single prepared source.
	close(pb.release)
	<-pb.flight(nil, 0, core.ClientCaps{}, "", false)
	if _, err := pb.result(); err != nil {
		t.Fatalf("flight result after release: %v", err)
	}
	w = servePrepareRead(lazy, req)
	if w.Code != http.StatusOK {
		t.Fatalf("retry after the flight finished: status=%d body=%q", w.Code, w.Body.String())
	}
	if pb.flights != 1 || pb.fakePlayback.prepares != 1 {
		t.Fatalf("flights=%d prepares=%d, want one preparation reused by the retry", pb.flights, pb.fakePlayback.prepares)
	}
}

// Other surfaces keep the unbounded wait: no bound is applied and the read
// is answered only when the preparation completes.
func TestNonWebDAVReadKeepsUnboundedPrepare(t *testing.T) {
	pb := &slowSurfacePlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 10}, release: make(chan struct{}), entered: make(chan struct{})}
	lazy := newSlowSurfaceLazy(t, "stremio", pb)
	req := frontend.PlanRequest{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "stremio-device"}, Protocol: "stremio", Item: core.MovieKey(1), Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true}}}

	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- servePrepareRead(lazy, req) }()
	<-pb.entered
	close(pb.release)
	w := <-result
	if w.Code != http.StatusOK {
		t.Fatalf("stremio status=%d body=%q, want 200", w.Code, w.Body.String())
	}
	if waits := pb.boundedWaits(); len(waits) != 0 {
		t.Fatalf("non-WebDAV surface used a bounded prepare: %v", waits)
	}
}

func prepareWaitWebDAVRequest() frontend.PlanRequest {
	return frontend.PlanRequest{
		Viewer:   &core.Viewer{ID: 1},
		Device:   core.Device{ID: "webdav-file-1"},
		Protocol: "webdav",
		Item:     core.MovieKey(1),
		Intent:   frontend.PlayIntent{Options: frontend.DecideOptions{DirectPlay: true}},
	}
}
