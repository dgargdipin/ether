package builtin

import (
	"context"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/agent/tools"
)

const expectedSettingsDescription = "Fingerprint of the settings that were reviewed"

func viewerLanguagesSetTool(d Deps) tools.Tool {
	return tool(tools.Tool{
		Name: "viewer_languages_set", Title: "Change preferred languages",
		Description: "Propose the languages a viewer prefers for recommendations. Use two- or three-letter language codes. An empty list clears the preference.",
		InputSchema: schema(map[string]any{
			"viewerId":         pInt("Viewer ID from viewers_list", 1, 1<<50),
			"expectedSettings": pString(expectedSettingsDescription, 64),
			"languages": map[string]any{
				"type": "array", "maxItems": 200,
				"items": map[string]any{"type": "string", "pattern": "^[A-Za-z]{2,3}$"},
			},
			"additionalLanguages": map[string]any{
				"description": "For lists longer than 200, supply up to 50 more language codes here.",
				"type":        "array", "maxItems": 50,
				"items": map[string]any{"type": "string", "pattern": "^[A-Za-z]{2,3}$"},
			},
		}, "viewerId", "languages"),
		Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			service, ok := d.Viewers.(viewerLanguageService)
			if !ok {
				return tools.Result{}, tools.Userf(viewersUnavailable)
			}
			id, err := int64Arg(in, "viewerId", true, 1)
			if err != nil {
				return tools.Result{}, err
			}
			_, viewer, err := lookupViewer(ctx, d.Viewers, id)
			if err != nil {
				return tools.Result{}, err
			}
			languages, err := stringSliceArg(in["languages"], "languages", 200, 3)
			if err != nil {
				return tools.Result{}, err
			}
			additional, err := stringSliceArg(in["additionalLanguages"], "additionalLanguages", 50, 3)
			if err != nil {
				return tools.Result{}, err
			}
			languages = append(languages, additional...)
			before, err := service.PreferredLanguages(ctx, id)
			if err != nil {
				return tools.Result{}, err
			}
			replay, match, err := withSettingMatch(in, before)
			if err != nil {
				return tools.Result{}, err
			}
			desc := fmt.Sprintf("Change preferred languages for %s", firstNonEmpty(viewer.Title, viewer.Username))
			if len(languages) == 0 {
				desc = fmt.Sprintf("Clear preferred languages for %s", firstNonEmpty(viewer.Title, viewer.Username))
			}
			details := []tools.ProposalDetail{{Label: "Languages", Value: truncate(strings.Join(languages, ", "), 240)}}
			return propose("Change preferred languages", desc, details, replay, func(ctx context.Context) (tools.Result, error) {
				saved, err := service.SetPreferredLanguages(tools.WithSettingMatch(ctx, match), id, languages)
				if err != nil {
					return tools.Result{}, err
				}
				return reversibleResult(tools.Result{
					Data:  map[string]any{"viewerId": id, "previousLanguages": before, "preferredLanguages": saved},
					Links: []tools.Link{{Label: "Open Viewers", Route: "/viewers"}},
				}, curationUndo{Kind: "languages", ViewerID: id}, before, saved), nil
			}), nil
		},
	})
}
