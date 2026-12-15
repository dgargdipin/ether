package playback

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
)

type ownerPinResolver struct {
	core.Resolver
	id string
}

func (r ownerPinResolver) PinnedReleaseID(core.ResolveRequest) string { return r.id }

// Cached alternatives were selected before the pin. Neither sequential nor
// raced failover may fetch them, and the shared open boundary rejects them too.
func TestOwnerPinPreventsCachedSourceSubstitution(t *testing.T) {
	h := newHarness(t, nil, []string{"A"})
	h.m.deps.Resolver = ownerPinResolver{Resolver: h.resolver, id: "A"}
	s := &session{title: h.catalog.titles[movieKey], caps: defaultCaps("pin")}
	fetched := 0
	h.m.deps.FetchNZB = func(context.Context, core.Release) ([]byte, error) {
		fetched++
		return []byte("payload"), nil
	}
	wrong := core.Release{ID: "B"}
	res, err := h.m.nextResolution(t.Context(), s, nil, []core.Release{wrong})
	if err != nil || res == nil || res.Release.ID != "A" || fetched != 0 {
		t.Fatalf("sequential substituted cached release: %+v %v fetches=%d", res, err, fetched)
	}
	g, _, err := h.m.raceAlternates(t.Context(), s, nil, []core.Release{wrong}, nil, 2, nil, nil)
	if err != nil || g != nil || fetched != 0 {
		t.Fatalf("raced a cached release: %v fetches=%d", err, fetched)
	}
	_, err = h.m.openGeneration(t.Context(), s, &core.Resolution{Release: wrong}, nil)
	if !errors.Is(err, core.ErrNotAvailable) || h.engine.openCount() != 0 {
		t.Fatalf("cached source reached engine: %v opens=%d", err, h.engine.openCount())
	}
}

// Under "Always Usenet" the resolver never picks a non-Usenet release, so a
// strict pin on one must not make playback refuse the Usenet release it chose.
func TestOwnerPinSkippedByAlwaysUsenetAllowsUsenetRelease(t *testing.T) {
	for _, always := range []bool{true, false} {
		h := newHarness(t, nil, []string{"A"})
		db, err := store.OpenMemory(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		cfg := config.Defaults(t.TempDir())
		cfg.Resolver.SourcePreference = resolver.PreferUsenet
		cfg.Resolver.SourceAlwaysFirst = always
		svc := resolver.New(nil, nil, db, cfg, resolver.Options{})
		t.Cleanup(func() { svc.Close() })
		torrent := core.Release{ID: "torrent", Name: "Release.torrent", Protocol: core.ProtocolTorrent}
		if _, err := svc.Pin(t.Context(), movieKey, "", torrent, ""); err != nil {
			t.Fatal(err)
		}
		h.m.deps.Resolver = realPinResolver{fakeResolver: h.resolver, pins: svc}
		req := core.ResolveRequest{Title: h.catalog.titles[movieKey], Client: defaultCaps("pin")}
		if got := h.m.ownerPinAllowsRequest(req, "usenet-release"); got != always {
			t.Fatalf("alwaysUsenet=%v: usenet release allowed = %v, want %v", always, got, always)
		}
		if !h.m.ownerPinAllowsRequest(req, "torrent") && !always {
			t.Fatalf("usenet first: the pinned release must stay allowed")
		}
		if !always {
			continue
		}
		h.m.SetConfig(cfg)
		h.m.deps.FetchNZB = func(_ context.Context, r core.Release) ([]byte, error) {
			t.Fatalf("unexpected fetch of %s", r.ID)
			return nil, nil
		}
		backup := core.Release{ID: "usenet-release", Protocol: core.ProtocolUsenet}
		ctx := context.WithValue(t.Context(), verifiedAlternatesKey{}, map[string][]byte{backup.ID: []byte("verified")})
		s := &session{title: req.Title, caps: req.Client}
		res, err := h.m.nextResolution(ctx, s, []string{"failed-usenet"}, []core.Release{torrent, backup})
		if err != nil || res == nil || res.Release.ID != backup.ID || string(res.NZB) != "verified" {
			t.Fatalf("expected the verified Usenet backup: %+v %v", res, err)
		}
	}
}
