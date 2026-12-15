package plex

import (
	"net/http"
	"sort"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/go-chi/chi/v5"
)

// RouteInventory enumerates the same registration tree used by the server,
// without starting background workers or needing runtime dependencies.
func RouteInventory() frontend.RouteInventory {
	routes := make([]frontend.Route, 0)
	wildcard := make(map[string]bool)
	r := (&Server{}).routesWithWildcardObserver(func(pattern string) {
		wildcard[pattern] = true
		routes = append(routes, frontend.Route{Method: "*", Pattern: pattern})
	})
	_ = chi.Walk(r, func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		// chi.Walk expands a HandleFunc registration into every HTTP method.
		if !wildcard[pattern] {
			routes = append(routes, frontend.Route{Method: method, Pattern: pattern})
		}
		return nil
	})
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].Pattern == routes[j].Pattern {
			return routes[i].Method < routes[j].Method
		}
		return routes[i].Pattern < routes[j].Pattern
	})
	return frontend.RouteInventory{Available: true, Routes: routes}
}

// ReservedPaths reports the root namespaces in the Plex registration tree.
func (Frontend) ReservedPaths() []string {
	var paths []string
	for _, route := range RouteInventory().Routes {
		root := frontend.RouteRoot(route.Pattern)
		if root == transcodeRoot {
			for _, kind := range strings.Split(transcodeTypes, "|") {
				paths = append(paths, "/"+kind)
			}
			continue
		}
		paths = append(paths, root)
	}
	return paths
}
