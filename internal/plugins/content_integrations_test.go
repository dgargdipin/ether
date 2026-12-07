package plugins

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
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
	t.Setenv(name, "example-protected-token")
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
	env.m.deps.Busy = func() bool { return true }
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
	t.Cleanup(job.cancel)
	env.m.QueueViewJob(rec.ID, raw)
	select {
	case <-job.done:
	case <-time.After(3 * time.Second):
		t.Fatal("catalogue job did not leave the background gate")
	}
	if status := job.snapshot(); status.State != "done" || status.Attempts != 1 {
		t.Fatalf("unexpected promoted job: %+v", status)
	}
}
