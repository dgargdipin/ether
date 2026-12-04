package admin_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

func TestOperatorPolicyBootstrapAndSetup(t *testing.T) {
	t.Setenv(operatorpolicy.DisableEnv, "updates,downloads,frontend:dlna,video-encode,plugins.code,livetv")
	t.Setenv(operatorpolicy.SetupPresetsEnv, "")
	t.Setenv(operatorpolicy.DebridKindsEnv, "torbox")
	cfg := newStore(t, nil)
	h := admin.NewHandler(admin.Deps{Config: cfg, Frontends: &frontendsFake{}})
	rec := serve(h, req("GET", "/api/bootstrap", ""))
	var boot struct {
		Capabilities                      map[string]bool
		Locked, SetupPresets, DebridKinds []string
	}
	decode(t, rec, &boot)
	for _, key := range []string{"updates", "downloads", "frontend:dlna", "video-encode", "plugins.code", "livetv"} {
		if value, ok := boot.Capabilities[key]; !ok || value {
			t.Fatalf("bootstrap capability %q: %s", key, rec.Body)
		}
	}
	for _, field := range []string{"downloads.enabled", "updates.enabled", "frontends.dlna.enabled", "liveTV.offerToApps", "transcode.videoTranscoding"} {
		if !slices.Contains(boot.Locked, field) {
			t.Fatalf("bootstrap omitted lock %q", field)
		}
	}
	if boot.SetupPresets == nil || len(boot.SetupPresets) != 0 || !slices.Equal(boot.DebridKinds, []string{"torbox"}) || cfg.OperatorPolicy().AllowsDebridKind("realdebrid") {
		t.Fatalf("bootstrap allowlists: %s", rec.Body)
	}
	for _, request := range []*http.Request{
		req("GET", "/api/setup/presets/torrentio", ""),
		req("PUT", "/api/frontends/dlna/enabled", `{"enabled":true}`),
	} {
		rec := serve(h, request)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "operator_policy") {
			t.Fatalf("%s %s: %d %s", request.Method, request.URL, rec.Code, rec.Body)
		}
	}
}

func TestOperatorPolicySettingsAPI(t *testing.T) {
	t.Setenv(operatorpolicy.DisableEnv, "cache.persistent,downloads,external-commands")
	cfg := newStore(t, nil)
	h := admin.NewHandler(admin.Deps{Config: cfg})
	for section, body := range map[string]string{
		"cache":     `{"storage":"shared"}`,
		"downloads": `{"enabled":true}`,
		"extras":    `{"resolverCommand":"custom-tool"}`,
		"transcode": `{"ffprobePath":"custom-probe"}`,
	} {
		rec := serve(h, req("PATCH", "/api/config/"+section, body))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "fixed by operator policy") {
			t.Errorf("%s: %d %s", section, rec.Code, rec.Body)
		}
	}
	rec := serve(h, req("PATCH", "/api/config/server", `{"friendlyName":"Household"}`))
	if rec.Code != http.StatusOK || cfg.Read().Server.FriendlyName != "Household" {
		t.Fatalf("unlocked save: %d %s", rec.Code, rec.Body)
	}
}
