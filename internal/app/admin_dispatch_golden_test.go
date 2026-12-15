package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/plugins"
)

// adminDispatchPlugin is the installed plugin the dispatch fixtures route to;
// a Studio draft takes the same plugin ID to make an installed-name collision.
const adminDispatchPlugin = "community.example.dispatch"

// adminDispatchSetup installs one plugin and creates two Studio drafts: one
// whose plugin ID collides with the installed plugin and one that is not
// installed. It returns the drafts' project IDs.
func adminDispatchSetup(t *testing.T, a *App) (collide, draft string) {
	t.Helper()
	ctx := context.Background()
	if a.pluginsRT == nil || a.pluginsRT.mgr == nil || a.pluginsRT.studio == nil || a.pluginsRT.pairing == nil {
		t.Fatal("plugin runtime with Studio and pairing is required")
	}
	manifest := []byte(`{"id":"` + adminDispatchPlugin + `","version":"1.0.0","name":"Dispatch","description":"Answers dispatch fixtures","ether":{"protocol":1,"kind":"extension","summary":"Answers dispatch fixtures","runtime":{"kind":"hosted","entry":"dist/plugin.js"}}}`)
	script := []byte(`function handle(req) { if (req.path === "/ether/health") return {status: 200, body: {status: "ok"}}; return {status: 200, body: {path: req.path}}; }`)
	preview, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: manifest, Files: map[string][]byte{"dist/plugin.js": script}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginsRT.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
	create := func(body string) string {
		w := doAdminAPI(t, a, http.MethodPost, "/api/plugins/studio/projects", body)
		if w.Code != http.StatusCreated {
			t.Fatalf("create draft: %d %s", w.Code, w.Body)
		}
		var out struct {
			Project struct {
				ID string `json:"id"`
			} `json:"project"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.Project.ID == "" {
			t.Fatalf("create draft: %s", w.Body)
		}
		return out.Project.ID
	}
	collide = create(`{"template":"page","name":"Dispatch","pluginId":"` + adminDispatchPlugin + `"}`)
	draft = create(`{"template":"page","name":"Dispatch Draft"}`)
	return collide, draft
}

// adminDispatchRequest is one fixture: method and path under /ether, an
// optional JSON body and optional extra headers ("Name: value"). For a
// content fixture only the status and headers other than ETag are pinned:
// its body is data that changes between releases, not routing.
type adminDispatchRequest struct {
	method, path, body string
	headers            []string
	content            bool
}

// adminDispatchRequests are the requests whose responses the golden file
// pins: each hand-written dispatcher's routes, wrong methods, HEAD, unknown
// paths, trailing slashes, redirects, Studio drafts (prefixed, bare and
// colliding with an installed plugin) and the plugin stack's order. Streams
// (SSE) are only sent with a method they refuse, so no request stays open.
func adminDispatchRequests(collide, draft string) []adminDispatchRequest {
	inst := adminDispatchPlugin
	r := func(method, path string, body ...string) adminDispatchRequest {
		req := adminDispatchRequest{method: method, path: "/ether/api" + path}
		if len(body) > 0 {
			req.body = body[0]
		}
		return req
	}
	content := func(req adminDispatchRequest) adminDispatchRequest {
		req.content = true
		return req
	}
	gz := func(req adminDispatchRequest) adminDispatchRequest {
		req.headers = append(req.headers, "Accept-Encoding: gzip")
		return req
	}
	return []adminDispatchRequest{
		r("GET", "/arr-integrations"), r("HEAD", "/arr-integrations/"),
		r("POST", "/arr-integrations/test", `{}`), r("GET", "/arr-integrations/test"),
		r("DELETE", "/arr-integrations/missing"),
		// Local folders: mount roots, read and write routes, and method dispatch.
		r("GET", "/local-folders"), r("GET", "/local-folders/"),
		r("GET", "/local-folders/roots"), r("HEAD", "/local-folders/roots"),
		r("POST", "/local-folders/roots", `{`), r("PATCH", "/local-folders/roots"),
		r("POST", "/local-folders/roots/nope/edit", `{}`), r("GET", "/local-folders/nope"),
		// Collection pages are previewed from the originating Home row draft.
		r("GET", "/pages/collection"), r("GET", "/pages/collection/sources"),
		r("POST", "/pages/collection/preview", `{}`),
		r("POST", "/pages/home/rows/preview", `{"collectionPage":true,"row":{"source":{"kind":"collection-cards","params":{"match":"No matching collection"}},"collectionPage":{"rows":[{"source":{"kind":"collection-recent"}}]}}}`),

		// Flows: reserved first segments, per-path 405 with Allow, flow IDs.
		r("GET", "/flows"), r("GET", "/flows/"), r("HEAD", "/flows"), r("DELETE", "/flows"),
		r("POST", "/flows/validate", `{}`), r("GET", "/flows/validate"), r("GET", "/flows/test"), r("PUT", "/flows/describe"),
		content(r("GET", "/flows/catalogue/events")), r("POST", "/flows/catalogue/actions"), r("GET", "/flows/catalogue/other"),
		r("GET", "/flows/templates"), r("GET", "/flows/templates/"), r("HEAD", "/flows/templates"),
		r("POST", "/flows/from-template/nope"), r("GET", "/flows/from-template/nope"), r("GET", "/flows/from-template"),
		r("GET", "/flows/customize-notification"), r("GET", "/flows/stats"), r("DELETE", "/flows/stats"),
		r("GET", "/flows/runs"), r("POST", "/flows/runs"), r("GET", "/flows/runs/r1"), r("DELETE", "/flows/runs/r1"),
		r("GET", "/flows/runs/r1/cancel"), r("POST", "/flows/runs/r1/cancel"), r("GET", "/flows/runs/r1/x"),
		r("POST", "/flows/runs/webhook-token/rotate"), r("POST", "/flows/stream"), r("HEAD", "/flows/stream"),
		r("GET", "/flows/flow_x"), r("PATCH", "/flows/flow_x"), r("HEAD", "/flows/flow_x"), r("DELETE", "/flows/flow_x"),
		r("GET", "/flows/flow_x/runs"), r("POST", "/flows/flow_x/runs"), r("GET", "/flows/flow_x/enable"),
		r("POST", "/flows/flow_x/enable"), r("POST", "/flows/flow_x/disable"), r("POST", "/flows/flow_x/test"),
		r("POST", "/flows/flow_x/run"), r("POST", "/flows/flow_x/bogus"), r("GET", "/flows/flow_x/bogus"),
		r("POST", "/flows/flow_x/webhook-token/rotate"), r("GET", "/flows/flow_x/webhook-token/rotate"),
		r("GET", "/flows/flow_x/a/b/c"), r("POST", "/flows/validate/enable"), r("GET", "/flows/stats/runs"),
		r("GET", "/flows//stats"), r("POST", "/flows/hooks/abc", `{}`), r("GET", "/flows/hooks/abc"),

		// Track preferences: user parsed first, 405 only on /{user}.
		r("GET", "/stream-preferences/1"), r("GET", "/stream-preferences/1/"), r("GET", "/stream-preferences"),
		r("GET", "/stream-preferences/"), r("GET", "/stream-preferences/abc"), r("POST", "/stream-preferences/abc"),
		r("POST", "/stream-preferences/1"), r("HEAD", "/stream-preferences/1"), r("GET", "/stream-preferences/1/shows"),
		r("PUT", "/stream-preferences/1/shows"), r("HEAD", "/stream-preferences/1/shows"),
		r("DELETE", "/stream-preferences/1/shows/abc"), r("DELETE", "/stream-preferences/1/shows/5"),
		r("GET", "/stream-preferences/1/shows/5"), r("GET", "/stream-preferences/1/x/y/z"), r("GET", "/stream-preferences/-1"),
		r("PUT", "/stream-preferences/1", `{"bogus":1}`), r("DELETE", "/stream-preferences/1"),

		// Subtitle sync: owner POST, titled list on the root, 405 otherwise.
		r("GET", "/subtitle-sync"), r("GET", "/subtitle-sync/"), r("GET", "/subtitle-sync/x"), r("HEAD", "/subtitle-sync/"),
		r("PUT", "/subtitle-sync/"), r("POST", "/subtitle-sync/"), r("POST", "/subtitle-sync/nope", `{"offsetMs":0}`),
		r("POST", "/subtitle-sync"),

		// Discovery: exact POST /translate, then the watchlist router.
		r("POST", "/discovery/translate", `{}`), r("POST", "/discovery/translate/", `{}`), r("GET", "/discovery/translate"),
		r("HEAD", "/discovery/translate"), r("GET", "/discovery/nope"),

		// Plugin stack root and the manager.
		r("GET", "/plugins"), r("GET", "/plugins/"), r("HEAD", "/plugins/"), r("PATCH", "/plugins/"),
		r("GET", "/plugins/"+inst), r("HEAD", "/plugins/"+inst), r("PATCH", "/plugins/"+inst), r("GET", "/plugins/nope"),
		r("GET", "/plugins/runtime-limits"), r("GET", "/plugins/"+inst+"/settings"), r("GET", "/plugins/"+inst+"/journal"),
		r("POST", "/plugins/"+inst+"/actions/a"), r("GET", "/plugins/"+inst+"/actions/a"),

		// Pairing comes first.
		r("POST", "/plugins/nope/pair"), r("GET", "/plugins/nope/pairings"), r("GET", "/plugins/"+inst+"/pairings"),
		r("HEAD", "/plugins/"+inst+"/pairings"), r("GET", "/plugins/"+inst+"/pairings/"), r("DELETE", "/plugins/"+inst+"/pairings/abc"),
		r("DELETE", "/plugins/"+inst+"/pairings/"), r("PUT", "/plugins/"+inst+"/pair"), r("GET", "/plugins/"+inst+"/pair/x/y"),
		r("GET", "/plugins/api/plugins/"+inst+"/pairings"), r("GET", "/plugins/"+draft+"/pairings"),
		r("GET", "/plugins/studio/pairings"),

		// Live events and screens, before Studio and the manager.
		r("GET", "/plugins/nope/live-events"), r("GET", "/plugins/"+inst+"/live-events?limit=x"), r("PUT", "/plugins/"+inst+"/live-events"),
		r("HEAD", "/plugins/"+inst+"/live-events"), r("GET", "/plugins/"+inst+"/live-events/?limit=x"),
		r("GET", "/plugins/"+draft+"/live-events?limit=x"), r("GET", "/plugins/screens/overlay-order"),
		r("DELETE", "/plugins/screens/overlay-order"), r("GET", "/plugins/"+inst+"/screen-publish"),
		r("PUT", "/plugins/nope/screen-publish", `{}`), r("GET", "/plugins/studio/projects/"+draft+"/screen-preview"),
		r("HEAD", "/plugins/studio/projects/"+draft+"/screen-preview"), r("POST", "/plugins/studio/projects/nope/screen-preview", `{}`),
		r("GET", "/plugins/studio/live-events?limit=x"),

		// Studio's own routes.
		r("GET", "/plugins/studio"), r("GET", "/plugins/studio/"), r("GET", "/plugins/studio/templates"),
		r("GET", "/plugins/studio/templates/"), r("HEAD", "/plugins/studio/templates"), r("POST", "/plugins/studio/templates"),
		r("GET", "/plugins/studio/projects"), r("PUT", "/plugins/studio/projects"), r("GET", "/plugins/studio/projects/"),
		r("GET", "/plugins/studio/projects/"+draft), r("GET", "/plugins/studio/projects/"+draft+"/"), r("HEAD", "/plugins/studio/projects/"+draft),
		r("PATCH", "/plugins/studio/projects/"+draft), r("GET", "/plugins/studio/projects/nope"),
		r("GET", "/plugins/studio/projects/"+draft+"/journal"), r("GET", "/plugins/studio/projects/"+draft+"/journal/"),
		r("POST", "/plugins/studio/projects/"+draft+"/journal"), r("POST", "/plugins/studio/projects/"+draft+"/bogus"),
		r("GET", "/plugins/studio/projects/"+draft+"/calls"), r("GET", "/plugins/studio/projects/"+draft+"/shadow"),
		r("POST", "/plugins/studio/projects/"+draft+"/install/preview/"), r("GET", "/plugins/studio/projects/"+draft+"/install/preview"),
		r("POST", "/plugins/studio/projects/"+draft+"/check", `{}`), r("PUT", "/plugins/studio/projects/"+draft+"/files", `{}`),
		r("GET", "/plugins/studio/inspect"), r("GET", "/plugins/studio/inspect/"), r("POST", "/plugins/studio/inspect/x"),
		r("GET", "/plugins/studio/inspect/"+inst), r("GET", "/plugins/studio/inspect/a/b"), r("GET", "/plugins/studio/nope"),
		r("POST", "/plugins/studio/import"), r("GET", "/plugins/api/plugins/studio/templates"),
		r("GET", "/plugins/api/pluginsstudio/templates"), r("GET", "/plugins/studiox/calls"),

		// Studio drafts against the manager: prefixed, bare, colliding.
		r("POST", "/plugins/studio:"+draft+"/views/overview"), r("POST", "/plugins/"+draft+"/views/overview"),
		r("POST", "/plugins/studio:"+collide+"/views/overview"), r("POST", "/plugins/"+inst+"/views/overview"),
		r("GET", "/plugins/studio:"+draft+"/calls"), r("GET", "/plugins/"+draft+"/calls/"), r("HEAD", "/plugins/studio:"+draft+"/calls"),
		r("GET", "/plugins/"+inst+"/calls"), r("GET", "/plugins/studio:"+collide+"/calls"),
		r("GET", "/plugins/studio:"+draft+"/views/overview"), r("POST", "/plugins/studio:"+draft+"/views"),
		r("POST", "/plugins/studio:"+draft+"/views/"), r("POST", "/plugins/studio:"+draft+"/actions/"),
		r("POST", "/plugins/studio:"+draft+"/actions/a/b"), r("GET", "/plugins/studio:nope/calls"),
		r("POST", "/plugins/studio:"+draft+"/calls/x"),

		// Plugin tests: owner gate, then the subtitle probe.
		r("DELETE", "/plugin-tests/subtitles/x"), r("GET", "/plugin-tests/subtitles/x"), r("HEAD", "/plugin-tests/subtitles/search"),
		r("GET", "/plugin-tests/nope"), r("GET", "/plugin-tests"),

		// Single-handler mounts.
		r("GET", "/markers/shows/1"), r("POST", "/markers/shows/1"), r("HEAD", "/markers/shows/1"), r("GET", "/markers/shows/x"),
		r("GET", "/markers/nope"), r("GET", "/markers"),
		r("GET", "/viewer-plex-defaults/1"), r("POST", "/viewer-plex-defaults/1"), r("HEAD", "/viewer-plex-defaults/1"),
		r("GET", "/viewer-plex-defaults/x"), r("GET", "/viewer-plex-defaults"),
		content(r("GET", "/extend/registry")), content(r("GET", "/extend/registry/anything")), r("POST", "/extend/registry"), r("HEAD", "/extend/registry"),
		r("GET", "/indexer-usage"), r("GET", "/indexer-usage/"), r("GET", "/indexer-usage/x"), r("POST", "/indexer-usage"),
		r("HEAD", "/indexer-usage"),
		r("POST", "/stream"), r("POST", "/stream/x"), r("HEAD", "/stream"),
		r("OPTIONS", "/addon-relay/tok"), r("GET", "/addon-relay/tok/x"), r("HEAD", "/addon-relay/tok"),

		// Wrapped routers: release console context and Live TV gzip.
		r("GET", "/releases/pins"), r("HEAD", "/releases/pins"), r("PATCH", "/releases/pins"), r("GET", "/releases/nope"),
		// chi builds its 405 Allow from a map, so only 200 and 404 are pinned.
		r("GET", "/livetv/groups"), gz(r("GET", "/livetv/groups")), gz(r("GET", "/livetv/nope")), r("GET", "/livetv/nope"),

		// Router mounts that move to route.Mux.
		r("GET", "/agent/status"), r("PATCH", "/agent/status"), r("HEAD", "/agent/threads"), r("GET", "/agent/mcp/clients"),
		r("PUT", "/agent/mcp/clients"), r("GET", "/simkl/1"), r("GET", "/adoption/migration/nope"),

		// The console's own fallbacks.
		r("GET", "/nope"), r("GET", "/stats/nope"),
	}
}

var (
	adminDispatchTime = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})`)
	adminDispatchMS   = regexp.MustCompile(`\b1\d{12}\b`)
	adminDispatchVary = regexp.MustCompile(`"(installedAt|ms)":\d+`)
	adminDispatchDate = regexp.MustCompile(`"(today|weekStart|monthStart)":"\d{4}-\d{2}-\d{2}"`)
)

// adminDispatchRecord renders one response: status, the headers that matter
// and the body (not for content fixtures). Times in bodies (draft and install times, call durations) are
// replaced before hashing; nothing else is rewritten. Short bodies are kept
// whole, longer ones as length, SHA-256 and their first 160 bytes.
func adminDispatchRecord(req adminDispatchRequest, w *httptest.ResponseRecorder) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s", req.method, strings.TrimPrefix(req.path, "/ether/api"))
	for _, h := range req.headers {
		fmt.Fprintf(&b, " [%s]", h)
	}
	fmt.Fprintf(&b, "\n  %d", w.Code)
	for _, name := range []string{"Allow", "Location", "Content-Type", "Content-Encoding", "Cache-Control", "Vary", "Etag", "Access-Control-Allow-Origin"} {
		if v, ok := w.Result().Header[name]; ok && !(req.content && name == "Etag") {
			fmt.Fprintf(&b, " %s=%q", name, strings.Join(v, ", "))
		}
	}
	if req.content {
		b.WriteString("\n  body not pinned\n")
		return b.String()
	}
	body := w.Body.Bytes()
	if w.Result().Header.Get("Content-Encoding") == "" {
		body = adminDispatchTime.ReplaceAll(body, []byte("<time>"))
		body = adminDispatchMS.ReplaceAll(body, []byte("<ms>"))
		body = adminDispatchVary.ReplaceAll(body, []byte(`"$1":0`))
		body = adminDispatchDate.ReplaceAll(body, []byte(`"$1":"<date>"`))
	}
	sum := sha256.Sum256(body)
	if len(body) <= 200 {
		fmt.Fprintf(&b, "\n  body %s\n", strconv.Quote(string(body)))
	} else {
		fmt.Fprintf(&b, "\n  body len=%d sha256=%s %s...\n", len(body), hex.EncodeToString(sum[:8]), strconv.Quote(string(body[:160])))
	}
	return b.String()
}

// TestAdminDispatchGolden pins how the assembled console handler answers the
// fixtures above. Run with ETHER_UPDATE_ADMIN_DISPATCH=1 to regenerate the
// fixture and review the diff for deliberate dispatch changes.
func TestAdminDispatchGolden(t *testing.T) {
	a := setupTestAppOwnerWith(t, Options{fixtureDisablePluginScheduler: true})
	collide, draft := adminDispatchSetup(t, a)
	var out strings.Builder
	out.WriteString("# Generated by TestAdminDispatchGolden (ETHER_UPDATE_ADMIN_DISPATCH=1). Do not edit.\n")
	for _, req := range adminDispatchRequests(collide, draft) {
		r := httptest.NewRequest(req.method, "http://localhost"+req.path, strings.NewReader(req.body))
		r.RemoteAddr = "127.0.0.1:1000"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Plex-Token", "test-owner")
		r.Header.Set("X-Ether-Request", "1")
		for _, h := range req.headers {
			name, value, _ := strings.Cut(h, ": ")
			r.Header.Set(name, value)
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		out.WriteString(adminDispatchRecord(req, w))
	}
	const golden = "testdata/admin_dispatch.golden"
	if os.Getenv("ETHER_UPDATE_ADMIN_DISPATCH") == "1" {
		if err := os.WriteFile(golden, []byte(out.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != string(want) {
		gotLines, wantLines := strings.Split(got, "\n"), strings.Split(string(want), "\n")
		for i := 0; i < len(gotLines) || i < len(wantLines); i++ {
			var g, w string
			if i < len(gotLines) {
				g = gotLines[i]
			}
			if i < len(wantLines) {
				w = wantLines[i]
			}
			if g != w {
				t.Errorf("line %d:\n got  %s\n want %s", i+1, g, w)
			}
		}
	}
}
