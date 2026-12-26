package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admins"
)

func TestMediUXConsoleRoutesAreOwnerOnly(t *testing.T) {
	a := setupTestApp(t, true)
	fullAccess := admins.Role{FullAccess: true}
	libraryManager := admins.Role{Permissions: []string{"library.manage"}}
	check := func(method, pattern string) {
		t.Helper()
		if got := admins.Permission(method, pattern); got != admins.OwnerOnly {
			t.Errorf("%s %s permission = %q, want %q", method, pattern, got, admins.OwnerOnly)
		}
		if fullAccess.Allows(method, pattern) || libraryManager.Allows(method, pattern) {
			t.Errorf("%s %s admits a delegated administrator", method, pattern)
		}
	}
	found := false
	for _, route := range a.adminRoutes.Routes() {
		if !strings.HasPrefix(route.Pattern, "/api/artwork/mediux/") {
			continue
		}
		found = true
		check(route.Method, route.Pattern)
		if route.Method == http.MethodGet {
			check(http.MethodHead, route.Pattern)
		}
	}
	if !found {
		t.Fatal("no MediUX console routes registered")
	}
}

func TestOverlayFontsConsoleRead(t *testing.T) {
	a := setupTestAppOwner(t)
	const path = "http://localhost/ether/api/discovery/overlays/fonts"
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			r := httptest.NewRequest(method, path, nil)
			r.RemoteAddr = "127.0.0.1:1000"
			w := httptest.NewRecorder()
			a.Handler().ServeHTTP(w, r)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("unauthenticated fonts: status %d, want 401", w.Code)
			}

			r = httptest.NewRequest(method, path, nil)
			r.RemoteAddr = "127.0.0.1:1000"
			r.Header.Set("X-Plex-Token", "test-owner")
			w = httptest.NewRecorder()
			a.Handler().ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("owner fonts: status %d, want 200", w.Code)
			}
			if method == http.MethodGet {
				var body struct{ Fonts []struct{ ID string } }
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Fonts) == 0 {
					t.Fatalf("owner fonts: %s, decode error %v", w.Body, err)
				}
			}
		})
	}
}

func TestRegisteredConsolePermissions(t *testing.T) {
	a := setupTestApp(t, true)
	for _, route := range a.adminRoutes.Routes() {
		if !strings.HasPrefix(route.Pattern, "/api/") {
			continue
		}
		p := admins.Permission(route.Method, route.Pattern)
		if p != admins.OwnerOnly && p != admins.ConsoleRead && !admins.Known(p) {
			t.Errorf("classify %s %s", route.Method, route.Pattern)
		}
		// Remote image reads submit their URL in a JSON body so it stays out
		// of the request path. They still use the console's auth and CSRF checks.
		remoteImageRead := route.Method == http.MethodPost && route.Pattern == "/api/image/remote"
		if route.Method != http.MethodGet && route.Method != http.MethodHead && !remoteImageRead && p == admins.ConsoleRead {
			t.Errorf("unrestricted write %s %s", route.Method, route.Pattern)
		}
	}
}

// The owner's Unblock (which makes the vault forget a rejected verdict, so
// that content may be downloaded again) is a source-management write: the owner and delegated admins with
// sources.manage may use it; read-only source access and other roles may
// not.
func TestUnblockNeedsSourceManagement(t *testing.T) {
	a := setupTestApp(t, true)
	var found bool
	for _, route := range a.adminRoutes.Routes() {
		if route.Method != http.MethodDelete || !strings.HasSuffix(route.Pattern, "/blocklist/{id}") {
			continue
		}
		found = true
		if p := admins.Permission(route.Method, route.Pattern); p != "sources.manage" {
			t.Fatalf("%s %s needs %q, want sources.manage", route.Method, route.Pattern, p)
		}
		for _, tc := range []struct {
			role admins.Role
			want bool
		}{
			{admins.Role{FullAccess: true}, true},
			{admins.Role{Permissions: []string{"sources.manage"}}, true},
			{admins.Role{Permissions: []string{"sources.view"}}, false},
			{admins.Role{Permissions: []string{"library.manage", "viewers.manage"}}, false},
			{admins.Role{}, false},
		} {
			if got := tc.role.Allows(route.Method, route.Pattern); got != tc.want {
				t.Errorf("role %+v: allowed %v, want %v", tc.role, got, tc.want)
			}
		}
	}
	if !found {
		t.Fatal("no Unblock route registered")
	}
}
