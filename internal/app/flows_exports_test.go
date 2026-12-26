package app

import (
	"context"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFlowExportDownloads(t *testing.T) {
	a := setupTestAppOwner(t)
	sink := a.flowActionDeps().Exports
	for _, tc := range []struct{ name, body string }{
		{"fixture.csv", "title\nSample\n"},
		{"digest.html", "<p>Sample digest</p>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			artifact, err := sink.Save(context.Background(), tc.name, []byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if want := "/ether/api/flows/exports/" + tc.name; artifact.DownloadURL != want {
				t.Fatalf("export URL = %q, want %q", artifact.DownloadURL, want)
			}
			req := httptest.NewRequest(http.MethodGet, "http://localhost"+artifact.DownloadURL, nil)
			req.RemoteAddr = "127.0.0.1:1000"
			rec := httptest.NewRecorder()
			a.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("signed-out download: %d", rec.Code)
			}
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				w := doAdminAPI(t, a, method, strings.TrimPrefix(artifact.DownloadURL, "/ether"), "")
				disposition, params, err := mime.ParseMediaType(w.Header().Get("Content-Disposition"))
				if w.Code != http.StatusOK || err != nil || disposition != "attachment" || params["filename"] != tc.name ||
					w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Content-Type") != "application/octet-stream" ||
					!strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
					t.Fatalf("%s download: %d, %v, %v", method, w.Code, w.Header(), err)
				}
				want := tc.body
				if method == http.MethodHead {
					want = ""
				}
				if got := w.Body.String(); got != want {
					t.Errorf("%s body = %q, want %q", method, got, want)
				}
			}
		})
	}
	if w := doAdminAPI(t, a, http.MethodGet, "/api/flows/exports/missing.csv", ""); w.Code != http.StatusNotFound {
		t.Errorf("missing artifact: %d", w.Code)
	}
	if err := os.Symlink("fixture.csv", filepath.Join(a.flowExportsDir(), "alias.csv")); err != nil {
		t.Logf("symlinks unavailable: %v", err)
	} else if w := doAdminAPI(t, a, http.MethodGet, "/api/flows/exports/alias.csv", ""); w.Code != http.StatusNotFound {
		t.Errorf("non-regular artifact: %d", w.Code)
	}
}
