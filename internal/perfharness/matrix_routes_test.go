package perfharness

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/conform"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestSweepPlexShowSectionRequestsIncludeRestrictedViewer(t *testing.T) {
	client := Client{Name: "plex-appletv", Surface: "plex"}
	want := []string{
		"/hubs/sections/{showSection}",
		"/hubs/sections/{showSection}/continueWatching/items",
		"/hubs/sections/{showSection}/popular",
		"/library/sections/{showSection}/onDeck",
	}
	seen := make(map[MatrixRouteKey]bool)
	for _, step := range sweepContractSteps(client) {
		path, _, _ := strings.Cut(step.Path, "?")
		if !slices.Contains(want, path) {
			continue
		}
		key := MatrixRouteKey{Surface: client.Surface, Method: sweepMethod(step), Pattern: path}
		request := sweepRequest{key: key, client: client, step: step, variant: true}
		if seen[key] || !sweepRestrictedRequest(request) || !slices.Equal(request.phases(), []string{"cold", "warm"}) {
			t.Fatalf("unexpected coverage for %s %s", key.Method, key.Pattern)
		}
		seen[key] = true
	}
	for _, path := range want {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			if !seen[MatrixRouteKey{Surface: client.Surface, Method: method, Pattern: path}] {
				t.Errorf("missing %s %s", method, path)
			}
		}
	}
	manage := sweepRequest{key: MatrixRouteKey{Surface: client.Surface, Method: http.MethodGet, Pattern: "/hubs/sections/{showSection}/manage"}, client: client}
	if sweepRestrictedRequest(manage) {
		t.Error("section management must not be replayed as a restricted viewer")
	}
}

func TestSweepRestrictedPlexDecisionDiscoversOwnMovie(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"visible movie", `{"MediaContainer":{"Metadata":[{"type":"movie","ratingKey":"202"}]}}`, "202"},
		{"owner-only movie", `{"MediaContainer":{"Metadata":[]}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			for path, body := range map[string]string{
				"/library/sections":       `{"MediaContainer":{"Directory":[{"type":"movie","key":"2"}]}}`,
				"/library/sections/2/all": tc.body,
			} {
				mux.HandleFunc("GET "+path, func(w http.ResponseWriter, req *http.Request) {
					if req.Header.Get("X-Plex-Token") != "restricted-token" {
						t.Error("movie discovery used the owner's identity")
						http.Error(w, "wrong viewer", http.StatusForbidden)
						return
					}
					_, _ = io.WriteString(w, body)
				})
			}
			server := httptest.NewServer(mux)
			defer server.Close()
			address, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			port, err := strconv.Atoi(address.Port())
			if err != nil {
				t.Fatal(err)
			}
			viewer := Viewer{ID: 2, Username: "restricted", PlexToken: "restricted-token"}
			runner := NewRunner(port, true, []Viewer{viewer})
			defer runner.Close()
			client := plexClient("plex-appletv", "Plex for Apple TV", "tvOS", "Apple TV")
			prepared := runner.session(viewer, client)
			prepared.vars["movieSection"] = "1"
			prepared.vars["movieKey"] = "101"
			prepared.vars[restrictedPlexDecisionMovie] = "101"
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				for _, pattern := range []string{plexDecisionFixture, "/{ttype:video|music|audio|subtitles}/:/transcode/universal/decision"} {
					request := sweepRequest{key: MatrixRouteKey{"plex", method, pattern}, client: client}
					if !sweepRestrictedRequest(request) {
						t.Errorf("missing restricted replay for %s %s", method, pattern)
					}
				}
			}
			err = runner.discoverRestrictedPlexDecision(t.Context(), viewer, client)
			if got := prepared.vars[restrictedPlexDecisionMovie]; got != tc.want || (err == nil) != (tc.want != "") {
				t.Fatalf("restricted key = %q, err = %v, want %q", got, err, tc.want)
			}
			if prepared.vars["movieSection"] != "1" || prepared.vars["movieKey"] != "101" {
				t.Fatal("decision discovery changed other sweep fixture bindings")
			}
		})
	}
}

func TestSweepRestrictedPluginHubsUseViewerShare(t *testing.T) {
	const hidden = `{"MediaContainer":{"Directory":[{"key":"1"}]}}`
	const visible = `{"MediaContainer":{"Directory":[{"key":"100"},{"key":"101"}]}}`
	for _, tc := range []struct {
		name      string
		libraries []core.LibraryID
		list      string
		status    int
		wantOK    bool
		wantError bool
	}{
		{name: "allowed", libraries: []core.LibraryID{100, 101}, list: visible, status: 200, wantOK: true},
		{name: "denied", libraries: []core.LibraryID{1, 2}, list: hidden, status: 404, wantOK: true},
		{name: "unexpected access", libraries: []core.LibraryID{1, 2}, list: hidden, status: 200},
		{name: "advertised outside share", libraries: []core.LibraryID{1, 2}, list: visible, wantError: true},
		{name: "missing within share", libraries: []core.LibraryID{100, 101}, list: hidden, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			checkViewer := func(req *http.Request) {
				if req.Header.Get("X-Plex-Token") != "restricted-token" {
					t.Error("restricted fixture used another viewer's credentials")
				}
			}
			mux.HandleFunc("GET /library/sections", func(w http.ResponseWriter, req *http.Request) {
				checkViewer(req)
				_, _ = io.WriteString(w, tc.list)
			})
			mux.HandleFunc("GET /hubs/sections/{id}", func(w http.ResponseWriter, req *http.Request) {
				checkViewer(req)
				if id := req.PathValue("id"); id != "100" && id != "101" {
					t.Errorf("queried unrelated section %s", id)
				}
				w.WriteHeader(tc.status)
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			port, err := strconv.Atoi(strings.TrimPrefix(server.URL, "http://127.0.0.1:"))
			if err != nil {
				t.Fatal(err)
			}
			viewer := Viewer{ID: 2, Username: "restricted", PlexToken: "restricted-token", AllowedLibraries: tc.libraries}
			runner := NewRunner(port, true, []Viewer{viewer})
			defer runner.Close()
			client := plexClient("plex-appletv", "Plex for Apple TV", "tvOS", "Apple TV")
			prepared := runner.session(viewer, client)
			prepared.vars["pluginSection"] = "100"
			prepared.vars["pluginCollectionSection"] = "101"
			var requests []sweepRequest
			for _, step := range client.Steps {
				if step.Name == "plugin Recommended" || step.Name == "plugin collection Recommended" {
					requests = append(requests, sweepRequest{
						key:    MatrixRouteKey{Surface: "plex", Method: sweepMethod(step)},
						client: client, step: step, restricted: true,
					})
				}
			}
			if len(requests) != 2 {
				t.Fatalf("found %d plugin sections, want 2", len(requests))
			}
			err = runner.prepareRestrictedPluginHubs(t.Context(), viewer, requests)
			if (err != nil) != tc.wantError {
				t.Fatalf("unexpected section discovery result: %v", err)
			}
			if tc.wantError {
				return
			}
			for _, request := range requests {
				if res := runner.do(t.Context(), "sweep-cold", client, prepared, request.step); res.outcome().success() != tc.wantOK {
					t.Errorf("%s: status %d, expected %d, error %q", request.step.Name, res.Status, res.ExpectedStatus, res.Err)
				}
			}
		})
	}
}

func TestRouteSweepRegisteredConsoleCatalogSearchColdAndWarm(t *testing.T) {
	const path = "/ether/api/catalog/search"
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "q=star&limit=20" || r.Header.Get("X-Ether-Admin-Token") != "test-owner" {
			t.Errorf("unexpected console search query or authorization: %s", r.URL.RawQuery)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"key":"1"}]}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(address.Port())
	if err != nil {
		t.Fatal(err)
	}
	viewer := Viewer{ID: 1, Username: "owner", PlexToken: "test-owner"}
	runner := NewRunner(port, true, []Viewer{viewer})
	client := console()
	runner.SetMatrixRoutes(MatrixRoutes{"console": {{Method: http.MethodPost, Pattern: path}}})
	key := MatrixRouteKey{Surface: "console", Method: http.MethodPost, Pattern: path}
	if !sweepReadRegistration(key) || sweepReadRegistration(MatrixRouteKey{Surface: "console", Method: http.MethodPost, Pattern: "/ether/api/catalog/browse"}) {
		t.Fatal("expected only the named console search POST to be a registered read")
	}
	session := runner.session(viewer, client)
	request := sweepRequest{key: key, client: client, step: runner.sweepStep(client, session, key, "/catalog/search")}
	if phases := request.phases(); !slices.Equal(phases, []string{"cold", "warm"}) {
		t.Fatalf("console search phases = %v", phases)
	}
	for _, phase := range request.phases() {
		result := runner.do(t.Context(), "sweep-"+phase, client, session, request.step)
		if result.Status != http.StatusOK || result.Err != "" || result.Step != "catalog search" ||
			request.registration(result) != key || !sweepRegistrationMatches(key, "POST /api/catalog/search") {
			t.Fatalf("%s console search = %+v", phase, result)
		}
	}
	keyCold := request.sampleKey("cold")
	sample := SweepSample{Status: http.StatusOK, Trace: TraceRecord{Writes: 1}}
	failures := CompareRouteSweep(io.Discard, SweepResults{keyCold: sample}, SweepResults{keyCold: sample})
	if len(failures) != 1 || !slices.Contains(failures[0].Verdicts, sweepWriteVerdict) {
		t.Fatalf("unexpected console search writes did not fail: %+v", failures)
	}
}

func TestMatrixRoutePrefersExactMountedLeaf(t *testing.T) {
	runner := &Runner{http: &http.Client{}}
	runner.SetMatrixRoutes(MatrixRoutes{"console": []conform.Route{
		{Method: "*", Pattern: "/ether/api/example/"},
		{Method: "GET", Pattern: "/ether/api/example/{$}"},
		{Method: "GET", Pattern: "/ether/api/example/{id}"},
	}})
	for path, want := range map[string]string{
		"/ether/api/example/":   "GET /ether/api/example/{$}",
		"/ether/api/example/42": "GET /ether/api/example/{id}",
	} {
		if got := runner.matrixRoute("console", "GET", path); got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
}

func TestMatrixRouteRespectsPlexPathConstraints(t *testing.T) {
	runner := &Runner{http: &http.Client{}}
	runner.SetMatrixRoutes(MatrixRoutes{"plex": {
		{Method: "GET", Pattern: "/library/parts/{part}/{changestamp:[0-9]+}/{file}"},
		{Method: "GET", Pattern: "/library/parts/{part}/{file}"},
		{Method: "*", Pattern: "/{ttype:video|music|audio|subtitles}/:/transcode/universal/ping"},
	}})
	for path, want := range map[string]string{
		"/library/parts/17/12345/file.mp4":   "GET /library/parts/{part}/{changestamp:[0-9]+}/{file}",
		"/library/parts/17/asset/file.mp4":   "",
		"/library/parts/17/file.mp4":         "GET /library/parts/{part}/{file}",
		"/video/:/transcode/universal/ping":  "* /{ttype:video|music|audio|subtitles}/:/transcode/universal/ping",
		"/photos/:/transcode/universal/ping": "",
	} {
		if got := runner.matrixRoute("plex", http.MethodGet, path); got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
}

func TestSweepConsoleExactRootAliases(t *testing.T) {
	const root = "/ether/api/database"
	runner := &Runner{http: &http.Client{}}
	runner.SetMatrixRoutes(addSweepConsoleRootAliases(MatrixRoutes{"console": {
		{Method: "*", Pattern: root},
		{Method: "*", Pattern: root + "/"},
		{Method: http.MethodGet, Pattern: root + "/{$}"},
		{Method: http.MethodHead, Pattern: root + "/{$}"},
	}}))
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for path, pattern := range map[string]string{root: root, root + "/": root + "/{$}"} {
			if got, want := runner.matrixRoute("console", method, path), method+" "+pattern; got != want {
				t.Errorf("%s %s matched %q, want %q", method, path, got, want)
			}
			key := MatrixRouteKey{Surface: "console", Method: method, Pattern: pattern}
			if !sweepRegistrationMatches(key, "GET /api/database/{$}") {
				t.Errorf("%s %s rejected the serving GET registration", method, path)
			}
		}
		if got := runner.matrixRoute("console", method, root+"/unregistered"); got != "" {
			t.Errorf("%s matched an unregistered descendant as %q", method, got)
		}
	}
}
