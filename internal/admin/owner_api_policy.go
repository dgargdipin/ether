package admin

import (
	_ "embed"
	"net/http"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/identity"
)

const ownerAPISpecPath = "/api/openapi.json"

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

// ownerAPIParameterValues describes the path parameters that narrow token
// access. Both dispatch and the scoped OpenAPI documents use these values.
func ownerAPIParameterValues(rt route.Route, scope string) (string, []string) {
	switch rt.Pattern {
	case "/api/status/{name}":
		names := []string{"artwork", "cache", "catalog", "catalog-jobs", "clients", "database", "prefetch", "providers", "storage", "stream", "updates", "upload-budget", "widget"}
		if scope == identity.ScopeFull {
			names = append(names, "hwaccel", "indexers", "remote", "sessions")
		}
		return "name", names
	case "/api/config/{section}":
		// Transcode writes can change the executable path.
		sections := []string{"availability", "downloads", "extras", "personalize", "quality"}
		if rt.Method == http.MethodGet {
			sections = append(sections, "transcode")
		}
		return "section", sections
	default:
		return "", nil
	}
}

func ownerAPIOperationAllowed(rt route.Route, scope string) bool {
	if scope != identity.ScopeRead && scope != identity.ScopeFull {
		return false
	}
	// The reference is available to both scopes and shows only their operations.
	return rt == (route.Route{Method: http.MethodGet, Pattern: ownerAPISpecPath}) ||
		ownerAPIReadRoutes[rt] || (scope == identity.ScopeFull && ownerAPIFullRoutes[rt])
}

func ownerAPIRouteAllowed(r *http.Request, rt route.Route, scope string) bool {
	if !ownerAPIOperationAllowed(rt, scope) {
		return false
	}
	if name, values := ownerAPIParameterValues(rt, scope); name != "" {
		return slices.Contains(values, r.PathValue(name))
	}
	// The plugins mux also uses GET / as its unmatched-path fallback.
	return rt.Pattern != "/api/plugins/" || r.URL.Path == "/"
}

func allowOwnerAPIRoute(w http.ResponseWriter, r *http.Request, rt route.Route) bool {
	access, _ := RequestAccess(r.Context())
	if ownerAPIRouteAllowed(r, rt, access.OwnerAPIScope) {
		return true
	}
	ownerAPIForbidden(w)
	return false
}
