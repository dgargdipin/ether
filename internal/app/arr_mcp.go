package app

import (
	"context"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/collections"
)

func (a *App) arrTools() []tools.Tool {
	return []tools.Tool{
		{
			Name: "arr_options", Title: "List Arr options",
			Description: "Read the root folders, quality profiles and tags of a saved Radarr or Sonarr connection.",
			InputSchema: json.RawMessage(`{"type":"object","required":["connection"],"properties":{"connection":{"type":"string"}}}`),
			ReadOnly:    true, OpenWorld: true, Audience: tools.AudienceOwner, Owner: "builtin",
			Execute: func(ctx context.Context, _ tools.Principal, input map[string]any) (tools.Result, error) {
				id, _ := input["connection"].(string)
				row, ok := a.arrConnection(id)
				if !ok {
					return tools.Result{}, tools.Userf("This connection no longer exists")
				}
				options, err := collections.ReadArrOptions(ctx, row)
				if err != nil {
					return tools.Result{}, tools.Userf("%s", err)
				}
				return tools.Result{Data: map[string]any{"roots": options.Roots, "profiles": options.Profiles, "tags": options.Tags}}, nil
			},
		},
		{
			Name: "arr_title_state", Title: "Read Radarr and Sonarr title state",
			Description: "List Arr membership, monitoring, download state, profile and tags for a catalogue title, including eligible connections for adding it.",
			InputSchema: json.RawMessage(`{"type":"object","required":["titleKey"],"properties":{"titleKey":{"type":"string"}}}`),
			ReadOnly:    true, OpenWorld: true, Audience: tools.AudienceOwner, Owner: "builtin",
			Execute: func(ctx context.Context, _ tools.Principal, input map[string]any) (tools.Result, error) {
				key, _ := input["titleKey"].(string)
				facts, err := a.getArrTitleFacts(ctx, key)
				if err != nil {
					return tools.Result{}, tools.Userf("%s", err)
				}
				return tools.Result{Data: map[string]any{"connections": facts}}, nil
			},
		},
		{
			Name: "arr_title_apply", Title: "Add an Arr title or change monitoring",
			Description: "Add a catalogue title to Radarr or Sonarr using saved defaults. Supply a season and monitored value to change a Sonarr season, or also supply an episode number to change one episode.",
			InputSchema: json.RawMessage(`{"type":"object","required":["titleKey","connection"],"properties":{"titleKey":{"type":"string"},"connection":{"type":"string"},"season":{"type":"integer","minimum":0},"episode":{"type":"integer","minimum":1},"monitored":{"type":"boolean"}}}`),
			OpenWorld:   true, Audience: tools.AudienceOwner, Owner: "builtin",
			Execute: func(ctx context.Context, _ tools.Principal, input map[string]any) (tools.Result, error) {
				data, err := json.Marshal(input)
				if err != nil {
					return tools.Result{}, tools.Userf("Invalid title action")
				}
				var body arrTitleRequest
				if err := json.Unmarshal(data, &body); err != nil {
					return tools.Result{}, tools.Userf("Invalid title action")
				}
				if err := a.applyArrTitleAction(ctx, body); err != nil {
					return tools.Result{}, tools.Userf("%s", err)
				}
				return tools.Result{Data: map[string]any{"saved": true}}, nil
			},
		},
	}
}
