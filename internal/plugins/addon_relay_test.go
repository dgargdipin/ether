package plugins

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAddonRelayUsesApprovedOrigin(t *testing.T) {
	m := newTestEnv(t).m
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/configure":
			http.Redirect(w, r, "/settings", http.StatusFound)
		case "/settings":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><head></head><body><img src="/logo.png"></body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	for _, tc := range []struct {
		lan  bool
		code int
	}{{false, http.StatusBadGateway}, {true, http.StatusOK}} {
		page, err := m.AddonLinkConfigPage(srv.URL+"/manifest.json", tc.lan)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		m.RelayHandler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/"+strings.TrimPrefix(page, RelayPublicPrefix), nil))
		if w.Code != tc.code {
			t.Errorf("local access %v returned %d, want %d", tc.lan, w.Code, tc.code)
		}
		if tc.lan && !strings.Contains(w.Body.String(), page+"logo.png") {
			t.Error("same-origin asset was not relayed")
		}
	}
}

func TestAddonRelayRewritesOnlyItsOrigin(t *testing.T) {
	const prefix = "/ether/api/addon-relay/fixture"
	const page = `<img src="https://addon.example:443/own.png"><img src="https://other.addon.example/other.png"><img src="https://addon.example:8443/port.png">`
	const want = `<img src="` + prefix + `/own.png"><img src="https://other.addon.example/other.png"><img src="https://addon.example:8443/port.png">`
	if got := string(relayRewrite([]byte(page), prefix, "https://addon.example")); got != want {
		t.Fatalf("unexpected rewritten page %s", got)
	}
}
