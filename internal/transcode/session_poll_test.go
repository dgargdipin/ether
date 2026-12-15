package transcode

import (
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// segmentDone reports whether the session has published segment n.
func segmentDone(s *Session, n int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done[0][n]
}

// waitWritten waits until the fake producer has listed segment n.
func waitWritten(t *testing.T, fr *fakeRunner, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if p := fr.lastProc(); p != nil {
			p.mu.Lock()
			last := p.last
			p.mu.Unlock()
			if last >= n {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("producer did not write segment %d", n)
}

// A player waiting on a new run's first segment must not wait out the
// regular output poll; once that segment is published the run goes back to
// the regular interval. With an hour-long interval, "regular" means never
// within the test.
func TestOpeningPollFastUntilFirstSegment(t *testing.T) {
	fr := newFakeRunner()
	fr.segGate = make(chan struct{})
	m := newTestManager(t, fr, config.Transcode{}, withPollInterval(time.Hour), WithSegmentTimeout(20*time.Second))
	go func() {
		for fr.lastProc() == nil { // the run has started
			time.Sleep(time.Millisecond)
		}
		time.Sleep(150 * time.Millisecond) // several fast polls see nothing
		fr.segGate <- struct{}{}
	}()
	s := startSession(t, m, transcodeRequest(t, "opening-poll"))
	defer s.Close()
	start := time.Now()
	if r := get(t, s, 0); r.Code != http.StatusOK {
		t.Fatalf("segment 0: status %d", r.Code)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("first segment took %v", d)
	}
	fr.segGate <- struct{}{} // segment 1 is written now
	waitWritten(t, fr, 1)
	time.Sleep(300 * time.Millisecond)
	if segmentDone(s, 1) {
		t.Fatal("segment 1 was collected within 300 ms: the watcher kept polling fast after the first segment")
	}
}

// A run whose first segment does not come stops polling fast after
// openingPollWindow.
func TestOpeningPollEndsAfterWindow(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out the opening poll window")
	}
	fr := newFakeRunner()
	fr.segGate = make(chan struct{})
	m := newTestManager(t, fr, config.Transcode{}, withPollInterval(time.Hour), WithSegmentTimeout(20*time.Second))
	s := startSession(t, m, transcodeRequest(t, "opening-window"))
	defer s.Close()
	time.Sleep(openingPollWindow + 200*time.Millisecond)
	fr.segGate <- struct{}{}
	waitWritten(t, fr, 0)
	time.Sleep(300 * time.Millisecond)
	if segmentDone(s, 0) {
		t.Fatalf("segment 0 was collected %v after the window ended: the watcher still polled fast", 300*time.Millisecond)
	}
}

func TestOpeningPollConditions(t *testing.T) {
	fast, slow := openingPollInterval, 150*time.Millisecond
	future, past := time.Now().Add(time.Hour), time.Now().Add(-time.Millisecond)
	for _, c := range []struct {
		name     string
		produced int
		paused   bool
		current  bool
		end      time.Time
		want     time.Duration
	}{
		{"opening", 0, false, true, future, fast},
		{"first segment published", 1, false, true, future, slow},
		{"suspended", 0, true, true, future, slow},
		{"not the current run", 0, false, false, future, slow},
		{"window ended", 0, false, true, past, slow},
	} {
		r := &run{produced: c.produced, paused: c.paused}
		s := &Session{}
		if c.current {
			s.cur = r
		}
		if got := s.openingPollLocked(r, c.end, fast, slow); got != c.want {
			t.Errorf("%s: interval %v, want %v", c.name, got, c.want)
		}
	}
}
