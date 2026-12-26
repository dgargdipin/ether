package perfharness

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/conform"
)

type SweepSample struct {
	Trace  TraceRecord
	Work   SweepWork
	Issue  string
	Skip   string
	Shape  string
	Status int
	// A present zero means the step expected a 2xx response. Older parts
	// omitted this field and recorded rejected statuses in Issue.
	ExpectedStatus *int `json:",omitempty"`
	// ResponseTime covers the request through the end of its body.
	// Older shard parts and intentionally open streams omit it.
	ResponseTime time.Duration `json:",omitempty"`
	// WarmRepeats stores only additional timing confirmations. Trace and Work
	// always describe the original request.
	WarmRepeats     []time.Duration `json:",omitempty"`
	WarmRepeatIssue string          `json:",omitempty"`
	// OutputRows is the length of the longest list the response returned
	// (responseOutputRows).
	OutputRows  int64                 `json:",omitempty"`
	OrderedPage *sweepPageEvidence    `json:",omitempty"`
	SectionHubs *sweepSectionEvidence `json:",omitempty"`
}

// SweepWork describes work the plan can do before returning SQL rows.
type SweepWork struct {
	// PendingStreamClaim records the evidence for a single cluster admission.
	// No SQL arguments or session data are retained here.
	PendingStreamClaim bool `json:",omitempty"`
	ScanRows           int64
	SortRows           int64
	// ReadSteps is the work the request's reads did with the arguments
	// they ran with: the virtual machine instructions SQLite executed
	// re-running each on the planning clone. It counts every row any loop
	// visited, so it grows with a per-row subquery or a range that reads
	// more of a growing library, which the plan's shape alone cannot show.
	// On PostgreSQL it is the rows the reads' scans read and discarded,
	// from EXPLAIN ANALYZE with the same arguments on the planning copy.
	ReadSteps  int64
	Statements map[string]SweepStatementWork `json:",omitempty"`
}

// SweepStatementWork combines executions of the same normalized SQL.
type SweepStatementWork struct {
	Count     int64
	ScanRows  int64
	SortRows  int64
	ReadSteps int64
	Write     bool
	// Arguments counts the different argument sets the statement ran with
	// in the request, among the executions whose arguments were kept.
	Arguments int `json:",omitempty"`
	// Site is where the statement ran most often.
	Site string `json:",omitempty"`
}

type SweepKey struct {
	MatrixRouteKey
	Phase   string
	Client  string
	Variant string
}

type SweepResults map[SweepKey]SweepSample

type sweepRequest struct {
	key     MatrixRouteKey
	client  Client
	step    Step
	skip    string
	variant bool
	// restricted replays the request as the restricted viewer.
	restricted bool
}

func sweepMethod(step Step) string {
	if step.Method == "" {
		return http.MethodGet
	}
	return step.Method
}

// SweepWorker owns an HTTP listener, a private database clone and its trace
// collector. Routes within each worker are measured sequentially.
type SweepWorker struct {
	Port int
	// Cold starts a fresh App before the next request's prerequisites run.
	// Force restoration of the sealed fixture when confirming a warm overrun.
	Cold func(forceRestore bool) error
	// ConfirmWarm enables timing confirmation for the release comparison.
	ConfirmWarm bool
	// BeforeCold runs immediately before each measured cold request, after
	// its setup requests. It expires caches that keep data for a span of
	// wall-clock time, which setup at one scale would otherwise leave warm.
	BeforeCold   func()
	IssueWebCode func(context.Context, int64) (string, error)
	Trace        func(string) (TraceRecord, SweepWork, error)
}

// SweepRoutes measures registered reads and every client request variant.
// The route matcher checks which handler actually served each request.
func (r *Runner) SweepRoutes(ctx context.Context, owner, portal, restricted Viewer, inventory MatrixRoutes, profileDir string, skips map[MatrixRouteKey]string, tools []SweepTool, include func(SweepKey) bool, plan func(SweepKey), setup func() ([]SweepWorker, error), progress func(SweepKey, SweepSample)) (SweepResults, error) {
	// The console forwards a slashless extension mount to its exact root.
	// Keep the slashful registration intact so it never matches a subtree.
	inventory = addSweepConsoleRootAliases(inventory)
	matching := make(MatrixRoutes, len(inventory))
	for surface, routes := range inventory {
		matching[surface] = slices.Clone(routes)
		if surface != "vela" {
			continue
		}
		head := map[string]bool{}
		for _, route := range routes {
			if route.Method == http.MethodHead {
				head[route.Pattern] = true
			}
		}
		for _, route := range routes {
			if route.Method == http.MethodGet && !head[route.Pattern] {
				route.Method = http.MethodHead
				matching[surface] = append(matching[surface], route)
			}
		}
	}
	r.SetMatrixRoutes(matching)
	clients := MatrixClients(true, false)
	primary := map[string]string{"plex": "plex-appletv", "jellyfin": "infuse-jellyfin", "emby": "emby-sdk", "vela": "vela", "console": "console", "stremio": "stremio"}
	corpus, err := sweepCorpora(profileDir, clients)
	if err != nil {
		return nil, err
	}
	requests := []sweepRequest{}
	for _, client := range clients {
		if primary[client.Surface] == "" {
			continue
		}
		s := r.session(owner, client)
		if client.SignIn != nil {
			login := s
			if client.Surface == "console" {
				login = r.session(portal, client)
			}
			res := r.do(ctx, "sweep-setup", client, login, *client.SignIn)
			if res.Err != "" || login.vars["token"] == "" {
				return nil, fmt.Errorf("%s %s %s: fixture sign-in failed (HTTP %d)", client.Name, sweepMethod(*client.SignIn), client.SignIn.Path, res.Status)
			}
			if client.Surface == "console" {
				s.vars["token"] = login.vars["token"]
				s.vars["sweepContactViewer"] = login.vars["viewerId"]
			}
		}
		if client.Surface == "emby" || client.Surface == "jellyfin" {
			s.vars["position_ticks"] = "1000000"
			s.vars["play_session_id"] = "route-sweep-playback"
		}
		mount := client.SharedPrefix + client.Prefix
		// Use existing fixture discovery, without executing mutation workflows.
		for _, step := range client.Steps {
			if step.Discover != nil && sweepMethod(step) == http.MethodGet && step.Stream == 0 {
				r.do(ctx, "sweep-setup", client, s, step)
			}
		}
		for _, step := range sweepFixtureSteps(client) {
			r.do(ctx, "sweep-setup", client, s, step)
		}
		var rs *session
		if restricted.ID != 0 && client.Surface != "console" {
			var err error
			if rs, err = r.sweepRestrictedSession(ctx, restricted, client, s); err != nil {
				return nil, err
			}
		}
		if client.Surface != "console" {
			client.Steps = append(client.Steps, sweepContractSteps(client)...)
			requests = append(requests, r.sweepClientRequests(client, s, skips)...)
			for _, captured := range corpus {
				if primary[client.Surface] != client.Name || captured.Surface != client.Surface {
					continue
				}
				prepared := r.session(owner, captured)
				maps.Copy(prepared.vars, s.vars)
				if rs != nil {
					maps.Copy(r.session(restricted, captured).vars, rs.vars)
				}
				requests = append(requests, r.sweepClientRequests(captured, prepared, skips)...)
			}
		}
		if primary[client.Surface] != client.Name {
			continue
		}
		explicit := map[MatrixRouteKey]bool{}
		for _, entry := range inventory[client.Surface] {
			explicit[MatrixRouteKey{client.Surface, entry.Method, entry.Pattern}] = true
		}
		for _, entry := range inventory[client.Surface] {
			methods := []string{entry.Method}
			if entry.Method == "*" || (entry.Method == http.MethodGet && client.Surface == "vela") {
				// ServeMux supplies implicit HEAD for a GET registration.
				methods = []string{http.MethodGet, http.MethodHead}
			}
			for _, method := range methods {
				key := MatrixRouteKey{client.Surface, method, entry.Pattern}
				if !sweepReadRegistration(key) {
					continue
				}
				if entry.Method != method && explicit[key] {
					continue
				}
				registered := MatrixRouteKey{client.Surface, entry.Method, entry.Pattern}
				reason := sweepSkip(skips, key, registered)
				relative, mounted := strings.CutPrefix(entry.Pattern, mount)
				if !mounted {
					return nil, fmt.Errorf("%s: registered outside client mount %q", entry.Pattern, mount)
				}
				if client.Surface == "plex" && relative == "/library/sections/{section}/{sub}" && reason == "" {
					// These requests share a router pattern but have different SQL plans.
					for _, leaf := range []string{"all", "collections", "categories", "firstCharacter"} {
						variant := key
						variant.Pattern = mount + "/library/sections/{section}/" + leaf
						step := Step{Method: method, Class: classBrowse,
							Path: "/library/sections/{movieSection}/" + leaf + "?type=1&X-Plex-Container-Start=0&X-Plex-Container-Size=50"}
						requests = append(requests, sweepRequest{key: variant, client: client, step: step})
					}
				}
				step := r.sweepStep(client, s, key, relative)
				if client.Surface == "console" {
					switch {
					case relative == "/me" || strings.HasPrefix(relative, "/me/"):
						step.Headers = sweepPortalHeader
					case relative == "/viewer-groups":
						step.Headers = sweepOwnerHeader
					}
				}
				requests = append(requests, sweepRequest{key: key, client: client, step: step, skip: reason})
			}
		}
	}
	mcp := mcpClient()
	for _, step := range mcp.Steps[:2] {
		r.do(ctx, "sweep-setup", mcp, r.session(owner, mcp), step)
	}
	for _, tool := range tools {
		args, reason := tool.arguments(r.session(owner, clients[0]).vars, owner)
		step := Step{Name: tool.Name, Class: classConsole, Method: http.MethodPost,
			Body:   fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool.Name, args),
			Accept: acceptSweepTool,
		}
		requests = append(requests, sweepRequest{key: MatrixRouteKey{"mcp", http.MethodPost, "/ether/mcp tools/call " + tool.Name}, client: mcp, step: step, skip: reason})
	}
	if restricted.ID != 0 {
		// A restricted viewer's Home runs policy checks the owner's never
		// does. Replay Home, named Plex decision fixtures and reads of
		// surfaces with per-viewer catalogues as that viewer too.
		for _, request := range slices.Clone(requests) {
			if request.skip == "" && sweepRestrictedRequest(request) {
				switch request.key.Surface {
				case "plex":
					if sweepRestrictedPlexDecision(request) {
						// Construct the request anew even if the registered
						// fallback already bound the owner's fixture variables.
						request.step.Path = strings.Replace(plexDecisionFixture, "{movieKey}", "{"+restrictedPlexDecisionMovie+"}", 1)
					}
				case "jellyfin", "emby":
					// Registered fallback steps bind parameters immediately,
					// including the user ID in the path and query.
					if !request.variant {
						mount := request.client.SharedPrefix + request.client.Prefix
						relative := strings.TrimPrefix(request.key.Pattern, mount)
						request.step = r.sweepStep(request.client, r.session(restricted, request.client), request.key, relative)
					}
				}
				request.variant, request.restricted = true, true
				requests = append(requests, request)
			}
		}
	}
	slices.SortStableFunc(requests, func(a, b sweepRequest) int {
		return cmp.Or(cmp.Compare(a.priority(), b.priority()), cmp.Compare(a.key.Surface, b.key.Surface), cmp.Compare(a.key.Pattern, b.key.Pattern), cmp.Compare(a.key.Method, b.key.Method), cmp.Compare(a.variantName(), b.variantName()), cmp.Compare(a.variantID(), b.variantID()))
	})
	requests = slices.CompactFunc(requests, func(a, b sweepRequest) bool {
		return a.key == b.key && a.variant == b.variant && a.restricted == b.restricted && (!a.variant || a.client.Name == b.client.Name && a.variantID() == b.variantID())
	})
	if plan != nil {
		for _, request := range requests {
			for _, phase := range request.phases() {
				plan(request.sampleKey(phase))
			}
		}
	}
	if include != nil {
		requests = slices.DeleteFunc(requests, func(request sweepRequest) bool {
			return !include(request.sampleKey("cold"))
		})
	}
	if err := r.prepareRestrictedPluginHubs(ctx, restricted, requests); err != nil {
		return nil, err
	}
	for _, request := range requests {
		if request.restricted && sweepRestrictedPlexDecision(request) {
			if err := r.discoverRestrictedPlexDecision(ctx, restricted, request.client); err != nil {
				return nil, err
			}
			break
		}
	}
	if r.sweepReversed {
		slices.Reverse(requests)
	}
	results := SweepResults{}
	if len(requests) == 0 {
		return results, errors.New("no requests assigned to route sweep")
	}
	for _, request := range requests {
		for _, phase := range request.phases() {
			sample := SweepSample{Shape: request.step.Name, Skip: request.skip}
			if sample.Skip == "" {
				sample.Issue = "request was not measured"
			}
			results[request.sampleKey(phase)] = sample
		}
	}
	workers, err := setup()
	if err != nil {
		return results, err
	}
	if len(workers) == 0 {
		return results, errors.New("no route sweep workers available")
	}
	errs := make([]error, len(workers))
	var mu sync.Mutex
	var running sync.WaitGroup
	for workerID, worker := range workers {
		running.Go(func() {
			for n := workerID; n < len(requests); n += len(workers) {
				request := requests[n]
				if err := ctx.Err(); err != nil {
					errs[workerID] = err
					return
				}
				viewer := owner
				if request.restricted {
					viewer = restricted
				}
				s, missing, pathOK, coldErr := r.prepareSweepRequest(ctx, worker, viewer, request, false)
				var cold sweepMeasurement
				predecessorUnsettled := false
				for _, phase := range request.phases() {
					key := request.sampleKey(phase)
					sample := SweepSample{Skip: request.skip, Shape: request.step.Name}
					if request.skip == "" && !pathOK {
						sample.Issue = "missing fixture parameter {" + missing + "}"
					}
					if coldErr != nil {
						sample.Issue = "cold setup: " + coldErr.Error()
					} else if predecessorUnsettled {
						sample.Issue = "cold request did not settle"
					} else if request.skip == "" && pathOK {
						measured := r.measureSweepRequest(ctx, worker, request, s, phase)
						sample = measured.sample
						predecessorUnsettled = measured.unsettled
						if phase == "cold" {
							cold = measured
						} else if warmRepeatEligible(worker, request, cold, measured) {
							confirmWarmTiming(&sample, measured, func() (sweepMeasurement, string) {
								return r.repeatSweepWarm(ctx, worker, viewer, request, cold)
							})
						}
					}
					mu.Lock()
					results[key] = sample
					progress(key, sample)
					mu.Unlock()
				}
			}
		})
	}
	running.Wait()
	return results, errors.Join(errs...)
}

func addSweepConsoleRootAliases(inventory MatrixRoutes) MatrixRoutes {
	routes := inventory["console"]
	if len(routes) == 0 {
		return inventory
	}
	aliases := make(map[string][]conform.Route)
	for _, rt := range routes {
		if path, ok := strings.CutSuffix(rt.Pattern, "/{$}"); ok &&
			(rt.Method == http.MethodGet || rt.Method == http.MethodHead) {
			aliases[path] = append(aliases[path], conform.Route{Method: rt.Method, Pattern: path})
		}
	}
	console := make([]conform.Route, 0, len(routes))
	for _, rt := range routes {
		if roots := aliases[rt.Pattern]; rt.Method == "*" && len(roots) != 0 {
			console = append(console, roots...)
			continue
		}
		if rt.Method == "*" && strings.HasSuffix(rt.Pattern, "/") && len(aliases[strings.TrimSuffix(rt.Pattern, "/")]) != 0 {
			continue
		}
		console = append(console, rt)
	}
	out := maps.Clone(inventory)
	out["console"] = console
	return out
}

func sweepReadRegistration(key MatrixRouteKey) bool {
	// The console title picker posts a bounded read to a single registration.
	return key.Method == http.MethodGet || key.Method == http.MethodHead ||
		key == (MatrixRouteKey{Surface: "console", Method: http.MethodPost, Pattern: "/ether/api/catalog/search"})
}

func (r *Runner) sweepStep(client Client, s *session, key MatrixRouteKey, relative string) Step {
	fixture := key
	if fixture.Method == http.MethodHead {
		fixture.Method = http.MethodGet
	}
	if step, ok := r.sweepReadFixtures[fixture]; ok {
		step.Method = key.Method
		if key.Method == http.MethodHead {
			step.Accept = nil
		}
		return step
	}
	mount := client.SharedPrefix + client.Prefix
	if path := sweepSpecialPath(key); path != "" {
		return Step{Name: "sweep " + key.Pattern, Method: key.Method, Class: classStatic, Path: path}
	}
	// Prefer the real client's request when it can reach this registration.
	// Its query, headers and body often carry the window or a second fixture ID.
	for _, step := range client.Steps {
		// A cold Home step is the matrix's first-paint check, listed before
		// the client's own request. The sweep supplies cold and warm itself,
		// as sweepClientRequests does for the clients' rows.
		if step.ColdHome {
			continue
		}
		method := sweepMethod(step)
		if step.Stream != 0 || (method != key.Method && !(key.Method == http.MethodHead && method == http.MethodGet)) ||
			step.ExpectedStatus >= 400 {
			continue
		}
		path, _, ok := expand(step.Path, s.vars)
		if !ok {
			continue
		}
		pattern := r.matrixRoute(client.Surface, key.Method, strings.SplitN(mount+path, "?", 2)[0])
		if pattern == key.Method+" "+key.Pattern || pattern == "* "+key.Pattern {
			step.Method, step.Discover = key.Method, nil
			if key.Method == http.MethodHead {
				step.Accept = nil
			}
			return step
		}
	}
	path := routePlaceholder.ReplaceAllStringFunc(relative, func(token string) string {
		if token == "{$}" {
			return ""
		}
		name, _, _ := strings.Cut(strings.Trim(token, "{}"), ":")
		name = strings.TrimSuffix(name, "...")
		if value := sweepPathValue(key, name, s.vars); value != "" {
			return value
		}
		// An unknown parameter fails coverage and identifies the fixture
		// needed for a new route instead of silently measuring a 404.
		return "{missing_" + strings.Trim(name, "*") + "}"
	})
	// Fixed windows keep both libraries answering the same logical request.
	query := url.Values{}
	switch client.Surface {
	case "plex":
		query.Set("X-Plex-Container-Start", "0")
		query.Set("X-Plex-Container-Size", "24")
		query.Set("count", "12")
		query.Set("limit", "24")
	case "jellyfin", "emby":
		query.Set("Limit", "24")
		query.Set("userId", s.vars["userId"])
	case "console", "vela":
		query.Set("limit", "24")
	}
	if strings.Contains(strings.ToLower(relative), "search") {
		query.Set("query", "star")
		query.Set("q", "star")
		query.Set("searchTerm", "star")
	}
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	return Step{Method: key.Method, Class: classStatic, Path: path}
}

func sweepPathValue(key MatrixRouteKey, name string, vars map[string]string) string {
	if value := vars[name]; value != "" {
		return value
	}
	p := strings.ToLower(key.Pattern)
	switch key.Surface {
	case "plex":
		switch name {
		case "key":
			switch {
			case strings.HasPrefix(p, "/library/collections/"):
				return vars["collectionKey"]
			case strings.HasPrefix(p, "/playlists/"):
				return vars["playlistKey"]
			case strings.Contains(p, "/{sub}/"):
				return "Action"
			case strings.HasSuffix(p, "/parent"), strings.HasSuffix(p, "/grandparent"):
				return vars["episodeKey"]
			case strings.HasSuffix(p, "/children"), strings.HasSuffix(p, "/grandchildren"), strings.HasSuffix(p, "/allleaves"):
				return vars["showKey"]
			default:
				return vars["movieKey"]
			}
		case "id":
			switch {
			case strings.HasPrefix(p, "/accounts/"):
				return vars["plexAccount"]
			case strings.HasPrefix(p, "/devices/"):
				return vars["plexDevice"]
			case strings.HasPrefix(p, "/library/people/"):
				return vars["actorId"]
			case strings.HasPrefix(p, "/library/metadata/"):
				return vars["movieKey"]
			}
		case "sub":
			if strings.HasSuffix(p, "/{key}") {
				return "genre"
			}
			return "all"
		case "element":
			return "thumb"
		case "ts", "version":
			return "1"
		case "identifier":
			return "home.continue"
		case "channel":
			return vars["plexChannel"]
		case "programme":
			return vars["plexProgramme"]
		case "device":
			return vars["plexTuner"]
		case "section":
			return vars["movieSection"]
		case "pq":
			return vars["playQueueID"]
		case "guide":
			return "matrix-sports"
		case "category":
			return "sports"
		case "history":
			return vars["plexHistory"]
		case "dvr":
			return "1"
		case "row":
			return "live-for-you"

		case "ttype":
			return "video"
		case "type":
			return "movie"
		}
	case "jellyfin", "emby":
		if name == "playlistId" {
			return vars["matrixPlaylist"]
		}
		if name == "name" {
			switch {
			case strings.Contains(p, "genre"):
				return "Drama"
			case strings.Contains(p, "/studios/"):
				return "Sweep%20Studio"
			}
		}
		if name == "id" || name == "itemId" {
			switch {
			case strings.Contains(p, "/users/{id}"):
				return vars["userId"]
			case strings.Contains(p, "/shows/"):
				return vars["seriesId"]
			case strings.Contains(p, "/livetv/channels/"):
				return vars["mbLiveChannel"]
			case strings.Contains(p, "/livetv/programs/"):
				return vars["mbLiveProgram"]
			default:
				return vars["movieId"]
			}
		}
	case "vela":
		if name == "id" {
			switch {
			case strings.Contains(p, "/titles/"):
				return vars["velaMovie"]
			case strings.Contains(p, "/playlists/"):
				return vars["velaPlaylist"]
			case strings.Contains(p, "/libraries/"):
				return vars["movieLibrary"]
			case strings.Contains(p, "/collections/"):
				return vars["velaCollection"]
			case strings.Contains(p, "/people/"):
				return vars["velaPerson"]
			}
		}
		if name == "field" {
			return "genre"
		}
	case "console":
		switch {
		case name == "key" && strings.Contains(p, "/pages/"):
			return "home"
		case name == "key":
			return vars["consoleMovieKey"]
		case name == "show":
			return vars["consoleKey"]
		case name == "user":
			return vars["viewerId"]
		case name == "id" && strings.Contains(p, "/collections/"):
			return vars["sweepCollection"]
		case name == "id" && (strings.Contains(p, "/stats/plays/") || strings.Contains(p, "/activity/plays/")):
			return "route-sweep-play"
		case name == "plugin":
			return vars["consolePlugin"]
		case name == "field" || name == "facet":
			return "genre"
		case name == "library":
			return "1"
		case name == "ref":
			return vars["consoleItemRef"]
		case name == "app" && strings.Contains(p, "/releases/"):
			return "radarr"
		case name == "surface" && strings.Contains(p, "/me/apps/"):
			return "jellyfin"
		case name == "id" && strings.Contains(p, "/setup/presets/"):
			return "torrentio"
		case name == "id" && strings.Contains(p, "/viewers/"):
			return vars["viewerId"]
		case name == "id" && strings.Contains(p, "/users/"):
			return vars["viewerId"]
		case name == "id" && strings.Contains(p, "/frontends/"):
			return "jellyfin"
		case name == "id" && strings.Contains(p, "/libraries/"):
			return vars["pluginLibrary"]
		case name == "surface" && strings.Contains(p, "/apps/"):
			return "jellyfin"
		}
	}
	switch name {
	case "index", "offset", "start":
		return "0"
	case "language":
		return "eng"
	case "page":
		return "home"
	case "type", "kind", "imageType":
		return "Primary"
	}
	return ""
}

// SweepTool mirrors the registered HTTP-visible MCP tool's input schema.
type SweepTool struct {
	Name        string
	Schema      map[string]any
	FixtureArgs json.RawMessage
}

func (tool SweepTool) arguments(vars map[string]string, owner Viewer) ([]byte, string) {
	// These tools require outside services or resources absent from the fixture.
	switch tool.Name {
	case "web_search", "web_fetch", "collection_draft":
		return nil, "requires an external network or generation provider"
	case "approval_status", "flow_get", "flow_runs", "release_health":
		return nil, "requires a staged approval, flow or provider release"
	}
	if tool.FixtureArgs != nil {
		return tool.FixtureArgs, ""
	}
	fixture := map[string]any{
		"query": "star", "titleKey": vars["movieKey"], "viewerId": owner.ID,
		"pageSize": 24, "limit": 24, "pageId": "home",
	}
	args := map[string]any{}
	properties, _ := tool.Schema["properties"].(map[string]any)
	for key := range properties {
		if value, ok := fixture[key]; ok && value != "" {
			args[key] = value
		}
	}
	// Check new required inputs explicitly. RPC errors otherwise look like
	// successful HTTP responses and can mask work behind validation.
	schema, _ := json.Marshal(tool.Schema)
	var required struct{ Required []string }
	_ = json.Unmarshal(schema, &required)
	for _, key := range required.Required {
		if _, ok := args[key]; !ok {
			// Use an invalid call to surface missing fixture coverage as a failure.
			return []byte("{}"), ""
		}
	}
	body, _ := json.Marshal(args)
	return body, ""
}

func acceptSweepTool(body []byte) bool {
	var response struct {
		Result *struct {
			IsError           bool
			StructuredContent struct{ OK *bool }
		}
		Error json.RawMessage
	}
	if json.Unmarshal(body, &response) != nil || response.Result == nil || response.Result.IsError || len(response.Error) != 0 {
		return false
	}
	ok := response.Result.StructuredContent.OK
	return ok == nil || *ok
}

// Only these responses are independent of serving caches. Requests still get
// their own request memo and a worker discards the clone after any write.
func staticSweepRank(key MatrixRouteKey) int {
	switch key.Pattern {
	case "/identity", "/clients/profiles", "/clients/profiles/", "/updater/status",
		"/jellyfin/System/Ping", "/emby/System/Ping":
		return 0
	default:
		return 1
	}
}

func sweepRegistrationMatches(key MatrixRouteKey, registration string) bool {
	method, pattern, ok := strings.Cut(registration, " ")
	if !ok {
		return false
	}
	switch key.Surface {
	case "mcp":
		return method == "*" && pattern == "/ether/mcp"
	case "plex":
		if pattern == "/library/sections/{section}/{sub}" {
			switch key.Pattern {
			case "/library/sections/{section}/all", "/library/sections/{section}/collections",
				"/library/sections/{section}/categories", "/library/sections/{section}/firstCharacter":
				pattern = key.Pattern
			}
		}
	case "console":
		pattern = "/ether" + pattern
		if root, ok := strings.CutSuffix(pattern, "/{$}"); ok && root == key.Pattern {
			pattern = root
		}
	case "jellyfin", "emby", "stremio":
		// Mounted under the surface's prefix; the handler records its own
		// pattern without it.
		pattern = "/" + key.Surface + pattern
	}
	return pattern == key.Pattern && (method == key.Method || method == "*" ||
		key.Method == http.MethodHead && method == http.MethodGet && (key.Surface == "console" || key.Surface == "vela"))
}

// Plex clients send these viewer actions as GET requests. Match the exact
// route and method so browse routes and HEAD retain the zero-write rule.
func sweepPlexGETAction(key SweepKey) bool {
	if key.Surface != "plex" || key.Method != http.MethodGet {
		return false
	}
	path, _, _ := strings.Cut(key.Pattern, "?")
	switch path {
	case "/:/timeline", "/:/rate", "/:/scrobble", "/:/unscrobble":
		return true
	}
	return false
}

// A decision starts playback preparation. With an enforced cluster limit
// a new preparation has to reserve one slot while the admission lock is held.
// Require the same action at both sizes. An extra write or transaction, HEAD,
// an unrecognised statement or missing evidence still fails the read check.
func sweepPlexAdmission(key SweepKey, small, large SweepSample) bool {
	path, _, _ := strings.Cut(key.Pattern, "?")
	if key.Surface != "plex" || key.Method != http.MethodGet || path != "/video/:/transcode/universal/decision" {
		return false
	}
	claim := func(s SweepSample) bool {
		return s.Status == http.StatusOK && s.Work.PendingStreamClaim &&
			s.Trace.Writes == 1 && s.Trace.WriteTransactions == 1
	}
	return claim(small) && claim(large)
}

// CompareRouteSweep reports every registration and ranks failing requests by
// writes, read growth, scan growth, then large-library DB time.
func CompareRouteSweep(w io.Writer, small, large SweepResults) []SweepFailure {
	failures, _ := compareRouteSweep(w, small, large, false)
	return failures
}

// CompareRouteSweepForCI retains work-budget violations and slow responses as
// diagnostic evidence: a shared runner can take three times as long for the same
// work. Coverage, HTTP outcomes, response contracts and a warm page that takes
// more than sweepStuckLimit still gate CI.
func CompareRouteSweepForCI(w io.Writer, small, large SweepResults) (failures, diagnostics []SweepFailure) {
	return compareRouteSweep(w, small, large, true)
}

func compareRouteSweep(w io.Writer, small, large SweepResults, reportWork bool) ([]SweepFailure, []SweepFailure) {
	keys := make(map[SweepKey]bool, len(small)+len(large))
	for key := range small {
		keys[key] = true
	}
	for key := range large {
		keys[key] = true
	}
	type row struct {
		key                 SweepKey
		s, l                SweepSample
		why                 string
		issues, diagnostics []string
	}
	rows := make([]row, 0, len(keys))
	for key := range keys {
		s, sok := small[key]
		l, lok := large[key]
		var issues, diagnostics []string
		work := &issues
		if reportWork {
			work = &diagnostics
		}
		writes := func(sample SweepSample) int64 {
			return sample.Trace.Writes + sample.Trace.WriteTransactions
		}
		if !sok || !lok || s.Skip != l.Skip {
			issues = append(issues, "different route coverage across scales")
		}
		if s.Skip == "" && l.Skip == "" && s.Shape != l.Shape {
			issues = append(issues, "different fixture request shapes across scales")
		}
		if sweepComparable(s, l) && s.Status != l.Status {
			issues = append(issues, fmt.Sprintf("HTTP status differs across scales (%d → %d)", s.Status, l.Status))
		}
		if s.Issue != "" {
			issues = append(issues, "small: "+s.Issue)
		}
		if l.Issue != "" {
			issues = append(issues, "large: "+l.Issue)
		}
		if (sweepReadRegistration(key.MatrixRouteKey) || key.Surface == "mcp") && !sweepPlexGETAction(key) &&
			max(writes(s), writes(l)) > 0 && !sweepPlexAdmission(key, s, l) {
			*work = append(*work, sweepWriteVerdict)
		}
		for _, scale := range []struct {
			name   string
			sample SweepSample
			ok     bool
		}{{"small", s, sok}, {"large", l, lok}} {
			if scale.ok && scale.sample.Skip == "" {
				if scale.sample.WarmRepeatIssue != "" {
					issues = append(issues, scale.name+": "+scale.sample.WarmRepeatIssue)
				}
				if scale.sample.Issue == "" && !sweepHasResponse(scale.sample) {
					issues = append(issues, fmt.Sprintf("%s: request failed (HTTP %d)", scale.name, scale.sample.Status))
				}
				if took := scale.sample.warmResponseTime(); key.Phase == "warm" && took > sweepStuckLimit {
					issues = append(issues, scale.name+" "+sweepStuckVerdict)
				} else if key.Phase == "warm" && took > sweepWarmLimit {
					*work = append(*work, scale.name+" "+sweepTimeVerdict)
				}
				if budget := sweepClientBudget(key, scale.sample); budget != "" {
					*work = append(*work, scale.name+": "+budget)
				}
				if loops := sweepItemLoops(scale.sample.Work); loops != "" {
					*work = append(*work, scale.name+": "+sweepLoopVerdict+": "+loops)
				}
			}
		}
		if sweepComparable(s, l) && s.Status == l.Status {
			*work = appendSweepScaleIssues(*work, key.Phase, s, l)
		}
		verdict := "ok"
		if len(issues) > 0 {
			verdict = "FAIL: " + strings.Join(issues, "; ")
		} else if s.Skip != "" {
			verdict = "skip: " + s.Skip
		} else if sweepPlexAdmission(key, s, l) {
			verdict = "ok (one pending stream reservation at each size)"
		}
		if len(diagnostics) != 0 {
			diagnostic := "DIAGNOSTIC: " + strings.Join(diagnostics, "; ")
			if len(issues) == 0 {
				verdict = diagnostic
			} else {
				verdict += "; " + diagnostic
			}
		}
		rows = append(rows, row{key, s, l, verdict, issues, diagnostics})
	}
	slices.SortFunc(rows, func(a, b row) int {
		if (len(a.issues) != 0) != (len(b.issues) != 0) {
			return cmp.Compare(len(b.issues), len(a.issues))
		}
		if (len(a.diagnostics) != 0) != (len(b.diagnostics) != 0) {
			return cmp.Compare(len(b.diagnostics), len(a.diagnostics))
		}
		writes := func(r row) int64 {
			return max(r.s.Trace.Writes+r.s.Trace.WriteTransactions, r.l.Trace.Writes+r.l.Trace.WriteTransactions)
		}
		return cmp.Or(cmp.Compare(writes(b), writes(a)),
			cmp.Compare(b.l.Trace.Queries-b.s.Trace.Queries, a.l.Trace.Queries-a.s.Trace.Queries),
			cmp.Compare(b.l.Work.ScanRows-b.s.Work.ScanRows, a.l.Work.ScanRows-a.s.Work.ScanRows),
			cmp.Compare(b.l.Trace.DBTime, a.l.Trace.DBTime), cmp.Compare(a.key.Surface, b.key.Surface),
			cmp.Compare(a.key.Pattern, b.key.Pattern), cmp.Compare(a.key.Method, b.key.Method), cmp.Compare(a.key.Phase, b.key.Phase), cmp.Compare(a.key.Client, b.key.Client), cmp.Compare(a.key.Variant, b.key.Variant))
	})
	fmt.Fprintln(w, "### Route scaling sweep")
	fmt.Fprintln(w, "The PMS-style reference estimates statement counts for a batched implementation and is for review.")
	fmt.Fprintln(w, "| Surface | Client | Request | Scenario | Cache | HTTP S/L | Statements S/L | Writes S/L | Write transactions S/L | SQL rows S/L | Est. scan rows S/L | Est. SQLite sort rows S/L | Read steps S/L | Output rows S/L | DB time S/L | PMS-style reference | Verdict |")
	fmt.Fprintln(w, "|---|---|---|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|---|")
	failures := make([]SweepFailure, 0)
	diagnostics := make([]SweepFailure, 0)
	for _, row := range rows {
		a, b := row.s.Trace, row.l.Trace
		shape := row.s.Shape
		if shape == "" {
			shape = row.l.Shape
		}
		fmt.Fprintf(w, "| %s | %s | %s %s | %s | %s | %d/%d | %d/%d | %d/%d | %d/%d | %d/%d | %d/%d | %d/%d | %d/%d | %d/%d | %s / %s | %s | %s |\n",
			row.key.Surface, sweepReportText(row.key.Client), row.key.Method, sweepReportText(row.key.Pattern), sweepReportText(shape), row.key.Phase,
			row.s.Status, row.l.Status, a.Queries, b.Queries, a.Writes, b.Writes, a.WriteTransactions, b.WriteTransactions, a.Rows, b.Rows,
			row.s.Work.ScanRows, row.l.Work.ScanRows, row.s.Work.SortRows, row.l.Work.SortRows, row.s.Work.ReadSteps, row.l.Work.ReadSteps,
			row.s.OutputRows, row.l.OutputRows, a.DBTime, b.DBTime,
			sweepPMSComparison(row.key, a, b), sweepReportText(row.why))
		if row.s.ResponseTime > 0 || row.l.ResponseTime > 0 {
			fmt.Fprintf(w, "  Response time (small/large) %s / %s\n",
				sweepResponseTime(row.s.ResponseTime), sweepResponseTime(row.l.ResponseTime))
		}
		writeSweepWarmRepeats(w, "small", row.s)
		writeSweepWarmRepeats(w, "large", row.l)
		for _, side := range []struct {
			label   string
			page    *sweepPageEvidence
			section *sweepSectionEvidence
		}{{"small", row.s.OrderedPage, row.s.SectionHubs}, {"large", row.l.OrderedPage, row.l.SectionHubs}} {
			if side.page != nil {
				fmt.Fprintf(w, "  %s ordered page | items %d | ID order SHA-256 %s", side.label, side.page.Items, side.page.OrderSHA256)
				if side.page.Total != nil {
					fmt.Fprintf(w, " | total %d", *side.page.Total)
				}
				fmt.Fprintln(w)
			}
			if side.section != nil {
				fmt.Fprintf(w, "  %s movie section | JSON decoded %t | top-level hubs %d | partial %t\n",
					side.label, side.section.JSON, side.section.Hubs, side.section.Partial)
			}
		}
		evidence := newSweepFailure(row.key, shape, append(slices.Clone(row.issues), row.diagnostics...), row.s, row.l)
		evidence.writeNotes(w)
		if len(row.issues) != 0 {
			failure := evidence
			failure.Verdicts = evidence.Verdicts[:len(row.issues)]
			failures = append(failures, failure)
		}
		if len(row.diagnostics) != 0 {
			evidence.Verdicts = evidence.Verdicts[len(row.issues):]
			diagnostics = append(diagnostics, evidence)
		}
	}
	reportSweepClientCounts(w, small, large)
	return failures, diagnostics
}

var sweepReportEscaper = strings.NewReplacer("|", "\\|", "\r", " ", "\n", " ")

func sweepReportText(value string) string {
	return sweepReportEscaper.Replace(RedactSweepReportText(value))
}

func sweepPMSComparison(key SweepKey, small, large TraceRecord) string {
	if small.Tag == "" && large.Tag == "" {
		return "—"
	}
	path, _, _ := strings.Cut(strings.ToLower(key.Pattern), "?")
	estimate := "3 (access, lookup, details)"
	switch {
	case staticSweepRank(key.MatrixRouteKey) == 0:
		estimate = "0 (static)"
	case strings.Contains(path, "/hubs") || strings.Contains(path, "/rows") || strings.Contains(path, "/recommended"):
		estimate = "5 (access, rows, items, details, viewer state)"
	case strings.Contains(path, "/collections") || strings.Contains(path, "/playlists") || strings.Contains(path, "/sections") ||
		strings.Contains(path, "/items") || strings.Contains(path, "/children") || strings.Contains(path, "/search"):
		estimate = "4 (access, page, details, viewer state)"
	}
	if max(small.Queries, large.Queries) > 10 {
		estimate += " **review**"
	}
	return estimate
}

func reportSweepClientCounts(w io.Writer, small, large SweepResults) {
	type counts struct{ registered, measured, skipped int }
	inventory := map[[2]string]counts{}
	seen := map[SweepKey]bool{}
	for _, scale := range []SweepResults{small, large} {
		for key := range scale {
			if key.Client == "" || key.Phase != "cold" || seen[key] {
				continue
			}
			seen[key] = true
			id := [2]string{key.Surface, key.Client}
			count := inventory[id]
			count.registered++
			s, l := small[key], large[key]
			if s.Skip != "" && s.Skip == l.Skip {
				count.skipped++
			} else if s.Trace.Tag != "" && l.Trace.Tag != "" && s.Issue == "" && l.Issue == "" {
				count.measured++
			}
			inventory[id] = count
		}
	}
	fmt.Fprintln(w, "\n### Requests added by client traffic")
	fmt.Fprintln(w, "| Surface | Client | Requests | Measured at both scales | Allow-listed |")
	fmt.Fprintln(w, "|---|---|---:|---:|---:|")
	keys := slices.SortedFunc(maps.Keys(inventory), func(a, b [2]string) int {
		return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1]))
	})
	for _, key := range keys {
		count := inventory[key]
		fmt.Fprintf(w, "| %s | %s | %d | %d | %d |\n", key[0], sweepReportText(key[1]), count.registered, count.measured, count.skipped)
	}
}
