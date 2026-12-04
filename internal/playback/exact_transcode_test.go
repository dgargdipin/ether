package playback

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type discFallbackResolver struct {
	core.Resolver
	preferredOnly bool
}

func (r *discFallbackResolver) Resolve(_ context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	r.preferredOnly = req.PreferredOnly
	if req.PreferredOnly {
		return nil, core.ErrNotAvailable
	}
	// This is the real resolver's behaviour after the selected disc's health
	// check times out: it admits the best ordinary video instead. Exact source
	// validation then turns that fallback into ErrSourceChanged.
	return &core.Resolution{
		Title: req.Title.Key, Release: core.Release{ID: "ordinary"},
		NZB: []byte("nzb-ordinary"), ResolvedAt: time.Now(),
	}, nil
}

func TestExactDiscDoesNotResolveOrdinaryFallback(t *testing.T) {
	h := newHarness(t,
		[]*fakeRelease{mkv("disc", 20000, time.Minute), mkv("ordinary", 10000, time.Minute)},
		[]string{"disc", "ordinary"},
	)
	resolver := &discFallbackResolver{Resolver: h.m.deps.Resolver}
	h.m.deps.Resolver = resolver
	caps := defaultCaps("disc-menu")
	caps.Protocol = "vela"
	_, err := h.m.PrepareSurface(core.WithDiscNavigation(t.Context()), owner, movieKey, caps, "disc", true)
	if !errors.Is(err, core.ErrNotAvailable) || errors.Is(err, core.ErrSourceChanged) {
		t.Fatalf("PrepareSurface error = %v, want candidate-local ErrNotAvailable", err)
	}
	if !resolver.preferredOnly {
		t.Fatal("exact disc resolve admitted an ordinary fallback")
	}
}

func TestExactOrdinaryPlaybackDoesNotResolveDifferentRelease(t *testing.T) {
	h := newHarness(t,
		[]*fakeRelease{mkv("disc", 20000, time.Minute), mkv("ordinary", 10000, time.Minute)},
		[]string{"disc", "ordinary"},
	)
	resolver := &discFallbackResolver{Resolver: h.m.deps.Resolver}
	h.m.deps.Resolver = resolver
	caps := defaultCaps("ordinary-exact")
	caps.Protocol = "vela"
	_, err := h.m.PrepareSurface(t.Context(), owner, movieKey, caps, "disc", true)
	if !errors.Is(err, core.ErrNotAvailable) || errors.Is(err, core.ErrSourceChanged) {
		t.Fatalf("PrepareSurface error = %v, want candidate-local ErrNotAvailable", err)
	}
	if !resolver.preferredOnly {
		t.Fatal("exact ordinary playback allowed resolver fallback")
	}
}

func TestSelectedSourceServesAcrossSurfaces(t *testing.T) {
	for _, tc := range []struct {
		name, protocol string
		exact          bool
	}{
		{"exact jellyfin", "jellyfin", true},
		{"nonexact jellyfin", "jellyfin", false},
		{"exact plex", "plex", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("alternate", 10000, time.Minute), mkv("selected", 20000, time.Minute)}, []string{"alternate", "selected"})
			caps := defaultCaps(tc.name)
			caps.Protocol = core.Protocol(tc.protocol)
			caps.Profiles = &core.ClientCapabilityProfiles{Transcoding: []core.ClientTranscodeProfile{{MediaType: "video", VideoCodecs: []string{"h264"}}}}
			ps, err := h.m.PrepareSurface(context.Background(), owner, movieKey, caps, "selected", tc.exact)
			if err != nil || ps == nil || ps.Resolution.Release.ID != "selected" {
				t.Fatalf("selected session %+v: %v", ps, err)
			}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("GET", "/", nil)
			req.Header.Set("Range", "bytes=0-63")
			h.m.ServeRange(rec, req, ps.ID)
			if rec.Code != 206 || !bytes.Equal(rec.Body.Bytes(), expected("selected", 0, 64)) {
				t.Fatalf("selected source bytes: status %d, body %x", rec.Code, rec.Body.Bytes())
			}
		})
	}
}
