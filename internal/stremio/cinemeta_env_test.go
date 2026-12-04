package stremio

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

func TestCinemetaURLEnvOverridesSpecialMapperAndKeepsSafefetchGuarded(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/cinemeta/meta/series/tt7654321.json" {
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, `{"meta":{"videos":[{"season":0,"episode":4,"name":"The Final Encore"}]}}`)
	}))
	defer srv.Close()

	// Operator-set ETHER_CINEMETA_URL may point at a loopback/in-cluster address.
	t.Setenv(CinemetaURLEnv, srv.URL+"/cinemeta/")
	mapper := NewSpecialMapper(egress.Client(egress.CapStremio, 3*time.Second), EffectiveCinemetaURL())
	ep, ok := mapper.LookupSpecial(context.Background(), core.SearchRequest{
		Type:         core.TypeEpisode,
		IDs:          core.IDs{IMDB: "tt7654321"},
		Title:        "Example Show",
		Season:       0,
		Episode:      1,
		EpisodeTitle: "The Final Encore",
	})
	if !ok || ep != 4 {
		t.Fatalf("LookupSpecial = (%d, %v), want (4, true)", ep, ok)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}

	// User-supplied URLs fetched through safefetch remain blocked on private/loopback addresses.
	guarded := (&safefetch.Guard{}).Client(egress.Client(egress.CapStremio, 3*time.Second))
	if _, err := FetchManifest(context.Background(), guarded, srv.URL+"/manifest.json"); err == nil {
		t.Fatal("user-supplied loopback URL should still be blocked by safefetch")
	}

	// Invalid env value falls back to default.
	t.Setenv(CinemetaURLEnv, "http://user:pass@cinemeta.invalid")
	if got := EffectiveCinemetaURL(); got != DefaultCinemetaURL {
		t.Fatalf("invalid fallback = %q, want %q", got, DefaultCinemetaURL)
	}
}
