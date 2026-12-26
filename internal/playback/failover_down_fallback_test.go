package playback

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Down-failover on a direct-play (MKV) session whose first healthy
// size-mismatched candidate is HIGHER bitrate than the starving release,
// followed by a lower-bitrate mismatch: the lower one is the useful remux
// fallback and must be the release the session switches to.
func TestDownFailoverDirectFallbackPicksLowerBitrateMismatch(t *testing.T) {
	const dur = 100 * time.Second
	uhd := mkv("UHD", 630_000_000, dur) // 6.3 MB/s
	uhd.Height = 2160
	h := newHarness(t, []*fakeRelease{
		mkv("A", 390_000_000, dur), // 3.9 MB/s, starving
		uhd,
		mkv("LOW", 200_000_000, dur), // 2.0 MB/s
	}, []string{"A", "UHD", "LOW"})
	ps := h.prepare(owner, movieKey, "c1")
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
	s := h.m.lookup(ps.ID)

	g, err := h.m.failoverWith(context.Background(), s, s.current(), 10*time.Second,
		failoverOpts{reason: "source slower than playback", down: true})
	if !errors.Is(err, errRequireRemux) {
		t.Fatalf("down-failover err = %v, want remux switch", err)
	}
	if g == nil || g.releaseID() != "LOW" {
		t.Fatalf("down-failover release = %v, want LOW", g)
	}
	st, _ := h.m.Session(ps.ID)
	if st.Resolution.Release.ID != "LOW" || !st.RequiresRemux || st.DownFailovers != 1 || st.Failovers != 1 {
		t.Fatalf("down-failover state: %+v", st)
	}
}

func TestDirectFailoverFallbackRegressions(t *testing.T) {
	const dur = 100 * time.Second
	rels := func() []*fakeRelease {
		uhd := mkv("UHD", 630_000_000, dur) // 6.3 MB/s
		uhd.Height = 2160
		return []*fakeRelease{
			mkv("A", 390_000_000, dur),   // 3.9 MB/s
			uhd,                          //
			mkv("LOW", 200_000_000, dur), // 2.0 MB/s
			mkv("HIGH", 500_000_000, dur),
		}
	}

	t.Run("down: first mismatch already lower still switches to it", func(t *testing.T) {
		h := newHarness(t, rels(), []string{"A", "LOW", "UHD"})
		ps := h.prepare(owner, movieKey, "c1")
		h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
		s := h.m.lookup(ps.ID)

		g, err := h.m.failoverWith(context.Background(), s, s.current(), 10*time.Second,
			failoverOpts{reason: "source slower than playback", down: true})
		if !errors.Is(err, errRequireRemux) || g == nil || g.releaseID() != "LOW" {
			t.Fatalf("down-failover = %v, %v; want remux switch to LOW", g, err)
		}
		if st, _ := h.m.Session(ps.ID); st.Resolution.Release.ID != "LOW" || !st.RequiresRemux || st.DownFailovers != 1 {
			t.Fatalf("down-failover state: %+v", st)
		}
	})

	t.Run("down: no lower-bitrate mismatch still finds no working release", func(t *testing.T) {
		h := newHarness(t, rels(), []string{"A", "UHD", "HIGH"})
		ps := h.prepare(owner, movieKey, "c1")
		h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
		s := h.m.lookup(ps.ID)

		g, err := h.m.failoverWith(context.Background(), s, s.current(), 10*time.Second,
			failoverOpts{reason: "source slower than playback", down: true})
		if err == nil || errors.Is(err, errRequireRemux) || !errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("down-failover err = %v, want no working release", err)
		}
		if g != nil {
			t.Fatalf("down-failover release = %v, want none", g.releaseID())
		}
		if st, _ := h.m.Session(ps.ID); st.Resolution.Release.ID != "A" || st.RequiresRemux || st.DownFailovers != 0 || st.Failovers != 0 {
			t.Fatalf("failed down-failover changed session: %+v", st)
		}
	})

	t.Run("down: repeated misses retain the source", func(t *testing.T) {
		h := newHarness(t, rels(), []string{"A", "UHD", "HIGH"}, func(h *harness, o *Options) {
			o.MaxDownFailovers = 2
		})
		ps := h.prepare(owner, movieKey, "c1")
		h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
		s := h.m.lookup(ps.ID)
		var kinds []string
		h.m.Subscribe(func(ev Event) { kinds = append(kinds, ev.Kind) })

		if _, err := h.m.failoverWith(context.Background(), s, s.current(), 10*time.Second,
			failoverOpts{reason: "source slower than playback", down: true}); err == nil || !errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("first miss err = %v", err)
		}
		if _, ok := h.m.Session(ps.ID); !ok {
			t.Fatal("session stopped after one missed down-failover")
		}
		st, _ := h.m.Session(ps.ID)
		if st.Resolution.Release.ID != "A" || st.DownFailovers != 0 || st.Failovers != 0 {
			t.Fatalf("first miss swapped the session: %+v", st)
		}

		if _, err := h.m.failoverWith(context.Background(), s, s.current(), 10*time.Second,
			failoverOpts{reason: "source slower than playback", down: true}); err == nil || !errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("second miss err = %v", err)
		}
		if _, ok := h.m.Session(ps.ID); !ok {
			t.Fatal("session stopped after the down-failover cap")
		}
		if !slices.Contains(kinds, "error") || slices.Contains(kinds, "stop") {
			t.Fatalf("events = %v, want error without stop", kinds)
		}
	})

	t.Run("non-down: first mismatch still wins over a later lower one", func(t *testing.T) {
		h := newHarness(t, rels(), []string{"A", "UHD", "LOW"})
		ps := h.prepare(owner, movieKey, "c1")
		h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
		s := h.m.lookup(ps.ID)

		g, err := h.m.failover(context.Background(), s, s.current(), 10*time.Second, "source read failed")
		if !errors.Is(err, errRequireRemux) || g == nil || g.releaseID() != "UHD" {
			t.Fatalf("failover = %v, %v; want remux switch to first mismatch UHD", g, err)
		}
		if st, _ := h.m.Session(ps.ID); st.Resolution.Release.ID != "UHD" || !st.RequiresRemux || st.DownFailovers != 0 || st.Failovers != 1 {
			t.Fatalf("failover state: %+v", st)
		}
	})
}

func TestSlotRecoveryCooldownAcrossPlays(t *testing.T) {
	for _, recovery := range []struct {
		name       string
		opts       failoverOpts
		sourceErrs []error
		short      bool
	}{
		{"downshift", failoverOpts{reason: "source slower than playback", down: true}, nil, true},
		{"stall recovery", failoverOpts{reason: "source stalled", stallRecovery: true}, nil, true},
		{"timed out encoder input", failoverOpts{reason: "encoder input failed", stopOnFailure: true}, []error{context.DeadlineExceeded}, true},
		{"truncated encoder input", failoverOpts{reason: "encoder input failed", stopOnFailure: true}, []error{io.ErrUnexpectedEOF}, false},
		{"encoder input truncated after timeout", failoverOpts{reason: "encoder input failed", stopOnFailure: true}, []error{context.DeadlineExceeded, io.ErrUnexpectedEOF}, false},
		{"downshift after truncation", failoverOpts{reason: "source slower than playback", down: true}, []error{context.DeadlineExceeded, io.ErrUnexpectedEOF}, false},
		{"stall recovery after truncation", failoverOpts{reason: "source stalled", stallRecovery: true}, []error{context.DeadlineExceeded, io.ErrUnexpectedEOF}, false},
		{"unclassified encoder exit", failoverOpts{reason: "encoder input failed", stopOnFailure: true}, nil, false},
	} {
		t.Run(recovery.name, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute)}, []string{"A"}, withPlaybackDB)
			slot := core.VersionSelectorPrefix + "eyJrIjoidGllciIsImgiOjEwODB9"
			h.m.deps.Resolver = slotTestResolver{Resolver: h.resolver, selector: slot, release: "A"}
			caps := defaultCaps("slot-client")
			ps, err := h.m.PrepareVariant(t.Context(), owner, movieKey, caps, slot)
			if err != nil {
				t.Fatal(err)
			}
			s := h.m.lookup(ps.ID)
			g := s.current()
			for _, err := range recovery.sourceErrs {
				g.noteReadFailure(err)
			}
			_, err = h.m.failoverWith(t.Context(), s, g, time.Second, recovery.opts)
			if err != nil && !errors.Is(err, core.ErrNotAvailable) {
				t.Fatalf("recovery = %v, want no alternate", err)
			}
			h.resolver.mu.Lock()
			excluded := slices.Contains(h.resolver.excludes[len(h.resolver.excludes)-1], "A")
			h.resolver.mu.Unlock()
			if !excluded {
				t.Fatal("recovery tried to replace the source with itself")
			}

			wantTTL := 10 * time.Minute
			if recovery.short {
				wantTTL = 2 * time.Minute
			}
			h.m.mu.Lock()
			note := h.m.stalePrefers[stalePreferKey{s.ident.key, "A"}]
			h.m.mu.Unlock()
			if note.ttl != wantTTL {
				t.Fatalf("cooldown = %s, want %s", note.ttl, wantTTL)
			}

			h.m.Stop(ps.ID)
			prepare := func(wantSource bool) {
				t.Helper()
				retry, err := h.m.PrepareVariant(t.Context(), owner, movieKey, caps, slot)
				if !wantSource {
					if retry != nil || !errors.Is(err, core.ErrNotAvailable) {
						t.Fatalf("fresh slot play = %+v, %v, want A cooling down", retry, err)
					}
					return
				}
				if err != nil || retry.ID == ps.ID || !retry.Resolution.MatchesVersion(slot) || retry.Resolution.Release.ID != "A" {
					t.Fatalf("fresh slot play = %+v, %v, want A", retry, err)
				}
			}
			prepare(false)
			h.clock.Advance(2 * time.Minute)
			prepare(recovery.short)
		})
	}
}
