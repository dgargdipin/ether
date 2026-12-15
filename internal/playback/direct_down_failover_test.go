package playback

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestDirectPlayDownFailoverStopsSweepAndKeepsNonRestartableRepresentation(t *testing.T) {
	const dur = 100 * time.Second
	makeReleases := func() ([]*fakeRelease, []string) {
		rels := []*fakeRelease{
			mkv("A", 390_000_000, dur),  // 3.9 MB/s primary
			mkv("B1", 280_000_000, dur), // 2.8 MB/s alternate 1
			mkv("B2", 200_000_000, dur), // 2.0 MB/s alternate 2
			mkv("B3", 140_000_000, dur), // 1.4 MB/s alternate 3
			mkv("B4", 90_000_000, dur),  // 0.9 MB/s alternate 4
		}
		order := []string{"A", "B1", "B2", "B3", "B4"}
		return rels, order
	}

	t.Run("non-restartable byte-range client keeps representation without 409", func(t *testing.T) {
		rels, order := makeReleases()
		h := newHarness(t, rels, order, func(_ *harness, o *Options) { speedOpts(o) })
		for i, r := range rels {
			h.resolver.candidates[i].Size = r.Size
		}
		var nzbFetches atomic.Int32
		h.m.deps.FetchNZB = func(_ context.Context, r core.Release) ([]byte, error) {
			nzbFetches.Add(1)
			return []byte("nzb-" + r.ID), nil
		}

		caps := defaultCaps("8:jellyfinappletv")
		caps.Protocol = "jellyfin"
		caps.Product = "Infuse-Direct"
		ps, err := h.m.PrepareSurface(context.Background(), owner, movieKey, caps, "", false)
		if err != nil {
			t.Fatalf("PrepareSurface: %v", err)
		}
		h.m.MarkSurfaceOpened(ps.ID)
		h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: true, AudioCopy: true})
		h.m.PlaybackSessionProgress(ps.ID, 44*time.Second, "playing")

		srv := directPlayServer(t, h.m, ps.ID)
		resp, body, err := get(t, srv.URL, map[string]string{"Range": "bytes=0-4095"})
		if err != nil || resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, expected("A", 0, 4096)) {
			t.Fatalf("initial range status=%v len=%d err=%v", resp, len(body), err)
		}

		s := h.m.lookup(ps.ID)
		h.clock.Advance(2 * time.Second)
		feedFetches(s, 10, 64<<10, 200*time.Millisecond, h.clock.Now())
		h.m.checkSpeeds()
		h.m.checkSpeeds()

		cur := s.current()
		got, err := h.m.failoverWith(context.Background(), s, cur, 44*time.Second, failoverOpts{
			reason:         "source slower than playback",
			down:           true,
			sourceBps:      3_600_000,
			sourceMeasured: true,
		})
		if err != nil || got != cur {
			t.Fatalf("failoverWith = (%v, %v), want (%v, nil)", got, err, cur)
		}

		h.engine.mu.Lock()
		opens := append([]string(nil), h.engine.opens...)
		h.engine.mu.Unlock()
		replacementOpens := len(opens) - 1
		if replacementOpens > 1 {
			t.Fatalf("opened %d replacements (%v), want at most 1", replacementOpens, opens)
		}
		if nzbFetches.Load() > 1 {
			t.Fatalf("fetched %d alternate NZBs, want at most 1", nzbFetches.Load())
		}

		st, ok := h.m.Session(ps.ID)
		if !ok || st.Resolution.Release.ID != "A" || st.RequiresRemux || h.m.RequiresRemux(ps.ID) || st.Failovers != 0 || st.DownFailovers != 0 {
			t.Fatalf("non-restartable session swapped representation: ok=%t state=%+v", ok, st)
		}

		resp2, body2, err := get(t, srv.URL, map[string]string{"Range": "bytes=4096-8191"})
		if err != nil || resp2.StatusCode != http.StatusPartialContent || !bytes.Equal(body2, expected("A", 4096, 4096)) {
			t.Fatalf("follow-up range status=%d len=%d err=%v (must not be 409)", resp2.StatusCode, len(body2), err)
		}
	})

	t.Run("restartable direct-play client stops after first usable fallback", func(t *testing.T) {
		rels, order := makeReleases()
		h := newHarness(t, rels, order)
		for i, r := range rels {
			h.resolver.candidates[i].Size = r.Size
		}
		var nzbFetches atomic.Int32
		h.m.deps.FetchNZB = func(_ context.Context, r core.Release) ([]byte, error) {
			nzbFetches.Add(1)
			return []byte("nzb-" + r.ID), nil
		}

		caps := defaultCaps("plex-tv")
		caps.Protocol = "plex"
		ps, err := h.m.Prepare(context.Background(), owner, movieKey, caps)
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: true, AudioCopy: true})
		s := h.m.lookup(ps.ID)

		got, err := h.m.failoverWith(context.Background(), s, s.current(), 44*time.Second, failoverOpts{
			reason:         "source slower than playback",
			down:           true,
			sourceBps:      3_600_000, // 0.8 * 3.6 MB/s = 2.88 MB/s >= B1 (2.8 MB/s)
			sourceMeasured: true,
		})
		if !errors.Is(err, errRequireRemux) || got == nil || got.releaseID() != "B1" {
			t.Fatalf("restartable failoverWith = (%v, %v), want B1 with errRequireRemux", got, err)
		}

		h.engine.mu.Lock()
		opens := append([]string(nil), h.engine.opens...)
		h.engine.mu.Unlock()
		replacementOpens := len(opens) - 1
		if replacementOpens != 1 {
			t.Fatalf("opened %d replacements (%v), want 1 (no sweep)", replacementOpens, opens)
		}
		if nzbFetches.Load() != 1 {
			t.Fatalf("fetched %d alternate NZBs, want 1", nzbFetches.Load())
		}

		st, _ := h.m.Session(ps.ID)
		if st.Resolution.Release.ID != "B1" || !st.RequiresRemux || st.DownFailovers != 1 {
			t.Fatalf("restartable session state = %+v", st)
		}
	})
}
