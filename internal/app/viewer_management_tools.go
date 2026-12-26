package app

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/identity"
)

const viewerApprovalPassword = "viewer-creation-approval-password"

const viewerCreateSchema = `{
	"type":"object","additionalProperties":false,"required":["name","method"],
	"properties":{
		"name":{"type":"string"},
		"method":{"type":"string","enum":["local","invite"]},
		"username":{"type":"string","description":"Required for a local account."},
		"password":{"type":"string","description":"Required for a local account."},
		"streamLimit":{"type":"integer","minimum":0,"description":"Zero uses the server limit."},
		"allowedLibraries":{"type":"array","items":{"type":"integer"},"description":"Omit or leave empty to allow all libraries."},
		"streamPreferences":{"type":"object","required":["subtitleMode","subtitleStyle"],"additionalProperties":false,"properties":{
			"audioLanguages":{"type":"array","items":{"type":"string"}},
			"subtitleLanguages":{"type":"array","items":{"type":"string"}},
			"preferOriginal":{"type":"boolean"},
			"subtitleMode":{"type":"string","enum":["off","forced-only","foreign-only","always"]},
			"subtitleStyle":{"type":"string","enum":["normal","sdh","forced"]},
			"subtitleAppearance":{"type":"object"},
			"loudness":{"type":"boolean"},
			"nightMode":{"type":"boolean"},
			"dialogueBoost":{"type":"boolean"},
			"plexBoostDialog":{"type":"string","enum":["","dialogue","night","both"]},
			"maxBitrateKbps":{"type":"integer","minimum":0},
			"maxHeight":{"type":"integer","minimum":0},
			"preferredQuality":{"type":"string","enum":["auto","original","480p","720p","1080p","2160p"]}
		}}
	}
}`

func (a *App) viewerManagementTools() []tools.Tool {
	return []tools.Tool{
		{
			Name: "viewer_create", Title: "Add viewer",
			Description: "Ask the owner to add a viewer with a local sign-in or an invite link. The owner sees the invite link once after approving.",
			Owner:       "builtin", Audience: tools.AudienceOwner, InputSchema: json.RawMessage(viewerCreateSchema),
			// The console agent records its model's arguments before execution.
			// Keep this password-taking tool out of the model's catalogue.
			Visible: func(ctx context.Context, p tools.Principal) bool {
				return p.Surface == "mcp" || tools.IsApprovalReplay(ctx)
			},
			Execute: a.proposeViewerCreation,
		},
		a.viewerAccessTool("viewer_deactivate", "Pause access", "Pause this viewer's access and sign them out everywhere.", "Sign out everywhere", "pause", true),
		a.viewerAccessTool("viewer_reactivate", "Resume access", "Let this viewer sign in again if they still have access to the server.", "Let them sign in again", "resume", false),
	}
}

func (a *App) proposeViewerCreation(ctx context.Context, _ tools.Principal, input map[string]any) (tools.Result, error) {
	var request struct {
		admin.CreateLocalViewerRequest
		Method string `json:"method"`
	}
	if !decodeViewerToolInput(input, &request) || strings.TrimSpace(request.Name) == "" || !request.ViewerSettings.Valid() {
		return tools.Result{}, tools.Userf("Enter a viewer name and valid playback settings.")
	}
	body := request.CreateLocalViewerRequest
	body.Name = strings.TrimSpace(body.Name)
	var applyBody any
	var path, methodLabel string
	saved := maps.Clone(input)
	delete(saved, "password")
	transcript := maps.Clone(saved)
	switch request.Method {
	case "local":
		if !body.Validate() {
			return tools.Result{}, tools.Userf("Enter a name between 1 and 80 characters.")
		}
		if tools.IsApprovalReplay(ctx) {
			password, err := a.cfg.Unseal(viewerApprovalPassword, body.Password)
			if err != nil {
				return tools.Result{}, tools.Userf("The saved password is unavailable. Ask again to add this viewer.")
			}
			body.Password = string(password)
		}
		if err := identity.ValidateViewerCredentials(body.Username, body.Password); err != nil {
			return tools.Result{}, tools.Userf("Enter a username and a password with at least 12 characters.")
		}
		if !tools.IsApprovalReplay(ctx) {
			password, err := a.cfg.Seal(viewerApprovalPassword, []byte(body.Password))
			if err != nil {
				return tools.Result{}, tools.Userf("The password could not be saved for approval.")
			}
			saved["password"] = password
		}
		path, methodLabel = "/api/users/local", "Username and password"
		applyBody = body
	case "invite":
		if !identity.ValidInviteDisplay(body.Name) {
			return tools.Result{}, tools.Userf("Enter a shorter viewer name.")
		}
		if _, hasPassword := input["password"]; hasPassword || body.Username != "" {
			return tools.Result{}, tools.Userf("Choose either an invite link or a username and password.")
		}
		path, methodLabel = "/api/users/invite", "Invite link"
		applyBody = admin.CreateInviteViewerRequest{Display: body.Name, ViewerSettings: body.ViewerSettings}
	default:
		return tools.Result{}, tools.Userf("Choose a username and password or an invite link.")
	}
	details := []tools.ProposalDetail{{Label: "Name", Value: body.Name}, {Label: "Sign-in method", Value: methodLabel}}
	if body.Username != "" {
		details = append(details, tools.ProposalDetail{Label: "Username", Value: body.Username})
	}
	if len(body.AllowedLibraries) > 0 {
		names := make([]string, 0, len(body.AllowedLibraries))
		parts := make([]tools.ProposalDetailValuePart, 0, len(body.AllowedLibraries))
		for _, id := range body.AllowedLibraries {
			part := tools.ProposalDetailValuePart{Text: "Unavailable", Translate: true}
			if a.libraries != nil {
				if library, err := a.libraries.Get(ctx, id); err == nil && strings.TrimSpace(library.Name) != "" {
					part = tools.ProposalDetailValuePart{Text: library.Name}
				}
			}
			names = append(names, part.Text)
			parts = append(parts, part)
		}
		details = append(details, tools.ProposalDetail{Label: "Libraries", Value: strings.Join(names, ", "), ValueParts: parts})
	} else {
		details = append(details, tools.ProposalDetail{Label: "Libraries", Value: "All libraries"})
	}
	if body.StreamLimit != 0 {
		details = append(details, tools.ProposalDetail{Label: "Streams at once", Value: strconv.Itoa(body.StreamLimit)})
	}
	if prefs := body.StreamPreferences; prefs != nil {
		if prefs.PreferredQuality != "" {
			details = append(details, tools.ProposalDetail{Label: "Quality", Value: prefs.PreferredQuality})
		}
		if prefs.MaxHeight != 0 {
			details = append(details, tools.ProposalDetail{Label: "Maximum resolution", Value: strconv.Itoa(prefs.MaxHeight) + "p"})
		}
		if prefs.MaxBitrateKbps != 0 {
			details = append(details, tools.ProposalDetail{Label: "Maximum bitrate", Value: strconv.Itoa(prefs.MaxBitrateKbps) + " kbps"})
		}
	}
	proposal := &tools.Proposal{
		Category: "Add viewer", Description: "Create viewer",
		Input: saved, TranscriptInput: transcript, Details: details,
	}
	if tools.IsApprovalReplay(ctx) {
		proposal.Apply = func(ctx context.Context) (tools.Result, error) {
			var created struct {
				ID  int64  `json:"id"`
				URL string `json:"url"`
			}
			if err := a.curationRequest(ctx, http.MethodPost, path, "", applyBody, &created); err != nil {
				return tools.Result{}, err
			}
			return tools.Result{
				Data:             map[string]any{"viewerId": created.ID},
				ConsoleInviteURL: created.URL,
			}, nil
		}
	}
	return tools.Result{Proposal: proposal}, nil
}

func (a *App) viewerAccessTool(name, title, description, summary, route string, paused bool) tools.Tool {
	return tools.Tool{
		Name: name, Title: title, Description: description, Audience: tools.AudienceOwner, Owner: "builtin",
		InputSchema: json.RawMessage(`{"type":"object","required":["viewerId"],"additionalProperties":false,"properties":{"viewerId":{"type":"integer","minimum":1}}}`),
		Execute: func(ctx context.Context, _ tools.Principal, input map[string]any) (tools.Result, error) {
			var request struct {
				ID int64 `json:"viewerId"`
			}
			if !decodeViewerToolInput(input, &request) || request.ID <= 0 {
				return tools.Result{}, tools.Userf("Choose a viewer.")
			}
			if a.users == nil {
				return tools.Result{}, tools.Userf("Viewer accounts are unavailable.")
			}
			viewer, err := a.users.User(ctx, request.ID)
			if err != nil || viewer == nil {
				return tools.Result{}, tools.Userf("Could not find that viewer.")
			}
			if viewer.IsOwner {
				return tools.Result{}, tools.Userf("You can't change your own account this way.")
			}
			detail := tools.ProposalDetail{Label: "Viewer", Value: strings.TrimSpace(viewerDisplayName(viewer))}
			username := strings.TrimSpace(viewer.Username)
			switch {
			case detail.Value == "":
				detail.Value = "Unknown viewer"
				detail.ValueParts = []tools.ProposalDetailValuePart{{Text: detail.Value, Translate: true}}
			case username != "" && username != detail.Value:
				detail.Value += " (" + username + ")"
			}
			id := strconv.FormatInt(request.ID, 10)
			return tools.Result{Proposal: &tools.Proposal{
				Category: title, Description: summary, Input: input,
				Details: []tools.ProposalDetail{detail},
				Apply: func(ctx context.Context) (tools.Result, error) {
					err := a.curationRequest(ctx, http.MethodPost, "/api/users/"+id+"/"+route, "", nil, nil)
					return tools.Result{Data: map[string]any{"paused": paused}}, err
				},
			}}, nil
		},
	}
}

func decodeViewerToolInput(input map[string]any, target any) bool {
	data, err := json.Marshal(input)
	if err != nil {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(target) == nil
}
