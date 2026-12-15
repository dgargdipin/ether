package playback

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func newPrepareWaitHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"})
	// A real listener prevents synctest from advancing. Preparation uses
	// the fake engine directly.
	if err := h.m.srv.Close(); err != nil {
		t.Fatal(err)
	}
	return h
}

// A WebDAV read waits a bounded time on a cold preparation (ErrPrepareSlow)
// while the shared flight keeps running. The retry joins or reuses it; a caller
// without a bound still waits for completion.
func TestWebDAVPrepareWaitLeavesFlightRunning(t *testing.T) {
	const bound = 7 * time.Second
	synctest.Test(t, func(t *testing.T) {
		h := newPrepareWaitHarness(t)
		e := &ownedTestEngine{Engine: h.engine, openEntered: make(chan struct{}), openRelease: make(chan struct{})}
		var once bool
		unblock := func() {
			if !once {
				once = true
				close(e.openRelease)
			}
		}
		defer unblock()
		h.m.deps.Engine = e
		caps := defaultCaps("webdav-client")
		caps.Protocol = "webdav"

		type result struct {
			ps  *core.PlaySession
			err error
		}
		first := make(chan result, 1)
		go func() {
			ps, err := h.m.PrepareSurfaceWithin(context.Background(), bound, owner, movieKey, caps, "", false)
			first <- result{ps, err}
		}()
		<-e.openEntered
		got := <-first
		if !errors.Is(got.err, core.ErrPrepareSlow) || got.ps != nil {
			t.Fatalf("bounded prepare = (%v, %v), want ErrPrepareSlow", got.ps, got.err)
		}
		h.m.mu.Lock()
		flights := len(h.m.flights)
		var detached bool
		for _, f := range h.m.flights {
			detached = f.detached
		}
		h.m.mu.Unlock()
		if flights != 1 || !detached {
			t.Fatalf("after bound: flights=%d detached=%v, want the flight kept running and detached", flights, detached)
		}

		// Let the open finish. A retry reuses the flight's result: the flight was
		// not cancelled, and the source is opened exactly once.
		unblock()
		synctest.Wait()
		retry, err := h.m.PrepareSurfaceWithin(context.Background(), bound, owner, movieKey, caps, "", false)
		if err != nil || retry == nil {
			t.Fatalf("retry after the flight finished: ps=%v err=%v", retry, err)
		}
		if n := h.engine.openCount(); n != 1 {
			t.Fatalf("opens=%d after retry, want 1 (flight reused, not re-prepared)", n)
		}
	})
}

func TestUnboundedSurfacePrepareStillWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPrepareWaitHarness(t)
		e := &ownedTestEngine{Engine: h.engine, openEntered: make(chan struct{}), openRelease: make(chan struct{})}
		var once bool
		unblock := func() {
			if !once {
				once = true
				close(e.openRelease)
			}
		}
		defer unblock()
		h.m.deps.Engine = e
		caps := defaultCaps("stremio-client")
		caps.Protocol = "stremio"

		type result struct {
			ps  *core.PlaySession
			err error
		}
		done := make(chan result, 1)
		go func() {
			ps, err := h.m.PrepareSurface(context.Background(), owner, movieKey, caps, "", false)
			done <- result{ps, err}
		}()
		<-e.openEntered
		synctest.Wait()
		select {
		case got := <-done:
			t.Fatalf("unbounded prepare returned early: ps=%v err=%v", got.ps, got.err)
		default:
		}
		unblock()
		got := <-done
		if got.err != nil || got.ps == nil {
			t.Fatalf("unbounded prepare after completion: ps=%v err=%v", got.ps, got.err)
		}
	})
}

type webDAVWaitEngine struct {
	core.Engine
	canceled chan error
}

func (e webDAVWaitEngine) Open(ctx context.Context, _ string, _ []byte) (core.MediaSource, error) {
	<-ctx.Done()
	e.canceled <- ctx.Err()
	return nil, ctx.Err()
}

func TestDetachedWebDAVPrepareExpiresWithoutRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPrepareWaitHarness(t)
		canceled := make(chan error, 1)
		h.m.deps.Engine = webDAVWaitEngine{Engine: h.engine, canceled: canceled}
		caps := defaultCaps("webdav-client")
		caps.Protocol = "webdav"

		if _, err := h.m.PrepareSurfaceWithin(t.Context(), 7*time.Second, owner, movieKey, caps, "", false); !errors.Is(err, core.ErrPrepareSlow) {
			t.Fatalf("bounded prepare returned %v, want ErrPrepareSlow", err)
		}
		if err := <-canceled; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("detached preparation ended with %v, want deadline exceeded", err)
		}
		synctest.Wait()
		h.m.mu.Lock()
		defer h.m.mu.Unlock()
		if len(h.m.flights) != 0 || len(h.m.sessions) != 0 {
			t.Fatalf("abandoned prepare left %d flights and %d sessions", len(h.m.flights), len(h.m.sessions))
		}
	})
}
