package playback

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestBackgroundRecoveryOfIncompletePickedRelease(t *testing.T) {
	for _, tc := range []struct {
		name string
		alt  string
		pin  bool
	}{
		{name: "equivalent release", alt: "C"},
		{name: "no equivalent release"},
		{name: "pinned revision", pin: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b, c := mkv("A", 100_000, time.Minute), mkv("B", 100_000, time.Minute), mkv("C", 100_000, time.Minute)
			a.AudioLanguages, b.AudioLanguages, c.AudioLanguages = []string{"eng"}, []string{"eng"}, []string{"eng"}
			b.Height = 720
			ids := []string{"A", "B"}
			if tc.alt != "" || tc.pin {
				ids = append(ids, "C")
			}
			h := newHarness(t, []*fakeRelease{a, b, c}, ids)
			bad := &badCounter{Resolver: h.resolver}
			h.m.deps.Resolver = bad
			ps, err := h.m.PrepareSurface(t.Context(), owner, movieKey, defaultCaps("rar-recovery"), "A", true)
			if err != nil {
				t.Fatal(err)
			}
			h.m.BindSource(ps.ID, core.SourceBindingExplicit)
			h.tr.addHLS(ps.ID)
			if tc.pin {
				if err := h.m.PinSourceRevision(t.Context(), ps.ID, core.SourceRevision(ps)); err != nil {
					t.Fatal(err)
				}
			}
			s := h.m.lookup(ps.ID)
			s.mu.Lock()
			s.decision = core.DecisionTranscode
			s.alternates = nil // recovery must be able to resolve new candidates
			s.mu.Unlock()
			s.recordMediaBytes(1024, h.m.now())
			events := make(chan Event, 8)
			defer h.m.Subscribe(func(ev Event) { events <- ev })()
			old := s.current()
			oldURL := h.m.urlFor(old)
			a.setFail(60_000, 70_000, fmt.Errorf("%w: archive: volume read: %w", core.ErrReleaseRejected, core.ErrArticleMissing))
			read := func() int {
				req := httptest.NewRequest(http.MethodGet, oldURL, nil)
				req.SetPathValue("session", s.id)
				req.SetPathValue("token", old.token)
				req.Header.Set("Range", "bytes=60000-60999")
				resp := httptest.NewRecorder()
				h.m.serveLoopback(resp, req)
				return resp.Code
			}
			read()
			for range 5 {
				if status := read(); status != http.StatusGone {
					t.Fatalf("failed input reopened: HTTP %d", status)
				}
			}
			want := "failover"
			if tc.alt == "" {
				want = "stop"
			}
			failed := 0
			timeout, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			for {
				select {
				case ev := <-events:
					if ev.Kind == "error" && strings.Contains(ev.Error, "incomplete") {
						failed++
					}
					if ev.Kind != want {
						continue
					}
				case <-timeout.Done():
					t.Fatalf("expected %s event", want)
				}
				break
			}
			current, live := h.m.Session(ps.ID)
			if tc.alt == "" {
				if live || failed != 1 {
					t.Fatalf("live=%v incomplete errors=%d, want one terminal error", live, failed)
				}
			} else if !live || current.SourceReleaseID() != tc.alt {
				t.Fatalf("wanted equivalent release %s, got %+v", tc.alt, current)
			}
			if !h.resolver.isBad("A") || bad.n.Load() != 1 {
				t.Fatalf("bad release marks = %d, want one for A", bad.n.Load())
			}
		})
	}
}

func TestConcurrentSourceErrorsShareOneBackgroundRecovery(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute), mkv("B", 100_000, time.Minute)}, []string{"A", "B"})
	ps := h.prepare(owner, movieKey, "recovery-storm")
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int64
	h.m.deps.FetchNZB = func(ctx context.Context, r core.Release) ([]byte, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return nil, core.ErrSourceUnavailable
	}
	s := h.m.lookup(ps.ID)
	g := s.current()
	h.m.backgroundFailover(s, g, 10*time.Second)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("recovery did not start")
	}
	for range 100 {
		h.m.backgroundFailover(s, g, 10*time.Second)
	}
	close(release)
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	for g.backgroundFailover.Load() {
		select {
		case <-poll.C:
		case <-deadline.C:
			t.Fatal("background recovery did not finish")
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("one failed source queued %d recovery attempts", calls.Load())
	}
}

func TestStopCancelsRecoveryProviderWorkImmediately(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute), mkv("B", 100_000, time.Minute)}, []string{"A", "B"})
	ps := h.prepare(owner, movieKey, "cancel-recovery")
	started, cancelled := make(chan struct{}), make(chan struct{})
	h.m.deps.FetchNZB = func(ctx context.Context, r core.Release) ([]byte, error) {
		close(started)
		<-ctx.Done()
		close(cancelled)
		return nil, ctx.Err()
	}
	s := h.m.lookup(ps.ID)
	h.m.backgroundFailover(s, s.current(), 10*time.Second)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("recovery did not start")
	}
	h.m.Stop(ps.ID)
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("stopped playback kept provider work alive")
	}
	// Manager.Close also joins the worker; its normal janitor, speed and
	// pin loops remain live until then.

}

type recoveryContextHLS struct {
	*fakeHLS
	contextErr   chan error
	continueSwap chan struct{}
}

func (h *recoveryContextHLS) SwapInput(ctx context.Context, url string, info core.MediaInfo, at time.Duration) error {
	h.contextErr <- ctx.Err()
	select {
	case <-h.continueSwap:
	case <-ctx.Done():
		return ctx.Err()
	}
	return h.fakeHLS.SwapInput(ctx, url, info, at)
}

func TestBackgroundRecoveryKeepsOldInputUntilSwapCompletes(t *testing.T) {
	var lookup *synchronizedHLSLookup
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute), mkv("B", 100_000, time.Minute)}, []string{"A", "B"}, func(h *harness, _ *Options) {
		lookup = &synchronizedHLSLookup{Transcoder: h.tr}
		h.testTranscode = lookup
	})
	ps := h.prepare(owner, movieKey, "recovery-swap")
	actual := h.tr.addHLS(ps.ID)
	wrapped := &recoveryContextHLS{fakeHLS: actual, contextErr: make(chan error, 1), continueSwap: make(chan struct{})}
	lookup.set(wrapped)
	s := h.m.lookup(ps.ID)
	old := s.current()
	h.m.backgroundFailover(s, old, 10*time.Second)
	select {
	case err := <-wrapped.contextErr:
		if err != nil {
			t.Fatalf("retiring the old input cancelled the replacement: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("input replacement did not run")
	}
	if old.ctx.Err() != nil || s.current() != old {
		t.Fatal("old source retired before the encoder swap completed")
	}
	close(wrapped.continueSwap)
	if err := lock(t.Context(), s.failSem); err != nil {
		t.Fatal(err)
	}
	unlock(s.failSem)
	if old.ctx.Err() == nil || s.current() == old {
		t.Fatal("old source was not retired after the replacement committed")
	}
}

// A speed-triggered down-failover is background recovery too: stopping the
// session must cancel its resolver/provider work at once instead of letting
// it run out FailoverTimeout on a playback nobody watches.
func TestStopCancelsDownFailoverProviderWork(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute), mkv("B", 100_000, time.Minute)}, []string{"A", "B"})
	ps := h.prepare(owner, movieKey, "cancel-down")
	started, cancelled := make(chan struct{}), make(chan struct{})
	h.m.deps.FetchNZB = func(ctx context.Context, r core.Release) ([]byte, error) {
		close(started)
		<-ctx.Done()
		close(cancelled)
		return nil, ctx.Err()
	}
	s := h.m.lookup(ps.ID)
	h.m.startDownFailover(s, s.current(), 10*time.Second, failoverOpts{down: true, followPlayer: true, preserveBuffer: true})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("down-failover did not start")
	}
	h.m.Stop(ps.ID)
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("stopped playback kept down-failover provider work alive")
	}
}
