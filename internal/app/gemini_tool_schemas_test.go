package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/catalogue"
	"github.com/braedonsaunders/ether/internal/plugins/studio"
	"github.com/braedonsaunders/ether/internal/store"
)

// #1711: the console agent sends every tool in this catalogue to Gemini in
// one request, and one schema outside Gemini's Schema subset fails every
// turn. This registers the tools startup registers (app tools, built-ins,
// marketplace and Studio tools) and checks each translated schema; the
// built-ins that need services this App lacks are covered with full
// dependencies in internal/agent/builtin.
func TestEveryAgentToolSchemaIsAcceptedByGemini(t *testing.T) {
	db := store.OpenTest(t)
	mgr, err := plugins.New(plugins.Deps{
		DB:       db,
		Registry: extend.New(),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		IsLeader: func() bool { return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, pluginsRT: &pluginRuntime{mgr: mgr}}
	cat := tools.NewCatalogue()
	if err := a.registerBuiltinTools(cat); err != nil {
		t.Fatal(err)
	}
	if err := (&catalogue.Marketplaces{}).RegisterTools(cat); err != nil {
		t.Fatal(err)
	}
	if err := cat.Register(append(studio.Tools(studio.ToolDeps{}), studio.ProjectTools(&studio.Studio{})...)...); err != nil {
		t.Fatal(err)
	}

	// The console, its Studio page and MCP each see tools the others hide.
	seen := map[string]tools.Tool{}
	ctx := context.Background()
	for _, p := range []tools.Principal{
		{IsOwner: true, Surface: "console"},
		{IsOwner: true, Surface: "console", Route: "/plugins/studio"},
		{IsOwner: true, Surface: "mcp", Scopes: []string{"full"}},
	} {
		for _, tl := range cat.Visible(ctx, p) {
			seen[tl.Name] = tl
		}
	}
	for _, name := range []string{"quality_defaults_set", "viewer_create", "marketplaces_list", "studio_project_save", "plugin_check", "client_diagnostics"} {
		if _, ok := seen[name]; !ok {
			t.Errorf("%s is not in the catalogue this test checks", name)
		}
	}
	for name, tl := range seen {
		out := llm.GeminiSchema(tl.InputSchema)
		if problems := llm.GeminiSchemaProblems(out); len(problems) > 0 {
			t.Errorf("%s: Gemini would reject %s:\n%s", name, out, strings.Join(problems, "\n"))
		}
		var in struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(tl.InputSchema, &in); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		// LM Studio refuses the whole request when one object schema has no
		// "properties", also for a tool without arguments.
		if in.Properties == nil {
			t.Errorf("%s: the input schema has no properties object", name)
		}
		if len(in.Properties) > 0 && out == nil {
			t.Errorf("%s: arguments were dropped for Gemini", name)
		}
	}
}
