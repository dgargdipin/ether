package builtin

import (
	"context"

	"github.com/braedonsaunders/ether/internal/agent/tools"
)

func usenetStagedHealthTool(d Deps) tools.Tool {
	const title = "Start playback before the Usenet check finishes"
	return tool(tools.Tool{
		Name: "usenet_staged_health", Title: title,
		Description: "Read the Usenet playback check setting. Give enabled to propose turning it on or off. Changes require owner approval.",
		InputSchema: schema(map[string]any{
			"enabled": map[string]any{"type": "boolean"},
		}),
		Execute: func(_ context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			enabled, lockedBy := d.UsenetStagedHealth()
			state := tools.Result{Data: map[string]any{"enabled": enabled, "lockedBy": lockedBy}}
			raw, change := in["enabled"]
			if !change {
				return state, nil
			}
			next, ok := raw.(bool)
			if !ok {
				return tools.Result{}, tools.Userf("Choose on or off")
			}
			if next == enabled {
				return state, nil
			}
			if lockedBy != "" {
				return tools.Result{}, tools.Userf("This setting is managed by the environment")
			}
			before, after := "Off", "On"
			if enabled {
				before, after = after, before
			}
			details := []tools.ProposalDetail{{Label: "Before", Value: before}, {Label: "After", Value: after}}
			return propose(title, title, details, map[string]any{"enabled": next}, func(context.Context) (tools.Result, error) {
				if err := d.SetUsenetStagedHealth(next); err != nil {
					return tools.Result{}, err
				}
				return tools.Result{Data: map[string]any{"enabled": next}}, nil
			}), nil
		},
	})
}
