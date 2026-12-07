package transcode

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestAdmissionReclaimsAbandonedEncoder(t *testing.T) {
	for _, admission := range []string{"transcode", "waiting transcode", "continuous", "adaptive", "progressive"} {
		t.Run(admission, func(t *testing.T) {
			var elapsed atomic.Int64
			base := time.Unix(1000, 0)
			clock := func() time.Time { return base.Add(time.Duration(elapsed.Load())) }
			m := newTestManager(t, newFakeRunner(), config.Transcode{MaxTranscodes: 2, ABRLadder: true}, withNow(clock))
			req := transcodeRequest(t, "abandoned")
			if admission == "progressive" {
				req.Protocol = core.ProtocolHTTP
			}
			old, err := m.StartHLS(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			elapsed.Store(int64(core.PlayingEvidenceWindowHLS))
			active := startSession(t, m, transcodeRequest(t, "other-viewer"))
			if _, ok := m.Session(old.ID()); !ok {
				t.Fatal("abandoned session was reclaimed while a slot was available")
			}
			switch admission {
			case "continuous":
				_, _, release, err := m.acquirePrioritySlotForGroup(t.Context(), SlotViewer, false, "")
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			case "adaptive":
				req := ladderEncodeRequest(t, "next", 2*time.Minute)
				req.LazyStart, req.Continuous, req.AdaptiveHLS = true, true, true
				next := startSession(t, m, req)
				rungs := next.AdaptiveRungs()
				if len(rungs) < 2 {
					t.Fatalf("need two rungs, got %v", rungs)
				}
				w := httptest.NewRecorder()
				r := mediaRequest(next, httptest.NewRequest(http.MethodGet, "/", nil), 0)
				next.ServeRungSegment(w, r, rungs[1].ID, 0)
				if w.Code != http.StatusOK {
					t.Fatalf("adaptive media = %d, want 200: %s", w.Code, w.Body)
				}
			default:
				req := transcodeRequest(t, "next")
				req.WaitForEncoder = admission == "waiting transcode"
				startSession(t, m, req)
			}
			if _, ok := m.Session(old.ID()); ok {
				t.Fatal("abandoned session remained registered")
			}
			if active.encoder.isSealed() {
				t.Fatal("the other viewer lost their encoder")
			}
			if got := m.EncodingCount(); got != 2 {
				t.Fatalf("encoder slots = %d, want 2", got)
			}
		})
	}
}

func TestAdmissionKeepsActiveEncoder(t *testing.T) {
	for _, state := range []string{"recent segment", "playlist poll", "paused and polled", "progressive pause"} {
		t.Run(state, func(t *testing.T) {
			var elapsed atomic.Int64
			m := newTestManager(t, newFakeRunner(), config.Transcode{MaxTranscodes: 1}, withNow(func() time.Time {
				return time.Unix(1000, elapsed.Load())
			}))
			req := transcodeRequest(t, "active")
			if state == "progressive pause" {
				req.Protocol = core.ProtocolHTTP
			}
			old, err := m.StartHLS(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			elapsed.Store(int64(core.PlayingEvidenceWindowHLS))
			switch state {
			case "recent segment":
				if w := get(t, old.(*Session), 0); w.Code != http.StatusOK {
					t.Fatalf("segment = %d: %s", w.Code, w.Body)
				}
			case "playlist poll":
				old.ServePlaylist(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/index.m3u8", nil))
			case "paused and polled", "progressive pause":
				activity := old.(core.SessionActivity)
				activity.PlaybackState("paused")
				elapsed.Add(int64(core.PlayingEvidenceWindowHLS))
				activity.PlaybackState("paused")
			}
			_, err = m.StartHLS(t.Context(), transcodeRequest(t, "next"))
			if !errors.Is(err, ErrTooManyTranscodes) {
				t.Fatalf("admission error = %v, want capacity refusal", err)
			}
			life := old.(interface{ EncoderRetirement() core.EncoderRetirement }).EncoderRetirement().(*encoderLifetime)
			if life.isSealed() {
				t.Fatal("active encoder was sealed")
			}
		})
	}
}

// The existing background priority policy is separate from idle reclamation.
// A download holds a background job permit without a player access timestamp.
func TestAbandonedReclaimLeavesDownloadPermit(t *testing.T) {
	m := newTestManager(t, newFakeRunner(), config.Transcode{MaxTranscodes: 1})
	job, release, err := m.acquirePrioritySlot(t.Context(), SlotBackground, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	m.mu.Lock()
	m.reclaimAbandonedLocked(t.Context(), "", "", false)
	m.mu.Unlock()
	if job.Err() != nil || m.EncodingCount() != 1 {
		t.Fatal("abandonment reclaim canceled a download permit")
	}
}

func TestLifetimeAdmissionReclaimsAbandonedEncoder(t *testing.T) {
	var elapsed atomic.Int64
	runner := newFakeRunner()
	runner.lastSeg = 0
	m := newTestManager(t, runner, config.Transcode{}, WithIdleTimeout(0), withNow(func() time.Time {
		return time.Unix(1000, elapsed.Load())
	}))
	m.mu.Lock()
	m.encoderLimit = 1
	m.mu.Unlock()
	old := startSession(t, m, transcodeRequest(t, "old"))
	if _, err := m.StartHLS(t.Context(), transcodeRequest(t, "next")); !errors.Is(err, ErrEncoderCapacity) {
		t.Fatalf("lifetime admission with active viewer = %v, want capacity refusal", err)
	}
	// Let the fake encode finish and join its watcher before aging the session.
	// Reclaim skips a busy session lock. The session keeps its lifetime after EOF.
	old.watchers.Wait()
	elapsed.Store(int64(core.PlayingEvidenceWindowHLS))
	startSession(t, m, transcodeRequest(t, "next"))
	select {
	case <-old.encoder.done:
	default:
		t.Fatal("replacement was admitted before the abandoned encoder retired")
	}
	if _, ok := m.Session(old.ID()); ok {
		t.Fatal("abandoned session still holds the lifetime slot")
	}
}
