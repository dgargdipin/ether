package catalogue

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func (m *Marketplaces) RegisterTools(cat *tools.Catalogue) error {
	ownerTool := func(tool tools.Tool) tools.Tool {
		tool.Audience = tools.AudienceOwner
		tool.Owner = extend.Builtin
		tool.Visible = func(context.Context, tools.Principal) bool {
			return m.options.OperatorPolicy.Allows(operatorpolicy.Marketplace)
		}
		return tool
	}
	settings := func() tools.Result {
		view := m.Settings()
		return tools.Result{Data: map[string]any{
			"marketplaces": view.Marketplaces, "showAdultContent": view.ShowAdultContent,
			"marketplacesLocked": view.MarketplacesLocked, "adultContentLocked": view.AdultContentLocked,
		}}
	}
	return cat.Register(
		ownerTool(tools.Tool{
			Name: "marketplaces_list", Title: extend.T("Marketplaces").Source,
			Description: "List the signed plugin marketplaces and the current visibility setting.",
			ReadOnly:    true, OpenWorld: true,
			InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
			Execute:     func(context.Context, tools.Principal, map[string]any) (tools.Result, error) { return settings(), nil },
		}),
		ownerTool(tools.Tool{
			Name: "marketplace_search", Title: extend.T("Search marketplace plugins").Source,
			Description: "Search the visible plugin listings across all configured marketplaces.",
			ReadOnly:    true, OpenWorld: true,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","maxLength":300}},"additionalProperties":false}`),
			Execute: func(ctx context.Context, _ tools.Principal, input map[string]any) (tools.Result, error) {
				query, _ := input["query"].(string)
				items, err := m.Search(ctx, Filter{Query: query})
				if err != nil {
					return tools.Result{}, err
				}
				result := make([]map[string]any, 0, min(30, len(items)))
				for _, item := range items[:min(30, len(items))] {
					result = append(result, map[string]any{
						"id": item.ID, "name": item.Name, "summary": item.Summary, "kind": item.Kind,
						"marketplace": item.MarketplaceName, "installed": item.Installed, "version": item.LatestVersion,
					})
				}
				return tools.Result{Data: map[string]any{"entries": result}}, nil
			},
		}),
		ownerTool(tools.Tool{
			Name: "marketplace_plugin_details", Title: extend.T("Marketplace plugin details").Source,
			Description: "Read a visible marketplace listing by plugin ID.",
			ReadOnly:    true, OpenWorld: true,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"pluginId":{"type":"string","maxLength":300}},"required":["pluginId"],"additionalProperties":false}`),
			Execute: func(ctx context.Context, _ tools.Principal, input map[string]any) (tools.Result, error) {
				id, _ := input["pluginId"].(string)
				item, err := m.Detail(ctx, id)
				if errors.Is(err, plugins.ErrNotFound) {
					return tools.Result{}, tools.Userf("%s", extend.T("Plugin not found.").Source)
				}
				if err != nil {
					return tools.Result{}, err
				}
				return tools.Result{Data: map[string]any{
					"id": item.ID, "name": item.Name, "summary": item.Summary, "description": item.Description,
					"kind": item.Kind, "marketplace": item.MarketplaceName, "permissions": item.PermissionLines,
					"installed": item.Installed, "version": item.LatestVersion,
				}}, nil
			},
		}),
		ownerTool(tools.Tool{
			Name: "marketplace_add", Title: extend.T("Add marketplace").Source,
			Description: "Propose adding a signed plugin marketplace. Accepts a marketplace link with its signing key or a link and separate signing key.",
			OpenWorld:   true,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"link":{"type":"string","maxLength":4096},"publicKey":{"type":"string","maxLength":256}},"required":["link"],"additionalProperties":false}`),
			Execute: func(ctx context.Context, _ tools.Principal, input map[string]any) (tools.Result, error) {
				link, _ := input["link"].(string)
				key, _ := input["publicKey"].(string)
				if len(link) > 4096 || len(key) > 256 {
					return tools.Result{}, tools.Userf("%s", extend.T("Enter a shorter marketplace link.").Source)
				}
				entry, err := config.ParseMarketplace(link, key)
				if err != nil {
					return tools.Result{}, tools.Userf("%s", err.Error())
				}
				title := extend.T("Add marketplace").Source
				return marketplaceProposal(title, extend.T("Add this marketplace to Ether.").Source,
					map[string]any{"link": entry.IndexURL, "publicKey": entry.PublicKey},
					[]tools.ProposalDetail{{Label: extend.T("Marketplace link").Source, Value: entry.IndexURL},
						{Label: extend.T("Signing key").Source, Value: entry.PublicKey}},
					func(ctx context.Context) error { return m.Add(ctx, entry.IndexURL, entry.PublicKey) })
			},
		}),
		ownerTool(tools.Tool{
			Name: "marketplace_remove", Title: extend.T("Remove marketplace").Source,
			Description: "Propose removing a marketplace. Its installed plugins stay installed.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"marketplaceId":{"type":"string","maxLength":64}},"required":["marketplaceId"],"additionalProperties":false}`),
			Execute: func(ctx context.Context, _ tools.Principal, input map[string]any) (tools.Result, error) {
				id, _ := input["marketplaceId"].(string)
				for _, market := range m.Settings().Marketplaces {
					if market.ID != id {
						continue
					}
					return marketplaceProposal(extend.T("Remove marketplace").Source,
						extend.T("Remove this marketplace from Ether. Its installed plugins will keep working.").Source,
						map[string]any{"marketplaceId": id},
						[]tools.ProposalDetail{{Label: extend.T("Marketplace").Source, Value: market.Name}},
						func(ctx context.Context) error { return m.Remove(ctx, id) })
				}
				return tools.Result{}, tools.Userf("%s", extend.T("Marketplace not found.").Source)
			},
		}),
		ownerTool(tools.Tool{
			Name: "marketplace_set_adult_content", Title: extend.T("Show adult content").Source,
			Description: "Propose showing or hiding adult listings across all marketplaces.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"showAdultContent":{"type":"boolean"}},"required":["showAdultContent"],"additionalProperties":false}`),
			Execute: func(ctx context.Context, _ tools.Principal, input map[string]any) (tools.Result, error) {
				show, ok := input["showAdultContent"].(bool)
				if !ok {
					return tools.Result{}, tools.Userf("%s", extend.T("Choose whether to show adult content.").Source)
				}
				description := extend.T("Hide adult listings in the marketplace.").Source
				if show {
					description = extend.T("Show adult listings in the marketplace.").Source
				}
				return marketplaceProposal(extend.T("Show adult content").Source, description,
					map[string]any{"showAdultContent": show}, nil,
					func(ctx context.Context) error { return m.SetAdultContent(ctx, show) })
			},
		}),
	)
}

func marketplaceProposal(title, description string, input map[string]any, details []tools.ProposalDetail, change func(context.Context) error) (tools.Result, error) {
	apply := func(ctx context.Context) (tools.Result, error) {
		if err := change(ctx); err != nil {
			var input *marketplaceInputError
			switch {
			case errors.As(err, &input), errors.Is(err, errMarketplaceLocked), errors.Is(err, errDuplicateMarketplace),
				errors.Is(err, errMarketplaceRefresh), errors.Is(err, errMarketplaceSignature):
				return tools.Result{}, tools.Userf("%s", strings.TrimSpace(err.Error()))
			default:
				return tools.Result{}, err
			}
		}
		return tools.Result{Data: map[string]any{"changed": true}}, nil
	}
	return tools.Result{Proposal: &tools.Proposal{
		Category: title, Description: description, Details: details, Input: input, Apply: apply,
	}}, nil
}
