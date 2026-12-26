package plugins

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func buildTestEtherPkg(t *testing.T, id, version string, network []string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	man := map[string]any{
		"id":          id,
		"name":        "File Update Test",
		"version":     version,
		"description": "Test plugin for in-place file update.",
		"ether": map[string]any{
			"protocol": 1,
			"kind":     "extension",
			"summary":  "Test plugin for in-place file update.",
			"runtime":  map[string]any{"kind": "hosted", "entry": "plugin.js"},
			"permissions": map[string]any{
				"network": network,
			},
			"settings": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"note": map[string]any{"type": "string", "title": "Note"},
				},
			},
		},
	}
	manBytes, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	fw, err := zw.Create("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(manBytes); err != nil {
		t.Fatal(err)
	}
	cw, err := zw.Create("plugin.js")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cw.Write([]byte(`export function handle() { return { status: 200, body: { ok: true } }; }`)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUpdateFromPackageInPlace(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	m := env.m
	h := m.Handler()

	const id = "org.example.file-update"
	pkgV1 := buildTestEtherPkg(t, id, "1.0.0", []string{"example.com"})
	prev, err := m.PreviewInstall(ctx, Source{Kind: "pkg", Pkg: pkgV1})
	if err != nil {
		t.Fatalf("preview v1: %v", err)
	}
	if _, err := m.Install(ctx, prev, InstallOptions{
		Grants:   Grants{Viewers: []int64{42}},
		Settings: map[string]any{"note": "keep-me"},
	}); err != nil {
		t.Fatalf("install v1: %v", err)
	}

	// 1. Mismatched plugin ID is rejected with 400.
	wrongID := buildTestEtherPkg(t, "org.example.other", "1.1.0", []string{"example.com"})
	req := httptest.NewRequest(http.MethodPost, "/"+id+"/update", bytes.NewReader(wrongID))
	req.Header.Set("Content-Type", "application/octet-stream")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("mismatched ID status=%d want 400 body=%s", rec.Code, rec.Body.String())
	}

	// 2. Older SemVer downgrade is rejected.
	older := buildTestEtherPkg(t, id, "0.9.0", []string{"example.com"})
	req = httptest.NewRequest(http.MethodPost, "/"+id+"/update", bytes.NewReader(older))
	req.Header.Set("Content-Type", "application/octet-stream")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatalf("downgrade unexpectedly succeeded: %s", rec.Body.String())
	}

	// 3. In-place multipart update to 1.1.0 preserves settings, grants, and sets PrevVersion.
	pkgV2 := buildTestEtherPkg(t, id, "1.1.0", []string{"example.com"})
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("package", "file-update.etherpkg")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(pkgV2); err != nil {
		t.Fatal(err)
	}
	if err := mw.WriteField("options", `{}`); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodPost, "/"+id+"/update", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("update v2 status=%d body=%s", rec.Code, rec.Body.String())
	}
	var sum Summary
	if err := json.Unmarshal(rec.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Version != "1.1.0" || sum.PrevVersion != "1.0.0" {
		t.Fatalf("summary version=%q prev=%q, want 1.1.0 / 1.0.0", sum.Version, sum.PrevVersion)
	}
	gotSettings, err := m.store.settings(ctx, id)
	if err != nil || gotSettings.Settings["note"] != "keep-me" {
		t.Fatalf("settings lost on update: %v err=%v", gotSettings, err)
	}
	gotGrants, err := m.store.grants(ctx, id)
	if err != nil || len(gotGrants.Viewers) != 1 || gotGrants.Viewers[0] != 42 {
		t.Fatalf("grants lost on update: %+v err=%v", gotGrants, err)
	}

	// A failed same-version update must keep the current bundle and runtime.
	current, err := m.store.record(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := m.runtimeFor(ctx, current)
	if err != nil {
		t.Fatal(err)
	}
	db := m.store.db
	createTrigger := `CREATE TRIGGER fail_file_update BEFORE UPDATE ON plugins_installed
		WHEN NEW.manifest <> OLD.manifest BEGIN SELECT RAISE(ABORT, 'failed to save plugin'); END`
	dropTrigger := `DROP TRIGGER fail_file_update`
	if store.DialectOf(db) == store.Postgres {
		if _, err := db.ExecContext(ctx, `CREATE FUNCTION fail_file_update_fn() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'failed to save plugin'; END;
		$$`); err != nil {
			t.Fatal(err)
		}
		createTrigger = `CREATE TRIGGER fail_file_update BEFORE UPDATE ON plugins_installed
			FOR EACH ROW WHEN (NEW.manifest <> OLD.manifest) EXECUTE FUNCTION fail_file_update_fn()`
		dropTrigger += ` ON plugins_installed`
	}
	if _, err := db.ExecContext(ctx, createTrigger); err != nil {
		t.Fatal(err)
	}
	replacement := buildTestEtherPkg(t, id, "1.1.0", []string{})
	if _, err := m.UpdateFromPackage(ctx, id, replacement, InstallOptions{}); err == nil || !strings.Contains(err.Error(), "failed to save plugin") {
		t.Fatalf("expected the trigger to reject the update, got %v", err)
	}
	if got, _ := m.store.file(ctx, id, current.Version, "manifest.json"); !bytes.Equal(got, current.ManifestRaw) {
		t.Fatal("failed install replaced the active bundle")
	}
	if got, err := m.runtimeFor(ctx, current); err != nil || got != runtime {
		t.Fatalf("failed install displaced the active runtime: %v", err)
	}
	if _, err := db.ExecContext(ctx, dropTrigger); err != nil {
		t.Fatal(err)
	}

	// 4. Permission increase requires explicit acceptAddedPermissions.
	pkgV3 := buildTestEtherPkg(t, id, "1.2.0", []string{"example.com", "api.example.org"})
	req = httptest.NewRequest(http.MethodPost, "/"+id+"/update", bytes.NewReader(pkgV3))
	req.Header.Set("Content-Type", "application/octet-stream")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatalf("permission increase unexpectedly succeeded without approval")
	}
	var denial struct {
		Error struct{ Confirmation string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &denial); err != nil || denial.Error.Confirmation == "" {
		t.Fatalf("missing permission confirmation: %s (%v)", rec.Body.String(), err)
	}
	var body3 bytes.Buffer
	mw3 := multipart.NewWriter(&body3)
	part3, _ := mw3.CreateFormFile("package", "file-update-1.2.0.etherpkg")
	_, _ = part3.Write(pkgV3)
	_ = mw3.WriteField("options", `{"acceptAddedPermissions":true,"permissionConfirmation":"`+denial.Error.Confirmation+`"}`)
	_ = mw3.Close()
	req = httptest.NewRequest(http.MethodPost, "/"+id+"/update", &body3)
	req.Header.Set("Content-Type", mw3.FormDataContentType())
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("approved v3 update status=%d body=%s", rec.Code, rec.Body.String())
	}
}

type fileUpdateCatalogue struct {
	http.Handler
	artifact CatalogueArtifact
}

func (c fileUpdateCatalogue) Resolve(_ context.Context, _ string, version string) (CatalogueArtifact, error) {
	if version != "" && version != c.artifact.Version {
		return CatalogueArtifact{}, ErrCatalogueVersionNotFound
	}
	return c.artifact, nil
}

func TestFileUpdateKeepsCatalogueVerification(t *testing.T) {
	env := newTestEnv(t)
	m, ctx := env.m, context.Background()
	const id = "org.example.verified-file-update"
	v1 := buildTestEtherPkg(t, id, "1.0.0", nil)
	v2 := buildTestEtherPkg(t, id, "1.1.0", nil)
	cat := fileUpdateCatalogue{artifact: CatalogueArtifact{
		ID: id, Version: "1.0.0", Kind: "extension", URL: "https://example.com/plugin.etherpkg", SHA256: digestOf(v1),
	}}
	m.SetCatalogue(cat)
	p, err := m.PreviewInstall(ctx, Source{Kind: "catalogue", ID: id, Version: "1.0.0", Pkg: v1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Install(ctx, p, InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	cat.artifact.Version, cat.artifact.SHA256 = "1.1.0", digestOf(v2)
	m.SetCatalogue(cat)
	other := buildTestEtherPkg(t, id, "1.1.0", []string{"example.com"})
	if _, err := m.UpdateFromPackage(ctx, id, other, InstallOptions{}); !errors.Is(err, ErrMarketplaceFileUpdate) {
		t.Fatalf("expected Marketplace file update refusal, got %v", err)
	}
	unlisted := buildTestEtherPkg(t, id, "1.2.0", nil)
	if _, err := m.UpdateFromPackage(ctx, id, unlisted, InstallOptions{}); !errors.Is(err, ErrMarketplaceFileUpdate) {
		t.Fatalf("expected Marketplace refusal for an unlisted version, got %v", err)
	}
	r, err := m.UpdateFromPackage(ctx, id, v2, InstallOptions{})
	if err != nil || !r.Verified || r.SourceKind != "catalogue" || r.Version != "1.1.0" {
		t.Fatalf("signed update metadata: %+v, %v", r, err)
	}
}
