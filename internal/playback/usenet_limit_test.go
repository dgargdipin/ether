package playback

import (
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type articlePlaybackSource struct{ core.MediaSource }

func (articlePlaybackSource) UsesUsenetReadCallback() bool { return true }

func TestCachedUsenetGenerationOnlyClaimsOnNetworkRead(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute)}, []string{"A"},
		func(h *harness, _ *Options) {
			h.resolver.candidates[0].NZBURL = "https://example.invalid/release"
			h.cfg.Usenet.Providers = []config.UsenetProvider{{Enabled: true, Connections: 8}}
		})
	m := h.m
	first := h.prepare(owner, movieKey, "first")
	if !m.lookup(first.ID).current().usesUsenet() {
		t.Fatal("test setup did not occupy the Usenet slot")
	}
	id := identity{userID: owner.ID, clientID: "cached", surface: "plex", key: movie2}
	s := newSession("cached", id, owner, defaultCaps("cached"), &core.Title{Key: movie2}, "", m.now())
	defer s.stopCancel()
	g := &generation{sess: s, src: articlePlaybackSource{first.Source}, res: first.Resolution}
	s.cur = g
	release, err := m.claimUsenetStream(t.Context(), s, g)
	if err != nil {
		t.Fatalf("cached generation refused: %v", err)
	}
	release()

	m.mu.Lock()
	m.sessions[s.id] = s
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.sessions, s.id)
		m.mu.Unlock()
	}()

	readCtx := m.withUsenetRead(t.Context(), g)
	if core.UsenetReadAheadAllowed(readCtx) {
		t.Fatal("speculative read-ahead can fetch articles before admission")
	}
	admit := core.UsenetRead(readCtx)
	var limit *core.ServerStreamLimitError
	if err := admit(t.Context()); !errors.As(err, &limit) || limit.Limit != 1 || limit.UsenetConnectionsPerStream != 8 {
		t.Fatalf("cache miss got %v, want automatic Usenet limit", err)
	}
	if g.usesUsenet() {
		t.Fatal("refused network read charged a slot")
	}
	m.Stop(first.ID)
	if err := admit(t.Context()); err != nil || !g.usesUsenet() || !m.SessionVisible(s.id) || !core.UsenetReadAheadAllowed(readCtx) {
		t.Fatalf("network use should occupy a visible slot once capacity is available: %v", err)
	}
}
