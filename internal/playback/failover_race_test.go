package playback

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Broken alternates are opened side by side, so the stall is one open,
// not the sum of every broken one.
func TestFailoverRacesAlternates(t *testing.T) {
	slow := func(r *fakeRelease) *fakeRelease { r.ReadDelay = 400 * time.Millisecond; return r }
	b, c := slow(mkv("B", 100_000, time.Minute)), slow(mkv("C", 100_000, time.Minute))
	b.setFail(0, b.Size, nil)
	c.setFail(0, c.Size, nil)
	d := slow(mkv("D", 100_000, time.Minute))
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute), b, c, d}, []string{"A", "B", "C", "D"})
	failures := make(chan string, 8)
	h.m.deps.Resolver = &observedFailureResolver{Resolver: h.resolver, failures: failures}
	var mu sync.Mutex
	var fetched []string
	h.m.deps.FetchNZB = func(ctx context.Context, r core.Release) ([]byte, error) {
		mu.Lock()
		fetched = append(fetched, r.ID)
		mu.Unlock()
		if r.ID == "D" {
			// A winning probe cancels its unfinished siblings. Observe both
			// failures before allowing D to win, rather than depending on
			// equal-delay timers firing in a particular order.
			waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			seen := map[string]bool{}
			for !seen["B"] || !seen["C"] {
				select {
				case id := <-failures:
					seen[id] = true
				case <-waitCtx.Done():
					return nil, waitCtx.Err()
				}
			}
		}
		return []byte("nzb-" + r.ID), nil
	}
	ps := h.prepare(owner, movieKey, "race")
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true})
	ps2, err := h.m.Failover(context.Background(), ps.ID, 10*time.Second)
	if err != nil || ps2.Resolution.Release.ID != "D" {
		t.Fatalf("failover: %v %+v", err, ps2)
	}
	for _, id := range []string{"B", "C"} {
		if h.resolver.isBad(id) == false {
			t.Errorf("broken alternate %s was not marked bad", id)
		}
	}
	// The next failover does not retry the broken ones.
	mu.Lock()
	fetched = nil
	mu.Unlock()
	if _, err := h.m.Failover(context.Background(), ps.ID, 20*time.Second); err == nil {
		t.Log("failover after alternates exhausted found a release")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, id := range fetched {
		if id == "B" || id == "C" || id == "D" {
			t.Fatalf("retried %s", id)
		}
	}
}

type observedFailureResolver struct {
	core.Resolver
	failures chan string
}

func (r *observedFailureResolver) MarkBad(ctx context.Context, id, reason string) error {
	if err := r.Resolver.MarkBad(ctx, id, reason); err != nil {
		return err
	}
	select {
	case r.failures <- id:
	default:
	}
	return nil
}

type copyPreferenceHLS struct {
	*fakeHLS
	nonCopy chan struct{}
	once    sync.Once
}

func (h *copyPreferenceHLS) SwapWouldCopyVideo(info core.MediaInfo) bool {
	v := info.Video()
	if v != nil && v.ColorTransfer == "smpte2084" {
		h.once.Do(func() { close(h.nonCopy) })
		return false
	}
	return v != nil
}

func TestFailoverPrefersProbedCopyOverEarlierConversion(t *testing.T) {
	for _, raced := range []bool{false, true} {
		name := "serial"
		if raced {
			name = "raced"
		}
		t.Run(name, func(t *testing.T) {
			b := mkv("B", 100_000, time.Minute)
			b.HDR = true
			h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute), b, mkv("C", 100_000, time.Minute)}, []string{"A", "B", "C"})
			ps := h.prepare(owner, movieKey, "preferred-copy")
			hls := &copyPreferenceHLS{fakeHLS: h.tr.addHLS(ps.ID), nonCopy: make(chan struct{})}
			h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return hls, true }
			if raced {
				h.m.deps.FetchNZB = func(ctx context.Context, r core.Release) ([]byte, error) {
					if r.ID == "C" {
						select {
						case <-hls.nonCopy:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					return []byte("nzb-" + r.ID), nil
				}
			}
			h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true})
			got, err := h.m.Failover(t.Context(), ps.ID, 10*time.Second)
			if err != nil || got.Resolution.Release.ID != "C" {
				t.Fatalf("preferred failover = %+v, %v", got, err)
			}
			if h.resolver.isBad("B") {
				t.Fatal("valid converting release marked bad")
			}
		})
	}
}

type copyOnlySpeedHLS struct{ *copyPreferenceHLS }

func (h *copyOnlySpeedHLS) CheckSwap(info core.MediaInfo) error {
	if !h.SwapWouldCopyVideo(info) {
		return core.ErrNotAvailable
	}
	return nil
}

// Speed adaptation must enforce the copy contract on every acquisition path,
// including a pre-opened standby, and retain the old source on rejection.
func TestDownFailoverCopyContractAcrossCandidatePaths(t *testing.T) {
	for _, path := range []string{"serial", "race", "standby"} {
		t.Run(path, func(t *testing.T) {
			b := mkv("B", 20_000_000, 100*time.Second)
			b.HDR = true
			c := mkv("C", 10_000_000, 100*time.Second)
			c.HDR = true
			h := newHarness(t, []*fakeRelease{mkv("A", 80_000_000, 100*time.Second), b, c}, []string{"A", "B", "C"})
			ps := h.prepare(owner, movieKey, "copy-contract")
			s := h.m.lookup(ps.ID)
			old := s.current()
			f := &copyPreferenceHLS{fakeHLS: h.tr.addHLS(ps.ID), nonCopy: make(chan struct{})}
			f.swapC = make(chan swapCall, 1)
			h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return &copyOnlySpeedHLS{f}, true }
			if path == "race" {
				h.m.deps.FetchNZB = func(ctx context.Context, r core.Release) ([]byte, error) { return []byte("nzb-" + r.ID), nil }
			}
			if path == "standby" {
				h.m.prepareSpeedAlternate(old)
				old.standby.mu.Lock()
				done := old.standby.prepared
				old.standby.mu.Unlock()
				<-done
			}
			_, err := h.m.failoverWith(t.Context(), s, old, time.Second, failoverOpts{down: true})
			if err == nil || s.current() != old || s.isClosed() {
				t.Fatalf("incompatible speed replacement: err=%v closed=%v", err, s.isClosed())
			}
			select {
			case <-f.swapC:
				t.Fatal("conversion reached swap")
			default:
			}
			if h.resolver.isBad("B") {
				t.Fatal("copy incompatibility marked release bad")
			}
		})
	}
}

type rejectedSpeedSwapHLS struct{ *fakeHLS }

func (h *rejectedSpeedSwapHLS) SwapInput(context.Context, string, core.MediaInfo, time.Duration) error {
	return core.ErrNotAvailable
}

func TestDownFailoverRejectedSwapConsumesAttempt(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 80_000_000, 100*time.Second), mkv("B", 10_000_000, 100*time.Second)}, []string{"A", "B"}, func(h *harness, o *Options) {
		speedOpts(o)
		o.MaxDownFailovers = 1
	})
	ps := h.prepare(owner, movieKey, "rejected-swap")
	s := h.m.lookup(ps.ID)
	old := s.current()
	f := &rejectedSpeedSwapHLS{h.tr.addHLS(ps.ID)}
	h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return f, true }
	_, err := h.m.failoverWith(t.Context(), s, old, time.Second, failoverOpts{down: true})
	if err == nil || s.current() != old || s.isClosed() {
		t.Fatalf("rejected swap: err=%v closed=%v", err, s.isClosed())
	}
	s.mu.Lock()
	misses := s.downMisses
	s.mu.Unlock()
	if misses != 1 {
		t.Fatalf("rejected swap consumed %d attempts, want 1", misses)
	}
	h.clock.Advance(2 * time.Second)
	feedFetches(s, 10, 64<<10, 200*time.Millisecond, h.clock.Now())
	h.m.checkSpeeds()
	s.speedMu.Lock()
	checks := s.slowChecks
	s.speedMu.Unlock()
	if checks != 0 {
		t.Fatal("speed monitor continued adaptation after attempt cap")
	}
	if h.resolver.isBad("A") || h.resolver.isBad("B") {
		t.Fatal("rejected speed swap marked a release bad")
	}
}

func TestFailoverRaceSharesCandidateBudget(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
	}{
		{"one attempt", 1},
		{"initial fan-out", 2},
		{"refill", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids := []string{"A", "B", "C", "D", "E", "F"}
			h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute)}, ids, func(_ *harness, o *Options) {
				o.MaxAttempts = tc.limit
			})
			ps := h.prepare(owner, movieKey, "race-budget")
			h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux})
			started := make(chan string, len(ids)*2)
			fetchErr := errors.New("fetch failed")
			h.m.deps.FetchNZB = func(_ context.Context, r core.Release) ([]byte, error) {
				started <- r.ID
				return nil, fetchErr
			}
			if _, err := h.m.Failover(t.Context(), ps.ID, 0); !errors.Is(err, fetchErr) {
				t.Fatalf("failover error = %v, want fetch failure", err)
			}
			var got []string
			for len(started) > 0 {
				got = append(got, <-started)
			}
			slices.Sort(got)
			if want := ids[1 : tc.limit+1]; !slices.Equal(got, want) {
				t.Fatalf("candidate starts = %v, want %v", got, want)
			}
		})
	}
}

func TestFailoverBudgetSurvivesHLSSwapRetries(t *testing.T) {
	ids := []string{"A", "B", "C", "D", "E", "X"}
	h := newHarness(t, []*fakeRelease{
		mkv("A", 100_000, time.Minute), mkv("B", 100_000, time.Minute),
		mkv("D", 100_000, time.Minute), mkv("E", 100_000, time.Minute),
	}, ids, func(_ *harness, o *Options) {
		o.MaxAttempts = 4
	})
	ps := h.prepare(owner, movieKey, "hls-budget")
	s := h.m.lookup(ps.ID)
	s.mu.Lock()
	for i := range s.alternates {
		alt := &s.alternates[i]
		if alt.ID != "B" && alt.ID != "X" {
			alt.Protocol, alt.StreamURL, alt.StreamOnDemand = core.ProtocolHTTP, "https://example.invalid/stream", true
		}
	}
	s.mu.Unlock()
	hls := &budgetSwapHLS{fakeHLS: h.tr.addHLS(ps.ID)}
	h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return hls, true }
	started := make(chan string, len(ids)*2)
	loserStarted := make(chan struct{})
	h.m.deps.FetchNZB = func(ctx context.Context, r core.Release) ([]byte, error) {
		started <- r.ID
		switch r.ID {
		case "B":
			// Keep X in flight until B wins. X has spent an attempt even
			// though the race cancels it before it opens.
			select {
			case <-loserStarted:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case "X":
			select {
			case <-loserStarted:
				return nil, errors.New("retried the race loser")
			default:
				close(loserStarted)
			}
			<-ctx.Done()
			return nil, ctx.Err()
		case "C":
			return nil, errors.New("fetch failed")
		}
		return []byte("nzb-" + r.ID), nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := h.m.failoverWith(ctx, s, s.current(), 0, failoverOpts{stopOnFailure: true}); !errors.Is(err, errBudgetSwap) {
		t.Fatalf("failover error = %v, want swap failure", err)
	}
	var starts []string
	for len(started) > 0 {
		starts = append(starts, <-started)
	}
	slices.Sort(starts)
	if !slices.Equal(starts, []string{"B", "C", "D", "X"}) || hls.attempts != 2 {
		t.Fatalf("candidate starts = %v, swaps = %d, want B C D X and two swaps", starts, hls.attempts)
	}
}

var errBudgetSwap = errors.New("swap failed")

type budgetSwapHLS struct {
	*fakeHLS
	attempts int
}

func (h *budgetSwapHLS) SwapInput(context.Context, string, core.MediaInfo, time.Duration) error {
	h.attempts++
	return errBudgetSwap
}

func TestFailoverCancelAtRaceHandoffClosesWinner(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute), mkv("B", 100_000, time.Minute)}, []string{"A", "B"})
	ps := h.prepare(owner, movieKey, "cancel-race-handoff")
	s := h.m.lookup(ps.ID)
	old := s.current()
	ctx, cancel := context.WithCancel(withDeferredGenerationFills(t.Context()))
	defer cancel()
	hls := &cancelHandoffHLS{fakeHLS: h.tr.addHLS(ps.ID), cancel: cancel}
	h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return hls, true }
	h.m.deps.FetchNZB = func(_ context.Context, r core.Release) ([]byte, error) {
		return []byte("nzb-" + r.ID), nil
	}
	var closes atomic.Int32
	h.m.deps.OpenResolution = func(ctx context.Context, res *core.Resolution) (core.MediaSource, error) {
		src, err := h.engine.Open(ctx, res.Release.ID, res.NZB)
		if err != nil {
			return nil, err
		}
		return &countedHandoffSource{MediaSource: src, closes: &closes}, nil
	}
	if _, err := h.m.failoverWith(ctx, s, old, 0, failoverOpts{stopOnFailure: true}); !errors.Is(err, context.Canceled) {
		t.Fatalf("failover error = %v, want canceled", err)
	}
	if closes.Load() != 1 || s.current() != old || s.isClosed() || len(hls.swaps) != 0 {
		t.Fatalf("replacement closes = %d, current preserved = %t, session closed = %t, swaps = %d",
			closes.Load(), s.current() == old, s.isClosed(), len(hls.swaps))
	}
}

type cancelHandoffHLS struct {
	*fakeHLS
	cancel context.CancelFunc
}

func (h *cancelHandoffHLS) SwapWouldCopyVideo(core.MediaInfo) bool {
	// The race coordinator calls this after receiving a successful open.
	h.cancel()
	return true
}

type countedHandoffSource struct {
	core.MediaSource
	closes *atomic.Int32
}

func (s *countedHandoffSource) Close() error {
	s.closes.Add(1)
	return s.MediaSource.Close()
}

func TestFailoverSkipsAlternatesOnUnreachableProvider(t *testing.T) {
	h := newHarness(t, []*fakeRelease{
		mkv("A", 100_000, time.Minute), mkv("B", 100_000, time.Minute), mkv("C", 100_000, time.Minute),
	}, []string{"A", "B", "C"})
	ps := h.prepare(owner, movieKey, "provider-unreachable")
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true})
	h.m.opts.MaxAttempts = 1
	h.m.deps.UnreachableRelease = func(r core.Release) error {
		if r.ID == "B" {
			return core.ErrSourceUnavailable
		}
		return nil
	}
	var refusedFetches atomic.Int32
	h.m.deps.FetchNZB = func(_ context.Context, r core.Release) ([]byte, error) {
		if r.ID == "B" {
			refusedFetches.Add(1)
			return nil, core.ErrSourceUnavailable
		}
		return []byte("nzb-" + r.ID), nil
	}
	got, err := h.m.Failover(t.Context(), ps.ID, 10*time.Second)
	if err != nil || got.Resolution.Release.ID != "C" || refusedFetches.Load() != 0 {
		t.Fatalf("failover = %+v, err = %v, refused fetches = %d", got, err, refusedFetches.Load())
	}
}
