package builtin

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/onair"
)

type channelCommercials interface {
	ImportChannelCommercials(context.Context, string, []string) (onair.Reel, error)
}

// resolveChannelItems turns model-selected keys back into canonical catalogue
// items. The model never gets to supply identity-adjacent metadata, and a key
// that disappeared or resolves to a different title fails visibly instead of
// leaving a broad filter or stale draft to fill the channel with other films.
func resolveChannelItems(ctx context.Context, catalog CatalogService, selected []livetv.Item, scope string) ([]livetv.Item, string, error) {
	items := make([]livetv.Item, 0, len(selected))
	for _, item := range selected {
		title, err := catalog.Get(ctx, item.Key)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return nil, "", err
		}
		if err != nil || title == nil {
			label := strings.TrimSpace(item.Title)
			if label == "" {
				label = fmt.Sprintf("catalogue key %d", item.Key)
			}
			return nil, fmt.Sprintf("%s could not use %q because its catalogue key no longer resolves; the draft was left unchanged", scope, label), nil
		}
		if supplied := strings.TrimSpace(item.Title); supplied != "" && !strings.EqualFold(supplied, strings.TrimSpace(title.Title)) && supplied != truncate(title.Title, 200) {
			return nil, fmt.Sprintf("%s could not use %q because catalogue key %d resolves to %q; the draft was left unchanged", scope, supplied, item.Key, title.Title), nil
		}
		if title.Type == core.TypeShow {
			episodes, ok := catalog.(interface {
				Grandchildren(context.Context, core.RatingKey) ([]core.Title, error)
			})
			if !ok {
				return nil, fmt.Sprintf("Choose episodes from %q to add them to the channel.", title.Title), nil
			}
			resolved, err := livetv.ShowProgrammes(ctx, episodes, title.Key, 10000-len(items))
			if err != nil {
				return nil, "", err
			}
			if len(resolved) == 0 {
				return nil, fmt.Sprintf("%q has no episodes available to add.", title.Title), nil
			}
			items = append(items, resolved...)
			continue
		}
		if title.Runtime < time.Second {
			return nil, fmt.Sprintf("%s could not use %q because its running time is unavailable; the draft was left unchanged", scope, title.Title), nil
		}
		if len(items) == 10000 {
			return nil, "", tools.Userf("channel exceeds 10000 programmes")
		}
		items = append(items, livetv.ItemFromTitle(*title))
	}
	return items, "", nil
}

// Explicit selections take priority over selectors kept in the saved draft.
func normalizeChannelSelection(c *livetv.Channel, base, input livetv.Channel, patch map[string]json.RawMessage) {
	switch {
	case len(input.Items) > 0:
		c.Collection, c.Filter, c.Sources = 0, nil, nil
	case len(input.Sources) > 0:
		c.Items, c.Collection, c.Filter = nil, 0, nil
	case input.Collection != 0:
		c.Items, c.Filter, c.Sources = nil, nil, nil
	case input.Filter != nil:
		c.Items, c.Collection, c.Sources = nil, 0, nil
	default:
		// An explicit clear of the last selector also clears its old snapshot.
		if len(c.Sources) == 0 && c.Collection == 0 && c.Filter == nil &&
			(len(base.Sources) > 0 || base.Collection != 0 || base.Filter != nil) {
			if patch["items"] == nil {
				c.Items = nil
			}
		}
	}
}

// Hydrate only lists that are inputs to expansion. Other source kinds carry
// preview Items that will be rebuilt from their selectors.
func resolveChannelSources(ctx context.Context, catalog CatalogService, sources []livetv.ProgramSource, scope string, depth int) (string, error) {
	if len(sources) == 0 {
		return "", nil
	}
	if depth > 8 || len(sources) > 100 {
		return "", tools.Userf("too many programming sources")
	}
	for i := range sources {
		src := &sources[i]
		switch src.Kind {
		case "mix":
			if issue, err := resolveChannelSources(ctx, catalog, src.Sources, scope, depth+1); issue != "" || err != nil {
				return issue, err
			}
			continue
		case "", "items", "collection", "filter":
			if src.Collection != 0 || src.Filter != nil {
				continue
			}
		case "movies":
			if src.Filter != nil && src.Pool > 0 {
				continue
			}
		default:
			continue
		}
		items, issue, err := resolveChannelItems(ctx, catalog, src.Items, scope)
		if issue != "" || err != nil {
			return issue, err
		}
		src.Items = items
	}
	return "", nil
}

func validateChannelDraft(c livetv.Channel, links []string) error {
	if c.Kind != "virtual" || strings.TrimSpace(c.Name) == "" || utf8.RuneCountInString(c.Name) > 120 || strings.TrimSpace(c.Number) == "" || len(c.Number) > 32 {
		if strings.TrimSpace(c.Name) == "" || utf8.RuneCountInString(c.Name) > 120 {
			return tools.Userf("channel.name must contain 1–120 characters")
		}
		if strings.TrimSpace(c.Number) == "" || len(c.Number) > 32 {
			return tools.Userf("channel.number must fit in 32 bytes (a string, for example \"101\")")
		}
		return tools.Userf("channel.kind must be virtual")
	}
	if len(c.Items) > 10000 || len(c.Blocks) > 48 || len(c.Sources) > 32 || len(links) > 30 {
		return tools.Userf("channel proposal exceeds limits")
	}
	for i, b := range c.Blocks {
		for _, other := range c.Blocks[:i] {
			shared := len(b.Days) == 0 || len(other.Days) == 0
			for _, x := range b.Days {
				for _, y := range other.Days {
					shared = shared || x == y
				}
			}
			if shared && b.Start < other.End && other.Start < b.End {
				return tools.Userf("time blocks overlap")
			}
		}
		if b.Start < 0 || b.End > b.Start+1440 || b.End > 1440 || b.End <= b.Start || len(b.Items) > 10000 || len(b.Sources) > 32 {
			return tools.Userf("invalid time block")
		}
		for _, day := range b.Days {
			if day < 0 || day > 6 {
				return tools.Userf("invalid weekday")
			}
		}
	}
	for _, raw := range links {
		u, e := url.Parse(raw)
		if e != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
			return tools.Userf("commercials require HTTPS YouTube or Vimeo links")
		}
		h := strings.ToLower(u.Hostname())
		if h != "youtu.be" && h != "youtube.com" && h != "www.youtube.com" && h != "vimeo.com" && h != "www.vimeo.com" {
			return tools.Userf("commercials require YouTube or Vimeo links")
		}
	}
	return nil
}

func channelBuilderTools(d Deps) []tools.Tool {
	itemSchema := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"key"}, "properties": map[string]any{
		"key":   map[string]any{"type": "integer", "minimum": 1, "description": "Exact Ether key returned by catalog_search; never a TMDB/IMDb id or result position"},
		"title": pString("Optional title from catalog_search, used to check the key. Omit for a shortened title.", 201),
	}}
	filterSchema := map[string]any{"type": "object", "additionalProperties": true, "description": "Catalogue rules, e.g. {type:movie,genres:[Comedy],yearFrom:1980,yearTo:1989}"}
	blockSchema := map[string]any{"type": "object", "additionalProperties": true, "properties": map[string]any{
		"name": pString("Daypart name", 120), "start": pInt("Start minute after midnight", 0, 1439), "end": pInt("End minute after midnight", 1, 1440),
		"days":       map[string]any{"type": "array", "maxItems": 7, "items": pInt("Weekday, Sunday=0", 0, 6)},
		"items":      map[string]any{"type": "array", "maxItems": 200, "description": "Exact catalogue selections; when non-empty these replace collection/filter/sources in this block", "items": itemSchema},
		"collection": map[string]any{"type": "integer", "minimum": 1}, "filter": filterSchema,
	}}
	return []tools.Tool{tool(tools.Tool{Name: "livetv_channel_apply", OpenWorld: true, Title: "Apply channel", Description: `Propose creating or updating a virtual channel. Returns a reviewable before/after and never writes until owner approval. Submit channel programming fields (unrelated access and stream settings are preserved): id (empty for new), name, number, kind=virtual, enabled, items [{key,title}], collection, filter, sources, blocks [{name,start,end,days,items,mode,collection,filter,sources}], mode (order,shuffle,random,marathon,newest), timezone, look. Catalogue and collection keys must be JSON numbers, not strings. Copy the selection object for each title from catalog_search; never use a TMDB/IMDb id or a result position. A supplied programming source replaces the previous source. For a channel or block with several sources supplied together, exact items take priority, then weighted sources, then a collection, then a filter. Set marathonKey to zero to clear the chosen series. Filters use {type:"movie"|"show",genres:["Comedy"],yearFrom:1980,yearTo:1989,minVotes:100,minRating:6}. Prefer bounded collection/filter sources only when they express the requested set; enumerate exact search results for a finite named set that the filter cannot express. Ether resolves explicit keys and supplies canonical titles and runtimes. No theme or branding: omit style and channel.look; do not call look_draft. Optional style is a complete validated 9-role On Air look from look_draft (covering ident, upnext, tonight, break, back, offair, welcome, lowerthird, bug); complete all 9 roles before calling livetv_channel_apply. It is saved only on Apply. commercialLinks holds at most 30 HTTPS YouTube/Vimeo video links, downloaded only on Apply, each limited to 120 seconds. Use web_search to find links from search terms first. Preserve all unrelated fields on updates.`, InputSchema: schema(map[string]any{"editorChannel": map[string]any{"type": "object", "additionalProperties": true, "description": "Host-provided unsaved channel; never set this yourself"}, "expectedRevision": pString("Opaque revision for approval replay; omit on first proposal", 64), "applyId": pString("Internal approval identifier; omit on first proposal", 32), "channel": map[string]any{"type": "object", "description": "Channel programming. For a new channel provide name and number. Optional fields may be omitted; no theme means omit look and style.", "additionalProperties": true, "properties": map[string]any{
		"id":   pString("Existing channel id; omit for a new channel", 128),
		"name": pString("Channel name", 120), "number": pString("Channel number as a string, e.g. 101", 32),
		"kind": pEnum("Channel kind", "virtual"), "enabled": pBool("Whether the channel is enabled"),
		"mode":        pEnum("Programming order", "order", "shuffle", "random", "marathon", "newest"),
		"marathonKey": map[string]any{"type": "integer", "minimum": 0, "description": "Series to play in a marathon. Use 0 to clear."},
		"items":       map[string]any{"type": "array", "maxItems": 200, "description": "Exact catalogue selections; when non-empty these replace collection/filter/sources", "items": itemSchema},
		"collection":  map[string]any{"type": "integer", "description": "Existing numeric collection key"},
		"filter":      filterSchema,
		"blocks":      map[string]any{"type": "array", "maxItems": 48, "items": blockSchema},
	}}, "style": map[string]any{"type": "object", "additionalProperties": true}, "commercialLinks": map[string]any{"type": "array", "maxItems": 30, "items": pString("YouTube or Vimeo video URL", 2048)}}, "channel"), Execute: func(ctx context.Context, principal tools.Principal, in map[string]any) (tools.Result, error) {
		w, ok := d.LiveTV.(channelLookWriter)
		if !ok {
			return tools.Result{}, tools.Userf("Live TV is unavailable")
		}
		b, e := json.Marshal(in)
		if e != nil || len(b) > 256<<10 {
			return tools.Result{}, tools.Userf("channel proposal too large")
		}
		var input struct {
			Channel  livetv.Channel  `json:"channel"`
			RawStyle json.RawMessage `json:"style"`
			Links    []string        `json:"commercialLinks"`
		}
		if e = json.Unmarshal(b, &input); e != nil {
			return tools.Result{}, tools.Userf("invalid channel proposal: %v", e)
		}
		var stylePtr *onair.Look
		if rawStyle := bytes.TrimSpace(input.RawStyle); len(rawStyle) > 0 && string(rawStyle) != "null" {
			parsed, err := onair.ParseLookDraft(rawStyle)
			if err != nil {
				return tools.Result{}, tools.Userf("invalid style: %v", err)
			}
			stylePtr = &parsed
		}
		c := input.Channel
		var editor *livetv.Channel
		if raw, ok := in["editorChannel"]; ok {
			b, err := json.Marshal(raw)
			var draft livetv.Channel
			if err != nil || json.Unmarshal(b, &draft) != nil || draft.Kind != "virtual" {
				return tools.Result{}, tools.Userf("invalid editor draft")
			}
			editor = &draft
		}
		var before *livetv.Channel
		var original string
		if editor != nil {
			before = editor
		} else if c.ID != "" {
			v, err := w.Channel(ctx, c.ID)
			if err != nil {
				return tools.Result{}, err
			}
			if v.Kind != "virtual" {
				return tools.Result{}, tools.Userf("only virtual channels can be programmed")
			}
			before = &v
			original, err = recordChannelRevision(in, livetv.ChannelRevision(v))
			if err != nil {
				return tools.Result{}, err
			}
		}
		// Overlay only programming/branding fields; access, stream and owner
		// settings always come from the saved channel, never model output.
		base := livetv.Channel{Kind: "virtual", Enabled: true}
		if before != nil {
			base = *before
		}
		rawBase, _ := json.Marshal(base)
		merged := map[string]json.RawMessage{}
		_ = json.Unmarshal(rawBase, &merged)
		patchBytes, _ := json.Marshal(in["channel"])
		patch := map[string]json.RawMessage{}
		_ = json.Unmarshal(patchBytes, &patch)
		for _, key := range []string{"name", "number", "enabled", "items", "collection", "filter", "sources", "blocks", "mode", "marathonKey", "align", "fit", "timezone", "shuffle", "fallback", "offAir", "pins", "filler", "repeatDays", "watched", "seed", "epoch"} {
			if v, ok := patch[key]; ok {
				merged[key] = v
			}
		}
		mergedBytes, _ := json.Marshal(merged)
		c = livetv.Channel{}
		if e = json.Unmarshal(mergedBytes, &c); e != nil {
			return tools.Result{}, tools.Userf("invalid channel proposal: %v", e)
		}
		if raw, ok := patch["look"]; ok {
			var err error
			c.Look, err = patchChannelLook(base.Look, raw)
			if err != nil {
				return tools.Result{}, err
			}
		}
		normalizeChannelSelection(&c, base, input.Channel, patch)
		resolve := func(items *[]livetv.Item, sources []livetv.ProgramSource, scope string) (tools.Result, error) {
			var issue string
			var err error
			if len(*items) > 0 {
				*items, issue, err = resolveChannelItems(ctx, d.Catalog, *items, scope)
			} else {
				issue, err = resolveChannelSources(ctx, d.Catalog, sources, scope, 0)
			}
			if issue != "" {
				return tools.Result{Data: map[string]any{"status": "not_proposed", "message": issue}}, nil
			}
			return tools.Result{}, err
		}
		if len(input.Channel.Items) > 0 || (len(input.Channel.Sources) > 0 && len(c.Sources) > 0) {
			if rejected, err := resolve(&c.Items, c.Sources, "channel"); rejected.Data != nil || err != nil {
				return rejected, err
			}
		}
		if _, explicit := patch["blocks"]; explicit {
			for i := range c.Blocks {
				b := &c.Blocks[i]
				if len(b.Items) > 0 {
					b.Collection, b.Filter, b.Sources = 0, nil, nil
				} else if len(b.Sources) > 0 {
					b.Collection, b.Filter = 0, nil
				} else if b.Collection != 0 {
					b.Filter = nil
				}
				if rejected, err := resolve(&b.Items, b.Sources, fmt.Sprintf("block %q", b.Name)); rejected.Data != nil || err != nil {
					return rejected, err
				}
			}
		}
		if _, explicit := patch["pins"]; explicit {
			for i := range c.Pins {
				pin := &c.Pins[i]
				scope := fmt.Sprintf("pinned slot %q", pin.Name)
				if len(pin.Sources) > 0 {
					if issue, err := resolveChannelSources(ctx, d.Catalog, pin.Sources, scope, 0); err != nil {
						return tools.Result{}, err
					} else if issue != "" {
						return tools.Result{Data: map[string]any{"status": "not_proposed", "message": issue}}, nil
					}
				} else if rejected, err := resolve(&pin.Items, nil, scope); rejected.Data != nil || err != nil {
					return rejected, err
				}
			}
		}
		if e = validateChannelDraft(c, input.Links); e != nil {
			return tools.Result{}, e
		}
		preview, expanded := c, false
		if checker, ok := d.LiveTV.(interface {
			DraftChannel(context.Context, livetv.Channel) (livetv.Channel, error)
		}); ok {
			// Expansion writes into nested sources and blocks, so give it its own copy.
			draftBytes, err := json.Marshal(c)
			if err != nil {
				return tools.Result{}, err
			}
			var draft livetv.Channel
			if err := json.Unmarshal(draftBytes, &draft); err != nil {
				return tools.Result{}, err
			}
			preview, err = checker.DraftChannel(ctx, draft)
			if err != nil {
				return tools.Result{}, err
			}
			expanded = true
		}
		if stylePtr != nil {
			if d.OnAir == nil {
				return tools.Result{}, tools.Userf("On Air is unavailable")
			}
			l, err := d.OnAir.Draft(ctx, *stylePtr)
			if err != nil {
				return tools.Result{}, err
			}
			if missing := onair.MissingRoles(l); len(missing) > 0 {
				return tools.Result{}, tools.Userf("style is missing required roles (%s); complete all 9 roles with look_draft before calling livetv_channel_apply", strings.Join(missing, ", "))
			}
			stylePtr = &l
			in["style"] = l
		}
		commercials, ok := d.OnAir.(channelCommercials)
		if len(input.Links) > 0 && !ok {
			return tools.Result{}, tools.Userf("commercial imports unavailable")
		}
		local := channelReviewText(principal.Locale)
		old := local(extend.T("New channel"))
		if before != nil {
			old = describeChannelProgramming(*before, editor == nil, local)
		}
		review := describeChannelProgramming(preview, expanded, local)
		details := []tools.ProposalDetail{{Label: "Before", Value: old}, {Label: "After", Value: review}, {Label: "Commercial clips", Value: fmt.Sprint(len(input.Links))}}

		breaks := "Off"
		if c.Look != nil && c.Look.Breaks != "" {
			breaks = c.Look.Breaks
		}
		if len(input.Links) > 0 {
			breaks = "Between programmes"
		}
		details = append(details, tools.ProposalDetail{Label: "Commercials", Value: breaks})
		if stylePtr != nil {
			details = append(details, tools.ProposalDetail{Label: "Branding", Value: stylePtr.Name})
		}
		for _, link := range input.Links {
			details = append(details, tools.ProposalDetail{Label: "Commercial", Value: link})
		}

		applyID := channelApplyID(ctx, in)
		creating := before == nil
		var mu sync.Mutex
		var applied *livetv.Channel
		var lookID, reelID string
		result := propose("Apply channel", fmt.Sprintf("Apply programming and branding for %q", c.Name), details, in, func(ctx context.Context) (tools.Result, error) {
			mu.Lock()
			defer mu.Unlock()
			if applied != nil {
				return channelApplyResult(*applied), nil
			}

			draft := c
			if c.Look != nil {
				look := *c.Look
				draft.Look = &look
			}
			if creating {
				draft.ID = applyID
			}
			if editor == nil {
				current, err := w.Channel(ctx, draft.ID)
				if creating {
					if err == nil {
						return channelApplyResult(current), nil
					}
					if !errors.Is(err, core.ErrNotFound) {
						return tools.Result{}, err
					}
				} else {
					if err != nil {
						return tools.Result{}, err
					}
					if livetv.ChannelRevision(current) != original {
						return tools.Result{}, channelChanged()
					}
				}
			}
			if stylePtr != nil {
				if lookID == "" {
					style := *stylePtr
					style.ID = approvalResourceID(applyID, "look")
					style.ChannelIDs = nil
					l, err := d.OnAir.SaveLook(ctx, style)
					if err != nil {
						return tools.Result{}, err
					}
					lookID = l.ID
				}
				if draft.Look == nil {
					draft.Look = &livetv.ChannelLook{Ident: true, UpNext: true, OffAir: true}
				}
				draft.Look.LookID = lookID
			}
			if len(input.Links) > 0 {
				if reelID == "" {
					var reel onair.Reel
					var err error
					if importer, ok := commercials.(interface {
						ResumeChannelCommercials(context.Context, string, string, []string) (onair.Reel, error)
					}); ok {
						reel, err = importer.ResumeChannelCommercials(ctx, approvalResourceID(applyID, "reel"), draft.Name, input.Links)
					} else {
						reel, err = commercials.ImportChannelCommercials(ctx, draft.Name, input.Links)
					}
					if err != nil {
						return tools.Result{}, err
					}
					reelID = reel.ID
				}
				if draft.Look == nil {
					draft.Look = &livetv.ChannelLook{}
				}
				draft.Look.ReelID = reelID
				draft.Look.BreakContent = "reel"
				draft.Look.Breaks = "between"
				draft.Look.BreakSeconds = 120
				draft.Look.Placement = "insert"
			}
			if editor != nil {
				draft.Items = preview.Items
				draft.Blocks = slices.Clone(draft.Blocks)
				for i := range draft.Blocks {
					draft.Blocks[i].Items = preview.Blocks[i].Items
				}
				draft.Pins = slices.Clone(draft.Pins)
				for i := range draft.Pins {
					draft.Pins[i].Items = preview.Pins[i].Items
				}
				applied = &draft
				return channelApplyResult(draft), nil
			}
			saved, err := saveReviewedChannel(ctx, w, draft, original, creating)
			if err == nil {
				applied = &saved
			}
			return channelApplyResult(saved), err
		})
		result.Data = map[string]any{"channel": c, "style": stylePtr, "before": before, "programming": review, "status": "proposed"}
		return result, nil
	}})}
}

func channelApplyID(ctx context.Context, input map[string]any) string {
	if tools.IsApprovalReplay(ctx) {
		if id, ok := input["applyId"].(string); ok && len(id) == 32 {
			if _, err := hex.DecodeString(id); err == nil {
				return id
			}
		}
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		panic(err)
	}
	encoded := hex.EncodeToString(id[:])
	input["applyId"] = encoded
	return encoded
}

func approvalResourceID(applyID, resource string) string {
	sum := sha256.Sum256([]byte(applyID + ":" + resource))
	return hex.EncodeToString(sum[:16])
}

func channelApplyResult(channel livetv.Channel) tools.Result {
	return tools.Result{Data: map[string]any{"channel": channel}}
}

func saveReviewedChannel(ctx context.Context, writer channelLookWriter, draft livetv.Channel, revision string, creating bool) (livetv.Channel, error) {
	if w, ok := writer.(interface {
		SaveChannelRevision(context.Context, livetv.Channel, string) (livetv.Channel, error)
	}); ok {
		saved, err := w.SaveChannelRevision(ctx, draft, revision)
		if errors.Is(err, livetv.ErrChannelChanged) {
			if creating {
				return writer.Channel(ctx, draft.ID)
			}
			return livetv.Channel{}, channelChanged()
		}
		return saved, err
	}
	return writer.SaveChannel(ctx, draft)
}
