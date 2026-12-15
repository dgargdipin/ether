package resolver

import (
	"context"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// runLateLead runs a two-candidate window: the lead (0) answers healthy
// after leadAfter, the backup (1) is healthy at once.
func runLateLead(t *testing.T, leadAfter time.Duration, cfg RankedWindowConfig[bool]) (RankedWindowOutcome[bool], time.Duration) {
	t.Helper()
	cfg.Count, cfg.Width = 2, 2
	cfg.Run = func(ctx context.Context, i int, _ bool) bool {
		if i == 0 {
			select {
			case <-time.After(leadAfter):
				return true
			case <-ctx.Done():
				return false
			}
		}
		return true
	}
	cfg.Succeeded = func(ok bool) bool { return ok }
	start := time.Now()
	out := RunRankedWindow(context.Background(), cfg)
	return out, time.Since(start)
}

// A lead that starts late (here 1.5s after discovery began) gets no fresh
// grace: an equivalent healthy backup wins when the grace counted from
// discovery ends, not 2s after the lead's own start.
func TestRankedWindowLateLeadGetsNoFreshGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		origin := time.Now().Add(-1500 * time.Millisecond)
		out, elapsed := runLateLead(t, 5*time.Second, RankedWindowConfig[bool]{
			GraceStart: func(int) time.Time { return origin },
		})
		if out.Winner != 1 || elapsed != 500*time.Millisecond || !out.Early || out.Capped {
			t.Fatalf("winner=%d elapsed=%s early=%v capped=%v, want backup at 500ms", out.Winner, elapsed, out.Early, out.Capped)
		}
		if out.LeadAge != rankedSourceGrace || out.Waited != 500*time.Millisecond {
			t.Fatalf("lead age=%s waited=%s", out.LeadAge, out.Waited)
		}
	})
	// Without it the lead keeps the grace from its own start.
	synctest.Test(t, func(t *testing.T) {
		out, elapsed := runLateLead(t, 5*time.Second, RankedWindowConfig[bool]{})
		if out.Winner != 1 || elapsed != rankedSourceGrace || out.Early {
			t.Fatalf("winner=%d elapsed=%s early=%v", out.Winner, elapsed, out.Early)
		}
	})
}

// Once an equivalent backup is healthy, the lead keeps at most ReadyCap of
// what is left of its grace.
func TestRankedWindowReadyCapShortensRemainingGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out, elapsed := runLateLead(t, 5*time.Second, RankedWindowConfig[bool]{
			ReadyCap: func(int) time.Duration { return minHealthHedgeDelay },
		})
		if out.Winner != 1 || elapsed != minHealthHedgeDelay || !out.Early || !out.Capped {
			t.Fatalf("winner=%d elapsed=%s early=%v capped=%v", out.Winner, elapsed, out.Early, out.Capped)
		}
	})
}

// A lead that answers inside the shortened wait still wins.
func TestRankedWindowLeadInsideCapStillWins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out, elapsed := runLateLead(t, 300*time.Millisecond, RankedWindowConfig[bool]{
			GraceStart: func(int) time.Time { return time.Now().Add(-time.Second) },
			ReadyCap:   func(int) time.Duration { return minHealthHedgeDelay },
		})
		if out.Winner != 0 || elapsed != 300*time.Millisecond || out.Waited != 300*time.Millisecond {
			t.Fatalf("winner=%d elapsed=%s waited=%s", out.Winner, elapsed, out.Waited)
		}
	})
}

// A backup that is not equivalent, or not early-equivalent, never wins
// sooner: the first waits for the lead, the second keeps the full grace
// from the lead's start.
func TestRankedWindowShortGraceNeedsEquivalence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out, elapsed := runLateLead(t, 5*time.Second, RankedWindowConfig[bool]{
			Equivalent: func(int, int) bool { return false },
			GraceStart: func(int) time.Time { return time.Now().Add(-time.Hour) },
			ReadyCap:   func(int) time.Duration { return minHealthHedgeDelay },
		})
		if out.Winner != 0 || elapsed != 5*time.Second {
			t.Fatalf("non-equivalent: winner=%d elapsed=%s", out.Winner, elapsed)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		out, elapsed := runLateLead(t, 5*time.Second, RankedWindowConfig[bool]{
			GraceStart:      func(int) time.Time { return time.Now().Add(-time.Hour) },
			ReadyCap:        func(int) time.Duration { return minHealthHedgeDelay },
			EarlyEquivalent: func(int, int) bool { return false },
		})
		if out.Winner != 1 || elapsed != rankedSourceGrace || out.Early || out.Capped {
			t.Fatalf("not early-equivalent: winner=%d elapsed=%s early=%v capped=%v", out.Winner, elapsed, out.Early, out.Capped)
		}
	})
}

// On a viewer's Auto Play (equivalentGraceKey) the resolver's own rules
// decide who may win sooner. The lead (healthy at 5s) started 1s after
// discovery began; the backup starts at the 1.5s grab hedge and is healthy
// at once. Only an equivalent backup no worse in audio or HDR wins then;
// one worse in audio keeps the old full grace; a different resolution,
// edition, policy tier or score, or a verified lead, never loses to it.
func TestAutoPlayShortGraceKeepsEquivalenceRules(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(lead, backup *candidate)
		winner  int
		elapsed time.Duration
	}{
		{"equivalent", func(*candidate, *candidate) {}, 1, defaultHealthHedgeDelay},
		{"lower resolution", func(_, b *candidate) { b.rel.Info.Height = 720 }, 0, 5 * time.Second},
		{"different edition", func(_, b *candidate) { b.rel.Info.Edition = "extended" }, 0, 5 * time.Second},
		{"HDR to SDR", func(l, _ *candidate) { l.rel.Info.HDR10 = true }, 0, 5 * time.Second},
		{"DV to HDR10", func(l, b *candidate) { l.rel.Info.DolbyVision, b.rel.Info.HDR10 = true, true }, 0, 5 * time.Second},
		{"fallback policy tier", func(_, b *candidate) { b.policy.Fallback = 1 }, 0, 5 * time.Second},
		{"score outside margin", func(_, b *candidate) { b.rel.Score = 60 }, 0, 5 * time.Second},
		{"below profile score", func(_, b *candidate) { b.belowScore = true }, 0, 5 * time.Second},
		{"Atmos to plain", func(l, b *candidate) { l.rel.Info.Atmos = true }, 1, rankedSourceGrace},
		{"TrueHD to AAC", func(l, b *candidate) { l.rel.Info.AudioCodec, b.rel.Info.AudioCodec = "truehd", "aac" }, 1, rankedSourceGrace},
		{"fewer channels", func(l, b *candidate) { l.rel.Info.Channels, b.rel.Info.Channels = "7.1", "5.1" }, 1, rankedSourceGrace},
		{"unknown backup audio", func(l, _ *candidate) { l.rel.Info.AudioCodec = "eac3" }, 1, rankedSourceGrace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := windowHealth(func(ctx context.Context, id string) (bool, error) {
					if id == "lead" {
						select {
						case <-time.After(5 * time.Second):
						case <-ctx.Done():
							return false, ctx.Err()
						}
					}
					return true, nil
				})
				s := New(&fakeIndexer{}, h, nil, testCfg(), Options{})
				defer s.Close()
				cs, tr := windowCandidates("lead", "backup")
				tc.change(&cs[0], &cs[1])
				ctx := withEquivalentGrace(context.Background(), time.Now().Add(-time.Second))
				start := time.Now()
				winner, _, err := s.validateCandidates(ctx, cs, tr, 0)
				if err != nil || winner != tc.winner || time.Since(start) != tc.elapsed {
					t.Fatalf("winner=%d err=%v elapsed=%s, want %d at %s", winner, err, time.Since(start), tc.winner, tc.elapsed)
				}
			})
		})
	}
}

// A verified lead runs alone and is never overtaken, short grace or not.
func TestAutoPlayShortGraceNeverOvertakesVerifiedLead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := windowHealth(func(ctx context.Context, id string) (bool, error) {
			if id != "verified" {
				t.Errorf("speculative check alongside verified source: %s", id)
			}
			time.Sleep(3 * time.Second)
			return true, nil
		})
		s := New(&fakeIndexer{}, h, nil, testCfg(), Options{})
		defer s.Close()
		cs, tr := windowCandidates("verified", "backup")
		cs[0].verified = true
		ctx := withEquivalentGrace(context.Background(), time.Now().Add(-time.Hour))
		winner, _, err := s.validateCandidates(ctx, cs, tr, 0)
		if winner != 0 || err != nil || tr.Candidates[1].Attempted {
			t.Fatalf("winner=%d err=%v trace=%+v", winner, err, tr)
		}
		if equivalentHedge(cs[0], cs[1], defaultSourceScoreMargin) {
			t.Fatal("a verified lead counted as overtakable")
		}
	})
}

func TestEarlyEquivalentComparesAudioAndHDR(t *testing.T) {
	base := core.ReleaseInfo{Height: 2160, HDR10: true, AudioCodec: "truehd", Atmos: true, Channels: "7.1"}
	mk := func(change func(*core.ReleaseInfo)) candidate {
		info := base
		change(&info)
		return candidate{rel: core.Release{Info: info}}
	}
	lead := mk(func(*core.ReleaseInfo) {})
	for name, tc := range map[string]struct {
		change func(*core.ReleaseInfo)
		want   bool
	}{
		"same":              {func(*core.ReleaseInfo) {}, true},
		"better HDR":        {func(i *core.ReleaseInfo) { i.DolbyVision = true }, true},
		"SDR":               {func(i *core.ReleaseInfo) { i.HDR10 = false }, false},
		"no Atmos":          {func(i *core.ReleaseInfo) { i.Atmos = false }, false},
		"lossy codec":       {func(i *core.ReleaseInfo) { i.AudioCodec = "eac3" }, false},
		"unknown codec":     {func(i *core.ReleaseInfo) { i.AudioCodec = "" }, false},
		"fewer channels":    {func(i *core.ReleaseInfo) { i.Channels = "5.1" }, false},
		"unknown channels":  {func(i *core.ReleaseInfo) { i.Channels = "" }, false},
		"other lossless":    {func(i *core.ReleaseInfo) { i.AudioCodec = "dtshd" }, true},
		"codec letter case": {func(i *core.ReleaseInfo) { i.AudioCodec = "TrueHD" }, true},
	} {
		if got := earlyEquivalent(lead, mk(tc.change)); got != tc.want {
			t.Errorf("%s: earlyEquivalent=%v want %v", name, got, tc.want)
		}
	}
	// Unknown lead values ask nothing of the backup.
	if !earlyEquivalent(candidate{}, candidate{rel: core.Release{Info: core.ReleaseInfo{AudioCodec: "aac", Channels: "2.0"}}}) {
		t.Error("unknown lead audio blocked an early win")
	}
}

// Source preparation on an Auto Play: a Usenet backup that is already
// healthy proceeds when the grace counted from discovery start ends (or
// its cap), not 2s after preparation began; a backup worse in audio keeps
// the old hold; and an early check that already passed is adopted as the
// hedge, so no second check (or grab) starts.
func TestPrepareSourcesShortGraceOnAutoPlay(t *testing.T) {
	type result struct {
		elapsed time.Duration
		checks  map[string]int
	}
	run := func(t *testing.T, ctx context.Context, change func([]candidate), preChecked bool) result {
		t.Helper()
		var mu sync.Mutex
		checks := map[string]int{}
		health := overlapHealth{func(ctx context.Context, nzb []byte) (bool, error) {
			mu.Lock()
			checks[strings.TrimPrefix(string(nzb), "nzb:")]++
			mu.Unlock()
			return true, nil
		}}
		idx := &overlappingIndexer{fakeIndexer: fakeIndexer{}, fetches: map[string]int{}, prepare: func(ctx context.Context) { <-ctx.Done() }}
		cfg := testCfg()
		cfg.Resolver.SourcePreference = PreferDebrid
		s := New(idx, health, nil, cfg, Options{})
		defer s.Close()
		cands := []candidate{
			{rel: core.Release{ID: "torrent", Protocol: core.ProtocolTorrent, Score: 100, Info: core.ReleaseInfo{Height: 1080}}, trace: 0},
			{rel: core.Release{ID: "usenet", Protocol: core.ProtocolUsenet, Score: 100, Info: core.ReleaseInfo{Height: 1080}}, trace: 1},
			{rel: core.Release{ID: "usenet2", Protocol: core.ProtocolUsenet, Score: 100, Info: core.ReleaseInfo{Height: 1080}}, trace: 2},
		}
		if change != nil {
			change(cands)
		}
		scope := &candidateChecks{}
		defer scope.close()
		if preChecked {
			cands[1].prepared = scope.start(ctx, s, cands[1].rel)
			<-cands[1].prepared.done
		}
		tr := &Trace{Candidates: make([]CandidateTrace, len(cands))}
		start := time.Now()
		s.prepareSources(ctx, cands, nil, tr, scope)
		elapsed := time.Since(start)
		scope.close()
		mu.Lock()
		defer mu.Unlock()
		return result{elapsed, checks}
	}
	t.Run("grace from discovery start", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := withEquivalentGrace(context.Background(), time.Now().Add(-time.Second))
			if got := run(t, ctx, nil, false); got.elapsed != time.Second {
				t.Fatalf("hold %s, want 1s (2s grace from discovery start)", got.elapsed)
			}
		})
	})
	t.Run("capped once healthy", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := withEquivalentGrace(context.Background(), time.Time{})
			if got := run(t, ctx, nil, false); got.elapsed != defaultHealthHedgeDelay {
				t.Fatalf("hold %s, want the %s hedge delay", got.elapsed, defaultHealthHedgeDelay)
			}
		})
	})
	t.Run("worse audio keeps the hold", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := withEquivalentGrace(context.Background(), time.Now().Add(-time.Hour))
			worse := func(c []candidate) { c[0].rel.Info.Atmos = true }
			if got := run(t, ctx, worse, false); got.elapsed != rankedSourceGrace {
				t.Fatalf("hold %s, want the full %s", got.elapsed, rankedSourceGrace)
			}
		})
	})
	t.Run("not an Auto Play", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			if got := run(t, context.Background(), nil, false); got.elapsed != rankedSourceGrace {
				t.Fatalf("hold %s, want the full %s", got.elapsed, rankedSourceGrace)
			}
		})
	})
	t.Run("adopts a passed early check", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := withEquivalentGrace(context.Background(), time.Time{})
			got := run(t, ctx, nil, true)
			if got.elapsed != defaultHealthHedgeDelay {
				t.Fatalf("hold %s, want %s from when the early check passed", got.elapsed, defaultHealthHedgeDelay)
			}
			if got.checks["usenet"] != 1 || got.checks["usenet2"] != 0 {
				t.Fatalf("checks %v, want the passed check reused and no new one", got.checks)
			}
		})
	})
}

// The shared window state stays on its coordinator goroutine: many short
// windows with every option set run clean under -race.
func TestRankedWindowShortGraceRaceSafety(t *testing.T) {
	var wg sync.WaitGroup
	for n := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			origin := time.Now().Add(-time.Duration(n) * time.Millisecond)
			out := RunRankedWindow(context.Background(), RankedWindowConfig[bool]{
				Count: 4, Width: 2, Grace: 20 * time.Millisecond,
				Run: func(ctx context.Context, i int, _ bool) bool {
					if i == 0 {
						select {
						case <-time.After(time.Second):
						case <-ctx.Done():
						}
						return false
					}
					return true
				},
				Succeeded:       func(ok bool) bool { return ok },
				GraceStart:      func(int) time.Time { return origin },
				ReadyCap:        func(int) time.Duration { return 5 * time.Millisecond },
				EarlyEquivalent: func(_, other int) bool { return other%2 == 1 },
			})
			if out.Winner < 1 {
				t.Errorf("winner=%d", out.Winner)
			}
		}()
	}
	wg.Wait()
}

func TestPrepareSourcesReleasesVerifiedUsenetLead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prepStopped := make(chan error, 1)
		idx := &overlappingIndexer{fetches: map[string]int{}, prepare: func(ctx context.Context) {
			<-ctx.Done()
			prepStopped <- ctx.Err()
		}}
		cfg := testCfg()
		cfg.Resolver.SourcePreference = PreferAuto
		cfg.Resolver.OptimisticStart = true
		s := New(idx, fakeHealth{}, nil, cfg, Options{})
		defer s.Close()
		releases := routingReleases("The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-OTHER")
		cands := []candidate{{rel: releases[0]}, {rel: releases[1]}}
		ctx := withEquivalentGrace(t.Context(), time.Now())
		ctx = context.WithValue(ctx, preparedAutoKey{}, &core.Resolution{
			Release: releases[0], NZB: []byte("nzb:usenet"), HealthVerified: true,
		})
		scope := &candidateChecks{}
		got := s.prepareSources(ctx, cands, routingTitle(false), nil, scope)
		scope.close()
		if err := <-prepStopped; err != context.Canceled {
			t.Fatalf("torrent preparation should end when the verified lead is ready: %v", err)
		}
		check := got[0].prepared
		if check == nil || !check.result.healthy || !check.result.healthChecked || string(check.result.nzb) != "nzb:usenet" {
			t.Fatalf("expected the completed verified lead check for ranked validation: %+v", check)
		}
		if idx.fetches[releases[0].ID] != 0 {
			t.Fatal("verified NZB was grabbed again")
		}
	})
}
