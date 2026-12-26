package builtin_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/agent/builtin"
	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
)

type fakeHomeEnv struct {
	*fakeEnv
	viewers       map[int64]core.User
	summaries     map[int64]builtin.ViewerSummary
	tastes        map[int64]*core.TasteProfile
	catalogRules  map[int64]catalog.ViewerRules
	refreshed     []int64
	pages         map[core.PageKey]core.RowPage
	savedCalls    int
	variantCalls  int
	lastVariantID int64
	resetCalls    int
	draftCalls    int
	previewCalls  []time.Time
}

func newFakeHomeEnv() (*fakeHomeEnv, builtin.Deps) {
	base, d := newFakeEnv()
	h := &fakeHomeEnv{
		fakeEnv: base,
		viewers: map[int64]core.User{
			1: {ID: 1, Username: "owner", Title: "Owner", IsOwner: true},
			2: {ID: 2, Username: "alex", Title: "Alex", MaxContentRating: "R"},
			3: {ID: 3, Username: "sam", Title: "Sam", MaxContentRating: "PG-13"},
		},
		summaries: map[int64]builtin.ViewerSummary{
			1: {ID: 1, Username: "owner", Title: "Owner", IsOwner: true, Active: true, Origin: "plex"},
			2: {ID: 2, Username: "alex", Title: "Alex", Active: true, Origin: "plex", MaxContentRating: "R", Plays30d: 42, HoursWatched30d: 31.5},
			3: {ID: 3, Username: "sam", Title: "Sam", Active: true, Origin: "plexHome", MaxContentRating: "PG-13", Plays30d: 8, HoursWatched30d: 5.0},
		},
		tastes: map[int64]*core.TasteProfile{
			2: {
				UserID:     2,
				Confidence: 0.85,
				Genres:     []core.TasteWeight{{Name: "Sci-Fi", Weight: 0.9}, {Name: "Thriller", Weight: 0.7}},
				Keywords:   []core.TasteWeight{{Name: "time travel", Weight: 0.6}},
				Overrides:  []core.TasteOverride{{Kind: "genre", Value: "Horror", Weight: -0.8}},
			},
			3: {UserID: 3, Confidence: 0.3},
		},
		catalogRules: map[int64]catalog.ViewerRules{
			2: {Mode: "inherit", Exclusions: []core.LibraryExclusion{}, Exemptions: []string{}},
			3: {Mode: "inherit", Exclusions: []core.LibraryExclusion{}, Exemptions: []string{}},
		},
		pages: map[core.PageKey]core.RowPage{
			core.PageHome: {
				Key:       core.PageHome,
				ListOrder: true,
				Revision:  3,
				Rows: []core.Row{
					{
						ID:        "rcontw123",
						Source:    core.RowSource{Kind: "continue-watching"},
						Name:      "Continue Watching",
						Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: core.Audience{Mode: core.AudienceEveryone}},
					},
					{
						ID:        "rtrend123",
						Source:    core.RowSource{Kind: "trending"},
						Name:      "Trending Now",
						Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: core.Audience{Mode: core.AudienceEveryone}},
					},
				},
			},
		},
	}
	d.Viewers = h
	d.Pages = h
	d.Collections = h
	return h, d
}

func (h *fakeHomeEnv) ListViewers(_ context.Context) ([]builtin.ViewerSummary, error) {
	out := make([]builtin.ViewerSummary, 0, len(h.summaries))
	for _, id := range []int64{1, 2, 3} {
		out = append(out, h.summaries[id])
	}
	return out, nil
}

func (h *fakeHomeEnv) ViewerIdentities(context.Context) ([]core.User, error) {
	out := make([]core.User, 0, len(h.viewers))
	for _, viewer := range h.viewers {
		out = append(out, viewer)
	}
	return out, nil
}

func (h *fakeHomeEnv) GetViewer(_ context.Context, id int64) (*core.User, *builtin.ViewerSummary, error) {
	u, ok := h.viewers[id]
	if !ok {
		return nil, nil, core.ErrNotFound
	}
	sum := h.summaries[id]
	uCopy := u
	sumCopy := sum
	return &uCopy, &sumCopy, nil
}

func (h *fakeHomeEnv) Taste(_ context.Context, user *core.User) (*core.TasteProfile, error) {
	if tp, ok := h.tastes[user.ID]; ok {
		cp := *tp
		cp.Overrides = append([]core.TasteOverride(nil), tp.Overrides...)
		return &cp, nil
	}
	return &core.TasteProfile{UserID: user.ID}, nil
}

func (h *fakeHomeEnv) SetTasteOverrides(_ context.Context, user *core.User, overrides []core.TasteOverride) (*core.TasteProfile, error) {
	h.writes++
	tp := h.tastes[user.ID]
	if tp == nil {
		tp = &core.TasteProfile{UserID: user.ID}
		h.tastes[user.ID] = tp
	}
	tp.Overrides = append([]core.TasteOverride(nil), overrides...)
	cp := *tp
	return &cp, nil
}

func (h *fakeHomeEnv) RefreshViewer(_ context.Context, user *core.User) error {
	h.refreshed = append(h.refreshed, user.ID)
	return nil
}

func (h *fakeHomeEnv) CatalogRules(_ context.Context, viewerID int64) (catalog.ViewerRules, error) {
	return h.catalogRules[viewerID], nil
}

func (h *fakeHomeEnv) SetCatalogRules(_ context.Context, viewerID int64, rules catalog.ViewerRules) error {
	h.writes++
	h.catalogRules[viewerID] = rules
	return nil
}

func (h *fakeHomeEnv) Draft(ctx context.Context, raw, mediaType string) (*core.CollectionSpec, []string, error) {
	h.draftCalls++
	var parsed struct {
		Name      string `json:"name"`
		MediaType string `json:"mediaType"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, nil, err
	}
	if parsed.Name == "" {
		parsed.Name = "Draft Collection"
	}
	mt := parsed.MediaType
	if mt == "" {
		mt = mediaType
	}
	if mt == "" {
		mt = "movie"
	}
	return &core.CollectionSpec{
		Name:      parsed.Name,
		MediaType: mt,
		Match:     "all",
		Limit:     25,
	}, nil, nil
}

func (h *fakeHomeEnv) Preview(_ context.Context, sp core.CollectionSpec, n int) (*core.CollectionPreview, error) {
	return &core.CollectionPreview{
		Total: 12,
		Items: []core.Title{{Key: 501, Title: sp.Name + " Sample", Type: core.TypeMovie, Year: 2025, Rating: 8.4}},
	}, nil
}

func (h *fakeHomeEnv) CreateSpec(_ context.Context, sp core.CollectionSpec) (*core.CollectionSpec, error) {
	h.writes++
	if sp.ID == "" {
		sp.ID = fmt.Sprintf("coll_%d", len(h.createdSpecs)+1)
	}
	h.createdSpecs = append(h.createdSpecs, sp)
	cp := sp
	return &cp, nil
}

func (h *fakeHomeEnv) ListPages(_ context.Context) ([]core.PageSummary, error) {
	hp := h.pages[core.PageHome]
	return []core.PageSummary{
		{Key: core.PageHome, Name: "Home", RowCount: len(hp.Rows), Saved: true, Apps: []string{"vela", "plex", "mediaBrowser", "silo"}},
	}, nil
}

func (h *fakeHomeEnv) PageDocument(_ context.Context, key core.PageKey) (core.PageDocument, error) {
	p, ok := h.pages[key]
	if !ok {
		return core.PageDocument{}, core.ErrNotFound
	}
	return core.PageDocument{
		Page:  p,
		Saved: true,
		Libraries: []core.PageLibrary{
			{ID: 1, Name: "Movies", Experience: "watch", MediaType: core.TypeMovie},
			{ID: 2, Name: "TV Shows", Experience: "watch", MediaType: core.TypeShow},
		},
	}, nil
}

func (h *fakeHomeEnv) PageSources(_ context.Context, key core.PageKey) (core.PageSources, error) {
	return core.PageSources{
		Sources: []core.PageSource{
			{RowSourceInfo: core.RowSourceInfo{Kind: core.RowSourceCollection, Title: "Collection"}, Available: true},
			{RowSourceInfo: core.RowSourceInfo{Kind: "trending", Title: "Trending"}, Available: true},
		},
		Collections: []core.CollectionRef{
			{ID: "nature-1", Name: "Nature & Ocean", Count: 34, MediaType: "mixed"},
			{ID: "xmas-1", Name: "Christmas Classics", Count: 22, MediaType: "movie"},
		},
	}, nil
}

func (h *fakeHomeEnv) PreviewPage(_ context.Context, viewer *core.User, key core.PageKey, req core.PagePreviewRequest) (*core.PagePreview, error) {
	h.previewCalls = append(h.previewCalls, req.At)
	page := h.pages[key]
	if req.Page != nil {
		page = *req.Page
	}
	var viewerID int64
	if viewer != nil {
		viewerID = viewer.ID
	}
	var variant *core.PageVariant
	if viewerID > 0 {
		variant = page.VariantFor(viewerID)
	}
	var rows []core.HomeRow
	for i, r := range page.Rows {
		if !r.Placement.Audience.Includes(viewerID) {
			continue
		}
		hidden := false
		if variant != nil {
			for _, o := range variant.Rows {
				if o.Row == r.ID && o.Placement != nil && o.Placement.Mode == core.PlacementHide {
					hidden = true
				}
			}
		}
		if r.Placement.When != nil && !r.Placement.When.Allows(req.At) {
			hidden = true
		}
		rows = append(rows, core.HomeRow{
			RowID:  r.ID,
			HubID:  r.Source.Kind + ":" + r.ID,
			Title:  r.Name,
			Kind:   r.Source.Kind,
			Slot:   i + 1,
			Hidden: hidden,
			Items:  []core.Title{{Key: 101, Title: "Sample Movie", Type: core.TypeMovie, Year: 2025}},
		})
	}
	visible := 0
	for _, r := range rows {
		if !r.Hidden {
			visible++
		}
	}
	return &core.PagePreview{
		Summary:     core.PreviewCounts{Rows: visible},
		Rows:        rows,
		GeneratedAt: req.At,
	}, nil
}

func (h *fakeHomeEnv) SavePage(_ context.Context, p core.RowPage) (core.RowPage, error) {
	h.writes++
	h.savedCalls++
	p.Revision++
	h.pages[p.Key] = p
	return p, nil
}

func (h *fakeHomeEnv) SavePageVariant(_ context.Context, p core.RowPage, viewer int64) (core.RowPage, error) {
	h.writes++
	h.variantCalls++
	h.lastVariantID = viewer
	p.Revision++
	h.pages[p.Key] = p
	return p, nil
}

func (h *fakeHomeEnv) ResetPage(_ context.Context, key core.PageKey) error {
	h.writes++
	h.resetCalls++
	return nil
}

func TestHomeScreenReadAndPreviewTools(t *testing.T) {
	h, d := newFakeHomeEnv()
	cat := tools.NewCatalogue()
	if err := cat.Register(builtin.All(d)...); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	p := tools.Principal{ViewerID: 1, IsOwner: true, Surface: "console"}

	// viewers_list with query
	res, err := callTool(t, cat, ctx, p, "viewers_list", map[string]any{"query": "sam"})
	if err != nil {
		t.Fatal(err)
	}
	viewers := res.Data["viewers"].([]map[string]any)
	if len(viewers) != 1 || viewers[0]["username"] != "sam" {
		t.Fatalf("unexpected viewers_list result: %+v", viewers)
	}

	// viewer_profile
	res, err = callTool(t, cat, ctx, p, "viewer_profile", map[string]any{"viewerId": 2})
	if err != nil {
		t.Fatal(err)
	}
	if res.Data["maxContentRating"] != "R" || res.Data["taste"] == nil || res.Data["catalogRules"] == nil {
		t.Fatalf("unexpected viewer_profile data: %+v", res.Data)
	}

	// pages_list & page_get & page_sources
	if _, err := callTool(t, cat, ctx, p, "pages_list", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if _, err := callTool(t, cat, ctx, p, "page_get", map[string]any{"page": "home"}); err != nil {
		t.Fatal(err)
	}
	srcRes, err := callTool(t, cat, ctx, p, "page_sources", map[string]any{"page": "home", "query": "nature"})
	if err != nil {
		t.Fatal(err)
	}
	colls := srcRes.Data["collections"].([]core.CollectionRef)
	if len(colls) != 1 || colls[0].ID != "nature-1" {
		t.Fatalf("expected filtered nature collection, got %+v", colls)
	}

	// page_preview with a Christmas date, holiday-scheduled row, and inline new collection
	prevRes, err := callTool(t, cat, ctx, p, "page_preview", map[string]any{
		"page": "home",
		"at":   "2026-12-20",
		"newCollections": []any{
			map[string]any{
				"tempId":    "xmas_new",
				"mediaType": "movie",
				"draft":     `{"name":"Cozy Christmas Picks"}`,
			},
		},
		"addRows": []any{
			map[string]any{
				"sourceKind":    "collection",
				"collectionRef": "xmas_new",
				"name":          "Cozy Christmas Picks",
				"position":      1,
			},
			map[string]any{
				"sourceKind":   "collection",
				"collectionId": "xmas-1",
				"name":         "Holiday Spotlight",
				"when":         map[string]any{"holidays": []any{"christmas"}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.previewCalls) != 1 || h.previewCalls[0].Month() != time.December {
		t.Fatalf("expected December preview timestamp, got %+v", h.previewCalls)
	}
	if prevRes.Data["newCollectionPreviews"] == nil {
		t.Fatalf("expected newCollectionPreviews in page_preview response")
	}
}

func TestPageApplyChristmasEveryoneAndReplay(t *testing.T) {
	h, d := newFakeHomeEnv()
	describeCalls := 0
	d.DescribePageCollection = func(_ context.Context, prompt, mediaType string) (*core.CollectionSpec, error) {
		describeCalls++
		if prompt != "Top rated Christmas movies" || mediaType != "movie" {
			t.Fatalf("unexpected description: %q (%q)", prompt, mediaType)
		}
		return &core.CollectionSpec{Name: "Top Rated Christmas", MediaType: "movie"}, nil
	}
	cat := tools.NewCatalogue()
	if err := cat.Register(builtin.All(d)...); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	p := tools.Principal{ViewerID: 1, IsOwner: true, Surface: "console"}

	res, err := callTool(t, cat, ctx, p, "page_apply", map[string]any{
		"page":     "home",
		"viewerId": 0,
		"summary":  "Christmas Home screen for everyone",
		"newCollections": []any{
			map[string]any{
				"tempId":    "xmas_top",
				"mediaType": "movie",
				"draft":     "Top rated Christmas movies",
			},
		},
		"addRows": []any{
			map[string]any{
				"sourceKind":    "collection",
				"collectionRef": "xmas_top",
				"name":          "Top Rated Christmas",
				"position":      1,
				"look":          map[string]any{"style": "hero", "card": "landscape"},
				"when":          map[string]any{"holidays": []any{"christmas"}},
			},
			map[string]any{
				"sourceKind":   "collection",
				"collectionId": "xmas-1",
				"name":         "Holiday Classics",
				"when":         map[string]any{"holidays": []any{"christmas"}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Proposal == nil {
		t.Fatal("expected proposal")
	}
	if h.writes != 0 {
		t.Fatalf("mutated before approval: writes=%d", h.writes)
	}

	if describeCalls != 1 || h.draftCalls != 0 {
		t.Fatalf("plain words must use Describe it: describe=%d draft=%d", describeCalls, h.draftCalls)
	}
	if _, err := callTool(t, cat, ctx, p, "page_apply", res.Proposal.Input); err == nil {
		t.Fatal("a fresh tool call accepted an internal approval spec")
	}
	res2, err := callTool(t, cat, tools.WithApprovalReplay(ctx), p, "page_apply", res.Proposal.Input)
	if err != nil {
		t.Fatalf("replay failed: %v", err)
	}
	if describeCalls != 1 || h.draftCalls != 0 || h.writes != 0 {
		t.Fatalf("replay must reuse the draft without saving: describe=%d draft=%d writes=%d", describeCalls, h.draftCalls, h.writes)
	}

	applied, err := res2.Proposal.Apply(ctx)
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	if applied.Data["saved"] != true || h.savedCalls != 1 || len(h.createdSpecs) != 1 {
		t.Fatalf("unexpected apply outcome: data=%+v savedCalls=%d created=%d", applied.Data, h.savedCalls, len(h.createdSpecs))
	}
	savedPage := h.pages[core.PageHome]
	if savedPage.Rows[0].Name != "Top Rated Christmas" || savedPage.Rows[0].Source.Param("collection", "") != "coll_1" {
		t.Fatalf("expected created collection bound at position 1, got %+v", savedPage.Rows[0])
	}
}

func TestPageApplyViewerScopedCurationAndReset(t *testing.T) {
	h, d := newFakeHomeEnv()
	cat := tools.NewCatalogue()
	if err := cat.Register(builtin.All(d)...); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	p := tools.Principal{ViewerID: 1, IsOwner: true, Surface: "console"}

	res, err := callTool(t, cat, ctx, p, "page_apply", map[string]any{
		"page":             "home",
		"viewerId":         3,
		"hideAllOtherRows": true,
		"summary":          "Nature-only Home screen for Sam",
		"addRows": []any{
			map[string]any{
				"sourceKind":   "collection",
				"collectionId": "nature-1",
				"name":         "Nature & Ocean",
				"position":     1,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if h.writes != 0 {
		t.Fatal("mutated before approval")
	}
	if _, err := res.Proposal.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if h.variantCalls != 1 || h.lastVariantID != 3 {
		t.Fatalf("expected SavePageVariant for viewer 3, got calls=%d viewer=%d", h.variantCalls, h.lastVariantID)
	}
	page := h.pages[core.PageHome]
	vr := page.VariantFor(3)
	if vr == nil || vr.OnlyFixed == nil || !*vr.OnlyFixed {
		t.Fatalf("expected viewer 3 OnlyFixed=true, got %+v", vr)
	}
	if len(vr.Rows) != 2 {
		t.Fatalf("expected both shared rows hidden for viewer 3, got %+v", vr.Rows)
	}
	if page.Rows[0].Placement.Audience.Mode != core.AudienceOnly || page.Rows[0].Placement.Audience.Viewers[0] != 3 {
		t.Fatalf("expected viewer-only row for viewer 3, got %+v", page.Rows[0].Placement.Audience)
	}

	// Reset viewer variant
	resetRes, err := callTool(t, cat, ctx, p, "page_reset", map[string]any{"page": "home", "viewerId": 3})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resetRes.Proposal.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	afterReset := h.pages[core.PageHome]
	if afterReset.VariantFor(3) != nil || len(afterReset.Rows) != 2 {
		t.Fatalf("expected viewer 3 customizations removed, got rows=%d variant=%+v", len(afterReset.Rows), afterReset.VariantFor(3))
	}
}

func TestViewerCatalogRulesAndTasteTools(t *testing.T) {
	h, d := newFakeHomeEnv()
	cat := tools.NewCatalogue()
	if err := cat.Register(builtin.All(d)...); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	p := tools.Principal{ViewerID: 1, IsOwner: true, Surface: "console"}

	// Reject owner restriction
	if _, err := callTool(t, cat, ctx, p, "viewer_catalog_rules_set", map[string]any{
		"viewerId": 1, "mode": "custom", "visibilityDefault": "hide",
	}); err == nil || !strings.Contains(err.Error(), "owner") {
		t.Fatalf("expected owner rejection, got %v", err)
	}

	// Reject library scope
	if _, err := callTool(t, cat, ctx, p, "viewer_catalog_rules_set", map[string]any{
		"viewerId": 3, "mode": "custom", "visibilityDefault": "show",
		"exclusions": []any{map[string]any{
			"mediaType": "mixed", "match": "any", "action": "hide", "scope": "library",
			"rules": []any{map[string]any{"field": "genre", "op": "is", "value": "Horror"}},
		}},
	}); err == nil || !strings.Contains(err.Error(), "library scope") {
		t.Fatalf("expected library scope rejection, got %v", err)
	}

	// Valid allowlist rules for Sam
	res, err := callTool(t, cat, ctx, p, "viewer_catalog_rules_set", map[string]any{
		"viewerId":          3,
		"mode":              "custom",
		"visibilityDefault": "hide",
		"exclusions": []any{
			map[string]any{
				"name":      "Allow Nature & Documentary",
				"action":    "show",
				"mediaType": "mixed",
				"match":     "any",
				"rules": []any{
					map[string]any{"field": "genre", "op": "in", "value": []any{"Documentary"}},
					map[string]any{"field": "keyword", "op": "in", "value": []any{"nature", "ocean", "wildlife"}},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := res.Proposal.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if h.catalogRules[3].VisibilityDefault != "hide" || len(h.catalogRules[3].Exclusions) != 1 {
		t.Fatalf("expected saved catalog rules, got %+v", h.catalogRules[3])
	}

	// viewer_taste_set (merge=true preserves existing Horror suppression and adds Science)
	tasteRes, err := callTool(t, cat, ctx, p, "viewer_taste_set", map[string]any{
		"viewerId": 2,
		"overrides": []any{
			map[string]any{"kind": "genre", "value": "Science", "weight": 0.9},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tasteRes.Proposal.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.tastes[2].Overrides) != 2 || len(h.refreshed) != 1 || h.refreshed[0] != 2 {
		t.Fatalf("expected merged taste overrides + refresh for viewer 2, got overrides=%+v refreshed=%+v", h.tastes[2].Overrides, h.refreshed)
	}
}
