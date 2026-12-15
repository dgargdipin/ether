package admin

import (
	_ "embed"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/identity"
)

var ownerAPIReadRoutes = map[route.Route]bool{
	{Method: "GET", Pattern: "/api/status"}:               true,
	{Method: "GET", Pattern: "/api/status/{name}"}:        true,
	{Method: "GET", Pattern: "/api/llm/health"}:           true,
	{Method: "GET", Pattern: "/api/local-folders/health"}: true,
}

//go:embed owner_api_full_routes.txt
var ownerAPIFullOperations string

var ownerAPIFullRoutes = func() map[route.Route]bool {
	routes := make(map[route.Route]bool)
	for line := range strings.SplitSeq(ownerAPIFullOperations, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		method, pattern, ok := strings.Cut(line, " ")
		rt := route.Route{Method: method, Pattern: pattern}
		if !ok || method == "*" || !strings.HasPrefix(pattern, "/api/") || routes[rt] {
			panic("invalid owner API operation: " + line)
		}
		routes[rt] = true
	}
	return routes
}()

func ownerAPIRouteAllowed(r *http.Request, rt route.Route, scope string) bool {
	if rt.Pattern == "/api/status/{name}" {
		switch r.PathValue("name") {
		case "artwork", "cache", "catalog", "catalog-jobs", "clients", "database", "prefetch", "providers", "storage", "stream", "updates", "upload-budget", "widget":
			return rt.Method == http.MethodGet
		case "hwaccel", "indexers", "remote", "sessions":
			return rt.Method == http.MethodGet && scope == identity.ScopeFull
		default:
			return false
		}
	}
	if ownerAPIReadRoutes[rt] {
		return true
	}
	if scope != identity.ScopeFull || !ownerAPIFullRoutes[rt] {
		return false
	}
	switch rt.Pattern {
	case "/api/config/{section}":
		// The full configuration and credential-bearing sections stay in
		// the console. Transcode settings include an executable path.
		switch r.PathValue("section") {
		case "availability", "downloads", "extras", "personalize", "quality":
			return true
		case "transcode":
			return rt.Method == http.MethodGet
		default:
			return false
		}
	case "/api/plugins/":
		// Its ServeMux GET / is also the fallback for unmatched paths.
		return r.URL.Path == "/"
	}
	return true
}

func allowOwnerAPIRoute(w http.ResponseWriter, r *http.Request, rt route.Route) bool {
	access, _ := RequestAccess(r.Context())
	if ownerAPIRouteAllowed(r, rt, access.OwnerAPIScope) {
		return true
	}
	ownerAPIForbidden(w)
	return false
}
