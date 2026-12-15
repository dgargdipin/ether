package builtin

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safety"
)

func memberEditTools(d Deps) []tools.Tool {
	var out []tools.Tool
	if svc, ok := d.Collections.(interface {
		EditMembers(context.Context, string, []core.RatingKey, []core.RatingKey, []core.RatingKey) (*collections.MemberEdit, error)
	}); ok {
		out = append(out, tool(tools.Tool{
			Name: "collection_member_edit", Title: "Edit collection titles",
			Description: "Propose adding, removing or restoring a movie or show in an owner collection.",
			InputSchema: schema(map[string]any{
				"collectionKey": pString("Collection key from collection_list", 32),
				"titleKey":      pString("Title key from catalog_search", 32),
				"action":        pEnum("Membership change", "add", "remove", "restore"),
			}, "collectionKey", "titleKey", "action"),
			Execute: func(_ context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
				collection, err := keyArg(in, "collectionKey")
				if err != nil || collection.Kind() != core.KindSmart {
					return tools.Result{}, tools.Userf("Choose a collection from the collection list.")
				}
				key, err := keyArg(in, "titleKey")
				if err != nil || !key.IsTitleKey() {
					return tools.Result{}, tools.Userf("Choose a movie or show.")
				}
				keys := []core.RatingKey{key}
				var add, remove, restore []core.RatingKey
				var description string
				switch in["action"] {
				case "add":
					add, description = keys, "Add title to collection"
				case "remove":
					remove, description = keys, "Remove title from collection"
				case "restore":
					restore, description = keys, "Restore title to collection"
				default:
					return tools.Result{}, tools.Userf("Choose add, remove, or restore.")
				}
				return propose("Edit collection titles", description, nil, in, func(ctx context.Context) (tools.Result, error) {
					result, err := svc.EditMembers(ctx, fmt.Sprint(collection.TMDB()), add, remove, restore)
					if err != nil {
						return tools.Result{}, tools.Userf("Could not change this collection. Check the title and collection and try again.")
					}
					return tools.Result{Data: map[string]any{"collection": result.Collection, "added": result.Added, "removed": result.Removed, "restored": result.Restored, "skipped": result.Skipped}}, nil
				}), nil
			},
		}))
	}
	if d.SetViewerTags != nil {
		tagList := map[string]any{"type": "array", "maxItems": 32, "items": pString("Owner tag", 64)}
		out = append(out, tool(tools.Tool{
			Name: "viewer_tags_set", Title: "Change viewer tags",
			Description: "Propose changing the tags that a viewer can see or must avoid. Omit a list to keep it. Pass an empty list to clear it.",
			InputSchema: schema(map[string]any{
				"viewerId":     pInt("Viewer ID", 1, 1<<31-1),
				"allowedTags":  tagList,
				"excludedTags": tagList,
			}, "viewerId"),
			Execute: func(_ context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
				var args struct {
					ViewerID int64 `json:"viewerId"`
					safety.ViewerTags
				}
				raw, err := json.Marshal(in)
				if err != nil || json.Unmarshal(raw, &args) != nil || args.ViewerID <= 0 ||
					(args.AllowedTags == nil && args.ExcludedTags == nil) {
					return tools.Result{}, tools.Userf("Choose a viewer and at least one tag list.")
				}
				return propose("Change viewer tags", fmt.Sprintf("Change tags for viewer %d", args.ViewerID), nil, in, func(ctx context.Context) (tools.Result, error) {
					policy, err := d.SetViewerTags(ctx, args.ViewerID, args.ViewerTags)
					if err != nil {
						return tools.Result{}, tools.Userf("Could not save viewer tags. Check the viewer and tags and try again.")
					}
					return tools.Result{Data: map[string]any{"allowedTags": policy.AllowedTags, "excludedTags": policy.ExcludedTags}}, nil
				}), nil
			},
		}))
	}
	return out
}
