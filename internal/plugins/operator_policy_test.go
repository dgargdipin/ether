package plugins

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

func TestOperatorPolicyDisablesMarketplace(t *testing.T) {
	t.Setenv(operatorpolicy.DisableEnv, "plugins.marketplace")
	policy, _, err := operatorpolicy.Load()
	if err != nil {
		t.Fatal(err)
	}
	h := (&Manager{deps: Deps{OperatorPolicy: policy}}).Handler()
	for _, entry := range []struct{ method, path string }{
		{"GET", "/catalogue"}, {"POST", "/catalogue/refresh"}, {"POST", "/install/preview"}, {"POST", "/install"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(entry.method, entry.path, strings.NewReader(`{"kind":"catalogue","id":"sample"}`)))
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "operator_policy") {
			t.Errorf("%s %s: %d %s", entry.method, entry.path, rec.Code, rec.Body)
		}
	}
}

func TestOperatorPolicyBlocksInstalledAndNewCodePlugins(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	installed := env.installHello(t, "1.0.0")
	t.Setenv(operatorpolicy.DisableEnv, operatorpolicy.PluginCode)
	policy, _, err := operatorpolicy.Load()
	if err != nil {
		t.Fatal(err)
	}
	env.m.deps.OperatorPolicy = policy

	rec, err := env.m.Get(ctx, installed.ID)
	if err != nil || rec.Enabled {
		t.Fatalf("effective code plugin: %+v, %v", rec, err)
	}
	persisted, err := env.m.store.record(ctx, installed.ID)
	if err != nil || !persisted.Enabled {
		t.Fatalf("saved code plugin: %+v, %v", persisted, err)
	}
	h, err := env.m.HealthOf(ctx, installed.ID)
	if err != nil || h.Status != "disabled" || h.Reason != "operator_policy" {
		t.Fatalf("policy health: %+v, %v", h, err)
	}
	for _, err := range []error{
		env.m.SetEnabled(ctx, installed.ID, true),
		env.m.requireRuntimeAllowed(Manifest{Ether: &EtherBlock{Runtime: RuntimeDecl{Kind: "remote"}}}),
	} {
		if !errors.Is(err, operatorpolicy.ErrDisabled) {
			t.Errorf("code plugin should be blocked: %v", err)
		}
	}
	if _, err := env.m.runtimeFor(ctx, persisted); !errors.Is(err, operatorpolicy.ErrDisabled) {
		t.Errorf("runtime admission: %v", err)
	}
	src := Source{Kind: "studio", Manifest: helloManifest("1.1.0"), Files: helloFiles()}
	if _, err = env.m.PreviewInstall(ctx, src); !errors.Is(err, operatorpolicy.ErrDisabled) {
		t.Errorf("kit/preview admission: %v", err)
	}
	if err := env.m.requireRuntimeAllowed(Manifest{}); err != nil {
		t.Fatalf("plain Stremio add-on: %v", err)
	}
}
