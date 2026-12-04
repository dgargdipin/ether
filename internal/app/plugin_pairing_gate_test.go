package app

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// The pairing routes need an owner even while setup is open, whatever
// spelling of the path reaches the pairing handler.
func TestPluginPairingOwnerCheckWhileSetupOpen(t *testing.T) {
	a := setupTestApp(t, false)
	ctx := context.Background()
	const ownerToken = "pairing-owner"
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, ownerToken); err != nil {
		t.Fatal(err)
	}
	const id = "community.example.pairgate"
	raw := []byte(`{"id":"` + id + `","version":"1.0.0","name":"Pair gate","description":"Test plugin","ether":{"protocol":1,"kind":"extension","summary":"Test plugin","runtime":{"kind":"hosted","entry":"dist/plugin.js"}}}`)
	preview, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: raw, Files: map[string][]byte{"dist/plugin.js": []byte(`function handle(req) { return {status:200,body:{status:"ok"}}; }`)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginsRT.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
	serve := func(method, path, token string) (int, string) {
		r := httptest.NewRequest(method, "http://localhost/ether/api/plugins"+path, nil)
		r.RemoteAddr = "127.0.0.1:1024"
		r.Header.Set("X-Ether-Request", "1")
		if token != "" {
			r.Header.Set("X-Plex-Token", token)
		}
		w := httptest.NewRecorder()
		a.handler.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	const denied = "owner authentication required\n"
	for _, tc := range []struct {
		method, path string
		ownerCode    int
		ownerBody    string
	}{
		{"GET", "/" + id + "/pairings", 200, "{\"pairings\":[]}\n"},
		{"POST", "/" + id + "/pair", 409, "{\"error\":\"Conflict\"}\n"},
		{"DELETE", "/" + id + "/pairings/abc", 404, "{\"error\":\"Not Found\"}\n"},
	} {
		if code, body := serve(tc.method, tc.path, ""); code != 401 || body != denied {
			t.Errorf("%s %s without owner: %d %q", tc.method, tc.path, code, body)
		}
		if code, body := serve(tc.method, tc.path, ownerToken); code != tc.ownerCode || body != tc.ownerBody {
			t.Errorf("%s %s as owner: %d %q", tc.method, tc.path, code, body)
		}
		doubled := "/api/plugins" + tc.path
		if code, body := serve(tc.method, doubled, ""); code != 401 || body != denied {
			t.Errorf("%s %s without owner: %d %q", tc.method, doubled, code, body)
		}
	}
	// Other spellings answer as they always have: an escaped slash after the
	// mount is still gated (or reaches pairing's 404 for an empty id), and a
	// prefix repeated twice is not a pairing route at all.
	_, list := serve("GET", "/", "")
	for _, tc := range []struct {
		method, path, token string
		code                int
		body                string
	}{
		{"GET", "/%2F" + id + "/pairings", "", 401, denied},
		{"GET", "/%2F" + id + "/pairings", ownerToken, 200, list},
		{"GET", "/%2Fpairings", "", 404, "{\"error\":\"Not Found\"}\n"},
		{"DELETE", "/%2Fpairings", "", 404, "{\"error\":\"Not Found\"}\n"},
		{"GET", "/api/plugins/api/plugins/" + id + "/pairings", "", 200, list},
		{"POST", "/api/plugins/api/plugins/" + id + "/pair", "", 405, "Method Not Allowed\n"},
	} {
		if code, body := serve(tc.method, tc.path, tc.token); code != tc.code || body != tc.body {
			t.Errorf("%s %s owner=%v: %d %q", tc.method, tc.path, tc.token != "", code, body)
		}
	}
}
