package app

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

// adminDispatchHandlers names, for every route a console Switch can select,
// the handler that must serve it. Names are the Go functions behind the
// handlers, written from the dispatch code rather than generated.
var adminDispatchHandlers = map[string]string{
	"GET /api/flows/":                                        "admin.(*FlowsAPI).handleListFlows",
	"POST /api/flows/":                                       "admin.(*FlowsAPI).handleCreateFlow",
	"* /api/flows/":                                          "admin.flowsMethodNotAllowed.func1",
	"POST /api/flows/validate":                               "admin.(*FlowsAPI).handleValidate",
	"* /api/flows/validate":                                  "admin.flowsMethodNotAllowed.func1",
	"POST /api/flows/template-preview":                       "admin.(*FlowsAPI).handleTemplatePreview",
	"* /api/flows/template-preview":                          "admin.flowsMethodNotAllowed.func1",
	"POST /api/flows/test":                                   "admin.(*FlowsAPI).handleTestDraft",
	"* /api/flows/test":                                      "admin.flowsMethodNotAllowed.func1",
	"POST /api/flows/describe":                               "admin.(*FlowsAPI).handleDescribeFlow",
	"* /api/flows/describe":                                  "admin.flowsMethodNotAllowed.func1",
	"GET /api/flows/catalogue/events":                        "admin.(*FlowsAPI).handleEventCatalogue",
	"* /api/flows/catalogue/events":                          "admin.flowsMethodNotAllowed.func1",
	"GET /api/flows/catalogue/actions":                       "admin.(*FlowsAPI).handleActionCatalogue",
	"* /api/flows/catalogue/actions":                         "admin.flowsMethodNotAllowed.func1",
	"GET /api/flows/templates":                               "admin.(*FlowsAPI).handleListTemplates",
	"* /api/flows/templates":                                 "admin.flowsMethodNotAllowed.func1",
	"POST /api/flows/from-template/{templateId}":             "admin.(*FlowsAPI).handleFromTemplate",
	"* /api/flows/from-template/{templateId}":                "admin.flowsMethodNotAllowed.func1",
	"POST /api/flows/customize-notification":                 "admin.(*FlowsAPI).handleCustomizeNotification",
	"* /api/flows/customize-notification":                    "admin.flowsMethodNotAllowed.func1",
	"GET /api/flows/stats":                                   "admin.(*FlowsAPI).handleRunStats",
	"* /api/flows/stats":                                     "admin.flowsMethodNotAllowed.func1",
	"GET /api/flows/runs":                                    "admin.(*FlowsAPI).handleListRuns",
	"* /api/flows/runs":                                      "admin.flowsMethodNotAllowed.func1",
	"GET /api/flows/runs/{runId}":                            "admin.(*FlowsAPI).handleGetRun",
	"* /api/flows/runs/{runId}":                              "admin.flowsMethodNotAllowed.func1",
	"POST /api/flows/runs/{runId}/cancel":                    "admin.(*FlowsAPI).handleCancelRun",
	"* /api/flows/runs/{runId}/cancel":                       "admin.flowsMethodNotAllowed.func1",
	"* /api/flows/runs/{path...}":                            "admin.serveFlowsNotFound",
	"GET /api/flows/exports/{filename}":                      "admin.(*FlowsAPI).handleDownloadExport",
	"HEAD /api/flows/exports/{filename}":                     "admin.(*FlowsAPI).handleDownloadExport",
	"* /api/flows/exports/{filename}":                        "admin.flowsMethodNotAllowed.func1",
	"* /api/flows/exports/{path...}":                         "admin.serveFlowsNotFound",
	"* /api/flows/stream":                                    "admin.streamHandler.func1",
	"GET /api/flows/{id}":                                    "admin.(*FlowsAPI).handleGetFlow",
	"PUT /api/flows/{id}":                                    "admin.(*FlowsAPI).handleUpdateFlow",
	"DELETE /api/flows/{id}":                                 "admin.(*FlowsAPI).handleDeleteFlow",
	"* /api/flows/{id}":                                      "admin.flowsMethodNotAllowed.func1",
	"GET /api/flows/{id}/runs":                               "admin.(*FlowsAPI).handleListFlowRuns",
	"* /api/flows/{id}/runs":                                 "admin.flowsMethodNotAllowed.func1",
	"POST /api/flows/{id}/enable":                            "admin.(*FlowsAPI).handleEnableFlow",
	"POST /api/flows/{id}/disable":                           "admin.(*FlowsAPI).handleDisableFlow",
	"POST /api/flows/{id}/test":                              "admin.(*FlowsAPI).handleTestRun",
	"POST /api/flows/{id}/run":                               "admin.(*FlowsAPI).handleManualRun",
	"POST /api/flows/{id}/{action}":                          "admin.serveFlowsNotFound",
	"* /api/flows/{id}/{action}":                             "admin.flowsMethodNotAllowed.func1",
	"POST /api/flows/{id}/webhook-token/rotate":              "admin.(*FlowsAPI).handleRotateWebhookToken",
	"* /api/flows/{id}/webhook-token/rotate":                 "admin.flowsMethodNotAllowed.func1",
	"GET /api/stream-preferences/{user}/shows":               "trackprefs.(*Service).serveMemory",
	"DELETE /api/stream-preferences/{user}/shows/{show}":     "trackprefs.(*Service).serveForget",
	"GET /api/stream-preferences/{user}":                     "trackprefs.(*Service).serveGetRules",
	"PUT /api/stream-preferences/{user}":                     "trackprefs.(*Service).servePutRules",
	"DELETE /api/stream-preferences/{user}":                  "trackprefs.(*Service).serveDeleteRules",
	"* /api/stream-preferences/{user}":                       "trackprefs.serveRulesMethodNotAllowed",
	"POST /api/subtitle-sync/":                               "app.subtitleSyncHandler.func1",
	"POST /api/subtitle-sync/{id...}":                        "app.subtitleSyncHandler.func1",
	"GET /api/subtitle-sync/":                                "app.subtitleSyncHandler.func2",
	"* /api/subtitle-sync/":                                  "subtitles.(*Service).SyncHandler.func1",
	"* /api/subtitle-sync/{path...}":                         "subtitles.(*Service).SyncHandler.func1",
	"POST /api/discovery/translate":                          "app.(*App).translateOverview",
	"* /api/discovery/{path...}":                             "*chi.Mux",
	"* /api/livetv/{path...}":                                "route.wrapped",
	"* /api/onair/{path...}":                                 "route.wrapped",
	"* /api/markers/{path...}":                               "markers.(*Service).Handler.func1",
	"* /api/viewer-plex-defaults/{path...}":                  "auth.(*Service).PlexDefaultsHandler.func1",
	"* /api/extend/registry/{path...}":                       "extend.Handler.func1",
	"* /api/indexer-order/{path...}":                         "app.(*App).indexerOrderHandler.func1",
	"* /api/indexer-usage/{path...}":                         "app.(*App).serveIndexerUsage",
	"* /api/stream/{path...}":                                "admin.streamHandler.func1",
	"* /api/addon-relay/{path...}":                           "plugins.(*Manager).RelayHandler.func1",
	"POST /api/plugins/{id}/pair":                            "remote.(*Pairing).serveIssue",
	"* /api/plugins/{id}/pair":                               "remote.(*Pairing).serveNotFound",
	"* /api/plugins/{id}/pair/{rest...}":                     "remote.(*Pairing).serveNotFound",
	"GET /api/plugins/{id}/pairings":                         "remote.(*Pairing).serveList",
	"* /api/plugins/{id}/pairings":                           "remote.(*Pairing).serveNotFound",
	"DELETE /api/plugins/{id}/pairings/{hash}":               "remote.(*Pairing).serveRevoke",
	"* /api/plugins/{id}/pairings/{rest...}":                 "remote.(*Pairing).serveNotFound",
	"GET /api/plugins/{id}/indexer-activity":                 "app.(*App).servePluginIndexerActivity",
	"HEAD /api/plugins/{id}/indexer-activity":                "app.(*App).servePluginIndexerActivity",
	"GET /api/plugins/{id}/live-events":                      "app.(*App).servePluginLiveEvents",
	"POST /api/plugins/{id}/live-events":                     "app.(*App).servePluginLiveEvents",
	"* /api/plugins/{id}/live-events":                        "app.(*App).servePluginLiveEvents",
	"GET /api/plugins/screens/overlay-order":                 "app.(*App).handleOverlayOrder",
	"PUT /api/plugins/screens/overlay-order":                 "app.(*App).handleOverlayOrder",
	"* /api/plugins/screens/overlay-order":                   "app.(*App).handleOverlayOrder",
	"PUT /api/plugins/{id}/screen-publish":                   "app.(*App).serveScreenPublish",
	"* /api/plugins/{id}/screen-publish":                     "app.(*App).serveScreenPublish",
	"POST /api/plugins/studio/projects/{id}/screen-preview":  "app.(*App).serveScreenPreview",
	"* /api/plugins/studio/projects/{id}/screen-preview":     "app.(*App).serveScreenPreview",
	"GET /api/plugins/studio/templates":                      "studio.(*Studio).serveTemplates",
	"GET /api/plugins/studio/projects":                       "studio.(*Studio).serveListProjects",
	"POST /api/plugins/studio/projects":                      "studio.(*Studio).serveCreateProject",
	"POST /api/plugins/studio/import":                        "studio.(*Studio).serveImport",
	"POST /api/plugins/studio/compile":                       "studio.(*Studio).serveCompile",
	"POST /api/plugins/studio/check":                         "studio.(*Studio).serveCheck",
	"* /api/plugins/studio/projects/":                        "studio.serveProjectIDRequired",
	"* /api/plugins/studio/projects//{rest...}":              "studio.serveProjectIDRequired",
	"GET /api/plugins/studio/projects/{id}":                  "studio.(*Studio).serveGetProject",
	"GET /api/plugins/studio/projects/{id}/":                 "studio.(*Studio).serveGetProject",
	"DELETE /api/plugins/studio/projects/{id}":               "studio.(*Studio).serveDeleteProject",
	"DELETE /api/plugins/studio/projects/{id}/":              "studio.(*Studio).serveDeleteProject",
	"PUT /api/plugins/studio/projects/{id}":                  "studio.(*Studio).serveSaveProject",
	"PUT /api/plugins/studio/projects/{id}/":                 "studio.(*Studio).serveSaveProject",
	"PUT /api/plugins/studio/projects/{id}/files":            "studio.(*Studio).serveSaveProject",
	"POST /api/plugins/studio/projects/{id}/compile":         "studio.(*Studio).serveCompileProject",
	"POST /api/plugins/studio/projects/{id}/check":           "studio.(*Studio).serveCheckProject",
	"POST /api/plugins/studio/projects/{id}/run":             "studio.(*Studio).serveRunProject",
	"POST /api/plugins/studio/projects/{id}/preview":         "studio.(*Studio).servePreviewProject",
	"POST /api/plugins/studio/projects/{id}/install/preview": "studio.(*Studio).servePreviewInstallProject",
	"POST /api/plugins/studio/projects/{id}/install":         "studio.(*Studio).serveInstallProject",
	"GET /api/plugins/studio/projects/{id}/shadow":           "studio.(*Studio).serveProjectShadow",
	"POST /api/plugins/studio/projects/{id}/shadow":          "studio.(*Studio).serveSetProjectShadow",
	"GET /api/plugins/studio/projects/{id}/journal":          "studio.(*Studio).serveProjectJournal",
	"POST /api/plugins/studio/projects/{id}/undo":            "studio.(*Studio).serveUndoProject",
	"GET /api/plugins/studio/projects/{id}/calls":            "studio.(*Studio).serveProjectCalls",
	"GET /api/plugins/studio/inspect/{plugin...}":            "studio.(*Studio).serveInspect",
	"* /api/plugins/studio/inspect/{plugin...}":              "studio.(*Studio).serveInspect",
	"* /api/plugins/studio/{rest...}":                        "studio.serveRouteNotFound",
	"POST /api/plugins/{draft}/views/{page...}":              "studio.(*Studio).serveDraftView",
	"POST /api/plugins/{draft}/actions/{action...}":          "studio.(*Studio).serveDraftAction",
	"GET /api/plugins/{draft}/calls":                         "studio.(*Studio).serveDraftCalls",
	"GET /api/plugins/{draft}/calls/":                        "studio.(*Studio).serveDraftCalls",
}

// adminDispatchNoRoute are the handlers a Switch may end its fallback chain
// with: answers for a request that names no route.
var adminDispatchNoRoute = map[string]bool{
	"http.NotFound":            true,
	"admin.serveFlowsNotFound": true,
	"trackprefs.serveNoRoute":  true,
}

// adminDispatchSubtrees are the chi subtrees, which have one identity each:
// chi records patterns without methods, so its routes are not identities.
// The console gives a chi mount one with route.OpaqueChi; the others are
// wrapped in route.Opaque where they are built.
var adminDispatchSubtrees = map[string]string{
	"* /api/discovery/{path...}":          "watchlist chi router behind translate",
	"* /api/livetv/{path...}":             "Live TV chi router behind gzip",
	"* /api/discovery/overlays/{path...}": "chi mount",
	"* /api/discovery/ratings/{path...}":  "chi mount",
	"* /api/metadata/{path...}":           "chi mount",
	"* /api/onair/{path...}":              "On Air chi router behind owner proxy",
}

type adminLeafHit struct {
	registered route.Route
	selected   route.Route
	ok         bool
	handler    string
}

func adminHandlerName(h http.Handler) string {
	if f, ok := h.(http.HandlerFunc); ok {
		name := runtime.FuncForPC(reflect.ValueOf(f).Pointer()).Name()
		name = name[strings.LastIndexByte(name, '/')+1:]
		return strings.TrimSuffix(name, "-fm")
	}
	return fmt.Sprintf("%T", h)
}

// adminDispatchRequestFor builds a request for a route, with values that
// satisfy its guards: the draft for {draft}, a numeric user, a stream
// request the handler refuses before streaming, and an empty segment as %2F.
func adminDispatchRequestFor(rt route.Route, draft string) (method, path string) {
	method = rt.Method
	if method == "*" {
		method = http.MethodPatch
	}
	var segs []string
	for _, seg := range strings.Split(rt.Pattern, "/") {
		switch {
		case seg == "{draft}":
			seg = draft
		case seg == "{user}" || seg == "{show}":
			seg = "5"
		case seg == "{page...}":
			seg = "overview"
		case strings.HasSuffix(seg, "...}"):
			seg = "x/y/z"
		case strings.HasPrefix(seg, "{"):
			seg = "x"
		}
		segs = append(segs, seg)
	}
	// An empty segment is sent escaped: the console mux redirects "//".
	path = strings.ReplaceAll(strings.Join(segs, "/"), "//", "/%2F")
	if strings.HasSuffix(rt.Pattern, "/live-events") {
		path += "?limit=x"
	}
	return method, path
}

// TestAdminDispatchCoverage drives every route the console's Switches can
// select through the assembled handler. Each must reach the handler named
// in adminDispatchHandlers, and route.Selected at that handler must report
// the route. Leaves are watched by decorating them as the app assembles.
func TestAdminDispatchCoverage(t *testing.T) {
	var mu sync.Mutex
	var hits []adminLeafHit
	restore := route.DecorateLeaves(func(rt route.Route, h http.Handler) http.Handler {
		name := adminHandlerName(h)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			selected, ok := route.Selected(r)
			mu.Lock()
			hits = append(hits, adminLeafHit{registered: rt, selected: selected, ok: ok, handler: name})
			mu.Unlock()
			h.ServeHTTP(w, r)
		})
	})
	t.Cleanup(restore)
	a := setupTestAppOwner(t)
	restore()
	collide, draft := adminDispatchSetup(t, a)

	// leaf serves one request and returns the innermost leaf that ran.
	leaf := func(method, path string) (adminLeafHit, int) {
		mu.Lock()
		hits = nil
		mu.Unlock()
		r := httptest.NewRequest(method, "http://localhost/ether"+path, strings.NewReader(""))
		r.RemoteAddr = "127.0.0.1:1000"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Plex-Token", "test-owner")
		r.Header.Set("X-Ether-Request", "1")
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		mu.Lock()
		defer mu.Unlock()
		if len(hits) == 0 {
			return adminLeafHit{}, w.Code
		}
		return hits[len(hits)-1], w.Code
	}

	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/api/pages/home", http.StatusOK},
		{"GET", "/api/pages/collection", http.StatusNotFound},
		{"POST", "/api/pages/collection/rows/preview", http.StatusNotFound},
		{"POST", "/api/pages/home/rows/preview", http.StatusBadRequest}, // empty request reaches the preview handler
		{"POST", "/api/flows/template-preview", http.StatusBadRequest},
		{"GET", "/api/flows/template-preview", http.StatusMethodNotAllowed},
	} {
		if _, status := leaf(tc.method, tc.path); status != tc.want {
			t.Errorf("%s %s: status %d, want %d", tc.method, tc.path, status, tc.want)
		}
	}
	// The console must authenticate the preview request before it reaches Flows.
	r := httptest.NewRequest(http.MethodPost, "http://localhost/ether/api/flows/template-preview", strings.NewReader(`{"template":"Hello"}`))
	r.RemoteAddr = "127.0.0.1:1000"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Ether-Request", "1")
	unauthenticated := httptest.NewRecorder()
	a.Handler().ServeHTTP(unauthenticated, r)
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated template preview: status %d, want %d", unauthenticated.Code, http.StatusUnauthorized)
	}

	// Walk the console mounts and collect what the Switches can select.
	mounts := maps.Clone(a.extensionHandlers())
	maps.Copy(mounts, a.publicExtensionHandlers())
	mux := map[route.Route]bool{}
	if a.pluginsRT != nil && a.pluginsRT.mgr != nil {
		managed, _ := route.Registered(a.pluginsRT.mgr.Handler())
		for _, rt := range managed {
			mux[route.Route{Method: rt.Method, Pattern: "/api/plugins" + rt.Pattern}] = true
		}
	}
	selectable := map[string]bool{}
	// terminal follows a Switch's fallbacks to the handler that ends the
	// chain; it must be a route.Mux, a ServeMux or a declared answer for no
	// route, so nothing dispatches behind a Switch without an identity.
	terminal := func(name string, h http.Handler) {
		for {
			next, ok := route.Fallback(h)
			if !ok {
				break
			}
			h = next
		}
		// A chi router is accepted only inside route.Opaque, whose own
		// fallback the loop above has already followed.
		_, isMux := h.(*route.Mux)
		_, isServeMux := h.(*http.ServeMux)
		if !isMux && !isServeMux && !adminDispatchNoRoute[adminHandlerName(h)] {
			t.Errorf("console mount %q falls through to %s, which has no route identities", name, adminHandlerName(h))
		}
	}
	collect := func(prefix string, h http.Handler) {
		routes, _ := route.Selects(h)
		for _, rt := range routes {
			rt.Pattern = prefix + rt.Pattern
			if !mux[rt] {
				selectable[rt.Method+" "+rt.Pattern] = true
			}
		}
	}
	subtrees := map[string]bool{}
	for name, h := range mounts {
		if _, isChi := h.(chi.Routes); isChi {
			subtrees["* /api/"+name+"/{path...}"] = true // console wraps it
			continue
		}
		_, isSwitch := route.Selects(h)
		_, isRouter := route.Registered(h)
		_, isServeMux := h.(*http.ServeMux) // identity from r.Pattern
		switch {
		case isRouter, isServeMux:
		case isSwitch:
			collect("/api/"+name, h)
			terminal(name, h)
		default:
			t.Errorf("console mount %q dispatches without route identities (%T)", name, h)
		}
	}
	flows := admin.NewFlowsAPI(*a.flowsAdminDeps()).Handler()
	collect("/api/flows", flows)
	terminal("flows", flows)
	for key := range selectable {
		if strings.HasSuffix(key, "/{path...}") && adminDispatchSubtrees[key] != "" {
			subtrees[key] = true
		}
	}
	for _, key := range slices.Sorted(maps.Keys(adminDispatchSubtrees)) {
		if !subtrees[key] {
			t.Errorf("%s: declared chi subtree not found", key)
		}
	}
	for key := range subtrees {
		if adminDispatchSubtrees[key] == "" {
			t.Errorf("%s: chi subtree not declared", key)
		}
	}

	for _, key := range slices.Sorted(maps.Keys(adminDispatchHandlers)) {
		if !selectable[key] {
			t.Errorf("%s: listed but no Switch selects it", key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(selectable)) {
		want, ok := adminDispatchHandlers[key]
		if !ok {
			t.Errorf("%s: selectable route without an expected handler", key)
			continue
		}
		method, pattern, _ := strings.Cut(key, " ")
		rt := route.Route{Method: method, Pattern: pattern}
		reqMethod, path := adminDispatchRequestFor(rt, draft)
		hit, _ := leaf(reqMethod, path)
		if hit.handler != want || !hit.ok || hit.selected != rt {
			t.Errorf("%s %s: leaf %q selected %v %v, want %q %s", reqMethod, path, hit.handler, hit.selected, hit.ok, want, key)
		}
	}

	// The same request reaches Studio or the manager depending on state.
	inst := adminDispatchPlugin
	for _, tc := range []struct{ method, path, identity, handler string }{
		{"GET", "/api/plugins/" + draft + "/calls", "GET /api/plugins/{draft}/calls", "studio.(*Studio).serveDraftCalls"},
		{"GET", "/api/plugins/studio:" + draft + "/calls", "GET /api/plugins/{draft}/calls", "studio.(*Studio).serveDraftCalls"},
		{"GET", "/api/plugins/" + inst + "/calls", "GET /api/plugins/{id}/calls", "plugins.(*Manager).handleCalls"},
		{"GET", "/api/plugins/studio:" + collide + "/calls", "GET /api/plugins/{draft}/calls", "studio.(*Studio).serveDraftCalls"},
		{"POST", "/api/plugins/" + collide + "/views/overview", "POST /api/plugins/{id}/views/{page}", "plugins.(*Manager).handleView"},
		{"POST", "/api/plugins/studio:" + collide + "/views/overview", "POST /api/plugins/{draft}/views/{page...}", "studio.(*Studio).serveDraftView"},
		{"POST", "/api/plugins/" + draft + "/views/", "", ""}, // empty page: no Studio route, manager answers 405
		{"GET", "/api/plugins/studio:nope/calls", "GET /api/plugins/{id}/calls", "plugins.(*Manager).handleCalls"},
		{"HEAD", "/api/plugins/" + draft + "/calls", "GET /api/plugins/{id}/calls", "plugins.(*Manager).handleCalls"},
		{"GET", "/api/flows/validate", "* /api/flows/validate", "admin.flowsMethodNotAllowed.func1"},
		{"GET", "/api/flows/runs%2Fx", "GET /api/flows/runs/{runId}", "admin.(*FlowsAPI).handleGetRun"},
		{"GET", "/api/plugins/" + inst + "%2Fpairings", "GET /api/plugins/{id}/pairings", "remote.(*Pairing).serveList"},
		{"GET", "/api/plugins/studio/projects/%2Fx", "* /api/plugins/studio/projects//{rest...}", "studio.serveProjectIDRequired"},
		// chi subtrees: a request chi serves and a chi 404 get the subtree.
		{"GET", "/api/discovery/settings", "* /api/discovery/{path...}", "*chi.Mux"},
		{"PUT", "/api/discovery/settings", "* /api/discovery/{path...}", "*chi.Mux"},
		{"GET", "/api/discovery/nope", "* /api/discovery/{path...}", "*chi.Mux"},
		{"GET", "/api/livetv/groups", "* /api/livetv/{path...}", adminDispatchHandlers["* /api/livetv/{path...}"]},
		{"GET", "/api/livetv/nope", "* /api/livetv/{path...}", adminDispatchHandlers["* /api/livetv/{path...}"]},
		{"GET", "/api/onair/nope", "* /api/onair/{path...}", adminDispatchHandlers["* /api/onair/{path...}"]},
		{"GET", "/api/metadata/nope", "* /api/metadata/{path...}", "*chi.Mux"},
		{"GET", "/api/discovery/ratings/nope", "* /api/discovery/ratings/{path...}", "*chi.Mux"},
		{"GET", "/api/discovery/overlays/nope", "* /api/discovery/overlays/{path...}", "*chi.Mux"},
	} {
		hit, _ := leaf(tc.method, tc.path)
		if tc.identity == "" {
			if strings.HasPrefix(hit.handler, "studio.") {
				t.Errorf("%s %s: served by %s", tc.method, tc.path, hit.handler)
			}
			continue
		}
		if got := hit.selected.Method + " " + hit.selected.Pattern; hit.handler != tc.handler || got != tc.identity || !hit.ok {
			t.Errorf("%s %s: leaf %q selected %q, want %q %q", tc.method, tc.path, hit.handler, got, tc.handler, tc.identity)
		}
	}
	w := doAdminAPI(t, a, http.MethodPost, "/api/plugins/studio/projects/"+draft+"/install", `{"acceptAddedPermissions":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("install draft: %d %s", w.Code, w.Body)
	}
	if hit, _ := leaf("GET", "/api/plugins/"+draft+"/calls"); hit.handler != "plugins.(*Manager).handleCalls" || hit.selected.Pattern != "/api/plugins/{id}/calls" {
		t.Errorf("installed draft: leaf %q selected %v", hit.handler, hit.selected)
	}
	if hit, _ := leaf("GET", "/api/plugins/studio:"+draft+"/calls"); hit.handler != "studio.(*Studio).serveDraftCalls" {
		t.Errorf("installed draft, prefixed: leaf %q selected %v", hit.handler, hit.selected)
	}
}
