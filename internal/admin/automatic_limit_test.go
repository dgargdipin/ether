package admin_test

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
)

func TestEncoderLimitSettingsKeepManualValuesAndEnvironmentLock(t *testing.T) {
	t.Setenv(config.MaxTranscodesEnv, "")
	store := newStore(t, seededConfig)
	handler := func(s *config.Store) *admin.Handler {
		return admin.NewHandler(admin.Deps{Config: s, IsOwnerToken: storedOwner(s)})
	}
	put := func(h *admin.Handler, limit int) int {
		r := req(http.MethodPut, "/ether/api/config/transcode", fmt.Sprintf(`{"maxTranscodes":%d}`, limit))
		r.Header.Set("X-Plex-Token", ownerToken)
		return serve(h, r).Code
	}
	dir := filepath.Dir(store.Path())
	for _, limit := range []int{config.AutomaticTranscodes, 2, 0, config.AutomaticTranscodes} {
		if code := put(handler(store), limit); code != http.StatusOK {
			t.Fatalf("save %d: HTTP %d", limit, code)
		}
		var err error
		store, err = config.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := store.Read().Transcode.MaxTranscodes; got != limit {
			t.Fatalf("reopened %d, want %d", got, limit)
		}
	}
	t.Setenv(config.MaxTranscodesEnv, "0")
	locked, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if locked.Read().Transcode.MaxTranscodes != 0 || put(handler(locked), 2) != http.StatusBadRequest {
		t.Fatal("settings PUT ignored the environment lock")
	}
	t.Setenv(config.MaxTranscodesEnv, "bad")
	if _, err := config.Open(dir); err == nil || !strings.Contains(err.Error(), config.MaxTranscodesEnv) {
		t.Fatalf("invalid environment override: %v", err)
	}
	t.Setenv(config.MaxTranscodesEnv, "")
	unlocked, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := unlocked.Read().Transcode.MaxTranscodes; got != config.AutomaticTranscodes {
		t.Fatalf("environment changed saved limit to %d", got)
	}
}
