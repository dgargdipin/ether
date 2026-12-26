package builtin_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/agent/builtin"
	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/backup"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/problems"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/safety"
)

// allOptionalDeps turns on every optional service so builtin.All returns
// every tool it can register. Only schemas are read, so the stubs never run.
func allOptionalDeps() builtin.Deps {
	_, d := buildDeps()
	d.PlexBoostDialog = func(context.Context, int64) (string, error) { return "", nil }
	d.SetPlexBoostDialog = func(context.Context, int64, string) error { return nil }
	d.BlockBadRelease = func(context.Context, resolver.BlockRequest, string) (resolver.BlockEntry, error) {
		return resolver.BlockEntry{}, nil
	}
	d.Problems = &problems.Service{}
	d.SetViewerTags = func(context.Context, int64, safety.ViewerTags) (safety.Policy, error) { return safety.Policy{}, nil }
	d.AuditLog = &auditlog.Store{}
	d.ListBackups = func(context.Context) ([]backup.Snapshot, error) { return nil, nil }
	d.ResumeAutomaticUpdates = func() error { return nil }
	d.DescribePageCollection = func(context.Context, string, string) (*core.CollectionSpec, error) { return nil, nil }
	d.UsenetStagedHealth = func() (bool, string) { return false, "" }
	d.SetUsenetStagedHealth = func(bool) error { return nil }
	d.CheckPlexRemote = func(context.Context) (map[string]any, error) { return nil, nil }
	if d.OnAir == nil {
		d.OnAir = struct{ builtin.OnAirService }{}
	}
	if d.LiveTV == nil {
		d.LiveTV = struct{ builtin.LiveTVService }{}
	}
	if d.Plugins == nil {
		d.Plugins = struct{ builtin.PluginService }{}
	}
	if d.Approvals == nil {
		d.Approvals = struct{ builtin.ApprovalReader }{}
	}
	if d.QualityRules == nil {
		d.QualityRules = struct{ builtin.QualityRulesService }{}
	}
	if d.Flows == nil {
		d.Flows = struct{ builtin.FlowsService }{}
	}
	if d.Viewers == nil {
		d.Viewers = struct{ builtin.ViewerService }{}
	}
	if d.Pages == nil {
		d.Pages = struct{ builtin.PageService }{}
	}
	return d
}

// #1711: Gemini rejects the whole request when any one tool declares a
// schema outside its Schema subset, so the agent fails every turn. Every
// built-in tool must translate cleanly; a new tool that would break Gemini
// fails here.
func TestEveryBuiltinToolSchemaIsAcceptedByGemini(t *testing.T) {
	all := builtin.All(allOptionalDeps())
	if len(all) < 66 {
		t.Fatalf("expected at least the 66 default tools, got %d", len(all))
	}
	for _, tl := range all {
		out := llm.GeminiSchema(tl.InputSchema)
		if problems := llm.GeminiSchemaProblems(out); len(problems) > 0 {
			t.Errorf("%s: Gemini would reject %s:\n%s", tl.Name, out, strings.Join(problems, "\n"))
		}
		var in struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(tl.InputSchema, &in); err != nil {
			t.Fatalf("%s: %v", tl.Name, err)
		}
		if len(in.Properties) > 0 && out == nil {
			t.Errorf("%s: arguments were dropped for Gemini", tl.Name)
		}
	}
}

// The schema #1711 reported: quality_defaults_set's limits declare
// maxHeight as an integer enum.
func TestQualityDefaultsMaxHeightReachesGeminiAsDescription(t *testing.T) {
	for _, tl := range builtin.All(allOptionalDeps()) {
		if tl.Name != "quality_defaults_set" {
			continue
		}
		var out struct {
			Properties map[string]struct {
				Properties map[string]map[string]any `json:"properties"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(llm.GeminiSchema(tl.InputSchema), &out); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"defaultLimits", "defaultAwayLimits"} {
			height := out.Properties[key].Properties["maxHeight"]
			if height["type"] != "integer" || height["enum"] != nil || height["description"] != "One of: 0, 480, 720, 1080, 2160." {
				t.Errorf("%s.maxHeight = %v", key, height)
			}
		}
		return
	}
	t.Fatal("quality_defaults_set not registered")
}
