package app

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/clientlaunch"
)

func TestResolveLaunchProblem(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		status                int
		code, message         string
		wantCode, wantMessage string
	}{
		{"valid", 422, "setup_required", " Open\n settings.\x00 ", "setup_required", "Open settings."},
		{"invalid code", 409, "Setup Required", "Open settings.", "", ""},
		{"missing message", 409, "setup_required", "", "", ""},
		{"server error", 500, "setup_required", "Open settings.", "", ""},
		{"long message", 409, "setup_required", strings.Repeat("é", 600), "setup_required", strings.Repeat("é", 512)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{"error": map[string]string{"code": tc.code, "message": tc.message}})
			if err != nil {
				t.Fatal(err)
			}
			code, message := resolveLaunchProblem(plugins.Response{Status: tc.status, Body: body})
			if code != tc.wantCode || message != tc.wantMessage {
				t.Fatalf("got (%q, %q), want (%q, %q)", code, message, tc.wantCode, tc.wantMessage)
			}
		})
	}
}

func TestOpenLaunchBlobUsesAuthorizedLibrary(t *testing.T) {
	cache, err := blobcache.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	const library = "runtime-library"
	const asset = "assets/module.wasm"
	const payload = "fixture bytes"
	ref, err := cache.Namespace(library, blobcache.Quota{}).Put(t.Context(), "", strings.NewReader(payload), int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	a := &App{pluginsRT: &pluginRuntime{blobcache: cache}}
	plan := clientlaunch.Plan{Resources: map[string]clientlaunch.BlobSpec{
		asset: {Ref: ref.String(), MIME: "application/wasm"},
	}}
	if file, err := a.openLaunchResource(t.Context(), clientlaunch.Access{LibraryKey: "other-library"}, plan, asset); err == nil {
		file.Reader.Close()
		t.Fatal("opened a blob outside the authorized library")
	}
	file, err := a.openLaunchResource(t.Context(), clientlaunch.Access{LibraryKey: library}, plan, asset)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Reader.Close()
	digest, err := ref.Hash()
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(file.Reader)
	if err != nil || string(body) != payload || file.Digest != digest || file.MIME != "application/wasm" {
		t.Fatalf("unexpected blob: body %q, digest %q, MIME %q, error %v", body, file.Digest, file.MIME, err)
	}
}
