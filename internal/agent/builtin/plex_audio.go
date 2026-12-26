package builtin

import (
	"context"
	"strconv"

	"github.com/braedonsaunders/ether/internal/agent/tools"
)

func plexBoostDialogTools(d Deps) []tools.Tool {
	viewerID := pInt("Viewer ID from viewers_list, or 0 for the household default", 0, 1<<50)
	return []tools.Tool{
		tool(tools.Tool{
			Name: "plex_boost_dialog_get", Title: "View Plex Boost Dialog setting", ReadOnly: true,
			Description: "Read what the Plex Boost Dialog switch turns on for a viewer or the household.",
			InputSchema: schema(map[string]any{"viewerId": viewerID}, "viewerId"),
			Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
				id, err := int64Arg(in, "viewerId", true, 0)
				if err != nil {
					return tools.Result{}, err
				}
				mapping, err := d.PlexBoostDialog(ctx, id)
				return tools.Result{Data: map[string]any{"viewerId": id, "plexBoostDialog": mapping}}, err
			},
		}),
		tool(tools.Tool{
			Name: "plex_boost_dialog_set", Title: "Change Plex Boost Dialog setting",
			Description: "Propose changing what the Plex Boost Dialog switch turns on. Choose dialogue, night, both, or default to use the household setting. For the household itself, default restores dialogue boost.",
			InputSchema: schema(map[string]any{
				"viewerId":        viewerID,
				"plexBoostDialog": pEnum("Effect to turn on", "dialogue", "night", "both", "default"),
			}, "viewerId", "plexBoostDialog"),
			Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
				id, err := int64Arg(in, "viewerId", true, 0)
				if err != nil {
					return tools.Result{}, err
				}
				if _, err := d.PlexBoostDialog(ctx, id); err != nil {
					return tools.Result{}, err
				}
				mapping, _ := in["plexBoostDialog"].(string)
				label := ""
				switch mapping {
				case "dialogue":
					label = "Dialogue boost"
				case "night":
					label = "Night mode"
				case "both":
					label = "Both"
				case "default":
					label = "Use default"
					mapping = ""
				default:
					return tools.Result{}, tools.Userf("Choose Dialogue boost, Night mode, Both, or Use default.")
				}
				target := tools.ProposalDetail{Label: "Viewer", Value: "For everyone"}
				if id > 0 {
					target = tools.ProposalDetail{Label: "Viewer ID", Value: strconv.FormatInt(id, 10)}
				}
				details := []tools.ProposalDetail{target, {Label: "Effect", Value: label}}
				return propose("Change Plex Boost Dialog setting", `Plex "Boost Dialog" switch turns on`, details, in, func(ctx context.Context) (tools.Result, error) {
					if err := d.SetPlexBoostDialog(ctx, id, mapping); err != nil {
						return tools.Result{}, err
					}
					saved, err := d.PlexBoostDialog(ctx, id)
					return tools.Result{Data: map[string]any{"viewerId": id, "plexBoostDialog": saved}}, err
				}), nil
			},
		}),
	}
}
