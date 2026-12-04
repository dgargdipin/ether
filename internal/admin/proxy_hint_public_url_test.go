package admin_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
)

func TestProxyHintReportsPublicURLEnv(t *testing.T) {
	store := newStore(t, func(c *config.Config) { seededConfig(c); c.SetupComplete = true })
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store)})
	hint := func() *struct {
		Variable string `json:"variable"`
		URL      string `json:"url"`
		Invalid  bool   `json:"invalid"`
	} {
		r := req("GET", "/ether/api/server/proxy-hint", "")
		r.Header.Set("X-Plex-Token", ownerToken)
		w := serve(h, r)
		if w.Code != http.StatusOK {
			t.Fatal(w.Code, w.Body.String())
		}
		var body struct {
			PublicURL *struct {
				Variable string `json:"variable"`
				URL      string `json:"url"`
				Invalid  bool   `json:"invalid"`
			} `json:"publicUrl"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.PublicURL
	}

	t.Setenv(config.PublicURLEnv, "")
	if got := hint(); got != nil {
		t.Fatalf("publicUrl reported without the variable: %+v", got)
	}
	t.Setenv(config.PublicURLEnv, "https://alice.example.com:443")
	if got := hint(); got == nil || got.Variable != "ETHER_PUBLIC_URL" || got.URL != "https://alice.example.com:443" || got.Invalid {
		t.Fatalf("publicUrl not reported: %+v", got)
	}
	t.Setenv(config.PublicURLEnv, "garbage")
	if got := hint(); got == nil || !got.Invalid || got.URL != "" {
		t.Fatalf("invalid publicUrl not reported: %+v", got)
	}
}
