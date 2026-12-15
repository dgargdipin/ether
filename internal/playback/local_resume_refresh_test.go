package playback

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestLocalPayloadMatchesRelease(t *testing.T) {
	rel := core.Release{ID: "local:abc", GUID: "local-file:7", Name: "Film.mkv", Protocol: "direct", Size: 1024}

	if !localPayloadMatchesRelease([]byte("ETHER-LOCAL/1\n{\"localRef\":\"local-file:7\",\"releaseId\":\"local:abc\"}"), rel) {
		t.Fatal("valid matching local payload returned false")
	}
	for name, bad := range map[string][]byte{
		"stale-arrRef":    []byte("ETHER-LOCAL/1\n{\"arrRef\":\"arr-file:radarr:603\",\"releaseId\":\"arr:old\"}"),
		"wrong-localRef":  []byte("ETHER-LOCAL/1\n{\"localRef\":\"local-file:9\",\"releaseId\":\"local:abc\"}"),
		"wrong-releaseId": []byte("ETHER-LOCAL/1\n{\"localRef\":\"local-file:7\",\"releaseId\":\"local:other\"}"),
		"strm-direct":     []byte("ETHER-DEBRID/1\n{\"link\":\"https://example.test/a.mkv\"}"),
		"corrupt-json":    []byte("ETHER-LOCAL/1\n{bad"),
	} {
		if localPayloadMatchesRelease(bad, rel) {
			t.Fatalf("%s unexpectedly matched", name)
		}
	}
}

func TestMigratedLocalResumePayloadRefreshesOnOpen(t *testing.T) {
	h := newHarness(t, nil, nil)
	rel := core.Release{
		ID: "local:7", GUID: "local-file:7", Name: "The Matrix (1999).mkv",
		Protocol: "direct", Size: 4096, TitleIDs: core.IDs{TMDB: 603},
	}
	title := &core.Title{Key: core.MovieKey(603), Type: core.TypeMovie, Title: "The Matrix", Year: 1999, IDs: core.IDs{TMDB: 603}}
	owner := core.User{ID: 1, IsOwner: true}
	s := newSession("local-refresh", identity{userID: owner.ID, key: title.Key}, &owner, defaultCaps("local-refresh"), title, "", h.clock.Now())
	defer s.stopCancel()
	defer s.sources.seal()

	// Stale pre-0.4 arrRef payload (still begins with ETHER-LOCAL/1\n) must trigger FetchNZB refresh.
	stale := []byte("ETHER-LOCAL/1\n{\"arrRef\":\"arr-file:radarr:603:0:0:deadbeef\",\"releaseId\":\"arr:old\"}")
	fetches := 0
	sentinel := errors.New("refreshed-via-fetch")
	h.m.deps.FetchNZB = func(_ context.Context, got core.Release) ([]byte, error) {
		fetches++
		if got.GUID != rel.GUID || got.ID != rel.ID {
			t.Fatalf("FetchNZB got %+v, want %+v", got, rel)
		}
		return nil, sentinel
	}
	_, err := h.m.openGeneration(t.Context(), s, &core.Resolution{Release: rel, NZB: stale}, nil)
	if !errors.Is(err, sentinel) || fetches != 1 {
		t.Fatalf("stale arrRef payload did not refresh via FetchNZB: fetches=%d err=%v", fetches, err)
	}

	// Matching native local-file payload must NOT re-fetch via FetchNZB.
	valid := []byte("ETHER-LOCAL/1\n{\"localRef\":\"local-file:7\",\"releaseId\":\"local:7\"}")
	fetches = 0
	_, _ = h.m.openGeneration(t.Context(), s, &core.Resolution{Release: rel, NZB: valid}, nil)
	if fetches != 0 {
		t.Fatalf("matching native local payload unnecessarily triggered FetchNZB %d times", fetches)
	}
}
