package plugins

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestContentIntegrationConfigurationVisibility(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()
	man := baseManifest()
	man.Ether.Kind = KindContent
	man.Ether.Capabilities = append(man.Ether.Capabilities, CapCatalogProvider)
	man.Ether.Contributes.MediaKinds = []MediaKindMeta{{
		Key: "records", Label: "Records", Library: KindLibraryDecl{Name: "Records"},
		Levels: []KindLevel{{Key: "album", Label: "Album", Playable: true}}, Sync: KindSyncDecl{Mode: KindSyncPush},
	}}
	man.Ether.Contributes.Integrations = []ContentIntegration{
		{Key: "public-list", Role: "catalog", Label: "Public list", Description: "Browse the public catalogue.", MediaKinds: []string{"records"}, DefaultEnabled: true},
		{Key: "vendor", Role: "enrichment", Label: "Vendor", Description: "Add artwork to titles.", MediaKinds: []string{"records"}, RequiredFields: []string{"token"}},
	}
	man.Ether.Contributes.Setup = &SetupMeta{Steps: []SetupStep{
		{Key: "connect", Label: "Connect", Fields: []string{"token"}},
		{Key: "other", Label: "Other", Fields: []string{"personal"}},
	}}
	man.Ether.Settings = json.RawMessage(`{"fields":[{"key":"token","label":"API key","kind":"secret"},{"key":"personal","label":"Other","kind":"text"}]}`)
	man.Ether.Permissions.Secrets = []string{"token"}
	raw, _ := json.Marshal(man)
	preview, err := env.m.PreviewInstall(ctx, Source{Kind: "studio", Manifest: raw, Files: map[string][]byte{"dist/plugin.js": []byte("// fixture")}})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := env.m.Install(ctx, preview, InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	check := func(wantConfigured bool) []ContentIntegrationStatus {
		t.Helper()
		statuses, err := env.m.ContentIntegrationStatuses(ctx, rec, "en")
		if err != nil || len(statuses) != 2 || !statuses[0].Enabled || statuses[1].Configured != wantConfigured ||
			statuses[1].Enabled != wantConfigured {
			t.Fatalf("status = %+v, %v", statuses, err)
		}
		return statuses
	}
	check(false)
	name, _ := contentEnvironment(rec.Manifest, "token")
	checkSettings := func(want bool) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/settings", nil)
		req.SetPathValue("id", rec.ID)
		w := httptest.NewRecorder()
		env.m.handleGetSettings(w, req)
		var reply struct {
			Settings                   map[string]any
			IntegrationSettingPresence map[string]bool
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &reply) != nil {
			t.Fatalf("settings status = %d, want valid JSON", w.Code)
		}
		if got, ok := reply.IntegrationSettingPresence["token"]; !ok || got != want {
			t.Fatalf("credential presence = %v, want %t", reply.IntegrationSettingPresence, want)
		}
		if _, ok := reply.Settings["token"]; ok || strings.Contains(w.Body.String(), "example-protected-token") ||
			strings.Contains(w.Body.String(), "example-setup-token") {
			t.Fatal("settings response leaked integration credentials")
		}
	}
	t.Setenv(name, "")
	checkSettings(false)
	t.Setenv(name, "example-protected-token")
	checkSettings(true)
	status := check(true)[1]
	if status.Locks["token"] != name || status.Values["token"] != savedSecret {
		t.Fatalf("credential was not locked and masked: %+v", status)
	}
	got, err := env.m.HostFor(rec.ID).SecretGet(ctx, "token")
	if err != nil || got != "example-protected-token" {
		t.Fatalf("runtime did not receive the configured credential, %v", err)
	}
	if redacted := env.m.RedactDiagnostic(ctx, rec.ID, "invalid example-protected-token"); strings.Contains(redacted, "example-protected-token") {
		t.Fatal("environment credential leaked to diagnostics")
	}
	settings, schema := publicPluginSettings(rec.Manifest, map[string]any{"token": savedSecret, "personal": "visible"}, man.Ether.Settings)
	if len(settings) != 1 || settings["personal"] != "visible" || strings.Contains(string(schema), `"token"`) {
		t.Fatalf("plugin settings include integration fields: %v %s", settings, schema)
	}
	t.Setenv(name, "")
	if _, err := env.m.ConfigureSetupStep(ctx, rec.ID, "connect", map[string]any{"token": "example-setup-token"}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.m.ConfigureSetupStep(ctx, rec.ID, "other", map[string]any{"token": "should-not-replace"}); err != nil {
		t.Fatal(err)
	}
	got, err = env.m.HostFor(rec.ID).SecretGet(ctx, "token")
	if err != nil || got != "example-setup-token" {
		t.Fatalf("the declared setup step did not persist its token, %v", err)
	}
	checkSettings(true)
	settings, _, err = env.m.GetSettings(ctx, rec.ID)
	if err != nil || settings["token"] != savedSecret {
		t.Fatalf("stored setup credential is not masked, %v", err)
	}

}

func TestViewJobNameIsLocal(t *testing.T) {
	for _, name := range []string{"", "../other", "a/b", "other?plugin=another", "other#fragment", "other%2Fjob"} {
		if validViewJobName(name) {
			t.Fatalf("invalid route accepted: %s", name)
		}
	}
	if !validViewJobName("prepare-catalogue-2") {
		t.Fatal("local job rejected")
	}
}

func TestViewJobRunsOnDemandWhilePlaybackIsBusy(t *testing.T) {
	env := newTestEnv(t)
	rec := env.installHello(t, "1.0.0")
	waiting := make(chan struct{})
	var atGate sync.Once
	env.m.deps.Busy = func() bool {
		atGate.Do(func() { close(waiting) })
		return true
	}
	path := "/ether/job/prepare-catalogue"
	env.fake.mu.Lock()
	env.fake.routes[path] = func(req Request) (Response, error) {
		if !req.Foreground {
			t.Error("viewer-demanded step was not foreground")
		}
		return Response{Status: 200, Body: json.RawMessage(`{"done":true}`)}, nil
	}
	env.fake.mu.Unlock()
	raw := json.RawMessage(`{"job":"/ether/job/prepare-catalogue"}`)
	job, err := env.m.startResolverJob(rec.ID, raw, nil, "")
	if err != nil || job == nil {
		t.Fatalf("schedule job: %v", err)
	}
	t.Cleanup(func() {
		job.cancel()
		<-job.done
	})
	select {
	case <-waiting:
	case <-job.done:
		t.Fatalf("catalogue job finished before reaching the background gate: %+v", job.snapshot())
	}
	env.m.QueueViewJob(rec.ID, raw)
	<-job.done
	if status := job.snapshot(); status.State != "done" || status.Attempts != 1 {
		t.Fatalf("unexpected promoted job: %+v", status)
	}
}
