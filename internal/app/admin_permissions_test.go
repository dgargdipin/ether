package app

import (
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admins"
)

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
