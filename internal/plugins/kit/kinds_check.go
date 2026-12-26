package kit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// checkMediaKinds adds the content-kind conformance notes that
// Manifest.Validate does not cover (spec §9.4). Manifest rule errors
// themselves come from Validate in Check, so the kit and the host
// always report the same field errors (lint parity); this pass only
// adds warnings about declarations that are valid but noteworthy.
func checkMediaKinds(rep *Report, man plugins.Manifest) {
	if man.Ether == nil {
		return
	}
	c := man.Ether.Contributes
	for i, k := range c.MediaKinds {
		base := fmt.Sprintf("ether.contributes.mediaKinds[%d]", i)
		if man.HasCapability(plugins.CapKindResolver) && !man.HasCapability(plugins.CapCatalogProvider) {
			rep.addWarn("kinds", base, "kind is resolver-only: nothing syncs items into its library")
		}
		if k.Present.Plex != nil && (k.Present.Plex.Base == "show" || k.Present.Plex.Base == "artist") && len(k.Levels) > 3 {
			rep.addWarn("kinds", base+".present.plex", "Plex nests three levels; deeper levels are flattened with their indexes kept")
		}
		if k.Browse.LiveSearch && !k.Browse.Search {
			rep.addWarn("kinds", base+".browse.liveSearch", "live search results are stored like synced items, but local search is off, so earlier live results will not be found again locally")
		}
		if k.Sync.Mode == plugins.KindSyncPull && strings.TrimSpace(k.Sync.Refresh) == "" && k.Sync.OnOpen == nil {
			rep.addWarn("kinds", base+".sync.refresh", "pull kind declares no refresh, so it syncs once at install and then only on demand")
		}
	}
	if man.HasCapability(plugins.CapFrontendAdapter) && man.Ether.Runtime.Kind == "hosted" {
		rep.addWarn("kinds", "ether.contributes.frontendAdapters", "hosted frontend adapters can only serve small responses; media bytes must come from Ether stream URLs")
	}
	if man.HasCapability(plugins.CapMatcher) && !man.HasCapability(plugins.CapKindResolver) {
		rep.addWarn("kinds", "ether.capabilities", "matcher without kind_resolver scores matches nothing resolves")
	}
}

// CheckKindUpgrade reports the non-additive declaration changes
// between two manifests (spec §2.5) as kit issues, for the Studio
// save path and catalogue CI.
func CheckKindUpgrade(prev, next plugins.Manifest) []Issue {
	kindsOf := func(m plugins.Manifest) []plugins.MediaKindMeta {
		if m.Ether == nil {
			return nil
		}
		return m.Ether.Contributes.MediaKinds
	}
	err := plugins.ValidateMediaKindsUpgrade(kindsOf(prev), kindsOf(next))
	if err == nil {
		return nil
	}
	var out []Issue
	var ve *plugins.ValidationError
	if errors.As(err, &ve) {
		for _, f := range ve.Fields {
			out = append(out, Issue{Rule: "kind-upgrade", Field: f.Field, Message: f.Message})
		}
		return out
	}
	return []Issue{{Rule: "kind-upgrade", Message: err.Error()}}
}

// ValidateKindPage checks one provider page against its kind
// declaration: page size, per-item envelope rules, and that item ids
// are not repeated inside the page. It is the offline half of the
// browse/detail conformance checks (§9.4).
func ValidateKindPage(decl plugins.MediaKindMeta, page core.KindPage, limit int) []Issue {
	var out []Issue
	if limit > 0 && len(page.Items) > limit {
		out = append(out, Issue{Rule: "kinds", Field: "items", Message: fmt.Sprintf("page holds %d items, more than the %d requested", len(page.Items), limit)})
	}
	seen := map[string]bool{}
	for i, it := range page.Items {
		if seen[it.ID] && it.ID != "" {
			out = append(out, Issue{Rule: "kinds", Field: fmt.Sprintf("items[%d].id", i), Message: "item id repeats inside one page"})
		}
		seen[it.ID] = true
		if msg := plugins.CheckKindItem(decl, it); msg != "" {
			out = append(out, Issue{Rule: "kinds", Field: fmt.Sprintf("items[%d]", i), Message: msg})
		}
	}
	return out
}

// KindCaller invokes one plugin route for CheckKindProvider: the same
// shape Manager.Call wraps, supplied by Studio preview or a test fake.
type KindCaller func(ctx context.Context, req plugins.Request) (plugins.Response, error)

var urlPlaceholderRe = regexp.MustCompile(`\{[a-zA-Z]+\}`)

var knownURLPlaceholders = map[string]bool{
	"{itemIndex}": true, "{pageNumber}": true, "{byteStart}": true, "{byteEnd}": true, "{byteRange}": true,
}

// CheckKindProvider samples a provider's browse, detail, search, changes and
// resolve routes (§9.4). It never touches the network itself.
func CheckKindProvider(ctx context.Context, decl plugins.MediaKindMeta, hasResolver bool, call KindCaller) []Issue {
	const limit = 3
	const rootPageBudget = 32
	const childPageBudget = 32

	var out []Issue
	kindPath := "/ether/v1/kinds/" + decl.Key
	add := func(field, msg string) { out = append(out, Issue{Rule: "kinds", Field: field, Message: msg}) }
	post := func(route, subject string, body, dst any) bool {
		path := kindPath + "/" + route
		raw, err := json.Marshal(body)
		if err != nil {
			add(path, subject+" could not be sent")
			return false
		}
		resp, err := call(ctx, plugins.Request{Method: http.MethodPost, Path: path, Body: raw})
		if err == nil && route == "changes" && plugins.KindChangesDeclined(resp) {
			return false
		}
		if resp.Status != 0 && (resp.Status < 200 || resp.Status >= 300) {
			add(path, fmt.Sprintf("%s returned HTTP %d", subject, resp.Status))
			return false
		}
		if err != nil {
			add(path, subject+" failed: "+err.Error())
			return false
		}
		if resp.Status == 0 {
			add(path, subject+" returned no HTTP status")
			return false
		}
		// HTTP 202 can signal that playback is being prepared without a body.
		if route == "resolve" && resp.Status == http.StatusAccepted && len(resp.Body) == 0 {
			return true
		}
		if plugins.DecodeKindResponse(resp.Body, dst) != nil {
			add(path, fmt.Sprintf("%s returned HTTP %d without the expected JSON object", subject, resp.Status))
			return false
		}
		return true
	}

	browsePath := kindPath + "/browse"
	walk := func(req core.KindBrowseRequest, remaining *int) ([]core.KindItem, bool) {
		subject := fmt.Sprintf("Browse for level %q", req.Level)
		if req.ParentID != "" {
			subject += fmt.Sprintf(" under item %q", req.ParentID)
		}
		seenCursors := map[string]bool{}
		firstPage := map[string]int{}
		repeatedItem := false
		var items []core.KindItem
		for pageNum := 1; *remaining > 0; pageNum++ {
			*remaining = *remaining - 1
			pageSubject := fmt.Sprintf("%s, page %d", subject, pageNum)
			var page core.KindPage
			if !post("browse", pageSubject, req, &page) {
				return items, false
			}
			for i := range page.Items {
				it := &page.Items[i]
				plugins.NormalizeKindBrowseItem(req, it)
				if it.Level != req.Level {
					add(browsePath, fmt.Sprintf("%s returned item %q with level %q", pageSubject, it.ID, it.Level))
				}
				if it.ParentID != req.ParentID {
					add(browsePath, fmt.Sprintf("%s returned item %q with parent %q", pageSubject, it.ID, it.ParentID))
				}
				if first := firstPage[it.ID]; first == 0 {
					firstPage[it.ID] = pageNum
				} else if it.ID != "" && first != pageNum && !repeatedItem {
					add(browsePath, fmt.Sprintf("%s repeated item %q from page %d", pageSubject, it.ID, first))
					repeatedItem = true
				}
			}
			for _, issue := range ValidateKindPage(decl, page, req.Limit) {
				issue.Field = browsePath + " " + issue.Field
				issue.Message = pageSubject + ": " + issue.Message
				out = append(out, issue)
			}
			items = append(items, page.Items[:min(req.Limit, len(page.Items))]...)
			next := page.NextCursor
			if next == "" {
				return items, true
			}
			if seenCursors[next] {
				add(browsePath, pageSubject+" returned a cursor already used in this browse")
				return items, false
			}
			seenCursors[next] = true
			req.Cursor = next
		}
		out = append(out, Issue{Rule: "kinds-coverage", Field: browsePath, Message: subject + " has more pages than fit in this check"})
		return items, false
	}

	rootPages := rootPageBudget
	roots, complete := walk(core.KindBrowseRequest{Level: levelKey(decl, 0), Limit: limit}, &rootPages)
	if len(roots) == 0 {
		if complete {
			add(browsePath, "The provider returned no root items. Add at least one item to run this check.")
		}
		return out
	}
	first := roots[0]

	var detail core.KindItem
	detailRoute := "items/" + first.ID
	if post(detailRoute, fmt.Sprintf("Details for item %q", first.ID), struct{}{}, &detail) {
		if detail.ID != first.ID {
			add(kindPath+"/"+detailRoute, fmt.Sprintf("Details for item %q returned a different item ID %q", first.ID, detail.ID))
		} else if msg := plugins.CheckKindItem(decl, detail); msg != "" {
			add(kindPath+"/"+detailRoute, fmt.Sprintf("Details for item %q: %s", first.ID, msg))
		}
	}

	if decl.Browse.LiveSearch {
		word := strings.Fields(first.Title)
		query := ""
		if len(word) > 0 {
			query = word[0]
		}
		var page core.KindPage
		if post("search", "Live search", core.KindBrowseRequest{Query: query, Limit: limit}, &page) {
			out = append(out, ValidateKindPage(decl, page, limit)...)
		}
	}

	var changes core.KindChangePage
	if post("changes", "Changes feed", map[string]any{"cursor": "", "limit": 500}, &changes) {
		out = append(out, ValidateKindPage(decl, core.KindPage{Items: changes.Upserts}, 0)...)
	}

	// Follow the declared parent relationships and try siblings when the
	// first branch is empty. All child walks share a separate page budget.
	childLevels := make(map[string][]string)
	for _, level := range decl.Levels {
		if parent := decl.LevelParent(level.Key); parent != "" {
			childLevels[parent] = append(childLevels[parent], level.Key)
		}
	}
	childPages := childPageBudget
	childCoverageIncomplete := false
	var samplePlayable func([]core.KindItem, string) *core.KindItem
	samplePlayable = func(items []core.KindItem, level string) *core.KindItem {
		if playable := findPlayable(items); playable != nil {
			return playable
		}
		for _, parent := range items {
			if !plugins.ValidExternalID(parent.ID) {
				continue
			}
			for _, childLevel := range childLevels[level] {
				if childPages == 0 {
					childCoverageIncomplete = true
					return nil
				}
				children, _ := walk(core.KindBrowseRequest{ParentID: parent.ID, Level: childLevel, Limit: limit}, &childPages)
				if playable := samplePlayable(children, childLevel); playable != nil {
					return playable
				}
			}
		}
		return nil
	}
	playable := samplePlayable(roots, levelKey(decl, 0))
	if childCoverageIncomplete {
		out = append(out, Issue{Rule: "kinds-coverage", Field: browsePath, Message: "Some items' children did not fit in this check"})
	}
	if hasResolver && !decl.MetadataOnly {
		if playable == nil {
			out = append(out, Issue{Rule: "kinds-sample", Field: browsePath, Message: "The browse sample had no playable item, so playback could not be checked"})
		} else {
			var res core.KindResolveResponse
			if post("resolve", fmt.Sprintf("Playback for item %q", playable.ID), core.KindResolveRequest{Item: *playable}, &res) {
				for i, src := range res.Sources {
					out = append(out, checkPlayableSource(kindPath, i, src)...)
				}
			}
		}
	}
	return out
}

func levelKey(decl plugins.MediaKindMeta, i int) string {
	if i >= 0 && i < len(decl.Levels) {
		return decl.Levels[i].Key
	}
	return ""
}

func findPlayable(items []core.KindItem) *core.KindItem {
	for i := range items {
		if items[i].Playable {
			return &items[i]
		}
	}
	return nil
}

func checkPlayableSource(kindPath string, i int, src core.PlayableSource) []Issue {
	var out []Issue
	field := fmt.Sprintf("%s/resolve sources[%d]", kindPath, i)
	switch strings.ToLower(strings.TrimSpace(src.Pattern)) {
	case kindstream.PatternRange, kindstream.PatternDownload, kindstream.PatternDirect:
		if src.URL == "" && src.BlobRef == "" {
			out = append(out, Issue{Rule: "kinds", Field: field, Message: "pattern " + src.Pattern + " needs a url or blobRef"})
		}
	case kindstream.PatternFile:
		if strings.TrimSpace(src.Path) == "" {
			out = append(out, Issue{Rule: "kinds", Field: field, Message: "file playback needs a file path"})
		}
	case kindstream.PatternContainer:
		if src.Container == nil || len(src.Container.Volumes) == 0 {
			out = append(out, Issue{Rule: "kinds", Field: field, Message: "container pattern needs container volumes"})
		} else if src.Container.Member == "" && src.Container.MemberIndex == nil {
			out = append(out, Issue{Rule: "kinds", Field: field, Message: "container pattern needs a member name or memberIndex"})
		}
	case kindstream.PatternRelease:
		if src.Release == nil {
			out = append(out, Issue{Rule: "kinds", Field: field, Message: "release pattern needs a release hint"})
		}
	default:
		out = append(out, Issue{Rule: "kinds", Field: field, Message: "unknown pattern " + src.Pattern})
	}
	for _, ph := range urlPlaceholderRe.FindAllString(src.URL, -1) {
		if !knownURLPlaceholders[ph] {
			out = append(out, Issue{Rule: "kinds", Field: field, Message: "url placeholder " + ph + " is not one Ether substitutes"})
		}
	}
	return out
}
