package ratings

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestMDBListBaseURLEnvOverridesDefault(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/proxy/tmdb/show/42/" {
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"ratings":[{"source":"imdb","value":8.6}]}`))
	}))
	defer srv.Close()

	t.Setenv(config.MDBListBaseURLEnv, srv.URL+"/proxy/")
	s := New(db, Options{})
	if err := s.SaveSettings(ctx, Settings{Enabled: true, Provider: "mdblist", APIKey: "owner-key", CacheHours: 24}); err != nil {
		t.Fatal(err)
	}
	badges, err := s.Refresh(ctx, &core.Title{Key: core.ShowKey(42), Type: core.TypeShow, IDs: core.IDs{TMDB: 42}})
	if err != nil || len(badges) != 1 || badges[0].Value != 8.6 {
		t.Fatalf("Refresh via env override: badges=%v err=%v", badges, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}

	// Invalid value falls back to default.
	t.Setenv(config.MDBListBaseURLEnv, "not-a-url")
	sDefault := New(db, Options{})
	if sDefault.o.MDBListBaseURL != "https://api.mdblist.com" {
		t.Fatalf("invalid fallback = %q", sDefault.o.MDBListBaseURL)
	}
}
