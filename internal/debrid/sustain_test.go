package debrid

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/lru"
)

// The depth/parallelism decision must retain time-based headroom independently
// of single-connection throughput, while obeying memory, disk and host limits.
func TestSustainPolicy(t *testing.T) {
	const mib = 1 << 20
	for _, tt := range []struct {
		name          string
		rate, tput    float64
		budget, fixed int64
		cap           int
		window        int64
		runs          int
	}{
		{"startup", 0, 0, 128 * mib, 0, 4, 8 * mib, 4},
		{"steady UHD", 8 * mib, 4 * mib, 128 * mib, 0, 4, 100 * mib, 3},
		{"slow connection uses host cap", 8 * mib, 2 * mib, 128 * mib, 0, 4, 100 * mib, 4},
		{"fast connection", 8 * mib, 16 * mib, 128 * mib, 0, 4, 100 * mib, 1},
		{"reduced host", 8 * mib, 2 * mib, 128 * mib, 0, 1, 100 * mib, 1},
		{"configured connections", 8 * mib, 2 * mib, 128 * mib, 0, 2, 100 * mib, 2},
		{"memory only", 8 * mib, 2 * mib, 8 * mib, 0, 4, 8 * mib, 4},
		{"cache capacity", 8 * mib, 2 * mib, 24 * mib, 0, 4, 24 * mib, 4},
		{"high bitrate bounded", 100 * mib, 2 * mib, 1024 * mib, 0, 4, 128 * mib, 4},
		{"fixed window", 8 * mib, 2 * mib, 128 * mib, 16 * mib, 4, 16 * mib, 4},
		{"fixed also bounded", 8 * mib, 2 * mib, 8 * mib, 16 * mib, 4, 8 * mib, 4},
	} {
		t.Run(tt.name, func(t *testing.T) {
			window, runs := sustainPolicy(tt.rate, 0, tt.tput, tt.budget, tt.fixed, tt.cap, tt.rate > 0)
			if window != tt.window || runs != tt.runs {
				t.Fatalf("got depth=%d runs=%d; want depth=%d runs=%d", window, runs, tt.window, tt.runs)
			}
		})
	}
}

// A streaming reader measures supply when a CDN connection cannot keep up.
// Known media demand must size both the window and parallelism independently.
func TestSustainPolicyBitrateFloor(t *testing.T) {
	const mib = 1 << 20
	for _, tt := range []struct {
		name      string
		floor     float64
		measured  bool
		cap, runs int
		window    int64
	}{
		{"supply limited", 8 * mib, true, 4, 4, 100 * mib},
		{"unknown duration", 0, true, 4, 2, 25 * mib},
		{"open or seek before measurement", 0, false, 4, 4, 25 * mib},
		{"reduced cap before measurement", 8 * mib, false, 1, 1, 100 * mib},
		{"reduced cap after measurement", 8 * mib, true, 1, 1, 100 * mib},
		{"EWMA exceeds floor", mib, true, 4, 2, 25 * mib},
	} {
		t.Run(tt.name, func(t *testing.T) {
			window, runs := sustainPolicy(2*mib, tt.floor, 2*mib, 128*mib, 0, tt.cap, tt.measured)
			if window != tt.window || runs != tt.runs {
				t.Fatalf("got depth=%d runs=%d; want depth=%d runs=%d", window, runs, tt.window, tt.runs)
			}
		})
	}
}

func TestConsumptionContinuesAcrossEncoderRangesAndGaps(t *testing.T) {
	now := time.Unix(1, 0)
	e := &Engine{now: func() time.Time { return now }, block: 512 << 10, limit: newConnCap(4),
		log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	f := &remoteFile{e: e, size: 1 << 30, mem: lru.New(lru.Options[int64, []byte]{MaxEntries: memBlocksPerFile})}
	old := context.WithValue(t.Context(), concurrentRangeKey{}, false)
	current := context.WithValue(t.Context(), concurrentRangeKey{}, true)
	s := &httpSource{f: f, raCtx: current}
	s.SetPlaybackRate(4_000_000)
	s.SetPlaybackDuration(500 * time.Second)
	if got := f.bitrateFloor.Load(); got != 4_000_000 {
		t.Fatalf("duration replaced the peak floor: %d", got)
	}
	s.beginConsumption(now)
	s.recordConsumption(2_000_000, 0, current)
	now = now.Add(12 * time.Second)
	s.beginConsumption(now)
	s.recordConsumption(10_000_000, 20_000_000, old)
	if !s.sustain.measured || s.sustain.rate != 1_000_000 || s.sustain.playhead != 2_000_000 {
		t.Fatalf("lost valid range bytes across an idle gap/epoch change: %+v", s.sustain)
	}
	window, _ := sustainPolicy(s.sustain.rate, float64(f.bitrateFloor.Load()), 15_000_000, 128<<20, 0, 4, true)
	if window != 50_000_000 {
		t.Fatalf("window = %d, want 50MB", window)
	}
}

func TestLowReserveRefillsWhileForegroundRangeIsActive(t *testing.T) {
	rig := newEngineRig(t, 16<<20, -1)
	rig.eng.hc = &http.Client{Transport: deliveryTransport(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}
	src, err := rig.eng.Open(t.Context(), rig.rel.ID, rig.pl)
	if err != nil {
		t.Fatal(err)
	}
	s := src.(*httpSource)
	defer s.Close()
	epoch := s.raCtx
	defer func() {
		s.raCancel()
		epoch.Value(seekRunsKey{}).(*seekRuns).wait()
	}()
	f := s.f
	f.bmu.Lock()
	f.tput = 12_500_000 // 100 Mbps while a body is transferring
	f.bmu.Unlock()
	s.sustain = sourceSustain{measured: true, rate: 1_250_000}
	s.SetPlaybackRate(4_000_000)
	if _, started := f.startRun(epoch, 0, 1, fetchUrgent, false); !started {
		t.Fatal("foreground range did not start")
	}
	s.readAhead(t.Context(), s.raCtx, 0)
	f.bmu.Lock()
	defer f.bmu.Unlock()
	if f.runCount != 2 || f.flights[1] == nil || f.flights[1].mode != fetchReadAhead {
		t.Fatalf("near-empty reserve failed to refill alongside foreground, active runs=%d", f.runCount)
	}
}
