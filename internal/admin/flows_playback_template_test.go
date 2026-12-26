package admin

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/flows"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPlaybackIssuesTemplateDebouncesRepeatedFailures(t *testing.T) {
	templates := DefaultFlowTemplates()
	index := slices.IndexFunc(templates, func(tmpl flows.Template) bool { return tmpl.ID == "notify-playback-issues" })
	if index < 0 {
		t.Fatal("playback issues template is missing")
	}
	template := templates[index]
	flow, problems := instantiateFlowTemplate(template, fromTemplateRequest{})
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	custom, problems := instantiateFlowTemplate(template, fromTemplateRequest{Params: map[string]any{
		"threshold": float64(1), "window": "5m", "cooldown": "2m",
	}})
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	for _, node := range custom.Graph.Nodes {
		switch node.Kind {
		case flows.NodeLogicWindow:
			cfg, err := flows.DecodeConfig[flows.WindowNodeConfig](node)
			if err != nil || cfg.Threshold != 1 || cfg.Window != "5m" {
				t.Fatalf("custom threshold: %+v, %v", cfg, err)
			}
		case flows.NodeLogicDedupe:
			cfg, err := flows.DecodeConfig[flows.DedupeNodeConfig](node)
			if err != nil || cfg.Cooldown != "2m" {
				t.Fatalf("custom cooldown: %+v, %v", cfg, err)
			}
		}
	}

	db := store.OpenTest(t)
	ctx := t.Context()
	at := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return at }
	flowStore := flows.NewSQLStore(db, flows.WithStoreNow(now))
	if _, err := flowStore.SaveFlow(ctx, flow); err != nil {
		t.Fatal(err)
	}
	var alerts []string
	actions := flows.NewActionRegistry()
	if err := actions.Register(flows.ActionFunc{
		ActionSpec: flows.ActionSpec{Type: "notify.send", Label: "Notify"},
		Run: func(_ context.Context, actx flows.ActionContext, _ map[string]any) (flows.ActionResult, error) {
			var payload struct {
				TitleKey string `json:"titleKey"`
			}
			if err := json.Unmarshal(actx.Event.Payload, &payload); err != nil {
				return flows.ActionResult{}, err
			}
			alerts = append(alerts, payload.TitleKey)
			return flows.ActionResult{}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	engine := flows.NewEngine(flows.EngineOptions{Store: flowStore, Actions: actions, Events: events.NewBuiltinRegistry(), Now: now})
	outbox := flows.NewOutboxStore(db, now)
	const fail = "playback.session.failed"
	const failover = "playback.source.failover"
	for _, step := range []struct {
		advance time.Duration
		event   string
		key     string
		want    []string
	}{
		{0, fail, "movie:1", nil},
		{0, fail, "movie:2", nil},
		{0, failover, "movie:1", []string{"movie:1"}},
		{0, fail, "movie:1", []string{"movie:1"}},
		{0, failover, "movie:1", []string{"movie:1"}},
		{0, failover, "movie:2", []string{"movie:1", "movie:2"}},
		{11 * time.Minute, fail, "movie:1", []string{"movie:1", "movie:2"}},
		{0, failover, "movie:1", []string{"movie:1", "movie:2", "movie:1"}},
		{0, fail, "movie:3", []string{"movie:1", "movie:2", "movie:1"}},
		{11 * time.Minute, failover, "movie:3", []string{"movie:1", "movie:2", "movie:1"}},
	} {
		at = at.Add(step.advance)
		ev, err := events.NewEnvelope(step.event, map[string]string{
			"titleKey": step.key, "titleName": "Same title", "sessionId": "session-1",
		})
		if err != nil {
			t.Fatal(err)
		}
		if queued, err := outbox.Enqueue(ctx, ev); err != nil || !queued {
			t.Fatalf("enqueue = %t, %v", queued, err)
		}
		if err := engine.ProcessPending(ctx); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(alerts, step.want) {
			t.Fatalf("after %s for %s at %s, alerts = %v, want %v", step.event, step.key, at, alerts, step.want)
		}
	}
}
