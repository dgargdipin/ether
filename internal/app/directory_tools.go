package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/identity"
)

func (a *App) directoryTools() []tools.Tool {
	local, err := identity.NewLocal(a.db)
	if err != nil {
		return nil
	}
	grants, err := identity.NewGrants(a.db, a.users, 30*24*time.Hour, nil, a.cfg)
	if err != nil {
		return nil
	}
	a.wireSignInProviders(local, grants)
	a.wireIdentityGrants(grants)

	return []tools.Tool{
		{
			Name: "viewer_directory_find", Title: "Find a directory account",
			Description: "Find an active account by exact directory username. Use the returned account ID when proposing a link.",
			Owner:       "builtin", Audience: tools.AudienceOwner, ReadOnly: true, OpenWorld: true,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"pluginId":{"type":"string","maxLength":256},"username":{"type":"string","maxLength":128}},"required":["pluginId","username"]}`),
			Execute: func(ctx context.Context, p tools.Principal, input map[string]any) (tools.Result, error) {
				if !p.IsOwner {
					return tools.Result{}, tools.Userf("Only the owner can manage directory accounts.")
				}
				plugin, _ := input["pluginId"].(string)
				username, _ := input["username"].(string)
				if plugin == "" || len(plugin) > 256 || strings.TrimSpace(username) == "" || len(username) > 128 {
					return tools.Result{}, tools.Userf("Choose a provider and enter a username.")
				}
				account, err := local.FindDirectoryAccount(ctx, plugin, username)
				if err != nil {
					return tools.Result{}, tools.Userf("Could not search the directory. Check the provider and try again.")
				}
				if !account.Active {
					return tools.Result{Data: map[string]any{"found": false}}, nil
				}
				return tools.Result{Data: map[string]any{
					"found": true, "externalId": account.ExternalID, "displayName": account.DisplayName, "email": account.Email,
				}}, nil
			},
		},
		a.directoryChangeTool(local, false),
		a.directoryChangeTool(local, true),
	}
}

func (a *App) directoryChangeTool(local *identity.Local, unlink bool) tools.Tool {
	name, title, method := "viewer_directory_link", "Link to directory account", http.MethodPut
	description := "Propose linking a viewer to the selected directory account. The owner must approve before the viewer's sign-in changes."
	schema := json.RawMessage(`{"type":"object","properties":{"viewerId":{"type":"integer","minimum":1},"pluginId":{"type":"string","maxLength":256},"externalId":{"type":"string","maxLength":1024}},"required":["viewerId","pluginId","externalId"]}`)
	if unlink {
		name, title, method = "viewer_directory_unlink", "Unlink directory account", http.MethodDelete
		description = "Propose restoring a linked viewer's local sign-in. The owner must approve before the viewer's sign-in changes."
		schema = json.RawMessage(`{"type":"object","properties":{"viewerId":{"type":"integer","minimum":1}},"required":["viewerId"]}`)
	}
	return tools.Tool{
		Name: name, Title: title, Description: description, InputSchema: schema,
		Owner: "builtin", Audience: tools.AudienceOwner,
		Execute: func(ctx context.Context, p tools.Principal, args map[string]any) (tools.Result, error) {
			if !p.IsOwner || !p.HasScope("full") {
				return tools.Result{}, tools.Userf("Only the owner can manage directory accounts.")
			}
			viewer, err := strconv.ParseInt(fmt.Sprint(args["viewerId"]), 10, 64)
			if err != nil || viewer <= 0 {
				return tools.Result{}, tools.Userf("Choose a viewer.")
			}
			plugin, _ := args["pluginId"].(string)
			externalID, _ := args["externalId"].(string)
			if !unlink && (plugin == "" || len(plugin) > 256 || strings.TrimSpace(externalID) == "" || len(externalID) > 1024) {
				return tools.Result{}, tools.Userf("Choose a directory account.")
			}
			status, err := local.DirectoryLinkStatus(ctx, viewer)
			if err != nil || (unlink && status.Link == nil) || (!unlink && !status.CanLink) {
				return tools.Result{}, tools.Userf("This viewer cannot make that change.")
			}

			target := strconv.FormatInt(viewer, 10)
			details := []tools.ProposalDetail{{Label: "Viewer", Value: status.ViewerName}}
			if !unlink {
				account, err := local.LookupDirectoryAccount(ctx, plugin, externalID)
				if err != nil {
					return tools.Result{}, tools.Userf("Could not load the selected directory account.")
				}
				name := account.DisplayName
				if name == "" {
					name = externalID
				}
				details = append(details, tools.ProposalDetail{Label: "Sign-in provider", Value: plugin},
					tools.ProposalDetail{Label: "Directory account", Value: name})
				if account.Email != "" {
					details = append(details, tools.ProposalDetail{Label: "Email", Value: account.Email})
				}
			} else {
				details = append(details, tools.ProposalDetail{Label: "Directory account", Value: status.Link.Display})
			}
			return tools.Result{Proposal: &tools.Proposal{
				Category: title, Description: description, Details: details, Input: args,
				Apply: func(ctx context.Context) (tools.Result, error) {
					var err error
					if unlink {
						err = local.UnlinkDirectoryAccount(ctx, viewer)
					} else {
						err = local.LinkDirectoryAccount(ctx, viewer, plugin, externalID)
					}
					if errors.Is(err, identity.ErrDirectoryLinkConflict) {
						return tools.Result{}, tools.Userf("This viewer or directory account can no longer be changed.")
					}
					if err != nil {
						return tools.Result{}, err
					}
					if log := a.auditLog(); log != nil {
						entry, _ := auditlog.ConsoleEntry(auditlog.ConsoleRequest{
							Method: method, Pattern: "/api/viewers/{id}/directory-account",
							Path: "/api/viewers/" + target + "/directory-account", Status: http.StatusOK, ActorID: p.ViewerID,
						})
						entry.Target = status.ViewerName
						if entry.Target == "" {
							entry.Target = target
						}
						log.Record(entry)
					}
					return tools.Result{Data: map[string]any{"ok": true}}, nil
				},
			}}, nil
		},
	}
}
