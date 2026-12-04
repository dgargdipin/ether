package admin_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
)

func TestProxyHintReportsTrustedProxiesEnv(t *testing.T) {
	store := newStore(t, func(c *config.Config) { seededConfig(c); c.SetupComplete = true })
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store)})
	hint := func() (env *struct {
		Variable string   `json:"variable"`
		Entries  []string `json:"entries"`
	}) {
		r := req("GET", "/ether/api/server/proxy-hint", "")
		r.Header.Set("X-Plex-Token", ownerToken)
		w := serve(h, r)
		if w.Code != http.StatusOK {
			t.Fatal(w.Code, w.Body.String())
		}
		var body struct {
			Environment *struct {
				Variable string   `json:"variable"`
				Entries  []string `json:"entries"`
			} `json:"environment"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.Environment
	}

	t.Setenv(config.TrustedProxiesEnv, "")
	if env := hint(); env != nil {
		t.Fatalf("environment reported without the variable: %+v", env)
	}
	t.Setenv(config.TrustedProxiesEnv, "10.42.0.0/16, traefik, https://user:password@proxy.example")
	env := hint()
	if env == nil || env.Variable != "ETHER_TRUSTED_PROXIES" || !slices.Equal(env.Entries, []string{"10.42.0.0/16", "traefik"}) {
		t.Fatalf("environment not reported: %+v", env)
	}
}
