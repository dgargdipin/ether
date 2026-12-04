package admin_test

import (
	"encoding/json"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/tvdb"
)

func TestEnvironmentLocksPreserveSavedSettings(t *testing.T) {
	t.Setenv(tmdb.APIKeyEnv, "env-tmdb")
	t.Setenv(tvdb.APIKeyEnv, "env-tvdb")
	t.Setenv(config.TrustedProxiesEnv, "10.42.0.1")
	store := newStore(t, func(c *config.Config) {
		seededConfig(c)
		c.Catalog.TVDBKey = "saved-tvdb"
		c.Server.TrustedProxyCIDRs = []string{"192.168.0.1"}
	})
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store)})
	for _, tc := range []struct {
		section, field, variable string
		value                    any
	}{
		{"catalog", "tmdbKey", tmdb.APIKeyEnv, ""},
		{"catalog", "tvdbKey", tvdb.APIKeyEnv, "other"},
		{"server", "trustedProxyCIDRs", config.TrustedProxiesEnv, []string{"192.168.0.2"}},
	} {
		t.Run(tc.variable, func(t *testing.T) {
			patch, _ := json.Marshal(map[string]any{tc.field: tc.value})
			target := "/ether/api/config"
			assertLocked := func(method, path, body string) {
				t.Helper()
				rec := serve(h, req(method, path, body))
				var result struct {
					Error struct{ Fields []admin.FieldError }
				}
				decode(t, rec, &result)
				fields := result.Error.Fields
				if rec.Code != http.StatusBadRequest || len(fields) != 1 ||
					fields[0].Field != tc.section+"."+tc.field ||
					fields[0].Message != "set by environment ("+tc.variable+")" {
					t.Fatalf("expected field lock, got %d %s", rec.Code, rec.Body)
				}
			}
			assertLocked(http.MethodPatch, target+"/"+tc.section, string(patch))
			var env struct{ Config map[string]json.RawMessage }
			decode(t, serve(h, req(http.MethodGet, target, "")), &env)
			env.Config[tc.section] = mustReplace(t, env.Config[tc.section], tc.field, tc.value)
			body, _ := json.Marshal(env.Config)
			assertLocked(http.MethodPut, target, string(body))
		})
	}
	rec := serve(h, req(http.MethodPatch, "/ether/api/config/catalog", `{"minVotes":42,"tmdbDisabled":true}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("unrelated edits should work: %d %s", rec.Code, rec.Body)
	}
	got := store.Get()
	if got.Catalog.TMDBKey != "tmdb-key" || got.Catalog.TVDBKey != "saved-tvdb" ||
		len(got.Server.TrustedProxyCIDRs) != 1 || got.Server.TrustedProxyCIDRs[0] != "192.168.0.1" ||
		got.Catalog.MinVotes != 42 || !got.Catalog.TMDBDisabled {
		t.Fatal("saved fallbacks or editable settings changed unexpectedly")
	}
}

func TestOutboundEnvironmentLocksPreserveSavedSettings(t *testing.T) {
	for _, name := range []string{config.OutboundProxyEnv, config.OutboundProxyFileEnv, config.OutboundProxyRoutesEnv} {
		t.Setenv(name, "")
	}
	dir := t.TempDir()
	store, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Update(func(c *config.Config) error {
		seededConfig(c)
		c.Outbound = config.Outbound{Enabled: false, URL: "http://owner.example:8080", Debrid: true, Usenet: true}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.OutboundProxyEnv, "http://operator:secret@proxy.example:3128")
	t.Setenv(config.OutboundProxyRoutesEnv, "plextv")
	store, err = config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store)})
	effective := store.Get().Outbound
	if !effective.Enabled || effective.URL != "http://proxy.example:3128" || effective.Username != "operator" ||
		effective.Password != "secret" || !effective.PlexTV || effective.Debrid || effective.Usenet {
		t.Fatalf("effective outbound = %+v", effective)
	}
	var boot struct {
		Locked []string `json:"locked"`
	}
	decode(t, serve(h, req(http.MethodGet, "/ether/api/bootstrap", "")), &boot)
	for _, path := range []string{"outbound.enabled", "outbound.url", "outbound.plextv", "outbound.debrid", "outbound.usenet"} {
		if !slices.Contains(boot.Locked, path) {
			t.Fatalf("bootstrap omitted environment lock %q: %v", path, boot.Locked)
		}
	}

	for _, tc := range []struct{ body, variable string }{
		{`{"url":"http://other.example:8080"}`, config.OutboundProxyEnv},
		{`{"plextv":false}`, config.OutboundProxyRoutesEnv},
		{`{"debrid":true}`, config.OutboundProxyRoutesEnv},
	} {
		rec := serve(h, req(http.MethodPatch, "/ether/api/config/outbound", tc.body))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "set by environment ("+tc.variable+")") {
			t.Fatalf("environment edit accepted: %d %s", rec.Code, rec.Body)
		}
	}
	rec := serve(h, req(http.MethodPatch, "/ether/api/config/outbound", `{"bypass":["cache.internal"]}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("unlocked outbound edit rejected: %d %s", rec.Code, rec.Body)
	}
	got := store.Get().Outbound
	if !slices.Equal(got.Bypass, []string{"cache.internal"}) || got.URL != effective.URL || !got.PlexTV || got.Debrid {
		t.Fatalf("effective settings changed unexpectedly: %+v", got)
	}

	// Full section save from the console carries the redacted password while changing only bypass.
	var current struct {
		Config struct {
			Outbound map[string]any `json:"outbound"`
		} `json:"config"`
	}
	decode(t, serve(h, req(http.MethodGet, "/ether/api/config", "")), &current)
	current.Config.Outbound["bypass"] = []string{"cache.internal", "warp.internal"}
	payload, err := json.Marshal(current.Config.Outbound)
	if err != nil {
		t.Fatal(err)
	}
	rec = serve(h, req(http.MethodPatch, "/ether/api/config/outbound", string(payload)))
	if rec.Code != http.StatusOK {
		t.Fatalf("full console outbound save rejected: %d %s", rec.Code, rec.Body)
	}
	got = store.Get().Outbound
	if !slices.Equal(got.Bypass, []string{"cache.internal", "warp.internal"}) || got.Password != "secret" {
		t.Fatalf("full console save broke effective outbound: %+v", got)
	}

	// File-backed proxy lock reports ETHER_OUTBOUND_PROXY_FILE on edit rejection.
	secretFile := filepath.Join(t.TempDir(), "proxy")
	if err := os.WriteFile(secretFile, []byte("http://file-op:file-secret@file-proxy.example:3128\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.OutboundProxyEnv, "")
	t.Setenv(config.OutboundProxyFileEnv, secretFile)
	store, err = config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	h = admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store)})
	rec = serve(h, req(http.MethodPatch, "/ether/api/config/outbound", `{"url":"http://other.example:8080"}`))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "set by environment ("+config.OutboundProxyFileEnv+")") {
		t.Fatalf("file-backed proxy lock error = %d %s", rec.Code, rec.Body)
	}

	// Unsetting the env variables restores the owner-saved settings while keeping unlocked edits.
	for _, name := range []string{config.OutboundProxyEnv, config.OutboundProxyFileEnv, config.OutboundProxyRoutesEnv} {
		t.Setenv(name, "")
	}
	store, err = config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	restored := store.Get().Outbound
	if restored.Enabled || restored.URL != "http://owner.example:8080" || !restored.Debrid || !restored.Usenet || restored.PlexTV ||
		!slices.Equal(restored.Bypass, []string{"cache.internal", "warp.internal"}) {
		t.Fatalf("restored owner outbound = %+v", restored)
	}
}

func TestReleaseHealthEnvironmentLocks(t *testing.T) {
	t.Setenv(config.ReleaseBlocklistURLsEnv, "https://operator.example/list")
	t.Setenv(config.ReleaseHealthHubURLEnv, "http://operator-hub.internal")
	for _, disabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(disabled), func(t *testing.T) {
			if disabled {
				t.Setenv(operatorpolicy.DisableEnv, operatorpolicy.OwnerReleaseBlocklists)
			}
			store := newStore(t, seededConfig)
			h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store)})
			const path = "/ether/api/config/usenet"
			rec := serve(h, req(http.MethodGet, path, ""))
			var got struct {
				Environment struct {
					Feeds       []string `json:"operatorReleaseBlocklistUrls"`
					Hub         string   `json:"operatorReleaseHealthHubUrl"`
					FeedsLocked bool     `json:"releaseBlocklistUrls"`
					HubLocked   bool     `json:"releaseHealthHubUrl"`
				}
			}
			decode(t, rec, &got)
			env := got.Environment
			if !env.HubLocked || env.FeedsLocked != disabled || env.Hub != "http://operator-hub.internal" ||
				!slices.Equal(env.Feeds, []string{"https://operator.example/list"}) {
				t.Fatalf("incorrect operator settings: %s", rec.Body)
			}
			rec = serve(h, req(http.MethodPatch, path, `{"releaseHealth":{"hubUrl":"https://replace.example"}}`))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("environment hub could be changed: %d %s", rec.Code, rec.Body)
			}
			rec = serve(h, req(http.MethodPatch, path, `{"releaseHealth":{"blocklistUrls":["https://extra.example/list"]}}`))
			want := http.StatusOK
			if disabled {
				want = http.StatusBadRequest
			}
			if rec.Code != want {
				t.Fatalf("add owner feed: %d %s", rec.Code, rec.Body)
			}
			rec = serve(h, req(http.MethodPatch, path, `{"releaseHealth":{"lookup":true,"playEvents":true}}`))
			if rec.Code != http.StatusOK {
				t.Fatalf("opt-ins could not be set: %d %s", rec.Code, rec.Body)
			}
			effective, _ := store.UsenetReleaseHealth()
			wantURLs := []string{"https://operator.example/list"}
			if !disabled {
				wantURLs = append(wantURLs, "https://extra.example/list")
			}
			if !effective.Lookup || !effective.PlayEvents || effective.Report ||
				effective.HubURL != env.Hub || !slices.Equal(effective.BlocklistURLs, wantURLs) {
				t.Fatalf("unexpected effective config: %+v", effective)
			}
		})
	}
}

func TestReleaseHealthOperatorDefaultsPreserveOwnerChoices(t *testing.T) {
	t.Setenv(config.ReleaseHealthDefaultsEnv, " lookup, report, lookup, unrecognized ")
	store := newStore(t, func(c *config.Config) {
		seededConfig(c)
		// Legacy configurations could persist true and omitted false.
		c.Usenet.ReleaseHealth.PlayEvents = new(true)
	})
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store)})
	const path = "/ether/api/config/usenet"
	rec := serve(h, req(http.MethodGet, path, ""))
	var got struct {
		Value       config.Usenet
		Environment struct {
			Defaults *config.ReleaseHealthDefaults `json:"operatorReleaseHealthDefaults"`
		}
	}
	decode(t, rec, &got)
	if d := got.Environment.Defaults; d == nil || !d.Lookup || !d.Report || d.PlayEvents {
		t.Fatalf("unexpected operator defaults: %s", rec.Body)
	}
	if got.Value.ReleaseHealth.Lookup != nil || got.Value.ReleaseHealth.Report != nil {
		t.Fatalf("defaults should leave stored owner settings unset: %s", rec.Body)
	}
	effective, _ := store.UsenetReleaseHealth()
	if !effective.Lookup || !effective.Report || !effective.PlayEvents {
		t.Fatalf("expected operator defaults and legacy opt-in: %+v", effective)
	}
	for _, body := range []string{
		`{"releaseHealth":{"lookup":false,"playEvents":false}}`,
		`{"releaseHealth":{"blocklistUrls":["https://example.com/list"]}}`,
	} {
		rec = serve(h, req(http.MethodPatch, path, body))
		if rec.Code != http.StatusOK {
			t.Fatalf("save failed: %d %s", rec.Code, rec.Body)
		}
	}
	t.Setenv(config.ReleaseHealthDefaultsEnv, "lookup,report,playEvents")
	reopened, err := config.Open(filepath.Dir(store.Path()))
	if err != nil {
		t.Fatal(err)
	}
	effective, _ = reopened.UsenetReleaseHealth()
	if effective.Lookup || !effective.Report || effective.PlayEvents {
		t.Fatalf("owner choices did not survive reopening: %+v", effective)
	}
	t.Setenv(config.ReleaseHealthDefaultsEnv, "")
	effective, _ = reopened.UsenetReleaseHealth()
	if effective.Lookup || effective.Report || effective.PlayEvents {
		t.Fatalf("unset report should follow the changed default: %+v", effective)
	}
}

func TestOutboundRuleEditsAndMasking(t *testing.T) {
	const envSecret = "http://operator-user:operator-password@warp:8888"
	const ownerSecret = "socks5://owner-user:owner-password@broker:1080"
	t.Setenv(config.OutboundProxyRulesEnv, "plex.tv="+envSecret)
	dir := t.TempDir()
	store, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(c *config.Config) error { seededConfig(c); return nil }); err != nil {
		t.Fatal(err)
	}
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store)})
	call := func(method, path, body string, status int) string {
		t.Helper()
		rec := serve(h, req(method, "/ether/api"+path, body))
		if rec.Code != status {
			t.Fatalf("%s %s = %d %s", method, path, rec.Code, rec.Body)
		}
		result := rec.Body.String()
		for _, secret := range []string{"operator-password", "owner-password"} {
			if strings.Contains(result, secret) {
				t.Fatal("response included proxy credentials")
			}
		}
		return result
	}
	call(http.MethodPut, "/outbound/rules", `{"host":"plex.tv","remove":true}`, 400)
	call(http.MethodPut, "/outbound/rules", `{"host":".addon.example","proxy":"`+ownerSecret+`"}`, 200)
	got := call(http.MethodGet, "/config/outbound", "", 200)
	if !strings.Contains(got, "http://operator-user:%00@warp:8888") || !strings.Contains(got, "socks5://owner-user:%00@broker:1080") {
		t.Fatal("redacted addresses are missing")
	}
	got = call(http.MethodGet, "/outbound/connection?route=liveTV&host=one.addon.example", "", 200)
	if !strings.Contains(got, `"rule":".addon.example"`) || !strings.Contains(got, `"proxy":"socks5://broker:1080"`) {
		t.Fatalf("unexpected connection: %s", got)
	}
	call(http.MethodPut, "/outbound/rules", `{"host":".addon.example","previousHost":".addon.example","proxy":"socks5://owner-user:%00@broker:1080"}`, 200)
	call(http.MethodPut, "/outbound/rules", `{"host":".addon.example","previousHost":".addon.example","proxy":"socks5://xxxxx:xxxxx@broker:1080"}`, 200)
	call(http.MethodPut, "/outbound/rules", `{"host":"one.addon.example","previousHost":"one.addon.example","fromRule":".addon.example"}`, 200)
	call(http.MethodPut, "/outbound/rules", `{"host":"one.addon.example","proxy":"direct"}`, 400)
	call(http.MethodPatch, "/config/outbound", `{"liveTV":true}`, 200)
	t.Setenv(config.OutboundProxyRulesEnv, "")
	reopened, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	outbound := reopened.Get().Outbound
	if outbound.Rule("plex.tv").Proxy != "" || outbound.Rule(".addon.example").Proxy != ownerSecret ||
		outbound.Rule("one.addon.example").Proxy != ownerSecret {
		t.Fatal("effective rules did not persist and restore correctly")
	}
}
