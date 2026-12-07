package playback

import (
	"context"
	"github.com/braedonsaunders/ether/internal/core"
	"testing"
	"time"
)

func TestStreamingBitrateCapKeepsPreparedSource(t *testing.T) {
	for _, warm := range []bool{false, true} {
		h := newHarness(t, []*fakeRelease{mkv("large", 10<<30, 90*time.Minute), mkv("small", 1<<30, 90*time.Minute)}, []string{"large"})
		caps := defaultCaps("client")
		ctx := context.Background()
		if warm {
			if !h.m.Prewarm(ctx, owner, movieKey, caps, core.PrewarmOptions{Reason: core.PrewarmDetail}) {
				t.Fatal("warm skipped")
			}
			waitWarm(t, h, owner.ID, caps.ClientID, movieKey)
		} else {
			ps := h.prepare(owner, movieKey, caps.ClientID)
			h.m.Stop(ps.ID)
		}
		h.resolver.mu.Lock()
		h.resolver.candidates[0].ID = "small"
		h.resolver.mu.Unlock()
		caps.MaxBitrateKbps = 2000 // Slow Wi-Fi is constrained even inside the LAN.
		ps, err := h.m.Prepare(ctx, owner, movieKey, caps)
		if err != nil || ps.Resolution.Release.ID != "large" {
			t.Fatalf("warm=%v lost prepared source: %v %v", warm, ps, err)
		}
	}
}

func TestAutoRedecisionKeepsCurrentSourceUntilAdmission(t *testing.T) {
	for _, protocol := range []core.Protocol{"plex", "jellyfin", "emby", "vela"} {
		t.Run(string(protocol), func(t *testing.T) {
			large := mkv("large", 10<<30, 90*time.Minute)
			large.Height = 2160
			small := mkv("small", 1<<30, 90*time.Minute)
			small.Height = 720
			h := newHarness(t, []*fakeRelease{large, small}, []string{"large"})
			h.resolver.mu.Lock()
			h.resolver.candidates[0].Size = large.Size
			h.resolver.candidates[0].Info.Height = large.Height
			h.resolver.mu.Unlock()
			caps := defaultCaps("tv")
			caps.Protocol = protocol
			caps.MaxHeight = 2160
			first, err := h.m.Prepare(t.Context(), owner, movieKey, caps)
			if err != nil {
				t.Fatal(err)
			}

			h.resolver.mu.Lock()
			h.resolver.candidates[0].ID = "small"
			h.resolver.candidates[0].Size = small.Size
			h.resolver.candidates[0].Info.Height = small.Height
			h.resolver.mu.Unlock()

			caps.QualityRuleMaxHeight = 1080
			replacement, err := h.m.PrepareWithin(t.Context(), 0, owner, movieKey, caps, "", false)
			if err != nil {
				t.Fatal(err)
			}
			if replacement.ID == first.ID || replacement.SourceReleaseID() != "small" {
				t.Fatalf("wanted a fresh small release, got %s on %s", replacement.SourceReleaseID(), replacement.ID)
			}
			if current, ok := h.m.SessionForSurface(string(protocol), owner.ID, "tv", movieKey, "", false); !ok || current.ID != first.ID {
				t.Fatalf("current delivery changed during preparation: %+v", current)
			}
			if _, ok := h.m.Session(first.ID); !ok {
				t.Fatal("re-decision stopped the old delivery before admission")
			}
			if protocol == "plex" {
				admitted, err := h.m.Prepare(t.Context(), owner, movieKey, caps)
				if err != nil || admitted.ID != replacement.ID {
					t.Fatalf("legacy admission did not reuse its prepared source: %+v, %v", admitted, err)
				}
			} else if !h.m.MarkSurfaceOpened(replacement.ID) {
				t.Fatal("could not open the staged source")
			}
			if current, ok := h.m.SessionForSurface(string(protocol), owner.ID, "tv", movieKey, "", false); !ok || current.ID != replacement.ID {
				t.Fatalf("admission did not route to the replacement: %+v", current)
			}
		})
	}
}
