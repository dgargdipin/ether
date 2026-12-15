package admin

import (
	"encoding/json"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

var pathParameter = regexp.MustCompile(`\{([^{}]+)\}`)

func appendMountedRoutes(dst []route.Route, prefix string, handler http.Handler) []route.Route {
	routes := route.Operations(handler)
	if len(routes) == 0 {
		return append(dst, route.Route{Method: "*", Pattern: prefix + "/"})
	}
	for _, rt := range routes {
		rt.Pattern = prefix + rt.Pattern
		dst = append(dst, rt)
	}
	return dst
}

func (h *Handler) handleOpenAPI(w http.ResponseWriter, r *http.Request) {
	if access, _ := RequestAccess(r.Context()); !access.Owner {
		w.Header().Set("WWW-Authenticate", `Bearer realm="ether-admin"`)
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in with an owner account")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(h.openAPI)
}

func buildOpenAPI(version string, routes []route.Route) []byte {
	// OpenAPI considers templates with different parameter names but the same
	// hierarchy to be the same path. The route identities retain the original
	// names and include aliases selected by dispatch (for example Studio drafts).
	slices.SortFunc(routes, func(a, b route.Route) int {
		if order := strings.Compare(a.Pattern, b.Pattern); order != 0 {
			return order
		}
		return strings.Compare(a.Method, b.Method)
	})
	paths := map[string]map[string]any{}
	templates := map[string]string{}
	mounts := map[string]bool{}
	for _, rt := range routes {
		switch rt.Method {
		case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "TRACE":
		default:
			mounts[rt.Pattern] = true
			continue
		}
		path := "/ether" + strings.ReplaceAll(strings.TrimSuffix(rt.Pattern, "{$}"), "...}", "}")
		if strings.HasSuffix(path, "/*") {
			path = strings.TrimSuffix(path, "*") + "{path}"
		}
		key := pathParameter.ReplaceAllString(path, "{}")
		if canonical, ok := templates[key]; ok {
			path = canonical
		} else {
			templates[key] = path
			paths[path] = map[string]any{}
		}
		method := strings.ToLower(rt.Method)
		if existing, ok := paths[path][method].(map[string]any); ok {
			ids := existing["x-ether-route-ids"].([]string)
			if id := rt.Method + " " + rt.Pattern; !slices.Contains(ids, id) {
				existing["x-ether-route-ids"] = append(ids, id)
			}
			continue
		}
		paths[path][method] = openAPIOperation(rt, path)
	}

	var undocumented []string
	for pattern := range mounts {
		if _, documented := paths["/ether"+pattern]; !documented {
			undocumented = append(undocumented, "/ether"+pattern)
		}
	}
	slices.Sort(undocumented)
	doc := map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title": "Ether Owner API", "version": version,
			"description": "Owner Console operations registered on this server. Routes may depend on enabled features. The registered operations below require owner credentials. Console writes also require X-Ether-Request: 1.",
		},
		"paths": paths,
		"security": []map[string][]string{
			{"etherAdminToken": {}}, {"bearerAuth": {}}, {"plexToken": {}},
		},
		"components": map[string]any{"securitySchemes": map[string]any{
			"etherAdminToken": map[string]string{"type": "apiKey", "in": "header", "name": "X-Ether-Admin-Token"},
			"bearerAuth":      map[string]string{"type": "http", "scheme": "bearer"},
			"plexToken":       map[string]string{"type": "apiKey", "in": "header", "name": "X-Plex-Token"},
		}},
		"x-ether-owner-api-tokens": map[string]any{
			"issue":       "https://github.com/braedonsaunders/ether/issues/1034",
			"description": "The scoped token design uses X-Ether-Admin-Token or Authorization: Bearer. Both scopes are allow-listed. A read token can call only approved read operations. A full token can also call approved write operations. The current document describes Console access and does not advertise scoped token access.",
			"scopes":      []string{"read", "full"},
		},
	}
	if len(undocumented) > 0 {
		doc["x-ether-route-mounts"] = undocumented
	}
	// All values above are JSON primitives, slices, and string-keyed maps.
	data, _ := json.Marshal(doc)
	return data
}

func openAPIOperation(rt route.Route, path string) map[string]any {
	parameters := make([]map[string]any, 0)
	for _, match := range pathParameter.FindAllStringSubmatch(path, -1) {
		parameters = append(parameters, map[string]any{
			"in": "path", "name": match[1], "required": true, "schema": map[string]string{"type": "string"},
		})
	}
	if rt.Method != http.MethodGet && rt.Method != http.MethodHead && rt.Method != http.MethodOptions {
		parameters = append(parameters, map[string]any{
			"in": "header", "name": "X-Ether-Request", "required": true,
			"schema": map[string]string{"type": "string", "const": "1", "default": "1"},
		})
	}
	operation := map[string]any{
		"operationId":       rt.Method + " " + path,
		"x-ether-route-ids": []string{rt.Method + " " + rt.Pattern},
		"responses": map[string]map[string]string{
			"2XX": {"description": "Success"},
			"401": {"description": "Owner sign-in required"},
			"403": {"description": "Access denied"},
		},
	}
	switch rt.Pattern {
	case "/api/config":
		if rt.Method == http.MethodGet {
			operation["summary"] = "Read saved settings with secrets masked"
			parameters = append(parameters, map[string]any{
				"in": "query", "name": "include",
				"description": "Request extra information. Repeat the parameter to request both options.",
				"schema": map[string]any{
					"type":  "array",
					"items": map[string]any{"type": "string", "enum": []string{"environment", "streamLimit"}},
				},
			})
		} else {
			operation["summary"] = "Save the configuration document"
		}
	case "/api/config/{section}":
		parameters[0]["schema"] = map[string]any{"type": "string", "enum": slices.Sorted(maps.Keys(configSections))}
		if rt.Method == http.MethodGet {
			operation["summary"] = "Read one settings section"
		} else {
			operation["summary"] = "Update one settings section"
			operation["description"] = "Omitted top-level settings keep their values. Arrays are replaced as a whole. Pass the saved mask to retain credentials with the same destination."
		}
	case "/api/openapi.json":
		operation["summary"] = "Download the OpenAPI document"
	}
	if len(parameters) > 0 {
		operation["parameters"] = parameters
	}
	return operation
}
