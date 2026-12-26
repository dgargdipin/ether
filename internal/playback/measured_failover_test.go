package playback

import (
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestMeasuredDownFailoverKeepsAudio(t *testing.T) {
	const duration = 100 * time.Second
	current := mkv("REMUX", 1_000_000_000, duration)
	current.AudioLanguages = []string{"eng"}
	near := mkv("NEAR", 970_000_000, duration)
	near.AudioLanguages = []string{"eng"}
	spanish := mkv("SPANISH", 420_000_000, duration)
	spanish.AudioLanguages = []string{"spa"}
	dual := mkv("DUAL", 400_000_000, duration)
	dual.AudioLanguages = []string{"spa", "en"}
	h := newHarness(t, []*fakeRelease{current, near, spanish, dual}, []string{"REMUX", "NEAR", "SPANISH", "DUAL"})
	ps := h.prepare(owner, movieKey, "measured-down")
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay, AudioStream: 1})
	s := h.m.lookup(ps.ID)

	g, err := h.m.failoverWith(t.Context(), s, s.current(), 15*time.Second, failoverOpts{
		down: true, repeatedStalls: true, sourceMeasured: true, sourceBps: 6_000_000,
	})
	if !errors.Is(err, errRequireRemux) || g == nil || g.releaseID() != "DUAL" {
		t.Fatalf("failover = %v, %v; want DUAL with a restart", g, err)
	}
	next := s.snapshot(h.clock.Now())
	if next.RestartAudioStream == nil {
		t.Fatal("restart did not carry the selected audio track")
	}
	match := false
	for _, track := range next.Info.Streams {
		if track.Index == *next.RestartAudioStream && track.Type == "audio" && track.Language == "en" {
			match = true
		}
	}
	if !match {
		t.Fatalf("restart track %d did not select English", *next.RestartAudioStream)
	}
}

func TestMeasuredDownFailoverRestartsOriginalAtOutputBudget(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts failoverOpts
		want int
	}{
		{"source", failoverOpts{sourceMeasured: true, sourceBps: 4_000_000}, 22_400},
		{"client", failoverOpts{sourceMeasured: true, sourceBps: 15_000_000, clientLimitKbps: 7_000}, 7_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const duration = 100 * time.Second
			current := mkv("REMUX", 1_000_000_000, duration)
			near := mkv("NEAR", 970_000_000, duration)
			h := newHarness(t, []*fakeRelease{current, near}, []string{"REMUX", "NEAR"})
			ps := h.prepare(owner, movieKey, "budget-restart")
			h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
			s := h.m.lookup(ps.ID)
			old := s.current()
			tc.opts.down, tc.opts.repeatedStalls = true, true
			g, err := h.m.failoverWith(t.Context(), s, old, 15*time.Second, tc.opts)
			if !errors.Is(err, errRequireRemux) || g != old {
				t.Fatalf("failover = %v, %v; want restart on the same source", g, err)
			}
			next := s.snapshot(h.clock.Now())
			if got := next.RestartBitrateKbps; got != tc.want {
				t.Fatalf("output limit = %d, want %d", got, tc.want)
			}
			if next.DirectRestartAt != 15*time.Second {
				t.Fatalf("restart position = %v", next.DirectRestartAt)
			}
		})
	}
}

func TestSourceReserveTargetsConfiguredMediaTime(t *testing.T) {
	const cap = 256 << 20
	const target = 5 * time.Minute
	for _, tc := range []struct {
		rate float64
		want int64
	}{{0, 150 << 20}, {0.6 * (512 << 10), 90 << 20}, {1.2 * (512 << 10), 150 << 20}, {5 << 20, 150 << 20}} {
		if got := sourceReserveBytes(cap, target, 512<<10, tc.rate); got != tc.want {
			t.Errorf("rate %.0f: reserve = %d, want %d", tc.rate, got, tc.want)
		}
	}
	if got := sourceReserveBytes(cap, target, 2<<20, 3<<20); got != cap {
		t.Errorf("reserve = %d, want byte cap %d", got, cap)
	}
}

func TestDirectLinkLimitRequiresHealthySourceAndSlowWrites(t *testing.T) {
	if got := directLinkLimit(10_000_000, 12_000_000, 2_000_000); got != 11_200 {
		t.Fatalf("slow client limit = %d kbps", got)
	}
	for _, rates := range [][2]float64{{3_000_000, 2_000_000}, {12_000_000, 12_000_000}, {12_000_000, 0}} {
		if got := directLinkLimit(10_000_000, rates[0], rates[1]); got != 0 {
			t.Fatalf("source/client %v produced unexpected limit %d", rates, got)
		}
	}
}
