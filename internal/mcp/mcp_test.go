package mcp_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/agent"
	"github.com/braedonsaunders/ether/internal/agent/builtin"
	"github.com/braedonsaunders/ether/internal/agent/tools"
	_ "github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/mcp"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
)

type testMembers struct{ db *sql.DB }

func (m testMembers) ActiveUser(ctx context.Context, id int64) (*core.User, error) {
	var active, isOwner int
	err := m.db.QueryRowContext(ctx, `SELECT active, is_owner FROM auth_users WHERE id=?`, id).Scan(&active, &isOwner)
	if err != nil || active != 1 {
		return nil, core.ErrUnauthorized
	}
	return &core.User{ID: id, IsOwner: isOwner == 1}, nil
}

type stubServices struct {
	blocked        []string
	approvals      map[string]builtin.ApprovalInfo
	quality        config.Quality
	qualityUpdates int
	favoriteWrites int
}

func (s *stubServices) ServerStatus(ctx context.Context) (builtin.ServerStatus, error) {
	return builtin.ServerStatus{Version: "1.0.0", ServerName: "Ether", SetupComplete: true}, nil
}
func (s *stubServices) Health(ctx context.Context) ([]builtin.HealthCheck, error) {
	return []builtin.HealthCheck{{Name: "Database", Status: "ok", Detail: "Reachable"}}, nil
}
func (s *stubServices) History(ctx context.Context, viewerID int64, since time.Time, limit int) ([]core.HistoryEntry, error) {
	return nil, nil
}
func (s *stubServices) HistoryEntry(ctx context.Context, id int64) (resolver.HistoryRecord, error) {
	return resolver.HistoryRecord{}, core.ErrNotFound
}
func (s *stubServices) ReleaseHealth(ctx context.Context, releaseID string, titleKey core.RatingKey) (builtin.ReleaseHealth, error) {
	return builtin.ReleaseHealth{Known: releaseID == "rel-1", Blocked: len(s.blocked) > 0}, nil
}
func (s *stubServices) LookupRelease(id string) (core.Release, bool) {
	if id == "rel-1" {
		return core.Release{ID: "rel-1", Name: "Sample.Release.1080p", Indexer: "NZBGeek"}, true
	}
	return core.Release{}, false
}

func (s *stubServices) PinnableRelease(id string) (core.Release, bool) { return s.LookupRelease(id) }
func (s *stubServices) Block(ctx context.Context, req resolver.BlockRequest, reason string) (resolver.BlockEntry, error) {
	s.blocked = append(s.blocked, req.ReleaseID)
	return resolver.BlockEntry{ReleaseID: req.ReleaseID, Reason: reason}, nil
}
func (s *stubServices) PinRelease(ctx context.Context, titleKey core.RatingKey, releaseID, note string) error {
	return nil
}
func (s *stubServices) Tail(limit int, level, query string) []builtin.LogLine { return nil }
func (s *stubServices) Search(ctx context.Context, query string, types []core.MediaType, limit int) ([]core.Title, error) {
	return nil, nil
}
func (s *stubServices) Get(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	return nil, core.ErrNotFound
}
func (s *stubServices) GetSpec(_ context.Context, id string) (*core.CollectionSpec, error) {
	if id != "7" {
		return nil, core.ErrNotFound
	}
	return &core.CollectionSpec{ID: id, Name: "Weekend Movies"}, nil
}
func (s *stubServices) SetCollectionFavorite(context.Context, int64, string, bool) error {
	s.favoriteWrites++
	return nil
}
func (s *stubServices) SnapshotList(ctx context.Context, offset, limit int) ([]core.Collection, error) {
	return nil, nil
}
func (s *stubServices) SnapshotItems(ctx context.Context, key core.RatingKey, offset, limit int) (core.Page, error) {
	return core.Page{}, core.ErrNotFound
}
func (s *stubServices) Generate(ctx context.Context, prompt, mediaType string) (*core.CollectionSpec, string, error) {
	return &core.CollectionSpec{Name: "Draft", MediaType: "movie"}, "", nil
}
func (s *stubServices) Draft(ctx context.Context, raw, mediaType string) (*core.CollectionSpec, []string, error) {
	return &core.CollectionSpec{Name: "Draft", MediaType: "movie"}, nil, nil
}
func (s *stubServices) Preview(ctx context.Context, sp core.CollectionSpec, n int) (*core.CollectionPreview, error) {
	return &core.CollectionPreview{}, nil
}
func (s *stubServices) CreateSpec(ctx context.Context, sp core.CollectionSpec) (*core.CollectionSpec, error) {
	return &sp, nil
}
func (s *stubServices) Channels(ctx context.Context) ([]livetv.Channel, error) { return nil, nil }
func (s *stubServices) StreamSourceStatuses(ctx context.Context, channelID string) ([]livetv.StreamSourceStatus, error) {
	return nil, nil
}
func (s *stubServices) ImportSource(ctx context.Context, src livetv.Source) (livetv.Source, error) {
	return src, nil
}
func (s *stubServices) Sources(ctx context.Context) ([]builtin.SourceInfo, error) { return nil, nil }
func (s *stubServices) AddStremio(ctx context.Context, addonURL string) (builtin.SourceInfo, error) {
	return builtin.SourceInfo{Name: "stremio", Enabled: true}, nil
}
func (s *stubServices) Plugins(ctx context.Context) ([]builtin.PluginInfo, error) { return nil, nil }
func (s *stubServices) PluginHealth(ctx context.Context, id string) (builtin.PluginInfo, error) {
	return builtin.PluginInfo{}, core.ErrNotFound
}
func (s *stubServices) SetPluginEnabled(ctx context.Context, id string, enabled bool) error {
	return nil
}
func (s *stubServices) Approval(ctx context.Context, id string) (builtin.ApprovalInfo, error) {
	if a, ok := s.approvals[id]; ok {
		return a, nil
	}
	return builtin.ApprovalInfo{}, builtin.ErrApprovalNotFound
}
func (s *stubServices) Profiles(ctx context.Context) ([]builtin.ProfileInfo, error) {
	return []builtin.ProfileInfo{{Name: "Default"}}, nil
}
func (s *stubServices) SetQualityOrder(ctx context.Context, profile string, order []core.QualityItem) error {
	return nil
}

func (s *stubServices) SetFormatScores(ctx context.Context, profile string, scores map[string]int) error {
	return nil
}
func (s *stubServices) AddRule(ctx context.Context, profile string, rule core.ReleaseRule) error {
	return nil
}
func (s *stubServices) ensureQuality() {
	if len(s.quality.Profiles) == 0 {
		s.quality = config.DefaultQuality()
	}
}
func (s *stubServices) QualityRules(ctx context.Context, includeDevices bool) (builtin.QualityRulesSnapshot, error) {
	s.ensureQuality()
	profiles := make([]string, 0, len(s.quality.Profiles))
	for _, p := range s.quality.Profiles {
		profiles = append(profiles, p.Name)
	}
	return builtin.QualityRulesSnapshot{
		Default:     s.quality.Default,
		DefaultAway: s.quality.DefaultAway,
		Profiles:    profiles,
		Rules:       append([]config.QualityRule(nil), s.quality.Rules...),
	}, nil
}
func (s *stubServices) ExplainQuality(ctx context.Context, req builtin.QualityExplainRequest) (resolver.QualityAnswer, error) {
	s.ensureQuality()
	return resolver.ExplainQuality(resolver.QualityQuestion{
		Quality: s.quality,
		Caps:    core.ClientCaps{Remote: req.Remote, HDR10: true, DolbyVision: true},
		Kind:    req.Kind,
	}), nil
}
func (s *stubServices) ValidateQuality(ctx context.Context, mutate func(*config.Quality) error) (config.Quality, error) {
	s.ensureQuality()
	cfg := config.Defaults("")
	cfg.Quality = s.quality
	cfg.Quality.Rules = append([]config.QualityRule(nil), s.quality.Rules...)
	if err := mutate(&cfg.Quality); err != nil {
		return config.Quality{}, err
	}
	config.AssignRuleIDs(&cfg.Quality)
	if errs := admin.ValidateConfig(cfg); len(errs) > 0 {
		return config.Quality{}, tools.Userf("%s %s", errs[0].Field, errs[0].Message)
	}
	return cfg.Quality, nil
}
func (s *stubServices) UpdateQuality(ctx context.Context, mutate func(*config.Quality) error) (config.Quality, error) {
	next, err := s.ValidateQuality(ctx, mutate)
	if err != nil {
		return config.Quality{}, err
	}
	s.qualityUpdates++
	s.quality = next
	return next, nil
}
func (s *stubServices) Frontends(ctx context.Context) ([]builtin.FrontendInfo, error) {
	return []builtin.FrontendInfo{{ID: "plex", Name: "Plex", Enabled: true}}, nil
}
func (s *stubServices) SetFrontendEnabled(ctx context.Context, id string, enabled bool) error {
	return nil
}
func (s *stubServices) Restart(ctx context.Context, whenIdle bool) error { return nil }

type stubResolver struct{ *stubServices }

func (r stubResolver) History(ctx context.Context, f resolver.HistoryFilter) ([]resolver.HistoryRecord, int, error) {
	return nil, 0, nil
}

func newTestCatalogue(t *testing.T, svc *stubServices) *tools.Catalogue {
	t.Helper()
	cat := tools.NewCatalogue()
	deps := builtin.Deps{
		Status:       svc,
		Playback:     svc,
		Resolver:     stubResolver{svc},
		Logs:         svc,
		Catalog:      svc,
		Collections:  svc,
		LiveTV:       svc,
		Sources:      svc,
		Plugins:      svc,
		Approvals:    svc,
		Profiles:     svc,
		QualityRules: svc,
		Frontends:    svc,
		Server:       svc,
		OwnerUser: func(ctx context.Context) (*core.User, error) {
			return &core.User{ID: 1, Username: "owner", IsOwner: true}, nil
		},
		Routes: func() []builtin.RouteInfo {
			return []builtin.RouteInfo{{Route: "/releases", Label: "Releases"}}
		},
	}
	if err := cat.Register(builtin.All(deps)...); err != nil {
		t.Fatal(err)
	}
	return cat
}

func postRPC(t *testing.T, h http.Handler, token string, method string, params any) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:32400/ether/mcp", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec, body
}

func TestMCPApprovalInConsoleWithoutModel(t *testing.T) {
	for _, decision := range []string{"approved", "rejected"} {
		t.Run(decision, func(t *testing.T) {
			services := &stubServices{}
			catalogue := newTestCatalogue(t, services)
			agentStore := agent.NewStore(store.OpenTest(t))
			console := agent.New(agent.Options{
				Model: llm.NewClient(llm.ClientOptions{}), Catalogue: catalogue, Store: agentStore,
			}).Handler()
			server, err := mcp.New(mcp.Options{
				Catalogue: catalogue,
				Approvals: agentStore,
				ExternalOrigin: func(*http.Request) string {
					return "https://ether.example.test"
				},
				Authenticate: func(context.Context, string) (tools.Principal, error) {
					return tools.Principal{ViewerID: 1, IsOwner: true, Surface: "mcp", Scopes: []string{"full"}}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			_, rpc := postRPC(t, server.Handler(), "tok-full", "tools/call", map[string]any{
				"name":      "release_blocklist",
				"arguments": map[string]any{"releaseId": "rel-1"},
			})
			result, _ := rpc["result"].(map[string]any)
			proposal, _ := result["structuredContent"].(map[string]any)
			if got := proposal["consoleUrl"]; got != "https://ether.example.test/ether/" {
				t.Fatalf("approval link = %v", got)
			}
			id, _ := proposal["approvalId"].(string)
			if proposal["status"] != "pending_approval" || id == "" || len(services.blocked) != 0 {
				t.Fatalf("expected a pending proposal with no mutation, got %v, blocked %v", rpc, services.blocked)
			}

			request := func(method, path, body string, out any) {
				t.Helper()
				rec := httptest.NewRecorder()
				console.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
				if rec.Code != http.StatusOK {
					t.Fatalf("%s %s returned %d: %s", method, path, rec.Code, rec.Body)
				}
				if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
					t.Fatal(err)
				}
			}
			var status agent.Status
			request(http.MethodGet, "/status", "", &status)
			if status.Enabled {
				t.Fatal("expected an unconfigured model")
			}
			var history struct{ Threads []agent.Thread }
			request(http.MethodGet, "/threads", "", &history)
			if len(history.Threads) != 1 || history.Threads[0].Title != "Blocklist a release" {
				t.Fatalf("expected the proposal in history, got %+v", history.Threads)
			}
			messagesPath := "/threads/" + history.Threads[0].ID + "/messages"
			assertApprovalCard := func(want string) {
				t.Helper()
				var thread struct{ Messages []agent.Message }
				request(http.MethodGet, messagesPath, "", &thread)
				if len(thread.Messages) != 1 {
					t.Fatalf("expected one approval transcript message, got %d", len(thread.Messages))
				}
				var parts []struct{ Type, ApprovalID, Status string }
				if err := json.Unmarshal(thread.Messages[0].Parts, &parts); err != nil {
					t.Fatal(err)
				}
				for _, part := range parts {
					if part.Type == "approval-request" && part.ApprovalID == id && part.Status == want {
						return
					}
				}
				t.Fatalf("expected a %s card for %s, got %s", want, id, thread.Messages[0].Parts)
			}
			assertApprovalCard("pending")
			var decided struct{ Status string }
			request(http.MethodPost, "/approvals/"+id, `{"decision":"`+decision+`"}`, &decided)
			if decided.Status != decision {
				t.Fatalf("decision status = %q, want %q", decided.Status, decision)
			}
			assertApprovalCard(decision)
			if decision == "approved" {
				if len(services.blocked) != 1 || services.blocked[0] != "rel-1" {
					t.Fatalf("expected rel-1 to be blocklisted, got %v", services.blocked)
				}
			} else if len(services.blocked) != 0 {
				t.Fatalf("rejected approval blocklisted %v", services.blocked)
			}
		})
	}
}

func TestMCPConsoleNavigationOrigin(t *testing.T) {
	for _, tc := range []struct{ name, external, want string }{
		{"direct", "", "http://127.0.0.1:32400/ether/releases"},
		{"proxy", "https://ether.example.test", "https://ether.example.test/ether/releases"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, err := mcp.New(mcp.Options{
				Catalogue: newTestCatalogue(t, &stubServices{}),
				ExternalOrigin: func(*http.Request) string {
					return tc.external
				},
				Authenticate: func(context.Context, string) (tools.Principal, error) {
					return tools.Principal{ViewerID: 1, IsOwner: true, Surface: "mcp", Scopes: []string{"read"}}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			rec, _ := postRPC(t, server.Handler(), "fixture", "tools/call", map[string]any{
				"name": "navigate", "arguments": map[string]any{"route": "/releases"},
			})
			var reply struct {
				Result struct {
					Structured struct {
						URL   string `json:"consoleUrl"`
						Links []struct{ URL string }
					} `json:"structuredContent"`
				}
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
				t.Fatal(err)
			}
			got := reply.Result.Structured
			if rec.Code != http.StatusOK || got.URL != tc.want || len(got.Links) != 1 || got.Links[0].URL != tc.want {
				t.Fatalf("expected navigation and quick link to %s: %d %s", tc.want, rec.Code, rec.Body)
			}
		})
	}
}

func TestMCPBoundaryAuthResourcesAndScopes(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,is_owner,active,created_at,updated_at) VALUES(1,100,1,1,0,0)`); err != nil {
		t.Fatal(err)
	}
	svc := &stubServices{approvals: map[string]builtin.ApprovalInfo{}}
	cat := newTestCatalogue(t, svc)
	agentStore := agent.NewStore(db)

	var audits []mcp.AuditEvent
	var onApprovals []agent.Approval
	srv, err := mcp.New(mcp.Options{
		Catalogue: cat,
		Approvals: agentStore,
		OnApproval: func(ctx context.Context, a agent.Approval) {
			onApprovals = append(onApprovals, a)
			svc.approvals[a.ID] = builtin.ApprovalInfo{
				ID:          a.ID,
				Tool:        a.ToolName,
				Category:    a.Category,
				Description: a.Description,
				Status:      a.Status,
			}
		},
		Authenticate: func(ctx context.Context, token string) (tools.Principal, error) {
			switch token {
			case "tok-read":
				return tools.Principal{ViewerID: 1, IsOwner: true, Surface: "mcp", Scopes: []string{"read"}}, nil
			case "tok-full":
				return tools.Principal{ViewerID: 1, IsOwner: true, Surface: "mcp", Scopes: []string{"full"}}, nil
			default:
				return tools.Principal{}, errors.New("unauthorized")
			}
		},
		Resources: mcp.DefaultResources(""),
		Version:   "1.2.3",
		Audit: func(ctx context.Context, e mcp.AuditEvent) {
			audits = append(audits, e)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// 1. Boundary checks: DNS rebinding Host rejected with 421; cross-origin Origin rejected with 403.
	badHostReq := httptest.NewRequest(http.MethodPost, "http://evil.example.com/ether/mcp", strings.NewReader(`{}`))
	badHostRec := httptest.NewRecorder()
	h.ServeHTTP(badHostRec, badHostReq)
	if badHostRec.Code != http.StatusMisdirectedRequest {
		t.Fatalf("expected 421 for bad Host, got %d", badHostRec.Code)
	}

	localHostReq := httptest.NewRequest(http.MethodPost, "http://attacker.local/ether/mcp", strings.NewReader(`{}`))
	localHostRec := httptest.NewRecorder()
	h.ServeHTTP(localHostRec, localHostReq)
	if localHostRec.Code != http.StatusMisdirectedRequest {
		t.Fatalf("unconfigured local hostname: %d", localHostRec.Code)
	}

	badOriginReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:32400/ether/mcp", strings.NewReader(`{}`))
	badOriginReq.Header.Set("Origin", "https://evil.example.com")
	badOriginRec := httptest.NewRecorder()
	h.ServeHTTP(badOriginRec, badOriginReq)
	if badOriginRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin Origin, got %d", badOriginRec.Code)
	}

	// 2. Missing/invalid Bearer token -> 401 with WWW-Authenticate and X-Request-ID + Cache-Control: no-store.
	unauthRec, _ := postRPC(t, h, "", "ping", nil)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", unauthRec.Code)
	}
	if !strings.Contains(unauthRec.Header().Get("WWW-Authenticate"), `resource_metadata="http://127.0.0.1:32400/.well-known/oauth-protected-resource/ether/mcp"`) {
		t.Fatalf("expected WWW-Authenticate header, got %q", unauthRec.Header().Get("WWW-Authenticate"))
	}
	if unauthRec.Header().Get("Cache-Control") != "no-store" || unauthRec.Header().Get("X-Request-ID") == "" {
		t.Fatalf("missing Cache-Control or X-Request-ID headers: %v", unauthRec.Header())
	}

	// 3. initialize, ping, resources/list, resources/read.
	initRec, initBody := postRPC(t, h, "tok-read", "initialize", map[string]any{"protocolVersion": "2025-06-18"})
	if initRec.Code != http.StatusOK {
		t.Fatalf("initialize status = %d", initRec.Code)
	}
	initRes := initBody["result"].(map[string]any)
	if initRes["protocolVersion"] != "2025-06-18" {
		t.Fatalf("unexpected protocolVersion: %v", initRes["protocolVersion"])
	}

	_, resListBody := postRPC(t, h, "tok-read", "resources/list", nil)
	resources := resListBody["result"].(map[string]any)["resources"].([]any)
	if len(resources) != 6 {
		t.Fatalf("expected 6 static resources, got %d", len(resources))
	}

	_, schemaReadBody := postRPC(t, h, "tok-read", "resources/read", map[string]any{"uri": "ether://schemas/plugin-manifest"})
	contents := schemaReadBody["result"].(map[string]any)["contents"].([]any)
	schemaText := contents[0].(map[string]any)["text"].(string)
	var parsedSchema map[string]any
	if err := json.Unmarshal([]byte(schemaText), &parsedSchema); err != nil || parsedSchema["title"] == nil {
		t.Fatalf("expected valid embedded plugin-manifest.v1.json schema, got err=%v text=%q", err, schemaText)
	}

	// 4. Scope isolation: a read token sees read tools only and cannot call
	// write tools. The exact tool count changes as tools are added.
	_, listReadBody := postRPC(t, h, "tok-read", "tools/list", nil)
	readTools := listReadBody["result"].(map[string]any)["tools"].([]any)
	if len(readTools) == 0 {
		t.Fatal("expected read-scope tools, got none")
	}

	readNames := map[string]bool{}
	for _, raw := range readTools {
		readNames[raw.(map[string]any)["name"].(string)] = true
	}
	for _, name := range []string{"quality_profiles", "quality_rules_list", "quality_explain", "livetv_look_draft"} {
		if !readNames[name] {
			t.Fatalf("read scope must see %s", name)
		}
	}
	for _, name := range []string{
		"look_draft", "channel_summary", "livetv_look_save", "livetv_channel_look", "livetv_channel_apply",
		"quality_order_set", "quality_rule_add", "quality_rule_edit", "quality_rule_move", "quality_defaults_set",
		"collection_favorite_set",
	} {
		if readNames[name] {
			t.Fatalf("read scope exposes console-only or write tool %s", name)
		}
	}
	for _, name := range []string{
		"livetv_look_save", "livetv_channel_look", "livetv_channel_apply",
		"quality_order_set", "quality_rule_add", "quality_rule_edit", "quality_rule_move", "quality_defaults_set",
		"collection_favorite_set",
	} {
		_, denied := postRPC(t, h, "tok-read", "tools/call", map[string]any{"name": name, "arguments": map[string]any{}})
		if denied["error"] == nil {
			t.Fatalf("read scope called write proposal %s", name)
		}
	}
	_, deniedCall := postRPC(t, h, "tok-read", "tools/call", map[string]any{
		"name":      "release_blocklist",
		"arguments": map[string]any{"releaseId": "rel-1"},
	})
	if deniedCall["error"] == nil {
		t.Fatalf("expected error calling write tool with read scope, got %v", deniedCall)
	}

	// Read scope can call quality_rules_list and quality_explain cleanly.
	_, rulesReadBody := postRPC(t, h, "tok-read", "tools/call", map[string]any{
		"name":      "quality_rules_list",
		"arguments": map[string]any{},
	})
	if rulesReadBody["error"] != nil {
		t.Fatalf("quality_rules_list failed for read token: %v", rulesReadBody)
	}
	_, explainReadBody := postRPC(t, h, "tok-read", "tools/call", map[string]any{
		"name":      "quality_explain",
		"arguments": map[string]any{"remote": true},
	})
	if explainReadBody["error"] != nil {
		t.Fatalf("quality_explain failed for read token: %v", explainReadBody)
	}

	_, invalidRead := postRPC(t, h, "tok-read", "tools/call", map[string]any{
		"name":      "title_details",
		"arguments": map[string]any{},
	})
	invalidResult, _ := invalidRead["result"].(map[string]any)
	if invalidResult["isError"] != true {
		t.Fatalf("expected missing title key to fail: %v", invalidRead)
	}
	if len(audits) != 0 {
		t.Fatalf("read and denied calls created audit events: %+v", audits)
	}

	// 5. Full scope sees every read tool plus the write tools; calling a write
	// tool creates a pending approval without mutating state.
	_, listFullBody := postRPC(t, h, "tok-full", "tools/list", nil)
	fullTools := listFullBody["result"].(map[string]any)["tools"].([]any)
	if len(fullTools) <= len(readTools) {
		t.Fatalf("expected full scope to see more tools than read scope, got %d vs %d", len(fullTools), len(readTools))
	}

	fullNames := map[string]bool{}
	for _, raw := range fullTools {
		fullNames[raw.(map[string]any)["name"].(string)] = true
	}
	for _, name := range []string{"livetv_channel_apply", "quality_rule_add", "quality_rule_edit", "quality_rule_move", "quality_defaults_set", "collection_favorite_set"} {
		if !fullNames[name] {
			t.Fatalf("full scope must expose %s", name)
		}
	}

	_, propBody := postRPC(t, h, "tok-full", "tools/call", map[string]any{
		"name":      "release_blocklist",
		"arguments": map[string]any{"releaseId": "rel-1", "reason": "bad audio sync"},
	})
	propResult := propBody["result"].(map[string]any)
	structured := propResult["structuredContent"].(map[string]any)
	if structured["status"] != "pending_approval" {
		t.Fatalf("expected pending_approval status, got %v", structured)
	}
	approvalID, _ := structured["approvalId"].(string)
	if approvalID == "" {
		t.Fatalf("expected non-empty approvalId, got %v", structured)
	}
	if len(svc.blocked) != 0 {
		t.Fatalf("write tool mutated state before approval: %v", svc.blocked)
	}
	if len(onApprovals) != 1 || onApprovals[0].ID != approvalID {
		t.Fatalf("expected OnApproval callback for %s, got %+v", approvalID, onApprovals)
	}

	// Quality rule write over MCP also proposes without mutating.
	_, qrPropBody := postRPC(t, h, "tok-full", "tools/call", map[string]any{
		"name":      "quality_rule_add",
		"arguments": map[string]any{"name": "Away cap", "where": "away", "maxBitrateKbps": 8000},
	})
	qrStructured := qrPropBody["result"].(map[string]any)["structuredContent"].(map[string]any)
	if qrStructured["status"] != "pending_approval" || svc.qualityUpdates != 0 {
		t.Fatalf("expected quality_rule_add pending_approval without mutation, got %v (updates=%d)", qrStructured, svc.qualityUpdates)
	}

	_, favoriteBody := postRPC(t, h, "tok-full", "tools/call", map[string]any{
		"name":      "collection_favorite_set",
		"arguments": map[string]any{"collectionKey": core.SmartKey(7).String(), "favorite": true},
	})
	favoriteResult, _ := favoriteBody["result"].(map[string]any)
	favorite, _ := favoriteResult["structuredContent"].(map[string]any)
	if favorite["status"] != "pending_approval" || svc.favoriteWrites != 0 {
		t.Fatalf("favorite must wait for approval: %v, writes %d", favoriteBody, svc.favoriteWrites)
	}

	// Polling approval_status over MCP returns the pending approval.
	_, statusBody := postRPC(t, h, "tok-read", "tools/call", map[string]any{
		"name":      "approval_status",
		"arguments": map[string]any{"approvalId": approvalID},
	})
	statusStructured := statusBody["result"].(map[string]any)["structuredContent"].(map[string]any)
	if statusStructured["status"] != "pending" || statusStructured["approvalId"] != approvalID {
		t.Fatalf("unexpected approval_status: %v", statusStructured)
	}

	// 6. source_add_stremio over MCP requires console approval.
	_, secBody := postRPC(t, h, "tok-full", "tools/call", map[string]any{
		"name":      "source_add_stremio",
		"arguments": map[string]any{},
	})
	secStructured := secBody["result"].(map[string]any)["structuredContent"].(map[string]any)
	if secStructured["status"] != "pending_approval" {
		t.Fatalf("expected pending_approval, got %v", secStructured)
	}

	wantAudits := []string{"release_blocklist", "quality_rule_add", "collection_favorite_set", "source_add_stremio"}
	if len(audits) != len(wantAudits) {
		t.Fatalf("expected one audit event per write proposal: %+v", audits)
	}
	for i, want := range wantAudits {
		if audits[i].Tool != want || audits[i].Status != "proposal" {
			t.Fatalf("audit %d = %+v, want proposal for %s", i, audits[i], want)
		}
	}
}
