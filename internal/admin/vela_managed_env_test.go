package admin_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/veladist"
)

func TestVelaActionsForbiddenWhenManagedByEnvironment(t *testing.T) {
	store := newStore(t, func(c *config.Config) { seededConfig(c); c.SetupComplete = true })
	m := veladist.New(t.TempDir(), "0.3.29", nil)
	m.SetManagedByEnvironment(config.ClientsDirEnv)

	h := admin.NewHandler(admin.Deps{
		Config:       store,
		IsOwnerToken: storedOwner(store),
		Vela:         m,
	})

	// Status reports managedByEnvironment.
	r := req("GET", "/ether/api/vela/status", "")
	r.Header.Set("X-Plex-Token", ownerToken)
	w := serve(h, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status: %d %s", w.Code, w.Body.String())
	}
	var st veladist.Status
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.ManagedByEnvironment || st.EnvironmentVariable != config.ClientsDirEnv {
		t.Fatalf("unexpected status: %+v", st)
	}

	// Mutating endpoints are refused server-side with 403 Forbidden.
	for _, action := range []string{"check", "install", "rollback"} {
		r := req("POST", "/ether/api/vela/"+action, "{}")
		r.Header.Set("X-Plex-Token", ownerToken)
		w := serve(h, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s: status %d, want 403 (%s)", action, w.Code, w.Body.String())
		}
		var errBody struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &errBody); err != nil {
			t.Fatal(err)
		}
		if errBody.Error.Code != "managed_by_environment" {
			t.Fatalf("%s: code = %q, want managed_by_environment", action, errBody.Error.Code)
		}
	}
}
