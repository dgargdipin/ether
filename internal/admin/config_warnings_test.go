package admin_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
)

func TestSectionSaveWithStaleConfig(t *testing.T) {
	dir := t.TempDir()
	raw, err := os.ReadFile("../../testdata/config/stale-debridge.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: func(_ context.Context, token string) bool { return token == "fixture-plex-owner" }, PlexAuth: &fakePlex{}})
	request := func(method, path, body string, status int) string {
		t.Helper()
		r := req(method, "/ether/api"+path, body)
		r.Header.Set("X-Plex-Token", "fixture-plex-owner")
		res := serve(h, r)
		if res.Code != status {
			t.Fatalf("%s %s: %d: %s", method, path, res.Code, res.Body)
		}
		return res.Body.String()
	}

	field := "debrid.providers[0].baseUrl"
	item := `"item":"Old Debridge"`
	if body := request("GET", "/config/debrid", "", 200); !strings.Contains(body, field) || !strings.Contains(body, item) {
		t.Fatalf("missing section warning: %s", body)
	}
	if body := request("GET", "/dashboard", "", 200); !strings.Contains(body, field) || !strings.Contains(body, item) {
		t.Fatalf("missing dashboard warning: %s", body)
	}
	if body := request("PATCH", "/config/debrid", `{"cachedOnly":false}`, 400); !strings.Contains(body, field) || !strings.Contains(body, item) {
		t.Fatalf("missing validation field: %s", body)
	}
	request("PATCH", "/config/server", `{"friendlyName":"Recovered server","homeNetworks":["http://192.168.7.129:3400/"]}`, 200)
	var doc struct {
		Config map[string]json.RawMessage `json:"config"`
	}
	if err := json.Unmarshal([]byte(request("GET", "/config", "", 200)), &doc); err != nil {
		t.Fatal(err)
	}
	doc.Config["server"] = mustReplace(t, doc.Config["server"], "friendlyName", "Wizard server")
	full, err := json.Marshal(doc.Config)
	if err != nil {
		t.Fatal(err)
	}
	request("PUT", "/config", string(full), 200)
	request("POST", "/plex/pin", "{}", 200)
	request("POST", "/plex/pin/pin-1", "", 200)
	request("POST", "/plex/claim", "{}", 200)
	request("PUT", "/config/plex", `{"claimed":false}`, 200)
	got, err := config.Read(dir)
	if err == nil && (len(got.Server.HomeNetworks) != 1 || got.Server.HomeNetworks[0] != "192.168.7.129") {
		t.Fatalf("persisted home networks = %v", got.Server.HomeNetworks)
	}
	if err != nil || got.Server.FriendlyName != "Wizard server" || got.Plex.Claimed ||
		len(got.Debrid.Providers) != 1 || got.Debrid.Providers[0].BaseURL != "" {
		t.Fatalf("persisted state after unrelated writes: name=%q claimed=%v providers=%d error=%v",
			got.Server.FriendlyName, got.Plex.Claimed, len(got.Debrid.Providers), err)
	}
	request("PATCH", "/config/debrid", `{"providers":[{"id":"stale-debridge","kind":"debridge","enabled":true,"baseUrl":"https://debridge.example.com","apiKey":"replacement-fixture-key"}]}`, 200)
	if body := request("GET", "/dashboard", "", 200); strings.Contains(body, field) {
		t.Fatalf("warning survived the repair: %s", body)
	}
}
