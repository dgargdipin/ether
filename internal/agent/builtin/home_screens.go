package builtin

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
)

const (
	viewersUnavailable = "Viewers are not available on this server."
	pagesUnavailable   = "Home screen pages are not available on this server."
)

// ViewerSummary is one viewer row returned by viewers_list and viewer_profile.
type ViewerSummary struct {
	ID               int64
	Username         string
	Title            string
	IsOwner          bool
	Active           bool
	Origin           string
	MaxContentRating string
	AllowedLibraries []core.LibraryID
	Plays30d         int
	HoursWatched30d  float64
	LastActive       time.Time
}

// ViewerService exposes read/write viewer personalization and visibility rules
// behind a narrow interface for Ask Ether.
type ViewerService interface {
	ListViewers(ctx context.Context) ([]ViewerSummary, error)
	ViewerIdentities(ctx context.Context) ([]core.User, error)
	GetViewer(ctx context.Context, id int64) (*core.User, *ViewerSummary, error)
	Taste(ctx context.Context, user *core.User) (*core.TasteProfile, error)
	SetTasteOverrides(ctx context.Context, user *core.User, overrides []core.TasteOverride) (*core.TasteProfile, error)
	RefreshViewer(ctx context.Context, user *core.User) error
	CatalogRules(ctx context.Context, viewerID int64) (catalog.ViewerRules, error)
	SetCatalogRules(ctx context.Context, viewerID int64, rules catalog.ViewerRules) error
}

// PageService exposes Home screen and library Recommendations pages behind a
// narrow interface for Ask Ether.
type PageService interface {
	ListPages(ctx context.Context) ([]core.PageSummary, error)
	PageDocument(ctx context.Context, key core.PageKey) (core.PageDocument, error)
	PageSources(ctx context.Context, key core.PageKey) (core.PageSources, error)
	PreviewPage(ctx context.Context, viewer *core.User, key core.PageKey, req core.PagePreviewRequest) (*core.PagePreview, error)
	SavePage(ctx context.Context, p core.RowPage) (core.RowPage, error)
	SavePageVariant(ctx context.Context, p core.RowPage, viewer int64) (core.RowPage, error)
	ResetPage(ctx context.Context, key core.PageKey) error
}

// CreatedPageCollection identifies a collection created for a Home screen and
// the settings it had at creation time.
type CreatedPageCollection struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Revision string `json:"revision"`
}

// pageCollectionWriter uses the same collection operations as the console.
type pageCollectionWriter interface {
	CreatePageCollection(context.Context, core.CollectionSpec) (CreatedPageCollection, error)
	RemoveUnusedPageCollection(context.Context, CreatedPageCollection) error
}

func homeScreenTools(d Deps) []tools.Tool {
	return []tools.Tool{
		viewersListTool(d),
		viewerProfileTool(d),
		pagesListTool(d),
		pageGetTool(d),
		pageSourcesTool(d),
		pagePreviewTool(d),
		pageApplyTool(d),
		pageResetTool(d),
		viewerCatalogRulesSetTool(d),
		viewerTasteSetTool(d),
		viewerLanguagesSetTool(d),
		viewerDefaultVelaSkinSetTool(d),
		curationUndoTool(d),
	}
}

func viewersListTool(d Deps) tools.Tool {
	return tool(tools.Tool{
		Name: "viewers_list", Title: "Viewers", ReadOnly: true,
		Description: "List server viewers with their IDs, display names, usernames, owner flag, active status, age limit, and 30-day watch stats. Optional query filters by username or display name.",
		InputSchema: schema(merge(pPage(), map[string]any{
			"query": pString("Optional case-insensitive filter on username or display name", 100),
		})),
		Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			if d.Viewers == nil {
				return tools.Result{}, tools.Userf(viewersUnavailable)
			}
			page, pageSize, err := pageArgs(in)
			if err != nil {
				return tools.Result{}, err
			}
			query, err := optStr(in, "query", 100)
			if err != nil {
				return tools.Result{}, err
			}
			all, err := d.Viewers.ListViewers(ctx)
			if err != nil {
				return tools.Result{}, err
			}
			q := strings.ToLower(query)
			filtered := make([]ViewerSummary, 0, len(all))
			for _, v := range all {
				if q != "" && !strings.Contains(strings.ToLower(v.Username), q) && !strings.Contains(strings.ToLower(v.Title), q) {
					continue
				}
				filtered = append(filtered, v)
			}
			items, total := paged(filtered, page, pageSize)
			out := make([]map[string]any, 0, len(items))
			for _, v := range items {
				out = append(out, viewerSummaryMap(v))
			}
			res := pageMeta(page, pageSize, total)
			res["viewers"] = out
			return tools.Result{Data: res, Links: []tools.Link{{Label: "Open Viewers", Route: "/viewers"}}}, nil
		},
	})
}

func viewerProfileTool(d Deps) tools.Tool {
	return tool(tools.Tool{
		Name: "viewer_profile", Title: "Viewer profile", ReadOnly: true,
		Description: "Inspect one viewer's profile, default Vela skin, content-rating ceiling, allowed libraries, learned taste profile (top genres, keywords, people, decades, languages, overrides), and per-viewer catalog visibility rules.",
		InputSchema: schema(map[string]any{
			"viewerId": pInt("Viewer ID from viewers_list", 1, 1<<50),
			"offset":   pInt("Start after this number of global catalogue rules", 0, 1<<30),
			"limit":    pInt("Maximum global catalogue rules (default 20)", 1, 40),
		}, "viewerId"),
		Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			if d.Viewers == nil {
				return tools.Result{}, tools.Userf(viewersUnavailable)
			}
			viewerID, err := int64Arg(in, "viewerId", true, 1)
			if err != nil {
				return tools.Result{}, err
			}
			user, sum, err := lookupViewer(ctx, d.Viewers, viewerID)
			if err != nil {
				return tools.Result{}, err
			}
			offset, limit, err := curationWindow(in)
			if err != nil {
				return tools.Result{}, err
			}
			data := map[string]any{
				"viewer":            viewerSummaryMap(*sum),
				"maxContentRating":  user.MaxContentRating,
				"defaultVelaSkinId": user.DefaultVelaSkinID,
				"allowedLibraries":  user.AllowedLibraries,
			}
			if taste, err := d.Viewers.Taste(ctx, user); err == nil && taste != nil {
				data["taste"] = compactTaste(taste)
			}
			if svc, ok := d.Viewers.(viewerLanguageService); ok {
				if langs, err := svc.PreferredLanguages(ctx, viewerID); err == nil {
					data["preferredLanguages"] = langs
				}
			}
			if rules, err := d.Viewers.CatalogRules(ctx, viewerID); err == nil {
				data["catalogRules"] = rules
			}
			if svc, ok := d.Viewers.(interface {
				GlobalViewerCatalogRules() ([]core.LibraryExclusion, []string, string)
			}); ok {
				rules, ids, defaultMode := svc.GlobalViewerCatalogRules()
				items := make([]map[string]any, 0, limit)
				for i, rule := range curationSlice(rules, offset, limit) {
					items = append(items, map[string]any{"id": ids[i+offset], "rule": rule})
				}
				data["globalCatalogueRules"] = items
				data["globalCatalogueRuleCount"] = len(rules)
				data["globalCatalogueDefault"] = defaultMode
			}
			return tools.Result{Data: data, Links: []tools.Link{{Label: "Open Viewers", Route: "/viewers"}}}, nil
		},
	})
}

func pagesListTool(d Deps) tools.Tool {
	return tool(tools.Tool{
		Name: "pages_list", Title: "Home and library pages", ReadOnly: true,
		Description: "List customizable row pages (Home and each library's Recommended/rows tabs), including row counts and which client apps display each page.",
		InputSchema: schema(pPage()),
		Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			if d.Pages == nil {
				return tools.Result{}, tools.Userf(pagesUnavailable)
			}
			page, size, err := pageArgs(in)
			if err != nil {
				return tools.Result{}, err
			}
			list, err := d.Pages.ListPages(ctx)
			if err != nil {
				return tools.Result{}, err
			}
			items, total := paged(list, page, size)
			data := pageMeta(page, size, total)
			data["pages"] = items
			return tools.Result{
				Data:  data,
				Links: []tools.Link{{Label: "Open Home Screens", Route: "/recommendations"}},
			}, nil
		},
	})
}

func pageGetTool(d Deps) tools.Tool {
	return tool(tools.Tool{
		Name: "page_get", Title: "Page layout", ReadOnly: true,
		Description: "Read a Home screen or library page document: its revision, rows (ids, sources, looks, placements, schedules, audiences), libraries, and per-viewer variants. Pass viewerId to focus on one viewer's variant.",
		InputSchema: schema(map[string]any{
			"page":     pString(`Page key ("home" or "library:<id>/<tab>"). Defaults to "home".`, 80),
			"offset":   pInt("Start after this number of rows, viewer variants or libraries", 0, 1<<30),
			"limit":    pInt("Maximum entries per list (default 20)", 1, 40),
			"viewerId": pInt("Optional viewer ID to filter variants to one viewer (0 = all)", 0, 1<<50),
		}),
		Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			if d.Pages == nil {
				return tools.Result{}, tools.Userf(pagesUnavailable)
			}
			key, err := parsePageKey(in)
			if err != nil {
				return tools.Result{}, err
			}
			viewerID, err := int64Arg(in, "viewerId", false, 0)
			if err != nil {
				return tools.Result{}, err
			}
			doc, err := d.Pages.PageDocument(ctx, key)
			if err != nil {
				return tools.Result{}, mapPageErr(err)
			}
			offset, limit, err := curationWindow(in)
			if err != nil {
				return tools.Result{}, err
			}
			var viewerNames map[int64]string
			if len(doc.Page.Variants) > 0 {
				viewerNames = viewerNameMap(ctx, d.Viewers)
			}
			variants := make([]map[string]any, 0, len(doc.Page.Variants))
			for _, v := range doc.Page.Variants {
				if viewerID > 0 && v.Viewer != viewerID {
					continue
				}
				variants = append(variants, map[string]any{
					"viewerId":  v.Viewer,
					"name":      viewerNames[v.Viewer],
					"onlyFixed": v.OnlyFixed,
					"rows":      curationSlice(v.Rows, offset, limit),
					"rowCount":  len(v.Rows),
				})
			}
			rows := make([]map[string]any, 0, len(doc.Page.Rows))
			for i, r := range curationSlice(doc.Page.Rows, offset, limit) {
				rows = append(rows, map[string]any{
					"position":       offset + i + 1,
					"id":             r.ID,
					"name":           r.Name,
					"source":         r.Source,
					"scope":          r.Scope,
					"look":           r.Look,
					"placement":      r.Placement,
					"collectionPage": r.CollectionPage,
					"pickedHub":      r.PickedHub,
				})
			}
			data := map[string]any{
				"key":               doc.Page.Key,
				"saved":             doc.Saved,
				"revision":          doc.Page.Revision,
				"listOrder":         doc.Page.ListOrder,
				"onlyFixed":         doc.Page.OnlyFixed,
				"tuning":            doc.Page.Tuning,
				"rows":              rows,
				"variants":          curationSlice(variants, offset, limit),
				"offset":            offset,
				"limit":             limit,
				"rowCount":          len(doc.Page.Rows),
				"variantCount":      len(variants),
				"libraryCount":      len(doc.Libraries),
				"skipHome":          doc.Page.SkipHome,
				"excludedPicks":     curationSlice(doc.Page.ExcludedPicks, offset, limit),
				"excludedPickCount": len(doc.Page.ExcludedPicks),
			}
			if len(doc.Libraries) > 0 {
				data["libraries"] = curationSlice(doc.Libraries, offset, limit)
			}
			if doc.Library != nil {
				data["library"] = doc.Library
			}
			return tools.Result{Data: data, Links: []tools.Link{{Label: "Open Home Screens", Route: "/recommendations"}}}, nil
		},
	})
}

func pageSourcesTool(d Deps) tools.Tool {
	return tool(tools.Tool{
		Name: "page_sources", Title: "Available rows", ReadOnly: true,
		Description: "List available row sources, saved smart collections (with collection IDs for collection rows), and libraries for a page.",
		InputSchema: schema(map[string]any{
			"page":               pString(`Page key ("home" or "library:<id>/<tab>"). Defaults to "home".`, 80),
			"offset":             pInt("Start after this number of sources, collections or libraries", 0, 1<<30),
			"limit":              pInt("Maximum entries per list (default 20)", 1, 40),
			"query":              pString("Optional case-insensitive filter on collection name or ID", 100),
			"includeUnavailable": pBool("Include row sources unavailable for this page"),
		}),
		Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			if d.Pages == nil {
				return tools.Result{}, tools.Userf(pagesUnavailable)
			}
			key, err := parsePageKey(in)
			if err != nil {
				return tools.Result{}, err
			}
			query, err := optStr(in, "query", 100)
			if err != nil {
				return tools.Result{}, err
			}
			includeUnavailable, err := boolArg(in, "includeUnavailable", false)
			if err != nil {
				return tools.Result{}, err
			}
			offset, limit, err := curationWindow(in)
			if err != nil {
				return tools.Result{}, err
			}
			sources, err := d.Pages.PageSources(ctx, key)
			if err != nil {
				return tools.Result{}, mapPageErr(err)
			}
			compactSources := make([]map[string]any, 0, len(sources.Sources))
			for _, s := range sources.Sources {
				if !includeUnavailable && !s.Available {
					continue
				}
				m := map[string]any{
					"kind":        s.Kind,
					"title":       s.Title,
					"description": truncate(s.Description, 200),
					"group":       s.Group,
					"available":   s.Available,
					"used":        s.Used,
					"homeOnly":    s.HomeOnly,
				}
				if len(s.Libraries) > 0 {
					m["libraries"] = s.Libraries
				}
				if len(s.Params) > 0 {
					m["params"] = s.Params
				}
				if s.Unavailable != "" {
					m["unavailable"] = s.Unavailable
				}
				compactSources = append(compactSources, m)
			}
			q := strings.ToLower(query)
			colls := make([]core.CollectionRef, 0, len(sources.Collections))
			for _, c := range sources.Collections {
				if q != "" && !strings.Contains(strings.ToLower(c.Name), q) && !strings.Contains(strings.ToLower(c.ID), q) {
					continue
				}
				colls = append(colls, c)
			}
			data := map[string]any{
				"page":        key,
				"sources":     curationSlice(compactSources, offset, limit),
				"collections": curationSlice(colls, offset, limit),
				"libraries":   curationSlice(sources.Libraries, offset, limit),
				"sourceCount": len(compactSources), "collectionCount": len(colls), "libraryCount": len(sources.Libraries),
				"offset": offset, "limit": limit,
			}
			return tools.Result{Data: data}, nil
		},
	})
}

func pagePreviewTool(d Deps) tools.Tool {
	return tool(tools.Tool{
		Name: "page_preview", Title: "Preview Home screen", ReadOnly: true, OpenWorld: true,
		Description: "Preview a Home screen or library page for Everyone (viewerId=0) or a specific viewer, optionally at a given date/time (at, e.g. 2026-12-20 for Christmas) and optionally with draft changes matching page_apply.",
		InputSchema: schema(merge(pageDraftSchemaProps(false), map[string]any{
			"offset":    pInt("Start after this number of preview rows", 0, 1<<30),
			"limit":     pInt("Maximum preview rows (default 20)", 1, 40),
			"at":        pString("Optional date or timestamp to preview at (YYYY-MM-DD or RFC3339), useful for seasonal schedules", 40),
			"itemLimit": pInt("Sample titles per row (1..15, default 5)", 1, 15),
		})),
		Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			if d.Pages == nil {
				return tools.Result{}, tools.Userf(pagesUnavailable)
			}
			key, err := parsePageKey(in)
			if err != nil {
				return tools.Result{}, err
			}
			viewerID, err := int64Arg(in, "viewerId", false, 0)
			if err != nil {
				return tools.Result{}, err
			}
			itemLimit, err := intArg(in, "itemLimit", 5, 1, 15)
			if err != nil {
				return tools.Result{}, err
			}
			offset, limit, err := curationWindow(in)
			if err != nil {
				return tools.Result{}, err
			}
			at, err := parsePreviewTime(in, d.now())
			if err != nil {
				return tools.Result{}, err
			}
			var viewer *core.User
			if viewerID > 0 {
				if d.Viewers == nil {
					return tools.Result{}, tools.Userf(viewersUnavailable)
				}
				viewer, _, err = lookupViewer(ctx, d.Viewers, viewerID)
				if err != nil {
					return tools.Result{}, err
				}
			}
			var draftPage *core.RowPage
			var newCollPreviews []map[string]any
			if hasDraftChanges(in) {
				doc, err := d.Pages.PageDocument(ctx, key)
				if err != nil {
					return tools.Result{}, mapPageErr(err)
				}
				built, err := buildPageDraft(ctx, d, doc, key, viewerID, in, false)
				if err != nil {
					return tools.Result{}, err
				}
				draftPage = &built.previewable
				for _, nc := range built.newCollections {
					titles := make([]any, 0, len(nc.previewTitles))
					for _, t := range nc.previewTitles[:min(itemLimit, len(nc.previewTitles))] {
						titles = append(titles, titleSummary(t))
					}
					newCollPreviews = append(newCollPreviews, map[string]any{
						"tempId": nc.tempID,
						"name":   nc.spec.Name,
						"total":  nc.total,
						"titles": titles,
						"notes":  nc.notes,
					})
				}
			}
			preview, err := d.Pages.PreviewPage(ctx, viewer, key, core.PagePreviewRequest{
				Page:  draftPage,
				At:    at,
				Count: itemLimit,
			})
			if err != nil {
				return tools.Result{}, mapPageErr(err)
			}
			previewRows := curationSlice(preview.Rows, offset, limit)
			rowsOut := make([]map[string]any, 0, len(previewRows))
			for _, r := range previewRows {
				titles := make([]any, 0, min(itemLimit, len(r.Items)))
				for _, t := range r.Items[:min(itemLimit, len(r.Items))] {
					titles = append(titles, titleSummary(t))
				}
				rowMap := map[string]any{
					"rowId":        r.RowID,
					"hubId":        r.HubID,
					"title":        truncate(r.Title, 120),
					"kind":         r.Kind,
					"mode":         r.Mode,
					"slot":         r.Slot,
					"pinned":       r.Pinned,
					"hidden":       r.Hidden,
					"itemCount":    len(r.Items),
					"sampleTitles": titles,
				}
				if r.HiddenReason != "" {
					rowMap["hiddenReason"] = r.HiddenReason
				}
				if r.Why != "" {
					rowMap["why"] = truncate(r.Why, 160)
				}
				rowsOut = append(rowsOut, rowMap)
			}
			data := map[string]any{
				"page":     key,
				"at":       at.Format(time.RFC3339),
				"summary":  preview.Summary,
				"rows":     rowsOut,
				"rowCount": len(preview.Rows), "offset": offset, "limit": limit,
			}
			if preview.Access != nil {
				data["access"] = preview.Access
			}
			if len(newCollPreviews) > 0 {
				data["newCollectionPreviews"] = newCollPreviews
			}
			return tools.Result{Data: data, Links: []tools.Link{{Label: "Open Home Screens", Route: "/recommendations"}}}, nil
		},
	})
}

func pageApplyTool(d Deps) tools.Tool {
	return tool(tools.Tool{
		Name: "page_apply", Title: "Update Home screen", OpenWorld: true,
		Description: "Propose creating or updating a Home screen or library page for Everyone (viewerId=0) or one specific viewer (viewerId>0). Can draft/create new smart collections inline (newCollections + collectionRef), schedule holiday rows (when.holidays), add/reorder/style rows, or hide existing shared rows for a single viewer (hideAllOtherRows=true). Always returns a reviewable proposal card and never saves until the owner approves.",
		InputSchema: schema(merge(pageDraftSchemaProps(true), map[string]any{
			"expectedRevision": pInt("Set by Ether from the loaded page revision for optimistic concurrency", 0, 1<<50),
			"summary":          pString("Short plain-English summary of the Home screen design for the approval card", 240),
		})),
		Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			if d.Pages == nil {
				return tools.Result{}, tools.Userf(pagesUnavailable)
			}
			key, err := parsePageKey(in)
			if err != nil {
				return tools.Result{}, err
			}
			viewerID, err := int64Arg(in, "viewerId", false, 0)
			if err != nil {
				return tools.Result{}, err
			}
			if !hasDraftChanges(in) {
				return tools.Result{}, tools.Userf("provide at least one change (newCollections, addRows, updateRows, removeRowIds, onlyFixed, hideAllOtherRows, or tuning)")
			}
			summaryText, err := optStr(in, "summary", 240)
			if err != nil {
				return tools.Result{}, err
			}
			var viewer *core.User
			targetLabel := "Everyone"
			if viewerID > 0 {
				if d.Viewers == nil {
					return tools.Result{}, tools.Userf(viewersUnavailable)
				}
				var sum *ViewerSummary
				viewer, sum, err = lookupViewer(ctx, d.Viewers, viewerID)
				if err != nil {
					return tools.Result{}, err
				}
				targetLabel = firstNonEmpty(sum.Title, sum.Username, fmt.Sprintf("Viewer %d", viewerID))
			}

			doc, err := d.Pages.PageDocument(ctx, key)
			if err != nil {
				return tools.Result{}, mapPageErr(err)
			}
			if exp, hasExp, err := optInt64Arg(in, "expectedRevision", 0); err != nil {
				return tools.Result{}, err
			} else if hasExp && exp != doc.Page.Revision {
				return tools.Result{}, tools.Userf("the page changed since this draft was prepared (expected revision %d, current %d); reload and try again", exp, doc.Page.Revision)
			}

			built, err := buildPageDraft(ctx, d, doc, key, viewerID, in, true)
			if err != nil {
				return tools.Result{}, err
			}
			// Verify assembly via PreviewPage before proposing so invalid source
			// kinds or parameters are rejected before an approval card appears.
			preview, err := d.Pages.PreviewPage(ctx, viewer, key, core.PagePreviewRequest{
				Page:  &built.previewable,
				At:    d.now(),
				Count: 5,
			})
			if err != nil {
				return tools.Result{}, mapPageErr(err)
			}

			details := []tools.ProposalDetail{
				{Label: "Page", Value: string(key)},
				{Label: "Viewer", Value: targetLabel},
			}
			if summaryText != "" {
				details = append(details, tools.ProposalDetail{Label: "Summary", Value: summaryText})
			}
			if _, replaced := in["layout"]; replaced {
				details = append(details, tools.ProposalDetail{Label: "Effect", Value: "Replace the page layout for this viewer or for everyone, as shown above."})
			}
			if len(built.newCollections) > 0 {
				names := make([]string, 0, len(built.newCollections))
				for _, nc := range built.newCollections {
					names = append(names, fmt.Sprintf("%s (%d titles)", nc.spec.Name, nc.total))
				}
				details = append(details, tools.ProposalDetail{Label: "New collections", Value: truncate(strings.Join(names, ", "), 300)})
			}
			if len(built.addedRowLabels) > 0 {
				details = append(details, tools.ProposalDetail{Label: "Added rows", Value: truncate(strings.Join(built.addedRowLabels, ", "), 300)})
			}
			if len(built.updatedRowLabels) > 0 {
				details = append(details, tools.ProposalDetail{Label: "Updated rows", Value: truncate(strings.Join(built.updatedRowLabels, ", "), 300)})
			}
			if len(built.removedRowLabels) > 0 {
				details = append(details, tools.ProposalDetail{Label: "Removed rows", Value: truncate(strings.Join(built.removedRowLabels, ", "), 300)})
			}
			previewSummary := fmt.Sprintf("%d visible rows", preview.Summary.Rows)
			if len(built.rowCollectionRefs) > 0 {
				previewSummary = fmt.Sprintf("%d visible rows. %d rows use new collections and are previewed separately.", preview.Summary.Rows, len(built.rowCollectionRefs))
			}
			details = append(details, tools.ProposalDetail{
				Label: "Preview",
				Value: previewSummary,
			})

			desc := fmt.Sprintf("Update %s for %s", pageDisplayName(key), targetLabel)
			if summaryText != "" {
				desc = fmt.Sprintf("%s: %s", desc, summaryText)
			}

			finalDraft := built.finalDraft
			newSpecs := built.newCollections
			return propose("Update Home screen", desc, details, built.proposalInput, func(ctx context.Context) (_ tools.Result, applyErr error) {
				createdIDs := make(map[string]string, len(newSpecs))
				createdOut := make([]map[string]any, 0, len(newSpecs))
				createdSpecs := make([]CreatedPageCollection, 0, len(newSpecs))
				create := func(ctx context.Context, spec core.CollectionSpec) (CreatedPageCollection, error) {
					created, err := d.Collections.CreateSpec(ctx, spec)
					if err != nil {
						return CreatedPageCollection{}, err
					}
					return CreatedPageCollection{ID: created.ID, Name: created.Name}, nil
				}
				if writer, ok := d.Pages.(pageCollectionWriter); ok {
					create = writer.CreatePageCollection
					defer func() {
						if applyErr == nil || len(createdIDs) == 0 {
							return
						}
						cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
						defer cancel()
						for _, created := range createdSpecs {
							if err := writer.RemoveUnusedPageCollection(cleanupCtx, created); err != nil {
								applyErr = tools.Userf("%s Collection %s was kept. Open Collections to review it.", tools.SafeMessage(applyErr), created.ID)
							}
						}
					}()
				}
				for _, nc := range newSpecs {
					created, err := create(ctx, nc.spec)
					if err != nil {
						return tools.Result{}, err
					}
					createdIDs[nc.tempID] = created.ID
					createdSpecs = append(createdSpecs, created)
					createdOut = append(createdOut, map[string]any{"id": created.ID, "name": created.Name})
				}
				pageToSave := cloneRowPage(finalDraft)
				for i := range pageToSave.Rows {
					if ref, ok := built.rowCollectionRefs[pageToSave.Rows[i].ID]; ok {
						id, found := createdIDs[ref]
						if !found || id == "" {
							return tools.Result{}, fmt.Errorf("missing created collection id for %q", ref)
						}
						if pageToSave.Rows[i].Source.Params == nil {
							pageToSave.Rows[i].Source.Params = map[string]string{}
						}
						pageToSave.Rows[i].Source.Params["collection"] = id
					}
				}
				var saved core.RowPage
				if viewerID > 0 {
					saved, err = d.Pages.SavePageVariant(ctx, pageToSave, viewerID)
				} else {
					saved, err = d.Pages.SavePage(ctx, pageToSave)
				}
				if err != nil {
					return tools.Result{}, mapPageErr(err)
				}
				data := map[string]any{
					"saved":       true,
					"page":        saved.Key,
					"viewerId":    viewerID,
					"revision":    saved.Revision,
					"rowCount":    len(saved.Rows),
					"addedRows":   built.addedRowLabels,
					"updatedRows": built.updatedRowLabels,
					"removedRows": built.removedRowLabels,
					"onlyFixed":   saved.OnlyFixed,
					"listOrder":   saved.ListOrder,
					"skipHome":    saved.SkipHome,
				}
				if len(createdOut) > 0 {
					data["createdCollections"] = createdOut
				}
				return reversibleResult(tools.Result{
					Data:  data,
					Links: []tools.Link{{Label: "Open Home Screens", Route: "/recommendations"}},
				}, curationUndo{Kind: "page", Page: key, ViewerID: viewerID, Collections: createdSpecs},
					pageState(doc.Saved, doc.Page), pageState(true, saved)), nil
			}), nil
		},
	})
}

func pageResetTool(d Deps) tools.Tool {
	return tool(tools.Tool{
		Name: "page_reset", Title: "Reset Home screen", Destructive: true,
		Description: "Propose resetting a page: when viewerId>0, removes that viewer's custom variant and viewer-only rows so they see the shared layout again; when viewerId=0, resets the entire page back to Ether's default layout.",
		InputSchema: schema(map[string]any{
			"page":             pString(`Page key ("home" or "library:<id>/<tab>"). Defaults to "home".`, 80),
			"expectedRevision": pInt("Revision of the page being reset", 0, 1<<50),
			"viewerId":         pInt("Optional viewer ID (0 = reset whole page to defaults; >0 = reset only this viewer's changes)", 0, 1<<50),
		}),
		Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			if d.Pages == nil {
				return tools.Result{}, tools.Userf(pagesUnavailable)
			}
			key, err := parsePageKey(in)
			if err != nil {
				return tools.Result{}, err
			}
			viewerID, err := int64Arg(in, "viewerId", false, 0)
			if err != nil {
				return tools.Result{}, err
			}
			doc, err := d.Pages.PageDocument(ctx, key)
			if err != nil {
				return tools.Result{}, mapPageErr(err)
			}
			if rev, present, err := optInt64Arg(in, "expectedRevision", 0); err != nil {
				return tools.Result{}, err
			} else if present && rev != doc.Page.Revision {
				return tools.Result{}, tools.Userf("This page changed. Open the current page before trying again.")
			}
			inputCopy := map[string]any{"page": string(key), "viewerId": viewerID, "expectedRevision": doc.Page.Revision}
			if viewerID > 0 {
				if d.Viewers == nil {
					return tools.Result{}, tools.Userf(viewersUnavailable)
				}
				_, sum, err := lookupViewer(ctx, d.Viewers, viewerID)
				if err != nil {
					return tools.Result{}, err
				}
				targetName := firstNonEmpty(sum.Title, sum.Username, fmt.Sprintf("Viewer %d", viewerID))
				draft := doc.Page
				draft.Rows = slices.DeleteFunc(slices.Clone(draft.Rows), func(r core.Row) bool {
					return isSoleViewerRow(r, viewerID)
				})
				draft.Variants = slices.DeleteFunc(slices.Clone(draft.Variants), func(v core.PageVariant) bool {
					return v.Viewer == viewerID
				})
				draft.ExcludedPicks = slices.DeleteFunc(slices.Clone(draft.ExcludedPicks), func(p core.PagePickExclusion) bool {
					return p.Viewer == viewerID
				})
				details := []tools.ProposalDetail{
					{Label: "Page", Value: string(key)},
					{Label: "Viewer", Value: targetName},
					{Label: "Effect", Value: "Removes viewer-only rows and overrides; viewer reverts to shared layout"},
				}

				return propose("Reset Home screen", fmt.Sprintf("Reset %s customizations for %s", pageDisplayName(key), targetName), details, inputCopy,
					func(ctx context.Context) (tools.Result, error) {
						saved, err := d.Pages.SavePageVariant(ctx, draft, viewerID)
						if err != nil {
							return tools.Result{}, mapPageErr(err)
						}
						return reversibleResult(tools.Result{
							Data:  map[string]any{"reset": true, "page": saved.Key, "viewerId": viewerID, "revision": saved.Revision},
							Links: []tools.Link{{Label: "Open Home Screens", Route: "/recommendations"}},
						}, curationUndo{Kind: "page", Page: key, ViewerID: viewerID},
							pageState(doc.Saved, doc.Page), pageState(true, saved)), nil
					}), nil
			}
			details := []tools.ProposalDetail{
				{Label: "Page", Value: string(key)},
				{Label: "Effect", Value: "Deletes saved layout and restores Ether default rows"},
			}

			return propose("Reset Home screen", fmt.Sprintf("Reset %s to Ether defaults", pageDisplayName(key)), details, inputCopy,
				func(ctx context.Context) (tools.Result, error) {
					if err := resetPageAt(ctx, d.Pages, key, doc.Page.Revision); err != nil {
						return tools.Result{}, mapPageErr(err)
					}
					return reversibleResult(tools.Result{
						Data:  map[string]any{"reset": true, "page": key},
						Links: []tools.Link{{Label: "Open Home Screens", Route: "/recommendations"}},
					}, curationUndo{Kind: "page", Page: key}, pageState(doc.Saved, doc.Page), pageState(false, core.RowPage{})), nil
				}), nil
		},
	})
}

func viewerCatalogRulesSetTool(d Deps) tools.Tool {
	return tool(tools.Tool{
		Name: "viewer_catalog_rules_set", Title: "Change catalogue visibility", Destructive: true, OpenWorld: true,
		Description: "Propose per-viewer catalog visibility rules (separate from Home layout): e.g. allowlist-only mode (mode='custom', visibilityDefault='hide', with 'show' rules) or targeted hide rules with scope='discovery' (hide from browsing/Home/Trending/New Releases) or scope='everywhere' (hide from browsing and search). Never allowed on the owner account.",
		InputSchema: schema(map[string]any{
			"viewerId":          pInt("Target viewer ID (cannot be the owner)", 1, 1<<50),
			"mode":              pEnum("Rule mode", "inherit", "custom", "exempt"),
			"visibilityDefault": pEnum("Default visibility when mode='custom'", "show", "hide"),
			"expectedSettings":  pString(expectedSettingsDescription, 64),
			"exclusions": map[string]any{
				"type": "array", "maxItems": 50,
				"description": "Ordered visibility rules (first match wins) when mode='custom'",
				"items": map[string]any{
					"type": "object", "additionalProperties": false,
					"properties": map[string]any{
						"name":      pString("Optional rule label", 120),
						"action":    pEnum("Whether matching titles are shown or hidden", "show", "hide"),
						"mediaType": pEnum("Media type scope", "movie", "show", "mixed"),
						"match":     pEnum("How rules inside this group combine", "all", "any"),
						"scope":     pEnum("Where hide rules apply ('everywhere' includes search; 'discovery' keeps search; 'show' rules must omit or use 'everywhere')", "everywhere", "discovery"),
						"rules": map[string]any{
							"type": "array", "maxItems": 20,
							"items": map[string]any{
								"type": "object", "additionalProperties": false,
								"properties": map[string]any{
									"field": pString("Filter field (e.g. genre, keyword, contentRating, library, originalLanguage, voteAverage)", 64),
									"op":    pString("Operator (e.g. is, isNot, in, notIn, contains, gte, lte)", 32),
									"value": map[string]any{"description": "Value to match (string, number, boolean, or list)"},
								},
								"required": []string{"field", "op", "value"},
							},
						},
					},
					"required": []string{"mediaType", "match", "rules"},
				},
			},
			"exemptions": map[string]any{
				"type": "array", "maxItems": 100,
				"description": "Global library rule identity hashes to exempt when mode='exempt'",
				"items":       pString("Rule identity hash", 128),
			},
		}, "viewerId", "mode"),
		Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			if d.Viewers == nil {
				return tools.Result{}, tools.Userf(viewersUnavailable)
			}
			viewerID, err := int64Arg(in, "viewerId", true, 1)
			if err != nil {
				return tools.Result{}, err
			}
			user, sum, err := lookupViewer(ctx, d.Viewers, viewerID)
			if err != nil {
				return tools.Result{}, err
			}
			if user.IsOwner {
				return tools.Result{}, tools.Userf("cannot set catalog visibility restrictions on the owner account")
			}
			mode, err := reqStr(in, "mode", 16)
			if err != nil {
				return tools.Result{}, err
			}
			visDefault, err := optStr(in, "visibilityDefault", 16)
			if err != nil {
				return tools.Result{}, err
			}
			rules, err := parseViewerRulesInput(mode, visDefault, in)
			if err != nil {
				return tools.Result{}, err
			}
			if validator, ok := d.Viewers.(interface {
				ValidateViewerRules(context.Context, catalog.ViewerRules) error
			}); ok {
				err = validator.ValidateViewerRules(ctx, rules)
			} else if rules.Mode == "custom" {
				_, err = libraryfilter.CompilePolicy(rules.Exclusions, rules.VisibilityDefault)
			}
			if err != nil {
				return tools.Result{}, tools.Userf("Check the catalogue visibility rules: %v", err)
			}

			targetName := firstNonEmpty(sum.Title, sum.Username, fmt.Sprintf("Viewer %d", viewerID))
			details := []tools.ProposalDetail{
				{Label: "Viewer", Value: targetName},
				{Label: "Mode", Value: rules.Mode},
			}
			if rules.Mode == "custom" {
				defDesc := rules.VisibilityDefault
				if defDesc == "hide" {
					defDesc = "hide (allowlist only)"
				}
				details = append(details, tools.ProposalDetail{Label: "Default visibility", Value: defDesc})
				labels := make([]string, 0, len(rules.Exclusions))
				for _, rule := range rules.Exclusions {
					labels = append(labels, strings.TrimSpace(rule.Action+" "+rule.Name))
				}
				details = append(details, tools.ProposalDetail{
					Label: "Rules",
					Value: truncate(fmt.Sprintf("%d rules · %s", len(labels), strings.Join(labels, ", ")), 300),
				})
			}
			before, err := d.Viewers.CatalogRules(ctx, viewerID)
			if err != nil {
				return tools.Result{}, err
			}
			replay, match, err := withSettingMatch(in, before)
			if err != nil {
				return tools.Result{}, err
			}
			return propose("Change catalogue visibility", fmt.Sprintf("Change what %s can see in the catalogue", targetName), details, replay,
				func(ctx context.Context) (tools.Result, error) {
					if err := d.Viewers.SetCatalogRules(tools.WithSettingMatch(ctx, match), viewerID, rules); err != nil {
						return tools.Result{}, err
					}
					saved, err := d.Viewers.CatalogRules(context.WithoutCancel(ctx), viewerID)
					if err != nil {
						return tools.Result{}, err
					}
					return reversibleResult(tools.Result{
						Data:  map[string]any{"updated": true, "viewerId": viewerID, "mode": saved.Mode, "visibilityDefault": saved.VisibilityDefault, "ruleCount": len(saved.Exclusions), "exceptionCount": len(saved.Exemptions)},
						Links: []tools.Link{{Label: "Open Viewers", Route: "/viewers"}},
					}, curationUndo{Kind: "catalogue", ViewerID: viewerID}, before, saved), nil
				}), nil
		},
	})
}

func viewerTasteSetTool(d Deps) tools.Tool {
	return tool(tools.Tool{
		Name: "viewer_taste_set", Title: "Adjust viewer recommendations",
		Description: "Propose boosting or suppressing genres, people (TMDB IDs), or keywords in a viewer's learned taste profile (weight -1.0 to 1.0) and refreshing their personalized recommendations.",
		InputSchema: schema(map[string]any{
			"viewerId":         pInt("Viewer ID from viewers_list", 1, 1<<50),
			"merge":            pBool("Merge into existing overrides by (kind, value) (default true); false replaces all overrides"),
			"expectedSettings": pString(expectedSettingsDescription, 64),
			"overrides": map[string]any{
				"type": "array", "maxItems": 50,
				"items": map[string]any{
					"type": "object", "additionalProperties": false,
					"properties": map[string]any{
						"kind":   pEnum("Taste dimension", "genre", "person", "keyword"),
						"value":  pString("Genre name, keyword, or TMDB person ID", 120),
						"weight": map[string]any{"type": "number", "minimum": -1, "maximum": 1, "description": "Affinity weight from -1 (suppress) to 1 (boost)"},
					},
					"required": []string{"kind", "value", "weight"},
				},
			},
		}, "viewerId", "overrides"),
		Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			if d.Viewers == nil {
				return tools.Result{}, tools.Userf(viewersUnavailable)
			}
			viewerID, err := int64Arg(in, "viewerId", true, 1)
			if err != nil {
				return tools.Result{}, err
			}
			mergeExisting, err := boolArg(in, "merge", true)
			if err != nil {
				return tools.Result{}, err
			}
			incoming, err := parseTasteOverrides(in["overrides"])
			if err != nil {
				return tools.Result{}, err
			}
			user, sum, err := lookupViewer(ctx, d.Viewers, viewerID)
			if err != nil {
				return tools.Result{}, err
			}
			before, err := currentTasteOverrides(ctx, d.Viewers, user)
			if err != nil {
				return tools.Result{}, err
			}
			replay, match, err := withSettingMatch(in, before)
			if err != nil {
				return tools.Result{}, err
			}
			finalOverrides := incoming
			if mergeExisting {
				finalOverrides = mergeTasteOverrides(before, incoming)
			}
			targetName := firstNonEmpty(sum.Title, sum.Username, fmt.Sprintf("Viewer %d", viewerID))
			summaries := make([]string, 0, len(incoming))
			for _, o := range incoming {
				summaries = append(summaries, fmt.Sprintf("%s:%s=%+.2f", o.Kind, o.Value, o.Weight))
			}
			details := []tools.ProposalDetail{
				{Label: "Viewer", Value: targetName},
				{Label: "Preferences", Value: truncate(strings.Join(summaries, ", "), 300)},
			}
			savedUser := *user
			savedOverrides := slices.Clone(finalOverrides)
			return propose("Adjust viewer recommendations", fmt.Sprintf("Adjust recommendations for %s", targetName), details, replay,
				func(ctx context.Context) (tools.Result, error) {
					profile, err := d.Viewers.SetTasteOverrides(tools.WithSettingMatch(ctx, match), &savedUser, savedOverrides)
					if err != nil {
						return tools.Result{}, err
					}
					refreshErr := d.Viewers.RefreshViewer(ctx, &savedUser)
					saved := savedOverrides
					if profile != nil {
						saved = profile.Overrides
					}
					return reversibleResult(tools.Result{
						Data:  map[string]any{"updated": true, "viewerId": viewerID, "overrideCount": len(saved), "changedPreferences": incoming, "refreshed": refreshErr == nil},
						Links: []tools.Link{{Label: "Open Viewers", Route: "/viewers"}},
					}, curationUndo{Kind: "taste", ViewerID: viewerID}, before, saved), nil
				}), nil
		},
	})
}

// --- Shared schemas and helpers ---

func pageDraftSchemaProps(includeReplayFields bool) map[string]any {
	rowLookSchema := map[string]any{
		"type": "object", "additionalProperties": false,
		"properties": map[string]any{
			"style":        pEnum("Row layout style", "", "standard", "hero", "wide", "tiles", "tracks"),
			"card":         pEnum("Card aspect", "", "poster", "landscape", "square", "round"),
			"hideWatched":  pBool("Hide titles the viewer already watched"),
			"numbered":     pBool("Show rank numbers (1, 2, 3...)"),
			"trailer":      pBool("Show inline trailer when supported"),
			"keepWhole":    pBool("Keep titles even if shown in an earlier row"),
			"bannerSource": pEnum("Featured banner source", "", "visible-rows", "first-row"),
		},
	}
	scheduleSchema := map[string]any{
		"type": "object", "additionalProperties": false,
		"properties": map[string]any{
			"holidays": map[string]any{"type": "array", "maxItems": 30, "items": pString("Holiday ID (e.g. christmas, halloween, new-year)", 40)},
			"months":   map[string]any{"type": "array", "maxItems": 12, "items": pInt("Month 1..12", 1, 12)},
			"days":     map[string]any{"type": "array", "maxItems": 7, "items": pInt("Day of week 0=Sun..6=Sat", 0, 6)},
			"dayparts": map[string]any{"type": "array", "maxItems": 4, "items": pEnum("Daypart", "morning", "afternoon", "evening", "late")},
			"fromHour": pInt("Start hour 0..23", 0, 23),
			"toHour":   pInt("End hour 0..23", 0, 23),
			"dates": map[string]any{
				"type": "array", "maxItems": 20,
				"items": map[string]any{
					"type": "object", "additionalProperties": false,
					"properties": map[string]any{
						"from":   pString("YYYY-MM-DD or MM-DD", 16),
						"to":     pString("YYYY-MM-DD or MM-DD", 16),
						"yearly": pBool("Repeat every year (for MM-DD)"),
					},
					"required": []string{"from", "to"},
				},
			},
		},
	}
	newCollProps := map[string]any{
		"tempId":    pString("Temporary reference ID used by addRows[].collectionRef", 64),
		"draft":     pString("Smart collection spec JSON (same format as collection_draft) or plain-English prompt", 4000),
		"mediaType": pEnum("Media type", "movie", "show", "mixed"),
	}
	if includeReplayFields {
		newCollProps["spec"] = map[string]any{
			"type": "object", "additionalProperties": true,
			"description": "Set by Ether on approval; never send this",
		}
	}

	addRowProps := map[string]any{
		"sourceKind":    pString("Row source kind from page_sources (e.g. collection, new-releases, trending)", 64),
		"collectionId":  pString("Existing collection ID from page_sources when sourceKind='collection'", 200),
		"collectionRef": pString("tempId from newCollections when sourceKind='collection'", 64),
		"name":          pString("Optional row display title", 80),
		"params":        map[string]any{"type": "object", "additionalProperties": pString("Param value", 200)},
		"libraries":     map[string]any{"type": "array", "maxItems": 50, "items": pInt("Library ID", 1, 1<<30)},
		"perLibrary":    pBool("Split into one row per library when supported"),
		"look":          rowLookSchema,
		"mode":          pEnum("Placement mode", "pinned", "auto"),
		"position":      pInt("1-based position on the page", 1, 50),
		"when":          scheduleSchema,
		"audience": map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{
				"mode":    pEnum("Audience mode (ignored when viewerId>0)", "everyone", "only", "except"),
				"viewers": map[string]any{"type": "array", "maxItems": 100, "items": pInt("Viewer ID", 1, 1<<50)},
			},
			"required": []string{"mode"},
		},
	}
	if includeReplayFields {
		addRowProps["rowId"] = pString("Set by Ether on approval; never send this", 16)
	}

	return map[string]any{
		"page": pString(`Page key ("home" or "library:<id>/<tab>"). Defaults to "home".`, 80),
		"layout": map[string]any{
			"type":                 "object",
			"description":          "Optional complete page layout in the console format. Supports all row settings, including Seasonal rows, rows within a collection page, excluded picks, list order and viewer variants. Prefer individual row edits for small changes.",
			"additionalProperties": false,
			"properties": map[string]any{
				"rows":          map[string]any{"type": "array", "maxItems": 200, "items": map[string]any{"type": "object"}},
				"variants":      map[string]any{"type": "array", "maxItems": 200, "items": map[string]any{"type": "object"}},
				"excludedPicks": map[string]any{"type": "array", "maxItems": 200, "items": map[string]any{"type": "object"}},
				"listOrder":     pBool("Keep rows in the listed order"),
				"onlyFixed":     pBool("Show only fixed rows"),
				"skipHome":      pBool("Leave out titles already shown on Home"),
				"tuning":        map[string]any{"type": "object"},
			},
			"required": []string{"rows"},
		},
		"viewerId":         pInt("0 = edit shared page for Everyone; >0 = edit only this viewer's variant", 0, 1<<50),
		"onlyFixed":        pBool("Hide automatic Ether picks so only fixed/explicit rows appear"),
		"hideAllOtherRows": pBool("Only valid when viewerId>0: hides automatic picks and all existing shared rows not kept in updateRows"),
		"tuning": map[string]any{
			"type": "object", "additionalProperties": false,
			"description": "Page tuning dials (0..1), shared page (viewerId=0) only",
			"properties": map[string]any{
				"discovery": map[string]any{"type": "number", "minimum": 0, "maximum": 1},
				"freshness": map[string]any{"type": "number", "minimum": 0, "maximum": 1},
				"variety":   map[string]any{"type": "number", "minimum": 0, "maximum": 1},
			},
		},
		"newCollections": map[string]any{
			"type": "array", "maxItems": 10,
			"description": "New smart collections to draft and create alongside the page update",
			"items": map[string]any{
				"type": "object", "additionalProperties": false,
				"properties": newCollProps,
				"required":   []string{"tempId"},
			},
		},
		"addRows": map[string]any{
			"type": "array", "maxItems": 25,
			"items": map[string]any{
				"type": "object", "additionalProperties": false,
				"properties": addRowProps,
				"required":   []string{"sourceKind"},
			},
		},
		"updateRows": map[string]any{
			"type": "array", "maxItems": 50,
			"items": map[string]any{
				"type": "object", "additionalProperties": false,
				"properties": map[string]any{
					"rowId":    pString("Existing row ID from page_get", 16),
					"name":     pString("Updated display title (shared page only)", 80),
					"look":     rowLookSchema,
					"mode":     pEnum("Placement mode ('hide' only allowed when viewerId>0)", "pinned", "auto", "hide"),
					"position": pInt("1-based position on the page", 1, 50),
					"when":     scheduleSchema,
				},
				"required": []string{"rowId"},
			},
		},
		"removeRowIds": map[string]any{
			"type": "array", "maxItems": 50,
			"description": "Row IDs to remove (viewerId=0) or hide/remove for that viewer (viewerId>0)",
			"items":       pString("Row ID", 16),
		},
	}
}

type preparedCollection struct {
	tempID        string
	spec          core.CollectionSpec
	total         int
	previewTitles []core.Title
	notes         []string
}

type builtPageDraft struct {
	finalDraft        core.RowPage
	previewable       core.RowPage
	newCollections    []preparedCollection
	rowCollectionRefs map[string]string
	addedRowLabels    []string
	updatedRowLabels  []string
	removedRowLabels  []string
	proposalInput     map[string]any
}

func hasDraftChanges(in map[string]any) bool {
	for _, k := range []string{"layout", "onlyFixed", "hideAllOtherRows", "tuning", "newCollections", "addRows", "updateRows", "removeRowIds"} {
		if v, ok := in[k]; ok && v != nil {
			return true
		}
	}
	return false
}

func buildPageDraft(ctx context.Context, d Deps, doc core.PageDocument, key core.PageKey, viewerID int64, in map[string]any, forApply bool) (*builtPageDraft, error) {
	p := cloneRowPage(doc.Page)
	p.Key = key

	if layout, ok := in["layout"]; ok {
		raw, err := json.Marshal(layout)
		if err != nil || len(raw) > 128<<10 {
			return nil, tools.Userf("The layout is too large. Make smaller changes and try again.")
		}
		var draft core.RowPage
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&draft); err != nil {
			return nil, tools.Userf("Check the page layout: %v", err)
		}
		p.Rows, p.ListOrder = draft.Rows, draft.ListOrder
		p.OnlyFixed, p.SkipHome, p.Tuning = draft.OnlyFixed, draft.SkipHome, draft.Tuning
		// Omitted viewer data retains the stored choices.
		if draft.Variants != nil {
			p.Variants = draft.Variants
		} else if viewerID == 0 {
			kept := make(map[string]bool, len(p.Rows))
			for _, row := range p.Rows {
				kept[row.ID] = true
			}
			for i := range p.Variants {
				p.Variants[i].Rows = slices.DeleteFunc(p.Variants[i].Rows, func(o core.RowOverride) bool {
					return o.Row != "" && !kept[o.Row]
				})
			}
		}
		if draft.ExcludedPicks != nil {
			p.ExcludedPicks = draft.ExcludedPicks
		}
		for i := range p.Rows {
			if p.Rows[i].ID == "" {
				p.Rows[i].ID = newRowID()
			}
		}
	}

	prepared, replayNewColls, err := prepareNewCollections(ctx, d, in["newCollections"])
	if err != nil {
		return nil, err
	}
	var replayLayout map[string]any
	if layout, ok := in["layout"].(map[string]any); ok && forApply {
		replayLayout = cloneMap(layout)
		replayLayout["rows"] = append([]core.Row{}, p.Rows...)
	}
	tempIDs := make(map[string]bool, len(prepared))
	for _, nc := range prepared {
		tempIDs[nc.tempID] = true
	}

	if v, ok := in["onlyFixed"]; ok && v != nil {
		b, err := boolArg(in, "onlyFixed", false)
		if err != nil {
			return nil, err
		}
		if viewerID > 0 {
			vr := ensureVariant(&p, viewerID)
			vr.OnlyFixed = &b
		} else {
			p.OnlyFixed = &b
		}
	}

	hideAllOthers, err := boolArg(in, "hideAllOtherRows", false)
	if err != nil {
		return nil, err
	}
	if hideAllOthers {
		if viewerID == 0 {
			return nil, tools.Userf("hideAllOtherRows is only valid when viewerId > 0")
		}
		vr := ensureVariant(&p, viewerID)
		t := true
		vr.OnlyFixed = &t
	}

	if tRaw, ok := in["tuning"]; ok && tRaw != nil {
		if viewerID > 0 {
			return nil, tools.Userf("tuning applies to the shared page (viewerId=0) only")
		}
		t, err := decodePageTuning(tRaw)
		if err != nil {
			return nil, err
		}
		p.Tuning = t
	}

	out := &builtPageDraft{
		newCollections:    prepared,
		rowCollectionRefs: map[string]string{},
	}

	removeIDs, err := stringSliceArg(in["removeRowIds"], "removeRowIds", 50, 16)
	if err != nil {
		return nil, err
	}
	for _, rid := range removeIDs {
		idx := slices.IndexFunc(p.Rows, func(r core.Row) bool { return r.ID == rid })
		if idx < 0 {
			return nil, tools.Userf("removeRowIds: row %q is not on page %s", rid, key)
		}
		label := firstNonEmpty(p.Rows[idx].Name, p.Rows[idx].Source.Kind, rid)
		out.removedRowLabels = append(out.removedRowLabels, label)
		if viewerID > 0 && !p.Rows[idx].Placement.Audience.Includes(viewerID) {
			return nil, tools.Userf("That row is not available to this viewer.")
		}
		if viewerID == 0 || isSoleViewerRow(p.Rows[idx], viewerID) {
			p.Rows = append(p.Rows[:idx], p.Rows[idx+1:]...)
			removeOverride(&p, viewerID, rid)
		} else {
			vr := ensureVariant(&p, viewerID)
			setOverridePlacement(vr, rid, core.RowPlacement{Mode: core.PlacementHide})
		}
	}

	touchedShared := map[string]bool{}
	updatedRows, err := decodeUpdateRows(in["updateRows"])
	if err != nil {
		return nil, err
	}
	for _, upd := range updatedRows {
		idx := slices.IndexFunc(p.Rows, func(r core.Row) bool { return r.ID == upd.RowID })
		if idx < 0 {
			return nil, tools.Userf("updateRows: row %q is not on page %s", upd.RowID, key)
		}
		row := &p.Rows[idx]
		if viewerID > 0 && !row.Placement.Audience.Includes(viewerID) {
			return nil, tools.Userf("That row is not available to this viewer.")
		}
		out.updatedRowLabels = append(out.updatedRowLabels, firstNonEmpty(upd.Name, row.Name, row.Source.Kind, row.ID))
		if viewerID == 0 || isSoleViewerRow(*row, viewerID) {
			if upd.Name != "" {
				row.Name = upd.Name
			}
			if upd.Look != nil {
				row.Look = *upd.Look
			}
			if upd.When != nil {
				row.Placement.When = upd.When
			}
			if upd.Mode == core.PlacementHide {
				if viewerID == 0 {
					return nil, tools.Userf("updateRows: mode='hide' is only valid when viewerId > 0 (use removeRowIds on the shared page)")
				}
				idx = slices.IndexFunc(p.Rows, func(r core.Row) bool { return r.ID == upd.RowID })
				p.Rows = append(p.Rows[:idx], p.Rows[idx+1:]...)
				removeOverride(&p, viewerID, upd.RowID)
				continue
			}
			if upd.Mode != "" {
				row.Placement.Mode = upd.Mode
			}
			if upd.Position > 0 {
				moveOrPinRow(&p, idx, upd.Position, upd.Mode)
			}
		} else {
			if upd.Name != "" {
				return nil, tools.Userf("updateRows: cannot edit shared row %q name in a viewer variant; use addRows for viewer-specific rows", upd.RowID)
			}
			touchedShared[upd.RowID] = true
			vr := ensureVariant(&p, viewerID)
			if upd.Mode == core.PlacementHide {
				setOverridePlacement(vr, upd.RowID, core.RowPlacement{Mode: core.PlacementHide})
				continue
			}
			var pl *core.RowPlacement
			if upd.Mode != "" || upd.Position > 0 || upd.When != nil {
				mode := upd.Mode
				if mode == "" {
					if upd.Position > 0 {
						mode = core.PlacementPinned
					} else {
						mode = core.PlacementAuto
					}
				}
				pl = &core.RowPlacement{Mode: mode, Position: upd.Position, When: upd.When}
				if mode == core.PlacementPinned && pl.Position <= 0 {
					return nil, tools.Userf("updateRows: position (1..50) is required when mode='pinned'")
				}
				if mode != core.PlacementPinned {
					pl.Position = 0
				}
			}
			upsertOverride(vr, upd.RowID, upd.Look, pl)
		}
	}

	if hideAllOthers {
		vr := ensureVariant(&p, viewerID)
		for _, r := range p.Rows {
			if isSoleViewerRow(r, viewerID) || !r.Placement.Audience.Includes(viewerID) || touchedShared[r.ID] {
				continue
			}
			setOverridePlacement(vr, r.ID, core.RowPlacement{Mode: core.PlacementHide})
			out.removedRowLabels = append(out.removedRowLabels, firstNonEmpty(r.Name, r.Source.Kind, r.ID))
		}
	}

	addedSpecs, replayAddRows, err := decodeAddRows(in["addRows"])
	if err != nil {
		return nil, err
	}
	for i, ar := range addedSpecs {
		rowID := ar.RowID
		if rowID == "" {
			rowID = newRowID()
			if i < len(replayAddRows) {
				replayAddRows[i]["rowId"] = rowID
			}
		}
		src := core.RowSource{Kind: ar.SourceKind, Params: ar.Params}
		if ar.SourceKind == core.RowSourceCollection {
			if ar.CollectionRef != "" {
				if !tempIDs[ar.CollectionRef] {
					return nil, tools.Userf("addRows[%d].collectionRef %q does not match any newCollections[].tempId", i, ar.CollectionRef)
				}
				out.rowCollectionRefs[rowID] = ar.CollectionRef
				if src.Params == nil {
					src.Params = map[string]string{}
				}
				src.Params["collection"] = ar.CollectionRef
			} else if ar.CollectionID != "" {
				if src.Params == nil {
					src.Params = map[string]string{}
				}
				src.Params["collection"] = ar.CollectionID
			}
			if src.Param("collection", "") == "" {
				return nil, tools.Userf("addRows[%d]: collectionId or collectionRef is required when sourceKind='collection'", i)
			}
		}
		aud := core.Audience{Mode: core.AudienceEveryone}
		if viewerID > 0 {
			aud = core.Audience{Mode: core.AudienceOnly, Viewers: []int64{viewerID}}
		} else if ar.Audience != nil {
			aud = *ar.Audience
		}
		mode := ar.Mode
		if mode == "" {
			if ar.Position > 0 && !p.ListOrder {
				mode = core.PlacementPinned
			} else {
				mode = core.PlacementAuto
			}
		}
		row := core.Row{
			ID:     rowID,
			Name:   ar.Name,
			Source: src,
			Scope:  core.RowScope{Libraries: ar.Libraries, PerLibrary: ar.PerLibrary},
			Placement: core.RowPlacement{
				Mode:     mode,
				Position: ar.Position,
				When:     ar.When,
				Audience: aud,
			},
		}
		if ar.Look != nil {
			row.Look = *ar.Look
		}
		if p.ListOrder {
			row.Placement.Mode = core.PlacementAuto
			row.Placement.Position = 0
		} else if row.Placement.Mode == core.PlacementPinned && row.Placement.Position <= 0 {
			row.Placement.Position = len(p.Rows) + 1
		}
		insertRowAt(&p, row, ar.Position)
		out.addedRowLabels = append(out.addedRowLabels, firstNonEmpty(row.Name, row.Source.Kind))
	}

	previewable := cloneRowPage(p)
	if validator, ok := d.Pages.(interface {
		PreparePageDraft(context.Context, core.RowPage, int64) (core.RowPage, error)
	}); ok {
		previewable, err = validator.PreparePageDraft(ctx, previewable, viewerID)
		if err != nil {
			return nil, mapPageErr(err)
		}
	} else if err := previewable.ValidateStructure(); err != nil {
		return nil, tools.Userf("Invalid page draft: %v", err)
	}
	if len(out.rowCollectionRefs) > 0 {
		previewable.Rows = slices.DeleteFunc(previewable.Rows, func(r core.Row) bool {
			return out.rowCollectionRefs[r.ID] != ""
		})
		for id := range out.rowCollectionRefs {
			removeOverride(&previewable, 0, id)
		}
	}
	out.finalDraft = p
	out.previewable = previewable

	if forApply {
		replay := cloneMap(in)
		replay["page"] = string(key)
		replay["viewerId"] = viewerID
		if replayLayout != nil {
			replay["layout"] = replayLayout
		}
		if _, set := replay["expectedRevision"]; !set {
			replay["expectedRevision"] = doc.Page.Revision
		}
		if len(replayNewColls) > 0 {
			replay["newCollections"] = replayNewColls
		}
		if len(replayAddRows) > 0 {
			replay["addRows"] = replayAddRows
		}
		out.proposalInput = cloneMap(replay)
	}
	return out, nil
}

func prepareNewCollections(ctx context.Context, d Deps, raw any) ([]preparedCollection, []map[string]any, error) {
	if raw == nil {
		return nil, nil, nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, nil, tools.Userf("newCollections must be an array")
	}
	if len(arr) > 10 {
		return nil, nil, tools.Userf("at most 10 newCollections per request")
	}
	if len(arr) != 0 && d.Collections == nil {
		return nil, nil, core.ErrNotAvailable
	}
	out := make([]preparedCollection, 0, len(arr))
	replay := make([]map[string]any, 0, len(arr))
	seen := map[string]bool{}
	for i, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, nil, tools.Userf("newCollections[%d] must be an object", i)
		}
		tempID, err := reqStr(m, "tempId", 64)
		if err != nil {
			return nil, nil, tools.Userf("newCollections[%d]: %v", i, err)
		}
		if seen[tempID] {
			return nil, nil, tools.Userf("newCollections[%d]: duplicate tempId %q", i, tempID)
		}
		seen[tempID] = true
		mediaType, err := optStr(m, "mediaType", 16)
		if err != nil {
			return nil, nil, err
		}

		var spec *core.CollectionSpec
		var notes []string
		if tools.IsApprovalReplay(ctx) {
			storedSpec := m["spec"]
			if storedSpec == nil {
				return nil, nil, tools.Userf("The change could not be rebuilt. Ask again to create a fresh proposal.")
			}
			b, err := json.Marshal(storedSpec)
			if err != nil {
				return nil, nil, err
			}
			spec = &core.CollectionSpec{}
			if err := json.Unmarshal(b, spec); err != nil {
				return nil, nil, tools.Userf("newCollections[%d]: stored spec could not be read", i)
			}
		} else {
			draftText, err := reqStr(m, "draft", 4000)
			if err != nil {
				return nil, nil, tools.Userf("newCollections[%d]: draft or spec is required", i)
			}
			if strings.HasPrefix(strings.TrimSpace(draftText), "{") {
				spec, notes, err = d.Collections.Draft(ctx, draftText, mediaType)
				if err != nil {
					return nil, nil, tools.Userf("newCollections[%d]: %v", i, err)
				}
			} else {
				if d.DescribePageCollection == nil {
					return nil, nil, core.ErrNotAvailable
				}
				spec, err = d.DescribePageCollection(ctx, draftText, mediaType)
				if err != nil {
					return nil, nil, err
				}
			}
			if spec == nil {
				return nil, nil, tools.Userf("newCollections[%d]: draft produced an empty collection", i)
			}
		}
		if strings.TrimSpace(spec.Name) == "" {
			return nil, nil, tools.Userf("Give each new collection a name.")
		}
		prev, err := d.Collections.Preview(ctx, *spec, 5)
		if err != nil {
			return nil, nil, tools.Userf("newCollections[%d] preview failed: %v", i, err)
		}
		specMap, err := toJSONMap(spec)
		if err != nil {
			return nil, nil, err
		}
		entry := map[string]any{"tempId": tempID, "spec": specMap}
		if mediaType != "" {
			entry["mediaType"] = mediaType
		}
		replay = append(replay, entry)
		out = append(out, preparedCollection{
			tempID:        tempID,
			spec:          *spec,
			total:         prev.Total,
			previewTitles: prev.Items,
			notes:         append(notes, prev.Warnings...),
		})
	}
	return out, replay, nil
}

type addRowInput struct {
	RowID         string
	SourceKind    string
	CollectionID  string
	CollectionRef string
	Name          string
	Params        map[string]string
	Libraries     []core.LibraryID
	PerLibrary    bool
	Look          *core.RowLook
	Mode          string
	Position      int
	When          *core.Schedule
	Audience      *core.Audience
}

type updateRowInput struct {
	RowID    string
	Name     string
	Look     *core.RowLook
	Mode     string
	Position int
	When     *core.Schedule
}

func decodeAddRows(raw any) ([]addRowInput, []map[string]any, error) {
	if raw == nil {
		return nil, nil, nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, nil, tools.Userf("addRows must be an array")
	}
	if len(arr) > 25 {
		return nil, nil, tools.Userf("at most 25 addRows per request")
	}
	out := make([]addRowInput, 0, len(arr))
	replay := make([]map[string]any, 0, len(arr))
	for i, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, nil, tools.Userf("addRows[%d] must be an object", i)
		}
		b, err := json.Marshal(m)
		if err != nil {
			return nil, nil, err
		}
		var ar addRowInput
		if err := json.Unmarshal(b, &ar); err != nil {
			return nil, nil, tools.Userf("addRows[%d]: %v", i, err)
		}
		ar.SourceKind = strings.TrimSpace(ar.SourceKind)
		if ar.SourceKind == "" {
			return nil, nil, tools.Userf("addRows[%d].sourceKind is required", i)
		}
		out = append(out, ar)
		replay = append(replay, cloneMap(m))
	}
	return out, replay, nil
}

func decodeUpdateRows(raw any) ([]updateRowInput, error) {
	if raw == nil {
		return nil, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var out []updateRowInput
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, tools.Userf("updateRows: %v", err)
	}
	for i, u := range out {
		if strings.TrimSpace(u.RowID) == "" {
			return nil, tools.Userf("updateRows[%d].rowId is required", i)
		}
	}
	return out, nil
}

func decodePageTuning(raw any) (*core.PageTuning, error) {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var t core.PageTuning
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, tools.Userf("tuning: %v", err)
	}
	return &t, nil
}

func parseViewerRulesInput(mode, visDefault string, in map[string]any) (catalog.ViewerRules, error) {
	out := catalog.ViewerRules{
		Mode:              mode,
		VisibilityDefault: visDefault,
		Exclusions:        []core.LibraryExclusion{},
		Exemptions:        []string{},
	}
	switch mode {
	case "inherit":
		return out, nil
	case "exempt":
		ex, err := stringSliceArg(in["exemptions"], "exemptions", 100, 128)
		if err != nil {
			return out, err
		}
		out.Exemptions = ex
		return out, nil
	case "custom":
		if out.VisibilityDefault == "" {
			out.VisibilityDefault = "show"
		}
		if raw := in["exclusions"]; raw != nil {
			b, err := json.Marshal(raw)
			if err != nil {
				return out, err
			}
			if err := json.Unmarshal(b, &out.Exclusions); err != nil {
				return out, tools.Userf("exclusions: %v", err)
			}
		}
		for i, r := range out.Exclusions {
			if r.Scope == core.VisibilityLibrary {
				return out, tools.Userf("exclusions[%d]: viewer catalog rules cannot use library scope; use discovery or everywhere", i)
			}
		}
		return out, nil
	default:
		return out, tools.Userf("mode must be inherit, custom, or exempt")
	}
}

func parseTasteOverrides(raw any) ([]core.TasteOverride, error) {
	if raw == nil {
		return nil, tools.Userf("overrides is required")
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var list []core.TasteOverride
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, tools.Userf("overrides: %v", err)
	}
	if len(list) > 50 {
		return nil, tools.Userf("at most 50 overrides per request")
	}
	for i := range list {
		list[i].Kind = strings.TrimSpace(list[i].Kind)
		list[i].Value = strings.TrimSpace(list[i].Value)
		switch list[i].Kind {
		case "genre", "person", "keyword":
		default:
			return nil, tools.Userf("overrides[%d].kind must be genre, person, or keyword", i)
		}
		if list[i].Value == "" {
			return nil, tools.Userf("overrides[%d].value is required", i)
		}
		if list[i].Weight < -1 || list[i].Weight > 1 {
			return nil, tools.Userf("overrides[%d].weight must be between -1 and 1", i)
		}
	}
	return list, nil
}

func mergeTasteOverrides(existing, incoming []core.TasteOverride) []core.TasteOverride {
	merged := slices.Clone(existing)
	for _, next := range incoming {
		idx := slices.IndexFunc(merged, func(cur core.TasteOverride) bool {
			return cur.Kind == next.Kind && strings.EqualFold(cur.Value, next.Value)
		})
		if idx >= 0 {
			merged[idx] = next
		} else {
			merged = append(merged, next)
		}
	}
	return merged
}

func ensureVariant(p *core.RowPage, viewer int64) *core.PageVariant {
	for i := range p.Variants {
		if p.Variants[i].Viewer == viewer {
			return &p.Variants[i]
		}
	}
	p.Variants = append(p.Variants, core.PageVariant{Viewer: viewer, Rows: []core.RowOverride{}})
	return &p.Variants[len(p.Variants)-1]
}

func upsertOverride(v *core.PageVariant, rowID string, look *core.RowLook, pl *core.RowPlacement) {
	idx := slices.IndexFunc(v.Rows, func(o core.RowOverride) bool { return o.Row == rowID })
	if idx < 0 {
		v.Rows = append(v.Rows, core.RowOverride{Row: rowID, Look: look, Placement: pl})
		return
	}
	if look != nil {
		v.Rows[idx].Look = look
	}
	if pl != nil {
		v.Rows[idx].Placement = pl
	}
}

func setOverridePlacement(v *core.PageVariant, rowID string, pl core.RowPlacement) {
	upsertOverride(v, rowID, nil, &pl)
}

func removeOverride(p *core.RowPage, viewer int64, rowID string) {
	for i := range p.Variants {
		if viewer > 0 && p.Variants[i].Viewer != viewer {
			continue
		}
		p.Variants[i].Rows = slices.DeleteFunc(p.Variants[i].Rows, func(o core.RowOverride) bool {
			return o.Row == rowID
		})
	}
}

func insertRowAt(p *core.RowPage, row core.Row, pos int) {
	if pos <= 0 || pos > len(p.Rows)+1 {
		p.Rows = append(p.Rows, row)
		return
	}
	p.Rows = slices.Insert(p.Rows, pos-1, row)
}

func moveOrPinRow(p *core.RowPage, idx, pos int, mode string) {
	if p.ListOrder {
		row := p.Rows[idx]
		p.Rows = append(p.Rows[:idx], p.Rows[idx+1:]...)
		insertRowAt(p, row, pos)
		return
	}
	if mode == "" || mode == core.PlacementPinned {
		p.Rows[idx].Placement.Mode = core.PlacementPinned
		p.Rows[idx].Placement.Position = pos
	}
}

func isSoleViewerRow(r core.Row, viewerID int64) bool {
	return r.Placement.Audience.Mode == core.AudienceOnly &&
		len(r.Placement.Audience.Viewers) == 1 &&
		r.Placement.Audience.Viewers[0] == viewerID
}

func newRowID() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	var b [8]byte
	_, _ = rand.Read(b[:])
	out := make([]byte, 9)
	out[0] = 'r'
	for i, v := range b {
		out[i+1] = alphabet[int(v)%len(alphabet)]
	}
	return string(out)
}

func cloneRowPage(p core.RowPage) core.RowPage {
	b, _ := json.Marshal(p)
	var out core.RowPage
	_ = json.Unmarshal(b, &out)
	out.Key, out.Revision, out.UpdatedAt = p.Key, p.Revision, p.UpdatedAt
	if out.Rows == nil {
		out.Rows = []core.Row{}
	}
	return out
}

func cloneMap(in map[string]any) map[string]any {
	b, err := json.Marshal(in)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

func toJSONMap(v any) (map[string]any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func curationWindow(in map[string]any) (offset, limit int, err error) {
	offset, err = intArg(in, "offset", 0, 0, 1<<30)
	if err == nil {
		limit, err = intArg(in, "limit", 20, 1, 40)
	}
	return
}

func curationSlice[T any](items []T, offset, limit int) []T {
	start := min(offset, len(items))
	return items[start:min(start+limit, len(items))]
}

func parsePageKey(in map[string]any) (core.PageKey, error) {
	raw, err := optStr(in, "page", 80)
	if err != nil {
		return "", err
	}
	if raw == "" {
		return core.PageHome, nil
	}
	key := core.PageKey(raw)
	if !key.Valid() {
		return "", tools.Userf(`page %q must be "home" or "library:<id>/<tab>"`, raw)
	}
	return key, nil
}

func parsePreviewTime(in map[string]any, fallback time.Time) (time.Time, error) {
	raw, err := optStr(in, "at", 40)
	if err != nil {
		return time.Time{}, err
	}
	if raw == "" {
		return fallback, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, nil
	}
	if d, err := time.ParseInLocation("2006-01-02", raw, fallback.Location()); err == nil {
		return d.Add(12 * time.Hour), nil
	}
	return time.Time{}, tools.Userf("at %q must be YYYY-MM-DD or RFC3339", raw)
}

func int64Arg(in map[string]any, key string, required bool, minVal int64) (int64, error) {
	v, ok, err := optInt64Arg(in, key, minVal)
	if err != nil {
		return 0, err
	}
	if !ok && required {
		return 0, tools.Userf("%s is required", key)
	}
	return v, nil
}

func optInt64Arg(in map[string]any, key string, minVal int64) (int64, bool, error) {
	f, ok, err := num(in, key)
	if err != nil {
		return 0, false, err
	}
	if !ok {
		return 0, false, nil
	}
	n := int64(f)
	if float64(n) != f || n < minVal {
		return 0, false, tools.Userf("%s must be a whole number >= %d", key, minVal)
	}
	return n, true, nil
}

func stringSliceArg(raw any, field string, maxItems, maxLen int) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, tools.Userf("%s must be an array", field)
	}
	if len(arr) > maxItems {
		return nil, tools.Userf("%s supports at most %d entries", field, maxItems)
	}
	out := make([]string, 0, len(arr))
	for i, item := range arr {
		s, ok := item.(string)
		if !ok {
			return nil, tools.Userf("%s[%d] must be text", field, i)
		}
		s = strings.TrimSpace(s)
		if s == "" || len(s) > maxLen {
			return nil, tools.Userf("%s[%d] must be 1..%d characters", field, i, maxLen)
		}
		out = append(out, s)
	}
	return out, nil
}

func lookupViewer(ctx context.Context, svc ViewerService, id int64) (*core.User, *ViewerSummary, error) {
	u, sum, err := svc.GetViewer(ctx, id)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil, nil, tools.Userf("no viewer with id %d", id)
		}
		return nil, nil, err
	}
	return u, sum, nil
}

func viewerNameMap(ctx context.Context, svc ViewerService) map[int64]string {
	out := map[int64]string{}
	if svc == nil {
		return out
	}
	list, err := svc.ViewerIdentities(ctx)
	if err != nil {
		return out
	}
	for _, v := range list {
		out[v.ID] = firstNonEmpty(v.Title, v.Username, fmt.Sprintf("Viewer %d", v.ID))
	}
	return out
}

func viewerSummaryMap(v ViewerSummary) map[string]any {
	m := map[string]any{
		"id":              v.ID,
		"username":        v.Username,
		"title":           firstNonEmpty(v.Title, v.Username),
		"isOwner":         v.IsOwner,
		"active":          v.Active,
		"origin":          v.Origin,
		"plays30d":        v.Plays30d,
		"hoursWatched30d": v.HoursWatched30d,
	}
	if v.MaxContentRating != "" {
		m["ageLimit"] = v.MaxContentRating
	}
	if !v.LastActive.IsZero() {
		m["lastActive"] = v.LastActive.UTC().Format(time.RFC3339)
	}
	return m
}

func compactTaste(t *core.TasteProfile) map[string]any {
	return map[string]any{
		"confidence":    t.Confidence,
		"genres":        t.Genres[:min(10, len(t.Genres))],
		"keywords":      t.Keywords[:min(10, len(t.Keywords))],
		"people":        t.People[:min(10, len(t.People))],
		"decades":       t.Decades[:min(5, len(t.Decades))],
		"languages":     t.Languages[:min(5, len(t.Languages))],
		"overrides":     t.Overrides[:min(50, len(t.Overrides))],
		"overrideCount": len(t.Overrides),
	}
}

func mapPageErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, core.ErrNotFound) {
		return tools.Userf("page or viewer not found")
	}
	var inv interface {
		error
		InvalidFields() [][2]string
	}
	if errors.As(err, &inv) {
		return tools.Userf("%s", inv.Error())
	}
	if strings.Contains(err.Error(), "changed since it was loaded") {
		return tools.Userf("this page changed since it was loaded; reload and try again")
	}
	return err
}

func pageDisplayName(key core.PageKey) string {
	if key == core.PageHome {
		return "Home"
	}
	return string(key)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
