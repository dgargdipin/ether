package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/agent"
	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/resolver"
)

func TestMCPBuiltinToolsAndEndToEndWorkflow(t *testing.T) {
	const proxyKey = "mcp-hosting-test-shared-secret"
	const publicHost = "ether.example.com"
	const publicOrigin = "https://" + publicHost
	t.Setenv(config.PublicURLEnv, publicOrigin+":443")
	t.Setenv("ETHER_PROXY_AUTH_HEADER", "X-Ether-Console-Key")
	t.Setenv("ETHER_PROXY_AUTH_SECRET", proxyKey)
	t.Setenv(config.TrustedProxiesEnv, "127.0.0.1/32")
	t.Setenv("ETHER_POLICY_REQUIRE", "console.require-proxy-key")
	ctx := context.Background()
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: false}}
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	a, err := New(ctx, Options{
		DataDir: dir,
		Version: "2.0.0-test",
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)

	// 1. Verify all 93 built-in tools are registered in both the tool catalogue
	// and the descriptor registry (extend.KindTool). web_search and web_fetch
	// are among them but stay invisible to MCP principals.
	toolDescs := a.extendRT.registry.List(extend.KindTool)
	if len(toolDescs) != 93 {
		t.Fatalf("expected 93 extend.KindTool descriptors, got %d", len(toolDescs))
	}

	owner := tools.Principal{IsOwner: true, Surface: "mcp", Scopes: []string{"full"}}
	viewer := tools.Principal{Surface: "mcp", Scopes: []string{"full"}}
	ownerRead := tools.Principal{IsOwner: true, Surface: "mcp", Scopes: []string{"read"}}
	for _, tc := range []struct {
		name     string
		readOnly bool
	}{
		{"audit_log_list", true},
		{"backup_list", true},
		{"catalog_search", true},
		{"client_diagnostics", true},
		{"start_fresh", false},
		{"arr_options", true},
		{"arr_title_state", true},
		{"arr_title_apply", false},
		{"updates_resume_automatic", false},
		{"plex_boost_dialog_get", true},
		{"plex_boost_dialog_set", false},
		{"viewer_create", false},
		{"viewer_deactivate", false},
		{"viewer_reactivate", false},
	} {
		tool, found := a.extendRT.tools.Lookup(ctx, owner, tc.name)
		if !found || tool.ReadOnly != tc.readOnly {
			t.Errorf("owner MCP tool %s: found=%v, read-only=%v, want read-only=%v", tc.name, found, tool.ReadOnly, tc.readOnly)
		}
		if _, found := a.extendRT.tools.Lookup(ctx, viewer, tc.name); found {
			t.Errorf("viewer can access owner MCP tool %s", tc.name)
		}
		if !tc.readOnly {
			if _, found := a.extendRT.tools.Lookup(ctx, ownerRead, tc.name); found {
				t.Errorf("read-only MCP connection can access write tool %s", tc.name)
			}
		}
	}

	// Route-to-tool coverage for the existing guide match endpoint. Both MCP
	// and Ask Ether must resolve to the same owner-gated service operation.
	guideProbe := httptest.NewRecorder()
	a.livetv.Handler().ServeHTTP(guideProbe, httptest.NewRequest("POST", "/guide/match", strings.NewReader(`{"ai":"estimate"}`)))
	foundGuideRoute := guideProbe.Code == http.StatusOK
	guideTool, foundGuideTool := a.extendRT.tools.Lookup(ctx, tools.Principal{IsOwner: true, Surface: "mcp", Scopes: []string{"full"}}, "livetv_guide_match")
	if !foundGuideRoute || !foundGuideTool || guideTool.ReadOnly {
		t.Fatal("guide matching route lacks an owner-gated MCP tool")
	}
	t.Log("GUIDE_ROUTE_TOOL_COVERAGE PASS: POST /guide/match → livetv_guide_match (owner approval required)")

	for _, tc := range []struct {
		method, path, tool, body string
		readOnly                 bool
	}{
		{"GET", "/groups", "livetv_groups", "", true},
		{"POST", "/groups/guide-tabs", "livetv_guide_tabs_add", `{"sourceId":"missing","names":["News"]}`, false},
		{"POST", "/groups/bulk", "livetv_groups_bulk", `{"ids":["missing"],"action":"delete"}`, false},
	} {
		rec := httptest.NewRecorder()
		a.livetv.Handler().ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
		tl, found := a.extendRT.tools.Lookup(ctx, tools.Principal{IsOwner: true, Surface: "mcp", Scopes: []string{"full"}}, tc.tool)
		if (rec.Code != http.StatusOK && !strings.Contains(rec.Body.String(), `"code":"livetv"`)) || !found || tl.ReadOnly != tc.readOnly {
			t.Fatalf("%s %s route and MCP coverage: %d %q, tool found=%v", tc.method, tc.path, rec.Code, rec.Body, found)
		}
	}

	// Create local owner account and issue an owner console token.
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	ownerID, err := local.CreateOwner(ctx, "owner", "correct-horse-battery-staple")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	ownerToken, err := grants.Issue(ctx, ownerID, nil, "owner", core.Device{ID: "console-test"})
	if err != nil {
		t.Fatal(err)
	}

	// Direct or tokenless setup access must not mint owner grants.
	pairingHandler, err := a.buildMCPPairing()
	if err != nil {
		t.Fatal(err)
	}
	denied := httptest.NewRecorder()
	pairingHandler.Handler().ServeHTTP(denied, httptest.NewRequest(http.MethodPost, "http://localhost/authorization", strings.NewReader(`{}`)))
	if denied.Code != http.StatusForbidden {
		t.Fatalf("missing owner access: %d", denied.Code)
	}

	// Seed a title, playback history, resolver history trace, and a server log entry.
	movieKey := core.MovieKey(550)
	title := core.Title{
		Key:           movieKey,
		Type:          core.TypeMovie,
		IDs:           core.IDs{TMDB: 550, IMDB: "tt0113277"},
		Title:         "Heat",
		Year:          1995,
		Summary:       "A group of professional bank robbers start to feel the heat from LAPD.",
		ContentRating: "R",
		Rating:        8.3,
		Popularity:    90,
		VoteCount:     5000,
		Released:      time.Date(1995, 12, 15, 0, 0, 0, 0, time.UTC),
	}
	if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}
	// Commit the fixture before the MCP history reader queries the database.
	if err := a.state.ScrobbleMany(ctx, ownerID, []core.RatingKey{movieKey}); err != nil {
		t.Fatal(err)
	}

	trace := resolver.Trace{
		At:             time.Now().Add(-2 * time.Hour).UTC(),
		TitleKey:       movieKey,
		TitleName:      "Heat (1995)",
		Profile:        "Balanced",
		Winner:         "rel-heat-bad",
		SearchDuration: 110 * time.Millisecond,
		TotalDuration:  290 * time.Millisecond,
		Candidates: []resolver.CandidateTrace{
			{
				ReleaseID:     "rel-heat-bad",
				Name:          "Heat.1995.2160p.WEB-DL.DDP5.1.H.265-BADGRP",
				Indexer:       "NZBGeek",
				Score:         94,
				Size:          16 << 30,
				Height:        2160,
				Attempted:     true,
				HealthChecked: true,
				Healthy:       false,
				Reason:        "missing articles on primary provider during stream",
			},
			{
				ReleaseID:     "rel-heat-good",
				Name:          "Heat.1995.1080p.BluRay.x264-SPARKS",
				Indexer:       "DrunkenSlug",
				Score:         88,
				Size:          9 << 30,
				Height:        1080,
				Attempted:     false,
				HealthChecked: true,
				Healthy:       true,
			},
		},
	}
	rawTrace, _ := json.Marshal(trace)
	if _, err := a.db.ExecContext(ctx,
		`INSERT INTO resolver_history(resolved_at, rating_key, title_name, profile, release_id, release_name, indexer, size, error, failover, pinned, candidates, trace)
		 VALUES (?,?,?,?,?,?,?,?,?,0,0,2,?)`,
		trace.At.Unix(), int64(movieKey), trace.TitleName, trace.Profile,
		"rel-heat-bad", "Heat.1995.2160p.WEB-DL.DDP5.1.H.265-BADGRP", "NZBGeek", int64(16<<30),
		"article missing during playback", string(rawTrace)); err != nil {
		t.Fatal(err)
	}
	a.log.Warn("stream stalled on missing article", "title", "Heat", "release", "rel-heat-bad")

	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)

	for _, path := range []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/ether/mcp",
		"/.well-known/oauth-authorization-server",
	} {
		req := httptest.NewRequest(http.MethodGet, srv.URL+path, nil)
		req.Header.Set("X-Forwarded-For", "203.0.113.30")
		req.RemoteAddr = "127.0.0.1:4545"
		got := httptest.NewRecorder()
		a.Handler().ServeHTTP(got, req)
		if got.Code != http.StatusOK {
			t.Fatalf("direct discovery at %s: %d", path, got.Code)
		}
	}
	req := httptest.NewRequest(http.MethodPost, srv.URL+"/ether/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.RemoteAddr = "127.0.0.1:4545"
	req.Header.Set("X-Ether-Console-Key", proxyKey)
	req.Header.Set("Content-Type", "application/json")
	got := httptest.NewRecorder()
	a.Handler().ServeHTTP(got, req)
	if got.Code != http.StatusUnauthorized || got.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("console key without MCP grant: %d, %s", got.Code, got.Body.String())
	}

	// Simulate the HTTP request Traefik sends after terminating public HTTPS.
	proxyCall := func(method, host, path, body string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:4545"
		req.Header.Set("X-Forwarded-For", "203.0.113.30")
		req.Header.Set("X-Forwarded-Proto", "https")
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		rec := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, req)
		return rec
	}
	for path, fields := range map[string]map[string]any{
		"/.well-known/oauth-protected-resource": {
			"resource": publicOrigin + "/ether/mcp", "authorization_servers": []any{publicOrigin},
		},
		"/.well-known/oauth-protected-resource/ether/mcp": {
			"resource": publicOrigin + "/ether/mcp", "authorization_servers": []any{publicOrigin},
		},
		"/.well-known/oauth-authorization-server": {
			"issuer":                 publicOrigin,
			"authorization_endpoint": publicOrigin + "/ether/oauth/authorize",
			"registration_endpoint":  publicOrigin + "/ether/oauth/register",
			"token_endpoint":         publicOrigin + "/ether/oauth/token",
		},
	} {
		rec := proxyCall(http.MethodGet, publicHost, path, "", nil)
		var got map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("public discovery at %s: %d %s", path, rec.Code, rec.Body)
		}
		for key, want := range fields {
			if !reflect.DeepEqual(got[key], want) {
				t.Errorf("public discovery at %s %s = %v, want %v", path, key, got[key], want)
			}
		}
	}
	challenged := proxyCall(http.MethodPost, publicHost+":443", "/ether/mcp", "{}", map[string]string{"Origin": publicOrigin})
	wantChallenge := `Bearer resource_metadata="` + publicOrigin + `/.well-known/oauth-protected-resource/ether/mcp"`
	if challenged.Code != http.StatusUnauthorized || challenged.Header().Get("WWW-Authenticate") != wantChallenge {
		t.Fatalf("public challenge: %d %q", challenged.Code, challenged.Header().Get("WWW-Authenticate"))
	}
	for _, tc := range []struct {
		host, origin string
		postStatus   int
		allowOrigin  string
	}{
		{publicHost + ":443", publicOrigin, http.StatusUnauthorized, publicOrigin},
		{publicHost, "http://" + publicHost, http.StatusForbidden, ""},
		{publicHost, publicOrigin + ":8443", http.StatusForbidden, ""},
		{"unlisted.example.net", "https://unlisted.example.net", http.StatusMisdirectedRequest, ""},
	} {
		headers := map[string]string{"Origin": tc.origin, "X-Forwarded-Host": publicHost}
		if rec := proxyCall(http.MethodPost, tc.host, "/ether/mcp", "{}", headers); rec.Code != tc.postStatus {
			t.Errorf("POST Host %s Origin %s: %d, want %d", tc.host, tc.origin, rec.Code, tc.postStatus)
		}
		rec := proxyCall(http.MethodOptions, tc.host, "/ether/mcp", "", headers)
		if got := rec.Header().Get("Access-Control-Allow-Origin"); rec.Code != http.StatusNoContent || got != tc.allowOrigin {
			t.Errorf("preflight Host %s Origin %s: %d %q, want 204 %q", tc.host, tc.origin, rec.Code, got, tc.allowOrigin)
		}
	}

	// Pair through the public OAuth endpoints and authenticated console API.
	reg := proxyCall(http.MethodPost, publicHost, "/ether/oauth/register",
		`{"client_name":"Claude Desktop","redirect_uris":["http://127.0.0.1:9876/cb"]}`,
		map[string]string{"Content-Type": "application/json"})
	var registration struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(reg.Body.Bytes(), &registration); err != nil || reg.Code != http.StatusCreated {
		t.Fatalf("registration %d %v", reg.Code, err)
	}
	verifier := strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	redirect := "http://127.0.0.1:9876/cb"
	params := url.Values{"response_type": {"code"}, "client_id": {registration.ClientID}, "redirect_uri": {redirect}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}, "scope": {"full"}, "resource": {publicOrigin + ":443/ether/mcp"}}
	authorizePath := "/ether/oauth/authorize?"
	if blocked := proxyCall(http.MethodGet, publicHost, authorizePath+params.Encode(), "", nil); blocked.Code != http.StatusForbidden {
		t.Fatalf("authorize without proxy admission: %d", blocked.Code)
	}
	browserHeaders := map[string]string{"X-Ether-Console-Key": proxyKey, "Origin": publicOrigin}
	params.Set("resource", "http://"+publicHost+"/ether/mcp")
	if wrong := proxyCall(http.MethodGet, publicHost, authorizePath+params.Encode(), "", browserHeaders); wrong.Code != http.StatusBadRequest {
		t.Fatalf("authorize with HTTP resource: %d", wrong.Code)
	}
	params.Set("resource", publicOrigin+":443/ether/mcp")
	auth := proxyCall(http.MethodGet, publicHost, authorizePath+params.Encode(), "", browserHeaders)
	if auth.Code != http.StatusSeeOther {
		t.Fatalf("authorize: %d %s", auth.Code, auth.Body)
	}
	location, err := url.Parse(auth.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"request": location.Query().Get("request"), "approve": true})
	oauthApproveReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/ether/api/agent/mcp/authorization", bytes.NewReader(body))
	oauthApproveReq.Header.Set("Authorization", "Bearer "+ownerToken)
	oauthApproveReq.Header.Set("X-Ether-Console-Key", proxyKey)
	oauthApproveReq.Header.Set("Content-Type", "application/json")
	oauthApproveReq.Header.Set("X-Ether-Request", "1")
	approval, err := http.DefaultClient.Do(oauthApproveReq)
	if err != nil {
		t.Fatal(err)
	}
	defer approval.Body.Close()
	var approved struct {
		Redirect string `json:"redirect"`
	}
	if err := json.NewDecoder(approval.Body).Decode(&approved); err != nil || approval.StatusCode != 200 {
		t.Fatalf("approval %d %v", approval.StatusCode, err)
	}
	dest, err := url.Parse(approved.Redirect)
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {registration.ClientID}, "redirect_uri": {redirect}, "code": {dest.Query().Get("code")}, "code_verifier": {verifier}}
	tokenPath := "/ether/oauth/token"
	formHeaders := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	form.Set("resource", publicOrigin+":8443/ether/mcp")
	if wrong := proxyCall(http.MethodPost, publicHost, tokenPath, form.Encode(), formHeaders); wrong.Code != http.StatusBadRequest {
		t.Fatalf("exchange with wrong resource port: %d", wrong.Code)
	}
	form.Set("resource", publicOrigin+"/ether/mcp")
	if wrong := proxyCall(http.MethodPost, publicHost+":8443", tokenPath, form.Encode(), formHeaders); wrong.Code != http.StatusBadRequest {
		t.Fatalf("exchange on wrong origin: %d", wrong.Code)
	}
	// The token endpoint can infer the same resource even when Host includes :443.
	form.Del("resource")
	exchange := proxyCall(http.MethodPost, publicHost+":443", tokenPath, form.Encode(), formHeaders)
	var issued struct {
		Token string `json:"access_token"`
	}
	if err := json.Unmarshal(exchange.Body.Bytes(), &issued); err != nil || exchange.Code != http.StatusOK {
		t.Fatalf("token %d %v", exchange.Code, err)
	}
	mcpToken := issued.Token

	mcpCall := func(toolName string, args map[string]any) map[string]any {
		t.Helper()
		rpcBody, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      toolName,
				"arguments": args,
			},
		})
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/ether/mcp", bytes.NewReader(rpcBody))
		req.Header.Set("Authorization", "Bearer "+mcpToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("MCP tools/call %s HTTP %d: %s", toolName, resp.StatusCode, string(b))
		}
		var out struct {
			Result struct {
				StructuredContent map[string]any `json:"structuredContent"`
				IsError           bool           `json:"isError"`
			} `json:"result"`
			Error *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if out.Error != nil {
			t.Fatalf("MCP tools/call %s RPC error %d: %s", toolName, out.Error.Code, out.Error.Message)
		}
		if out.Result.IsError {
			t.Fatalf("MCP tools/call %s returned tool error: %v", toolName, out.Result.StructuredContent)
		}
		return out.Result.StructuredContent
	}

	decideInConsole := func(approvalID, outcome string) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/ether/api/agent/approvals/"+approvalID, strings.NewReader(fmt.Sprintf(`{"decision":%q}`, outcome)))
		req.Header.Set("Authorization", "Bearer "+ownerToken)
		req.Header.Set("X-Ether-Console-Key", proxyKey)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Ether-Request", "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
			t.Fatalf("POST /ether/api/agent/approvals/%s status = %d: %s", approvalID, resp.StatusCode, string(b))
		}
		var decision map[string]any
		if err := json.Unmarshal(b, &decision); err != nil || decision["status"] != outcome {
			t.Fatalf("approval %s did not reach %s", approvalID, outcome)
		}
		return decision
	}

	approveInConsole := func(approvalID string) map[string]any {
		return decideInConsole(approvalID, "approved")
	}

	t.Run("client diagnostics", func(t *testing.T) {
		a.support.Observe(diagnostics.Event{
			Kind:      diagnostics.KindPlaybackRequested,
			DeviceKey: "vela:shield-living-room",
			ViewerID:  ownerID,
			Route:     "/vela/v0/sessions",
			Status:    http.StatusOK,
		})
		receipt, err := a.support.RecordClient(ctx, diagnostics.ClientSubmission{
			DeviceKey:  "vela:shield-living-room",
			ViewerID:   ownerID,
			ViewerName: "owner",
			Credential: "vela-test-credential",
			Body:       []byte(`{"generation":1,"category":"playback","note":"stalled after seek","app":{"version":"0.4.2","platform":"android"},"device":{"model":"SHIELD Android TV"}}`),
		})
		if err != nil || !strings.HasPrefix(receipt.ReportID, "VD-") {
			t.Fatalf("RecordClient: %+v, err=%v", receipt, err)
		}
		diagRes := mcpCall("client_diagnostics", map[string]any{"reportId": receipt.ReportID})
		clientInfo, _ := diagRes["client"].(map[string]any)
		if diagRes["category"] != "playback" ||
			clientInfo["reportId"] != receipt.ReportID ||
			clientInfo["viewer"] != "owner" ||
			clientInfo["device"] != "SHIELD Android TV" ||
			clientInfo["appVersion"] != "0.4.2" {
			t.Fatalf("unexpected client_diagnostics summary: %v", diagRes)
		}
		if obs, _ := diagRes["observations"].([]any); len(obs) == 0 {
			t.Fatalf("expected recent device observation in client_diagnostics: %v", diagRes)
		}
		archivePath, _ := diagRes["archivePath"].(string)
		wantArchivePath := "/api/support/captures/" + url.PathEscape(receipt.ReportID) + "/archive"
		if archivePath != wantArchivePath {
			t.Fatalf("client_diagnostics archivePath = %q, want %q", archivePath, wantArchivePath)
		}
		archReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/ether"+archivePath, nil)
		archReq.Header.Set("Authorization", "Bearer "+ownerToken)
		archReq.Header.Set("X-Ether-Console-Key", proxyKey)
		archResp, err := http.DefaultClient.Do(archReq)
		if err != nil {
			t.Fatal(err)
		}
		archBytes, _ := io.ReadAll(archResp.Body)
		archResp.Body.Close()
		if archResp.StatusCode != http.StatusOK ||
			!strings.Contains(archResp.Header.Get("Content-Type"), "application/zip") ||
			len(archBytes) < 2 || archBytes[0] != 'P' || archBytes[1] != 'K' {
			t.Fatalf("owner archive fetch %s: status=%d type=%q len=%d", archivePath, archResp.StatusCode, archResp.Header.Get("Content-Type"), len(archBytes))
		}
	})

	t.Run("viewer approval", func(t *testing.T) {
		eventLog := events.NewRecorder(a.EventBus(), events.EventViewerAccessChanged)
		t.Cleanup(eventLog.Close)
		const password = "viewer-approval-test-password"
		propose := func(tool string, args map[string]any) string {
			t.Helper()
			result := mcpCall(tool, args)
			id, _ := result["approvalId"].(string)
			if result["status"] != "pending_approval" || id == "" || result["inviteUrl"] != nil {
				t.Fatal("viewer action did not return a secret-free pending approval")
			}
			return id
		}

		id := propose("viewer_create", map[string]any{
			"name": "Riley Morgan", "method": "local", "username": "riley-mcp", "password": password,
			"allowedLibraries": []int{2}, "streamLimit": 1,
			"streamPreferences": map[string]any{"subtitleMode": "off", "subtitleStyle": "normal", "maxHeight": 720, "preferredQuality": "720p"},
		})
		if _, _, err := local.Authenticate(ctx, "riley-mcp", password); err == nil {
			t.Fatal("viewer could sign in before approval")
		}
		store := agent.NewStore(a.db)
		saved, exists, err := store.GetApproval(ctx, id)
		if err != nil || !exists || saved.Input["password"] == nil || saved.Input["password"] == password {
			t.Fatal("approval did not seal the pending password")
		}
		var parts string
		if err := a.db.QueryRowContext(ctx, `SELECT parts FROM agent_messages WHERE id=?`, saved.MessageID).Scan(&parts); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(parts, password) || strings.Contains(parts, "ether-sealed") {
			t.Fatal("viewer credential reached the approval transcript")
		}
		assertScrubbed := func(id, status string) {
			t.Helper()
			stored, exists, err := store.GetApproval(ctx, id)
			_, hasPassword := stored.Input["password"]
			if err != nil || !exists || stored.Status != status || hasPassword || stored.Input["username"] == nil {
				t.Fatal("decision did not remove only the sealed password")
			}
		}
		rejected := propose("viewer_create", map[string]any{
			"name": "Declined Viewer", "method": "local", "username": "declined-mcp", "password": password,
		})
		decideInConsole(rejected, "rejected")
		assertScrubbed(rejected, "rejected")
		if _, _, err := local.Authenticate(ctx, "declined-mcp", password); err == nil {
			t.Fatal("declined viewer was created")
		}

		approveInConsole(id)
		assertScrubbed(id, "approved")
		viewerID, _, err := local.Authenticate(ctx, "riley-mcp", password)
		if err != nil {
			t.Fatal(err)
		}
		viewer, err := a.users.User(ctx, viewerID)
		if err != nil || viewer.Title != "Riley Morgan" || viewer.StreamLimit != 1 || !reflect.DeepEqual(viewer.AllowedLibraries, []core.LibraryID{2}) {
			t.Fatal("local name and access settings did not apply")
		}
		event := eventLog.WaitFor(t, events.EventViewerAccessChanged, 2*time.Second)
		access := decodePayload[events.ViewerAccessChangedPayload](t, event)
		if access.ViewerID != viewerID || access.Username != "riley-mcp" || access.StreamLimit != 1 ||
			!reflect.DeepEqual(access.AllowedLibraries, []string{"2"}) || access.PreferredQuality != "720p" || access.MaxHeight != 720 || access.Actor != "owner" {
			t.Fatalf("unexpected viewer access audit: %+v", access)
		}
		rules, err := a.trackprefs.GetRules(ctx, viewerID)
		if err != nil || rules.PreferredQuality != "720p" {
			t.Fatal("viewer playback settings did not apply")
		}
		approveInConsole(propose("viewer_deactivate", map[string]any{"viewerId": viewerID}))
		if _, err := a.users.ActiveUser(ctx, viewerID); err == nil {
			t.Fatal("viewer remained active after pausing")
		}
		approveInConsole(propose("viewer_reactivate", map[string]any{"viewerId": viewerID}))
		if _, err := a.users.ActiveUser(ctx, viewerID); err != nil {
			t.Fatal("viewer remained paused after resuming")
		}

		invite := propose("viewer_create", map[string]any{"name": "Invited Viewer", "method": "invite"})
		decision := approveInConsole(invite)
		link, _ := decision["inviteUrl"].(string)
		if !strings.Contains(link, "/ether/me#invite=") {
			t.Fatal("console approval did not return the invite link")
		}
		status := mcpCall("approval_status", map[string]any{"approvalId": invite})
		raw, _ := json.Marshal(status)
		if strings.Contains(string(raw), "#invite=") {
			t.Fatal("MCP approval status revealed the invite link")
		}
	})

	t.Run("viewer routes require full owner API access", func(t *testing.T) {
		issue := func(scope string) string {
			t.Helper()
			token, _, err := grants.IssueOwnerAPI(ctx, ownerID, "Viewer test "+scope, scope, time.Now().Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			return token
		}
		full := issue(identity.ScopeFull)
		read := issue(identity.ScopeRead)
		post := func(path, body, token string, want int) map[string]any {
			t.Helper()
			req := httptest.NewRequest(http.MethodPost, srv.URL+"/ether/api/users/"+path, strings.NewReader(body))
			req.RemoteAddr = "127.0.0.1:4545"
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Ether-Console-Key", proxyKey)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Ether-Request", "1")
			got := httptest.NewRecorder()
			a.Handler().ServeHTTP(got, req)
			if got.Code != want {
				t.Fatalf("%s: status %d, want %d", path, got.Code, want)
			}
			var result map[string]any
			if err := json.Unmarshal(got.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			return result
		}
		const local = `{"name":"API Local","username":"api-local","password":"local-viewer-test-password"}`
		const invite = `{"display":"API Invite"}`
		post("local", local, read, http.StatusForbidden)
		post("invite", invite, read, http.StatusForbidden)
		ownerRead, err := grants.IssueScoped(ctx, ownerID, "owner", core.Device{ID: "owner-read-probe"}, []string{identity.ScopeRead})
		if err != nil {
			t.Fatal(err)
		}
		post("local", local, ownerRead, http.StatusUnauthorized)
		created := post("local", local, full, http.StatusCreated)
		id, ok := created["id"].(float64)
		if !ok || id <= 0 || created["password"] != nil {
			t.Fatal("local response must include an ID and omit the password")
		}
		path := fmt.Sprint(int64(id))
		post(path+"/pause", "", read, http.StatusForbidden)
		post(path+"/resume", "", read, http.StatusForbidden)
		post(path+"/pause", "", full, http.StatusOK)
		post(path+"/resume", "", full, http.StatusOK)
		invited := post("invite", invite, full, http.StatusCreated)
		if link, _ := invited["url"].(string); !strings.Contains(link, "#invite=") {
			t.Fatal("invite response is missing the link")
		}
	})

	// 3. Answer "why did Heat buffer last night" using read tools over /ether/mcp.
	searchRes := mcpCall("catalog_search", map[string]any{"query": "Heat"})
	results, _ := searchRes["results"].([]any)
	if len(results) == 0 {
		t.Fatalf("catalog_search returned no results: %v", searchRes)
	}
	first := results[0].(map[string]any)
	foundKey := first["key"].(string)
	if foundKey != fmt.Sprint(int64(movieKey)) {
		t.Fatalf("catalog_search key = %q, want %d", foundKey, movieKey)
	}
	wantSelection := map[string]any{"key": float64(movieKey), "title": "Heat"}
	if first["type"] != "movie" || first["title"] != "Heat" || !reflect.DeepEqual(first["selection"], wantSelection) {
		t.Fatalf("catalog_search summary or selection changed: %v", first)
	}

	histRes := mcpCall("playback_history", map[string]any{"sinceHours": 24})
	entries, _ := histRes["entries"].([]any)
	if len(entries) == 0 {
		t.Fatalf("playback_history returned no entries: %v", histRes)
	}

	traceRes := mcpCall("resolve_trace", map[string]any{"titleKey": foundKey})
	if traceRes["releaseId"] != "rel-heat-bad" {
		t.Fatalf("resolve_trace winner = %v, want rel-heat-bad", traceRes["releaseId"])
	}

	relHealth := mcpCall("release_health", map[string]any{"releaseId": "rel-heat-bad", "titleKey": foundKey})
	if relHealth["status"] != "unhealthy" {
		t.Fatalf("release_health status = %v, want unhealthy (%v)", relHealth["status"], relHealth)
	}

	logsRes := mcpCall("logs_tail", map[string]any{"query": "rel-heat-bad"})
	logLines, _ := logsRes["lines"].([]any)
	if len(logLines) == 0 {
		t.Fatalf("expected logs_tail to find stall log line, got %v", logsRes)
	}

	// 4. Call release_blocklist over MCP: must return pending_approval without blocklisting yet.
	propRes := mcpCall("release_blocklist", map[string]any{
		"releaseId": "rel-heat-bad",
		"reason":    "buffered last night due to missing articles",
	})
	if propRes["status"] != "pending_approval" {
		t.Fatalf("expected pending_approval from release_blocklist, got %v", propRes)
	}
	approvalID, _ := propRes["approvalId"].(string)
	if approvalID == "" {
		t.Fatalf("missing approvalId in %v", propRes)
	}
	if blocked, err := a.resolver.ReleaseBlocked(ctx, "rel-heat-bad"); err != nil || blocked {
		t.Fatalf("release should not be blocked before owner approval (blocked=%v err=%v)", blocked, err)
	}

	// 5. Approve the proposal in the console and verify approval_status + blocklist effect.
	approveReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/ether/api/agent/approvals/"+approvalID,
		strings.NewReader(`{"decision":"approved","note":"Block bad release"}`))
	approveReq.Header.Set("Authorization", "Bearer "+ownerToken)
	approveReq.Header.Set("X-Ether-Console-Key", proxyKey)
	approveReq.Header.Set("Content-Type", "application/json")
	approveReq.Header.Set("X-Ether-Request", "1")
	approveResp, err := http.DefaultClient.Do(approveReq)
	if err != nil {
		t.Fatal(err)
	}
	defer approveResp.Body.Close()
	if approveResp.StatusCode != http.StatusOK && approveResp.StatusCode != http.StatusAccepted {
		b, _ := io.ReadAll(approveResp.Body)
		t.Fatalf("POST /ether/api/agent/approvals/%s status = %d: %s", approvalID, approveResp.StatusCode, string(b))
	}

	apprStatus := mcpCall("approval_status", map[string]any{"approvalId": approvalID})
	if apprStatus["status"] != "approved" {
		t.Fatalf("approval_status after approval = %v, want approved", apprStatus)
	}
	if blocked, err := a.resolver.ReleaseBlocked(ctx, "rel-heat-bad"); err != nil || !blocked {
		t.Fatalf("release should be blocked after owner approval (blocked=%v err=%v)", blocked, err)
	}
	// Quality grouping is readable over MCP and changes only after owner approval.
	beforeQuality := a.cfg.Get().Quality
	profileRows := mcpCall("quality_profiles", map[string]any{})["profiles"].([]any)
	if len(profileRows) != len(beforeQuality.Profiles) {
		t.Fatalf("profile count: %v", profileRows)
	}
	var target int = -1
	for i, p := range beforeQuality.Profiles {
		if p.Name == "4K" {
			target = i
			break
		}
	}
	if target < 0 {
		t.Fatal("missing default 4K profile")
	}
	row := profileRows[target].(map[string]any)
	if row["name"] != "4K" || len(row["qualityOrder"].([]any)) == 0 {
		t.Fatalf("profile read: %v", row)
	}
	grouped := []core.QualityItem{{Name: "HD and UHD", Qualities: []string{"webdl-2160", "webdl-1080"}}}
	qualityProposal := mcpCall("quality_order_set", map[string]any{"profile": "4K", "qualityOrder": grouped})
	if qualityProposal["status"] != "pending_approval" || !reflect.DeepEqual(a.cfg.Get().Quality, beforeQuality) {
		t.Fatal("quality changed before approval")
	}
	qualityApproval := qualityProposal["approvalId"].(string)
	approveInConsole(qualityApproval)
	expectedQuality := beforeQuality
	expectedQuality.Profiles = append([]core.QualityProfile(nil), beforeQuality.Profiles...)
	expectedQuality.Profiles[target].QualityOrder = grouped
	if !reflect.DeepEqual(a.cfg.Get().Quality, expectedQuality) {
		t.Fatalf("approval changed settings beyond the targeted quality order")
	}
	if status := mcpCall("approval_status", map[string]any{"approvalId": qualityApproval}); status["status"] != "approved" {
		t.Fatalf("quality approval status: %v", status)
	}
	// A fresh store proves the approved order survived persistence.
	reopened, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reopened.Get().Quality, expectedQuality) {
		t.Fatal("quality order was not persisted")
	}

	// Quality rules & defaults end-to-end over /ether/mcp + console approval.
	rulesList := mcpCall("quality_rules_list", map[string]any{"includeDevices": true})
	if rulesList["default"] == "" {
		t.Fatalf("quality_rules_list missing default: %v", rulesList)
	}
	if _, ok := rulesList["devices"].(map[string]any); !ok {
		t.Fatalf("quality_rules_list(includeDevices=true) missing devices: %v", rulesList)
	}

	// Propose changing defaultAway -> approve -> verify persisted.
	defProp := mcpCall("quality_defaults_set", map[string]any{"defaultAway": "720p"})
	if defProp["status"] != "pending_approval" || a.cfg.Get().Quality.DefaultAway == "720p" {
		t.Fatalf("quality_defaults_set mutated before approval: %v", defProp)
	}
	approveInConsole(defProp["approvalId"].(string))
	if a.cfg.Get().Quality.DefaultAway != "720p" {
		t.Fatalf("defaultAway not applied: %q", a.cfg.Get().Quality.DefaultAway)
	}

	// Propose adding rule 1 (away phones cap) -> approve -> verify server-assigned id.
	addProp1 := mcpCall("quality_rule_add", map[string]any{
		"name":           "Phones away cap",
		"devices":        []any{map[string]any{"group": "mobile"}},
		"where":          "away",
		"maxBitrateKbps": 8000,
	})
	if addProp1["status"] != "pending_approval" || len(a.cfg.Get().Quality.Rules) != 0 {
		t.Fatalf("quality_rule_add mutated before approval: %v", addProp1)
	}
	approveInConsole(addProp1["approvalId"].(string))
	rulesAfterAdd1 := a.cfg.Get().Quality.Rules
	if len(rulesAfterAdd1) != 1 || !strings.HasPrefix(rulesAfterAdd1[0].ID, "r_") {
		t.Fatalf("expected 1 rule with r_ id, got %+v", rulesAfterAdd1)
	}
	rule1ID := rulesAfterAdd1[0].ID

	// Propose adding rule 2 (movies 1080p) -> approve -> move rule 2 to position 1.
	addProp2 := mcpCall("quality_rule_add", map[string]any{
		"name":    "Movies 1080p",
		"kind":    "movie",
		"profile": "1080p",
	})
	approveInConsole(addProp2["approvalId"].(string))
	rule2ID := a.cfg.Get().Quality.Rules[1].ID

	moveProp := mcpCall("quality_rule_move", map[string]any{"ruleId": rule2ID, "position": 1})
	if moveProp["status"] != "pending_approval" || a.cfg.Get().Quality.Rules[0].ID != rule1ID {
		t.Fatalf("quality_rule_move mutated before approval: %v", moveProp)
	}
	approveInConsole(moveProp["approvalId"].(string))
	if got := a.cfg.Get().Quality.Rules; len(got) != 2 || got[0].ID != rule2ID || got[1].ID != rule1ID {
		t.Fatalf("unexpected rule order after move: %+v", got)
	}

	// Edit rule 1 by its stable ID (now at position 2) -> approve -> verify updated.
	editProp := mcpCall("quality_rule_edit", map[string]any{
		"ruleId":         rule1ID,
		"maxBitrateKbps": 6000,
		"stereoAudio":    true,
	})
	if editProp["status"] != "pending_approval" {
		t.Fatalf("expected pending_approval from quality_rule_edit, got %v", editProp)
	}
	approveInConsole(editProp["approvalId"].(string))
	if r1 := a.cfg.Get().Quality.Rules[1]; r1.ID != rule1ID || r1.MaxBitrateKbps != 6000 || !r1.StereoAudio {
		t.Fatalf("rule edit did not apply to stable id %s: %+v", rule1ID, r1)
	}

	// Explain a remote phone movie play: rule 2 picks 1080p, rule 1 adds 6000 kbps + stereo.
	explainRes := mcpCall("quality_explain", map[string]any{
		"viewerId": ownerID,
		"clientId": "plex-ios",
		"remote":   true,
		"kind":     "movie",
	})
	if explainRes["profile"] != "1080p" || explainRes["profileRuleId"] != rule2ID {
		t.Fatalf("quality_explain profile mismatch: %v", explainRes)
	}
	if explainRes["bitrateKbps"] != float64(6000) || explainRes["stereo"] != true {
		t.Fatalf("quality_explain accumulated limits mismatch: %v", explainRes)
	}

	// Verify persisted rules survive reopening config.Open(dir).
	reopenedRules, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopenedRules.Get().Quality.Rules; len(got) != 2 || got[0].ID != rule2ID || got[1].ID != rule1ID || got[1].MaxBitrateKbps != 6000 {
		t.Fatalf("quality rules were not persisted cleanly: %+v", got)
	}

	// MCP secret-requiring writes wait for approval and then present a secret card.
	sourceCount := len(a.cfg.Get().Indexers)
	secretProposal := mcpCall("source_add_stremio", map[string]any{})
	if secretProposal["status"] != "pending_approval" {
		t.Fatalf("secret proposal: %v", secretProposal)
	}
	secretApproval := secretProposal["approvalId"].(string)
	var threadID string
	if err := a.db.QueryRowContext(ctx, `SELECT thread_id FROM agent_approvals WHERE id=?`, secretApproval).Scan(&threadID); err != nil {
		t.Fatal(err)
	}
	approveSecret, _ := http.NewRequest(http.MethodPost, srv.URL+"/ether/api/agent/approvals/"+secretApproval, strings.NewReader(`{"decision":"approved"}`))
	approveSecret.Header.Set("Authorization", "Bearer "+ownerToken)
	approveSecret.Header.Set("X-Ether-Console-Key", proxyKey)
	approveSecret.Header.Set("Content-Type", "application/json")
	approveSecret.Header.Set("X-Ether-Request", "1")
	approveSecretResp, err := http.DefaultClient.Do(approveSecret)
	if err != nil {
		t.Fatal(err)
	}
	approveSecretResp.Body.Close()
	if approveSecretResp.StatusCode != http.StatusOK && approveSecretResp.StatusCode != http.StatusAccepted {
		t.Fatalf("secret approval: %d", approveSecretResp.StatusCode)
	}
	pendingSecretStatus := mcpCall("approval_status", map[string]any{"approvalId": secretApproval})
	if pendingSecretStatus["status"] != "pending_secret" {
		t.Fatalf("source added prematurely: %v", pendingSecretStatus)
	}
	var requestID string
	if err := a.db.QueryRowContext(ctx, `SELECT id FROM agent_secret_requests WHERE thread_id=? AND status='pending'`, threadID).Scan(&requestID); err != nil {
		t.Fatal(err)
	}
	if len(a.cfg.Get().Indexers) != sourceCount {
		t.Fatal("source added before secret submission")
	}
	const secretURL = "https://example.invalid/key123/manifest.json"
	secretReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/ether/api/agent/secrets/"+requestID, strings.NewReader(`{"value":"`+secretURL+`"}`))
	secretReq.Header.Set("Authorization", "Bearer "+ownerToken)
	secretReq.Header.Set("X-Ether-Console-Key", proxyKey)
	secretReq.Header.Set("Content-Type", "application/json")
	secretReq.Header.Set("X-Ether-Request", "1")
	secretResp, err := http.DefaultClient.Do(secretReq)
	if err != nil {
		t.Fatal(err)
	}
	secretResp.Body.Close()
	if secretResp.StatusCode != http.StatusOK {
		t.Fatalf("secret submit: %d", secretResp.StatusCode)
	}
	if len(a.cfg.Get().Indexers) != sourceCount+1 {
		t.Fatal("source was not added after secret submission")
	}
	storedSecretStatus := mcpCall("approval_status", map[string]any{"approvalId": secretApproval})
	if storedSecretStatus["status"] != "approved" {
		t.Fatalf("source approval after submit: %v", storedSecretStatus)
	}
	var leaked int
	if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_messages WHERE thread_id=? AND parts LIKE ?`, threadID, "%key123%").Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("secret in transcript: %d %v", leaked, err)
	}

}
