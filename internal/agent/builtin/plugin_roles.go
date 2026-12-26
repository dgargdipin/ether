package builtin

import (
	"context"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/agent/tools"
)

func pluginRolesTool(d Deps) tools.Tool {
	const title = "Change what a plugin does"
	return tool(tools.Tool{
		Name: "plugin_roles_set", Title: title,
		Description: "Propose which roles to turn off. Read the available roles with plugins_list. An empty list turns all roles on.",
		InputSchema: schema(map[string]any{
			"pluginId": pString("A plugin id from plugins_list", 128),
			"off":      map[string]any{"type": "array", "maxItems": 64, "items": pString("A role id", 64)},
		}, "pluginId", "off"),
		Execute: func(_ context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			service, ok := d.Plugins.(pluginRoleService)
			if !ok {
				return tools.Result{}, tools.Userf(pluginsUnavailable)
			}
			id, err := reqStr(in, "pluginId", 128)
			if err != nil {
				return tools.Result{}, err
			}
			var off []string
			raw, err := json.Marshal(in["off"])
			if err != nil || json.Unmarshal(raw, &off) != nil || off == nil || len(off) > 64 {
				return tools.Result{}, tools.Userf("Provide the list of roles to turn off.")
			}
			return propose(title, "Change the roles this plugin can perform.",
				[]tools.ProposalDetail{{Label: "Plugin", Value: id}}, in,
				func(ctx context.Context) (tools.Result, error) {
					state, err := service.SetPluginRoles(ctx, id, off)
					return tools.Result{Data: map[string]any{"roleSettings": state}}, err
				}), nil
		},
	})
}

func pluginSourceScopeTool(d Deps) tools.Tool {
	const title = "Where to look for copies"
	return tool(tools.Tool{
		Name: "plugin_source_scope_set", Title: title,
		Description: "Propose limiting a source to its own library, sharing it with all searches, or restoring the plugin default.",
		InputSchema: schema(map[string]any{
			"pluginId": pString("A plugin id from plugins_list", 128),
			"scope":    pEnum("Where Ether can ask the plugin for copies", "own", "shared", "default"),
		}, "pluginId", "scope"),
		Execute: func(_ context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			service, ok := d.Plugins.(pluginRoleService)
			if !ok {
				return tools.Result{}, tools.Userf(pluginsUnavailable)
			}
			id, err := reqStr(in, "pluginId", 128)
			if err != nil {
				return tools.Result{}, err
			}
			scope, err := reqStr(in, "scope", 16)
			if err != nil {
				return tools.Result{}, err
			}
			labels := map[string]string{"own": "Its own library", "shared": "All searches", "default": "Plugin default"}
			label, ok := labels[scope]
			if !ok {
				return tools.Result{}, tools.Userf("Choose where the plugin can look for copies.")
			}
			return propose(title, title,
				[]tools.ProposalDetail{{Label: "Plugin", Value: id}, {Label: "Search", Value: label}}, in,
				func(ctx context.Context) (tools.Result, error) {
					if scope == "default" {
						scope = ""
					}
					state, err := service.SetPluginSourceScope(ctx, id, scope)
					return tools.Result{Data: map[string]any{"roleSettings": state}}, err
				}), nil
		},
	})
}
