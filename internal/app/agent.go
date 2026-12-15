package app

import (
	"context"
	"net/http"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/agent"
	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/httpjson"
	"github.com/braedonsaunders/ether/internal/llm"
)

// agentRuntime is Ask Ether: the agent loop, transcripts and approvals (WS4).
type agentRuntime struct {
	svc *agent.Service
}

func (a *App) buildAgent(ctx context.Context, cfg config.Config) (*agentRuntime, error) {
	var client *llm.Client
	if a.llm != nil && a.llm.Client() != nil {
		// Share the personalization client so applyConfig updates reach the agent.
		client = a.llm.Client()
	} else {
		client = llm.NewClient(llm.ClientOptions{Health: &a.llmHealth, Config: cfg.LLM, Logger: a.log.With("component", "llm")})
	}
	svc := agent.New(agent.Options{
		Model:        client,
		Catalogue:    a.extendRT.tools,
		Store:        agent.NewStore(a.db),
		Logger:       a.log.With("component", "agent"),
		ConsolePages: a.problemConsolePages,
	})
	if a.collections != nil {
		a.collections.SetDescribeAgent(svc)
	}
	return &agentRuntime{svc: svc}, nil
}

func (a *App) problemConsolePages() []tools.Link {
	var pages []tools.Link
	for _, d := range a.extendRT.registry.List(extend.KindPage) {
		if d.Owner != extend.Builtin {
			continue
		}
		meta, err := extend.MetaOf[extend.PageMeta](d)
		if err == nil && meta.Route != "" {
			pages = append(pages, tools.Link{Label: d.Label.Source, Route: meta.Route})
		}
	}
	return pages
}

// agentHandlers mounts /api/agent (WS4).
func (a *App) agentHandlers(m map[string]http.Handler) {
	if a.agentRT == nil || a.agentRT.svc == nil {
		return
	}
	m["agent"] = route.Wrap(a.agentRT.svc.Handler(), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			access, _ := admin.RequestAccess(r.Context())
			if !access.Owner && (r.Method != http.MethodGet || r.URL.Path != "/status") {
				httpjson.Write(w, http.StatusForbidden, map[string]any{
					"error": map[string]string{"message": "Sign in as the owner to use Ask Ether."},
				})
				return
			}
			next.ServeHTTP(w, r)
		})
	})
}
