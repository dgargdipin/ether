package mediabrowser

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/webclient"
)

func TestJellyfinWebReadOnlyPreseededAndMissing(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	// 1. Pre-seeded read-only directory serves /web/ cleanly.
	preseeded := t.TempDir()
	verDir := filepath.Join(preseeded, webclient.Version)
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		t.Fatal(err)
	}
	indexHTML := `<html>preseeded-web<script src="main.jellyfin.bundle.js?build"></script><script src="runtime.bundle.js?build"></script></html>`
	if err := os.WriteFile(filepath.Join(verDir, "index.html"), []byte(indexHTML), 0o644); err != nil {
		t.Fatal(err)
	}
	marker := fmt.Sprintf("%s %s %d\n", webclient.Version, webclient.SHA256, webclient.Size)
	if err := os.WriteFile(filepath.Join(preseeded, "version-"+webclient.Version+".sha256"), []byte(marker), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(verDir, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(preseeded, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(preseeded, 0o755)
		_ = os.Chmod(verDir, 0o755)
	})
	inReady := webclient.New(preseeded, srv.Client())
	inReady.URL = srv.URL
	inReady.ReadOnly = true

	hReady := jellyfinRouter(t, inReady)
	w := httptest.NewRecorder()
	hReady.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/jellyfin/web/", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "preseeded-web") {
		t.Fatalf("preseeded /web/: %d %q", w.Code, w.Body.String())
	}

	// 2. Missing client in read-only directory reports missing-from-environment without downloading.
	empty := t.TempDir()
	if err := os.Chmod(empty, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(empty, 0o755) })
	inMissing := webclient.New(empty, srv.Client())
	inMissing.URL = srv.URL
	inMissing.ReadOnly = true

	hMissing := jellyfinRouter(t, inMissing)
	w = httptest.NewRecorder()
	hMissing.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/jellyfin/web/", nil))
	if got := w.Header().Get("X-Web-Client-Error"); got != "missing-from-environment" {
		t.Fatalf("X-Web-Client-Error = %q, want missing-from-environment", got)
	}
	if !strings.Contains(w.Body.String(), "ETHER_CLIENTS_DIR") {
		t.Fatalf("expected ETHER_CLIENTS_DIR note in body: %q", w.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP hits = %d, want 0", hits.Load())
	}
}

func TestDataDirPrefersCacheDirOverExternalClientsDir(t *testing.T) {
	inst := &instance{
		host: frontend.Host{
			CacheDir:   filepath.Join("/config", "cache", "frontends", "jellyfin"),
			ClientsDir: filepath.Join("/opt", "shared-clients"),
		},
	}
	if got, want := inst.dataDir(), filepath.Clean("/config"); got != want {
		t.Fatalf("dataDir() = %q, want %q", got, want)
	}
}
