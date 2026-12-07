package builtin

import (
	"context"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/livetv"
)

type liveTVGroupsService interface {
	GuideTabSources(context.Context) ([]livetv.Source, error)
	OwnerGroups(context.Context) ([]livetv.OwnerGroup, error)
	AddGuideTabs(context.Context, livetv.GuideTabSelection) (livetv.GuideTabResult, error)
	UpdateOwnerGroups(context.Context, livetv.OwnerGroupBatch) ([]livetv.OwnerGroup, error)
}

func liveTVGroupTools(d Deps) []tools.Tool {
	svc, ok := d.LiveTV.(liveTVGroupsService)
	if !ok {
		return nil
	}
	return []tools.Tool{
		tool(tools.Tool{
			Name: "livetv_groups", Title: "Your groups", ReadOnly: true,
			Description: "List owner groups and playlist provider groups, including newly discovered groups and the auto-add state. The optional source id returns that playlist's provider groups.",
			InputSchema: schema(map[string]any{"sourceId": pString("Playlist source ID", 160)}),
			Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
				sources, err := svc.GuideTabSources(ctx)
				if err != nil {
					return tools.Result{}, err
				}
				groups, err := svc.OwnerGroups(ctx)
				if err != nil {
					return tools.Result{}, err
				}
				sourceID, _ := in["sourceId"].(string)
				entries := make([]map[string]any, 0, len(sources))
				for _, src := range sources {
					if sourceID != "" && src.ID != sourceID {
						continue
					}
					entries = append(entries, map[string]any{"id": src.ID, "name": src.Name,
						"autoAdd": src.AutoAddGuideTabs, "providerGroups": src.Groups})
				}
				ownerGroups := make([]map[string]any, 0, len(groups))
				for _, group := range groups {
					ownerGroups = append(ownerGroups, map[string]any{"id": group.ID, "name": group.Name,
						"providerGroups": group.Groups, "hidden": group.Hidden, "apps": group.Apps})
				}
				return tools.Result{Data: map[string]any{"groups": ownerGroups, "sources": entries, "limit": livetv.MaxOwnerGroups}}, nil
			},
		}),
		tool(tools.Tool{
			Name: "livetv_guide_tabs_add", Title: "Add as guide tabs",
			Description: "Add selected provider groups from one playlist as Plex guide tabs. Existing links are skipped. Optionally enable or disable automatic tabs for future groups. The 200-group limit applies to the whole batch.",
			InputSchema: schema(map[string]any{
				"sourceId": pString("Playlist source ID", 160),
				"names":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"all":      pBool("Select all named provider groups in the playlist"),
				"autoAdd":  pBool("Automatically add tabs for groups first seen on a later refresh"),
			}, "sourceId"),
			Execute: func(_ context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
				var req livetv.GuideTabSelection
				if err := decodeLiveTVGroupInput(in, &req); err != nil {
					return tools.Result{}, err
				}
				return propose("livetv", "Add Plex guide tabs or update automatic guide tabs", nil, in, func(ctx context.Context) (tools.Result, error) {
					out, err := svc.AddGuideTabs(ctx, req)
					return tools.Result{Data: map[string]any{"added": out.Added, "skipped": out.Skipped, "autoAdd": out.AutoAdd}}, err
				}), nil
			},
		}),
		tool(tools.Tool{
			Name: "livetv_groups_bulk", Title: "Manage groups", Destructive: true,
			Description: "Delete, hide, show or move multiple owner groups as one change. Moving groups preserves their relative order. Omit app for group-wide visibility or pass an app for its channel publication rule.",
			InputSchema: schema(map[string]any{
				"ids":    map[string]any{"type": "array", "maxItems": livetv.MaxOwnerGroups, "items": pString("Owner group ID", 100)},
				"action": pEnum("Bulk action", "delete", "show", "hide", "top", "bottom"),
				"app":    pEnum("Optional app for show or hide", livetv.Apps...),
			}, "ids", "action"),
			Execute: func(_ context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
				var req livetv.OwnerGroupBatch
				if err := decodeLiveTVGroupInput(in, &req); err != nil {
					return tools.Result{}, err
				}
				return propose("livetv", "Apply a bulk change to Live TV groups", nil, in, func(ctx context.Context) (tools.Result, error) {
					groups, err := svc.UpdateOwnerGroups(ctx, req)
					return tools.Result{Data: map[string]any{"groupCount": len(groups)}}, err
				}), nil
			},
		}),
	}
}

func decodeLiveTVGroupInput(in map[string]any, dst any) error {
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}
