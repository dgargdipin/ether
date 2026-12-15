package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/onair"
)

type OnAirService interface {
	Generate(context.Context, string, string, onair.Look) (onair.Look, error)
	GenerateScene(context.Context, string, string, onair.Look, string) (onair.Look, error)
	Draft(context.Context, onair.Look) (onair.Look, error)
	Look(context.Context, string) (onair.Look, error)
	SaveLook(context.Context, onair.Look) (onair.Look, error)
}
type channelLookWriter interface {
	Channel(context.Context, string) (livetv.Channel, error)
	SaveChannel(context.Context, livetv.Channel) (livetv.Channel, error)
}

func lookInput(in map[string]any) (onair.Look, error) {
	var l onair.Look
	b, e := json.Marshal(in["look"])
	if e != nil || len(b) > 64<<10 {
		return l, tools.Userf("look must be an object under 64 KB")
	}
	l, e = onair.ParseLookDraft(b)
	if e != nil {
		return l, tools.Userf("invalid look: %v", e)
	}
	return l, nil
}
func channelSummary(ctx context.Context, d Deps, id string) (map[string]any, error) {
	w, ok := d.LiveTV.(channelLookWriter)
	if !ok {
		return nil, tools.Userf("Live TV is unavailable")
	}
	c, e := w.Channel(ctx, id)
	if e != nil {
		return nil, e
	}
	titles := []string{}
	genres := map[string]int{}
	sample := sampleChannelProgramming(c, 32)
	for _, example := range sample {
		it := example.item
		if len(titles) < 8 {
			titles = append(titles, it.Title)
		}
		for _, g := range it.Genres {
			genres[g]++
		}
	}
	return map[string]any{"id": c.ID, "name": c.Name, "kind": c.Kind, "genres": genres, "titles": titles, "examples": sample[:min(8, len(sample))], "look": c.Look}, nil
}
func onairTools(d Deps) []tools.Tool {
	draft := tool(tools.Tool{Name: "look_draft", Title: "Draft a style", ReadOnly: true, OpenWorld: true, Description: "Build a complete 9-role style in visible stages. First submit look with a brand kit, all 9 roles in roles, and scenes: [], then submit the cumulative look adding 1–3 designed scenes per call until all 9 roles (ident, upnext, tonight, break, back, offair, welcome, lowerthird, bug) are covered and missingRoles is empty. Never claim the style is done while missingRoles is non-empty. Omit prompt to validate a supplied look directly; obvious schema errors are repaired and remaining errors are returned. Use prompt only for a complete generated revision. Returns complete validated owned scenes, controls, motion and sound without saving. Include the current look as look to preserve unsaved edits, or lookId for a saved base. The owner saves with Save style. document.poster is a numeric timestamp in seconds (for example 4), never an image or string. Layer motion behaviours use the field behave (not behaviours or behaviors). " + onair.StyleDraftGuide, InputSchema: schema(map[string]any{"prompt": pString("Optional generated revision request. Omit when submitting look directly; do not send null.", 2000), "channelId": pString("Optional local channel id to match programming", 128), "lookId": pString("Optional saved base look id", 128), "sceneId": pString("Optional scene id to revise; preserves all other scenes", 128), "look": map[string]any{"type": "object", "additionalProperties": true, "description": "Complete cumulative style object. Required when prompt is omitted. First call: brand kit, roles for all 9 roles, and scenes: []; subsequent calls: preserve existing scenes and add 1–3 complete scenes until missingRoles is empty. Never send null."}}), Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
		if d.OnAir == nil {
			return tools.Result{}, tools.Userf("On Air is unavailable")
		}
		prompt, e := optStr(in, "prompt", 2000)
		if e != nil {
			return tools.Result{}, e
		}
		id, e := optStr(in, "lookId", 128)
		if e != nil {
			return tools.Result{}, e
		}
		var base onair.Look
		if id != "" {
			base, e = d.OnAir.Look(ctx, id)
			if e != nil {
				return tools.Result{}, e
			}
		}
		if in["look"] != nil {
			base, e = lookInput(in)
			if e != nil {
				return tools.Result{}, e
			}
		}
		summary := ""
		channel, e := optStr(in, "channelId", 128)
		if e != nil {
			return tools.Result{}, e
		}
		if channel != "" {
			v, e := channelSummary(ctx, d, channel)
			if e != nil {
				return tools.Result{}, e
			}
			b, _ := json.Marshal(v)
			summary = string(b)
		}
		sceneID, e := optStr(in, "sceneId", 128)
		if e != nil {
			return tools.Result{}, e
		}
		var l onair.Look
		if prompt == "" {
			if in["look"] == nil {
				return tools.Result{}, tools.Userf("input.look is required when input.prompt is omitted; supply the cumulative style object")
			}
			l, e = d.OnAir.Draft(ctx, base)
		} else {
			l, e = d.OnAir.GenerateScene(ctx, prompt, summary, base, sceneID)
		}
		if e != nil {
			return tools.Result{}, tools.Userf("%v", e)
		}
		if sceneID != "" {
			found := false
			for _, sc := range l.Scenes {
				if sc.ID == sceneID && len(sc.Document.Layers) > 0 {
					found = true
					break
				}
			}
			if !found {
				return tools.Result{}, tools.Userf("include a non-empty scene %q in look.scenes", sceneID)
			}
			return tools.Result{Data: map[string]any{"complete": true, "look": l, "missingRoles": []string{}}}, nil
		}
		missing := onair.MissingRoles(l)
		if missing == nil {
			missing = []string{}
		}
		data := map[string]any{
			"complete":        len(missing) == 0,
			"incompleteRoles": missing,
			"look":            l,
			"missingRoles":    missing,
		}
		if len(missing) > 0 {
			data["action"] = fmt.Sprintf("Style draft is incomplete: call look_draft with the cumulative look adding enabled, non-empty scenes for (%s) before finishing.", strings.Join(missing, ", "))
		}
		return tools.Result{Data: data}, nil
	}})
	alias := draft
	alias.Name = "livetv_look_draft"
	// Short names are the console route's internal vocabulary; MCP exposes the
	// public namespaced draft tool rather than a duplicate or helper summary.
	consoleOnly := func(_ context.Context, p tools.Principal) bool { return p.Surface != "mcp" }
	draft.Visible = consoleOnly
	return []tools.Tool{draft, alias, tool(tools.Tool{Name: "channel_summary", Visible: consoleOnly, Title: "Channel programming summary", ReadOnly: true, Description: "Read a bounded local summary of a channel's real programming and current look, without contacting providers.", InputSchema: schema(map[string]any{"channelId": pString("The channel id", 128)}, "channelId"), Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
		id, e := reqStr(in, "channelId", 128)
		if e != nil {
			return tools.Result{}, e
		}
		v, e := channelSummary(ctx, d, id)
		return tools.Result{Data: v}, e
	}}),
		tool(tools.Tool{Name: "livetv_look_save", Title: "Save a channel look", Description: "Propose saving a complete validated 9-role On Air look. Nothing is written until the owner approves.", InputSchema: schema(map[string]any{"look": map[string]any{"type": "object", "additionalProperties": true}}, "look"), Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			if d.OnAir == nil {
				return tools.Result{}, tools.Userf("On Air is unavailable")
			}
			l, e := lookInput(in)
			if e != nil {
				return tools.Result{}, e
			}
			l, e = d.OnAir.Draft(ctx, l)
			if e != nil {
				return tools.Result{}, tools.Userf("%v", e)
			}
			if missing := onair.MissingRoles(l); len(missing) > 0 {
				return tools.Result{}, tools.Userf("look is missing required roles (%s); include at least one enabled, non-empty scene for every role", strings.Join(missing, ", "))
			}
			b, _ := json.Marshal(l)
			var v map[string]any
			json.Unmarshal(b, &v)
			return propose("Save a channel look", fmt.Sprintf("Save the look %q", l.Name), []tools.ProposalDetail{{Label: "Name", Value: l.Name}, {Label: "Template", Value: l.Template}, {Label: "Scenes", Value: strconv.Itoa(len(l.Scenes))}}, map[string]any{"look": v}, func(ctx context.Context) (tools.Result, error) {
				saved, e := d.OnAir.SaveLook(ctx, l)
				return tools.Result{Data: map[string]any{"look": saved}}, e
			}), nil
		}}),
		tool(tools.Tool{Name: "livetv_channel_look", Title: "Apply a channel look", Description: "Propose changing one channel's look and enabled moments. Preserves programming, audience and other channel settings. Nothing changes until owner approval.", InputSchema: schema(map[string]any{"channelId": pString("Local channel id", 128), "expectedRevision": pString("Opaque revision for approval replay; omit on first proposal", 64), "look": map[string]any{"type": "object", "additionalProperties": true, "description": "ChannelLook: lookId, ident, upNext, offAir and optional break, placement and overlay settings"}}, "channelId", "look"), Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			w, ok := d.LiveTV.(channelLookWriter)
			if !ok || d.OnAir == nil {
				return tools.Result{}, tools.Userf("On Air is unavailable")
			}
			id, e := reqStr(in, "channelId", 128)
			if e != nil {
				return tools.Result{}, e
			}
			b, e := json.Marshal(in["look"])
			if e != nil {
				return tools.Result{}, e
			}
			c, e := w.Channel(ctx, id)
			if e != nil {
				return tools.Result{}, e
			}
			revision, e := recordChannelRevision(in, livetv.ChannelRevision(c.Look))
			if e != nil {
				return tools.Result{}, e
			}
			look, e := patchChannelLook(c.Look, b)
			if e != nil {
				return tools.Result{}, e
			}
			var lookID string
			if look != nil {
				lookID = look.LookID
			}
			if lookID != "" {
				if _, e = d.OnAir.Look(ctx, lookID); e != nil {
					return tools.Result{}, e
				}
			}
			return propose("Apply a channel look", fmt.Sprintf("Change the look on %q", c.Name), []tools.ProposalDetail{{Label: "Channel", Value: c.Name}, {Label: "Look", Value: lookID}}, in, func(ctx context.Context) (tools.Result, error) {
				if writer, ok := w.(interface {
					SaveChannelLook(context.Context, string, string, *livetv.ChannelLook) (livetv.Channel, error)
				}); ok {
					saved, e := writer.SaveChannelLook(ctx, id, revision, look)
					if errors.Is(e, livetv.ErrChannelChanged) {
						return tools.Result{}, channelChanged()
					}
					return tools.Result{Data: map[string]any{"channel": saved.ID, "look": saved.Look}}, e
				}
				current, e := w.Channel(ctx, id)
				if e != nil {
					return tools.Result{}, e
				}
				if livetv.ChannelRevision(current.Look) != revision {
					return tools.Result{}, channelChanged()
				}
				current.Look = look
				saved, e := w.SaveChannel(ctx, current)
				return tools.Result{Data: map[string]any{"channel": saved.ID, "look": saved.Look}}, e
			}), nil
		}})}
}
