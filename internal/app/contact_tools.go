package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/contactinfo"
)

func (a *App) viewerContactTools() []tools.Tool {
	contacts := contactinfo.Store{DB: a.db}
	viewerID := func(p tools.Principal, args map[string]any) (int64, error) {
		if !p.IsOwner {
			return 0, tools.Userf("Only the server owner can see viewer contact info.")
		}
		id, err := strconv.ParseInt(fmt.Sprint(args["viewerId"]), 10, 64)
		if err != nil || id <= 0 {
			return 0, tools.Userf("Choose a viewer.")
		}
		return id, nil
	}
	missing := func(err error) error {
		if errors.Is(err, contactinfo.ErrViewer) {
			return tools.Userf("Viewer unavailable.")
		}
		return tools.Userf("Contact info is unavailable.")
	}
	return []tools.Tool{
		{
			Name: "viewer_contact_get", Title: "View viewer contact info",
			Description: "Read the contact info saved for one viewer.",
			Owner:       "builtin", Audience: tools.AudienceOwner, ReadOnly: true,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"viewerId":{"type":"integer","minimum":1}},"required":["viewerId"]}`),
			Execute: func(ctx context.Context, p tools.Principal, args map[string]any) (tools.Result, error) {
				id, err := viewerID(p, args)
				if err != nil {
					return tools.Result{}, err
				}
				value, err := contacts.Get(ctx, id)
				if err != nil {
					return tools.Result{}, missing(err)
				}
				return tools.Result{Data: map[string]any{"contact": value}}, nil
			},
		},
		{
			Name: "viewer_contact_set", Title: "Edit viewer contact info",
			Description: "Replace a viewer's contact info after owner approval. Use an empty string to clear a field.",
			Owner:       "builtin", Audience: tools.AudienceOwner,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"viewerId":{"type":"integer","minimum":1},"email":{"type":"string"},"discord":{"type":"string"},"whatsapp":{"type":"string"},"telegram":{"type":"string"},"note":{"type":"string"}},"required":["viewerId","email","discord","whatsapp","telegram","note"]}`),
			Execute: func(ctx context.Context, p tools.Principal, args map[string]any) (tools.Result, error) {
				id, err := viewerID(p, args)
				if err != nil {
					return tools.Result{}, err
				}
				if !p.HasScope("full") {
					return tools.Result{}, tools.Userf("This connection cannot edit contact info.")
				}
				email, e := args["email"].(string)
				discord, d := args["discord"].(string)
				whatsapp, w := args["whatsapp"].(string)
				telegram, t := args["telegram"].(string)
				note, n := args["note"].(string)
				if !(e && d && w && t && n) {
					return tools.Result{}, tools.Userf("Enter all five fields. Leave any unused field empty.")
				}
				value := (contactinfo.Viewer{Email: email, Discord: discord, WhatsApp: whatsapp, Telegram: telegram, Note: note}).Normalize()
				if problems := value.Validate(); len(problems) > 0 {
					return tools.Result{}, tools.Userf("%s %s.", problems[0].Field, problems[0].Message)
				}
				if _, err := contacts.Get(ctx, id); err != nil {
					return tools.Result{}, missing(err)
				}
				return tools.Result{Proposal: &tools.Proposal{
					Category:    "Edit viewer contact info",
					Description: "Replace this viewer's contact info with the details shown.",
					Input: map[string]any{
						"viewerId": id, "email": value.Email, "discord": value.Discord,
						"whatsapp": value.WhatsApp, "telegram": value.Telegram, "note": value.Note,
					},
					Details: []tools.ProposalDetail{
						{Label: "Viewer ID", Value: strconv.FormatInt(id, 10)},
						{Label: "Email", Value: value.Email}, {Label: "Discord", Value: value.Discord},
						{Label: "WhatsApp", Value: value.WhatsApp}, {Label: "Telegram", Value: value.Telegram},
						{Label: "Note", Value: value.Note},
					},
					Apply: func(ctx context.Context) (tools.Result, error) {
						if _, err := contacts.Save(ctx, id, value); err != nil {
							return tools.Result{}, missing(err)
						}
						return tools.Result{Data: map[string]any{"saved": true}}, nil
					},
				}}, nil
			},
		},
	}
}
