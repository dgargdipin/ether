package builtin

import (
	"context"
	"fmt"

	"github.com/braedonsaunders/ether/internal/agent/tools"
)

type viewerSkinService interface {
	SetDefaultVelaSkin(context.Context, int64, string) (string, error)
}

func viewerDefaultVelaSkinSetTool(d Deps) tools.Tool {
	return tool(tools.Tool{
		Name: "viewer_default_vela_skin_set", Title: "Change default Vela skin",
		Description: "Propose changing the skin a viewer starts with in Vela. The viewer can still choose a different skin on each device unless the server locks one skin for everyone. Send an empty skin ID to use the server default.",
		InputSchema: schema(map[string]any{
			"viewerId":          pInt("Viewer ID from viewers_list", 1, 1<<50),
			"defaultVelaSkinId": pString("Built-in or installed Vela skin ID. Empty uses the server default.", 32),
			"expectedSettings":  pString(expectedSettingsDescription, 64),
		}, "viewerId", "defaultVelaSkinId"),
		Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			service, ok := d.Viewers.(viewerSkinService)
			if !ok {
				return tools.Result{}, tools.Userf(viewersUnavailable)
			}
			id, err := int64Arg(in, "viewerId", true, 1)
			if err != nil {
				return tools.Result{}, err
			}
			skin, ok := in["defaultVelaSkinId"].(string)
			if !ok || len(skin) > 32 {
				return tools.Result{}, tools.Userf("Choose a Vela skin or use the server default.")
			}
			user, viewer, err := lookupViewer(ctx, d.Viewers, id)
			if err != nil {
				return tools.Result{}, err
			}
			replay, match, err := withSettingMatch(in, user.DefaultVelaSkinID)
			if err != nil {
				return tools.Result{}, err
			}
			desc := fmt.Sprintf("Change the default Vela skin for %s", firstNonEmpty(viewer.Title, viewer.Username))
			details := []tools.ProposalDetail{{Label: "Skin", Value: firstNonEmpty(skin, "Server default")}}
			return propose("Change default Vela skin", desc, details, replay, func(ctx context.Context) (tools.Result, error) {
				saved, err := service.SetDefaultVelaSkin(tools.WithSettingMatch(ctx, match), id, skin)
				if err != nil {
					return tools.Result{}, err
				}
				return tools.Result{
					Data:  map[string]any{"viewerId": id, "defaultVelaSkinId": saved},
					Links: []tools.Link{{Label: "Open Viewers", Route: "/viewers"}},
				}, nil
			}), nil
		},
	})
}
