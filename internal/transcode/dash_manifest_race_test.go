package transcode

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// ServeManifest must read the media info under the session lock: a
// concurrent failover (SwapInput) replaces it. Run with -race.
//
// The swaps run one after another: two overlapping swaps are a real
// conflict that SwapInput rejects with core.ErrReplacementSuperseded,
// whereas this test is about manifest reads racing each swap.
func TestDASHManifestDuringSwapInputIsRaceFree(t *testing.T) {
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{})
	req := dashRequest(t, "manifest-swap", time.Hour)
	s := startDASHSession(t, m, req)
	swapped := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				rec := httptest.NewRecorder()
				s.ServeManifest(rec, httptest.NewRequest(http.MethodGet, "/manifest", nil))
				select {
				case <-swapped:
					return
				default:
				}
			}
		}()
	}
	for i := 0; i < 4; i++ {
		if err := s.SwapInput(context.Background(), "http://127.0.0.1:1/source/b", req.Info, 12*time.Second); err != nil {
			t.Error(err)
		}
	}
	close(swapped)
	wg.Wait()
}

// A newer run replaces (and deletes) a representation's init segment while
// requests for it are in flight: each request must serve the init it
// looked up or the new one, never a 500 for a file deleted in between.
func TestDASHInitServedWhileReplaced(t *testing.T) {
	fr := newFakeRunner()
	// This test only serves init segments. Keep the fake encoder from
	// writing media indefinitely while the reader and writer contend.
	fr.dashEnd, fr.dashHold = 5*time.Second, true
	m := newTestManager(t, fr, config.Transcode{})
	s := startDASHSession(t, m, dashRequest(t, "init-replace", time.Hour))
	r0 := httptest.NewRecorder()
	s.ServeInit(r0, httptest.NewRequest(http.MethodGet, "/init", nil), 0)
	if r0.Code != 200 {
		t.Fatalf("init: %d", r0.Code)
	}
	stop := make(chan struct{})
	const attempts = 256
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for k := range attempts {
			select {
			case <-stop:
				return
			default:
			}
			name := fmt.Sprintf("init-0-replace-%d.mp4", k)
			s.mu.Lock()
			if err := os.WriteFile(filepath.Join(s.dir, name), testVideoInit(1280, 720), 0o644); err != nil {
				s.mu.Unlock()
				t.Error(err)
				return
			}
			old := s.dash.inits[0]
			s.dash.inits[0] = name
			_ = os.Remove(filepath.Join(s.dir, old))
			s.mu.Unlock()
		}
	}()
	for i := range attempts {
		r := httptest.NewRecorder()
		s.ServeInit(r, httptest.NewRequest(http.MethodGet, "/init", nil), 0)
		if r.Code != 200 {
			t.Errorf("request %d: %d %s", i, r.Code, r.Body.String())
			break
		}
	}
	close(stop)
	wg.Wait()
}

// A run re-producing segments an earlier run already published (a seek
// back over cached media) must not keep its assembled copies on disk
// until it exits.
func TestDASHRedundantSegmentsAreRemoved(t *testing.T) {
	fr := newFakeRunner()
	// Four completed five-second segments plus the next boundary are enough.
	// Bound the producer while keeping it alive, so a slow instrumented
	// filesystem cannot create unlimited work and exit cleanup cannot mask a leak.
	fr.dashEnd, fr.dashHold = 25*time.Second, true
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(time.Hour, 0, 0))
	s := startDASHSession(t, m, dashRequest(t, "redundant", time.Hour))
	for n := 0; n < 4; n++ {
		if r := media(t, s, 0, n); r.Code != 200 {
			t.Fatalf("segment %d: %d", n, r.Code)
		}
	}
	s.mu.Lock()
	err := s.startRunLocked(0, false) // the new run makes 0..3 again
	r := s.cur
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "re-production", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return r.produced >= 4
	})
	select {
	case <-r.proc.Done():
		t.Fatal("producer exited before checking redundant segment cleanup")
	default:
	}
	// Only 0..3 are known to have been published by the earlier run. The
	// producer can already be assembling the next segment outside s.mu;
	// globbing every seg-* file mistakes that legitimate work for a leak.
	// Allow the normal removal retry loop to handle Windows sharing locks.
	waitFor(t, "redundant segment cleanup", func() bool {
		for n := 0; n < 4; n++ {
			_, err := os.Stat(filepath.Join(r.dash.dir, fmt.Sprintf("seg-0-%05d.m4s", n)))
			if !os.IsNotExist(err) {
				return false
			}
		}
		return true
	})
	select {
	case <-r.proc.Done():
		t.Fatal("producer exited before redundant segment cleanup completed")
	default:
	}
}
