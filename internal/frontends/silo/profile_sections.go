package silo

import (
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func (i *instance) profileSectionRoutes() error {
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		if err := i.router.Handle(method, "/api/v2/profile/sections", http.HandlerFunc(i.profileSections)); err != nil {
			return err
		}
	}
	for _, path := range []string{"settings", "flags"} {
		if err := i.router.Handle("GET", "/api/v2/profile/sections/"+path, http.HandlerFunc(i.profileSections)); err != nil {
			return err
		}
	}
	return nil
}

type sectionOverride struct {
	ID        string `json:"id"`
	SectionID string `json:"section_id"`
	Position  *int   `json:"position"`
	Hidden    bool   `json:"hidden"`
	Removed   bool   `json:"removed"`
}

func profileSectionInvalid(w http.ResponseWriter, detail string) {
	problem(w, 422, "https://siloserver.org/docs/api/v2/problems/validation_failed", "Unprocessable Entity", detail)
}

func (i *instance) profileSections(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	service := i.host.ProfileRowPages
	if service == nil || i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/flags") {
		reply(w, 200, map[string]bool{"allow_profile_custom_sections": false, "home_layout_baseline": false})
		return
	}
	scope, wire := r.URL.Query().Get("scope"), r.URL.Query().Get("library_id")
	switch {
	case (scope == "" || scope == "home") && wire == "":
	case scope == "library" && wire != "":
	default:
		profileSectionInvalid(w, "Specify scope=home, or scope=library with library_id")
		return
	}
	placement, native, err := i.sectionPlacement(r, v, wire)
	if err != nil {
		sectionReadError(w, err)
		return
	}
	if wire != "" {
		if id, err := strconv.ParseInt(native, 10, 64); err != nil || id <= 0 || placement != frontend.PlacementLibrary {
			notFound(w)
			return
		}
	}
	page := service.ViewerRowPage(r.Context(), native)
	views, err := i.host.Experience.Views(r.Context(), v)
	if err != nil {
		sectionReadError(w, err)
		return
	}
	var rows []frontend.Row
	if r.Method != "DELETE" {
		rows, _, err = i.sectionRows(r, v, placement, native, 0)
		if err != nil {
			sectionReadError(w, err)
			return
		}
	}
	projected := projectSections(rows, wire != "")
	bindings := service.ViewerRowBindings(r.Context(), page, v.ID, rows)
	byID := make(map[string]frontend.RowOverride, len(bindings))
	sectionIDs := map[string]string{}
	for n := range projected {
		s := projected[n]
		id := s.metadata["id"].(string)
		key := bindings[s.row.ID]
		if sectionKey(key) == "" {
			continue
		}
		byID[id] = key
		sectionIDs[sectionKey(key)] = id
	}
	saved := page.VariantFor(v.ID)
	if saved == nil {
		page.Variants = append(page.Variants, frontend.PageVariant{Viewer: v.ID})
		saved = &page.Variants[len(page.Variants)-1]
	}
	allowed := visiblePageOverrides(page, v.ID, views, saved.Rows)
	for _, override := range allowed {
		key := sectionKey(override)
		if _, visible := sectionIDs[key]; !visible {
			sectionIDs[key] = key
		}
		byID[key] = override
	}

	if r.Method == "GET" {
		if strings.HasSuffix(r.URL.Path, "/settings") {
			i.replyProfileSectionSettings(w, r, v, page, projected, allowed, sectionIDs)
		} else {
			items := make([]map[string]any, 0, len(allowed))
			for _, o := range allowed {
				p := o.Placement
				if p == nil {
					continue
				}
				id := sectionIDs[sectionKey(o)]
				var position *int
				if p.Mode == frontend.RowPlacementPinned {
					n := p.Position - 1
					position = &n
				}
				items = append(items, map[string]any{"id": sectionKey(o), "section_id": id, "position": position,
					"hidden": p.Mode == frontend.RowPlacementHide, "removed": false, "section_type": "", "title": "",
					"featured": nil, "item_limit": nil, "is_user_added": false, "user_section_type": "", "user_title": "",
					"created_at": nil, "updated_at": page.UpdatedAt})
			}
			reply(w, 200, map[string]any{"items": items})
		}
		return
	}

	var body struct {
		Overrides []sectionOverride `json:"overrides"`
	}
	if r.Method == "PUT" && (decode(r, &body) != nil || body.Overrides == nil || len(body.Overrides) > 500) {
		profileSectionInvalid(w, "Expected an overrides array of at most 500 rows")
		return
	}
	next, err := replaceSectionPlacements(page, saved.Rows, byID, allowed, body.Overrides, r.Method == "DELETE")
	if err != nil {
		profileSectionInvalid(w, err.Error())
		return
	}
	if slices.EqualFunc(saved.Rows, next, equalRowPlacement) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	saved.Rows = next
	if len(saved.Rows) == 0 && saved.Mode == "" && saved.Length == nil {
		page.Variants = slices.DeleteFunc(page.Variants, func(p frontend.PageVariant) bool { return p.Viewer == v.ID })
	}
	if err := service.SaveViewerRowPage(r.Context(), page); err != nil {
		if errors.Is(err, frontend.ErrRowPageConflict) {
			problem(w, 409, "https://siloserver.org/docs/api/v2/problems/conflict", "Conflict", "The layout changed. Reload it before saving.")
		} else {
			sectionReadError(w, err)
		}
		return
	}
	i.dropViewerSections(v.ID)
	w.WriteHeader(http.StatusNoContent)
}

func equalRowPlacement(a, b frontend.RowOverride) bool {
	return a.Row == b.Row && a.Hub == b.Hub && reflect.DeepEqual(a.Look, b.Look) && reflect.DeepEqual(a.Placement, b.Placement)
}

func sectionKey(o frontend.RowOverride) string {
	if o.Row != "" {
		return o.Row
	}
	return o.Hub
}

func visiblePageOverrides(page frontend.RowPage, viewer int64, views []frontend.View, overrides []frontend.RowOverride) []frontend.RowOverride {
	visible := make(map[string]bool, len(views))
	for _, view := range views {
		visible[view.ID] = true
	}
	allowed := make([]frontend.RowOverride, 0, len(overrides))
	for _, o := range overrides {
		if o.Row != "" {
			row := page.RowByID(o.Row)
			if row == nil || !row.Placement.Audience.Includes(viewer) || (o.Placement != nil && !o.Placement.Audience.Includes(viewer)) {
				continue
			}
			if len(row.Scope.Libraries) > 0 && !slices.ContainsFunc(row.Scope.Libraries, func(id frontend.LibraryID) bool {
				return visible[strconv.FormatInt(int64(id), 10)]
			}) {
				continue
			}
		} else if library, ok := strings.CutPrefix(o.Hub, "library.recent."); ok && !visible[library] {
			continue
		}
		allowed = append(allowed, o)
	}
	return allowed
}

func replaceSectionPlacements(page frontend.RowPage, previous []frontend.RowOverride, bindings map[string]frontend.RowOverride, allowed []frontend.RowOverride, writes []sectionOverride, reset bool) ([]frontend.RowOverride, error) {
	editable := map[string]bool{}
	for _, o := range allowed {
		editable[sectionKey(o)] = true
	}
	for _, o := range bindings {
		editable[sectionKey(o)] = true
	}
	old := make(map[string]frontend.RowOverride, len(previous))
	next := make([]frontend.RowOverride, 0, len(previous)+len(writes))
	for _, o := range previous {
		key := sectionKey(o)
		old[key] = o
		if !reset && !editable[key] {
			next = append(next, o)
		} else if o.Look != nil {
			o.Placement = nil
			next = append(next, o)
		}
	}

	seen := map[string]bool{}
	for _, write := range writes {
		o, ok := bindings[write.SectionID]
		if !ok || (write.Position != nil && (*write.Position < 0 || *write.Position >= 50)) {
			return nil, errors.New("Unknown section or position outside 0–49")
		}
		key := sectionKey(o)
		if seen[key] {
			// One configured source may fan out into several served sections.
			// Only its first placement is relevant to the design row.
			continue
		}
		seen[key] = true
		o.Look = old[key].Look
		place := frontend.RowPlacement{Audience: frontend.RowAudience{Mode: frontend.RowAudienceEveryone}}
		if base := page.RowByID(o.Row); base != nil {
			place = base.Placement
		}
		if previous := old[key].Placement; previous != nil {
			place = *previous
		}
		switch {
		case write.Hidden || write.Removed:
			place.Mode, place.Position = frontend.RowPlacementHide, 0
			o.Placement = &place
		case write.Position != nil:
			place.Mode, place.Position = frontend.RowPlacementPinned, *write.Position+1
			o.Placement = &place
		case old[key].Placement != nil && old[key].Placement.Mode == frontend.RowPlacementHide:
			if base := page.RowByID(o.Row); base != nil && base.Placement.Mode == frontend.RowPlacementHide {
				place.Mode, place.Position = frontend.RowPlacementShow, 0
				o.Placement = &place
			} else {
				o.Placement = nil
			}
		default:
			o.Placement = old[key].Placement
		}
		if o.Look != nil || o.Placement != nil {
			next = slices.DeleteFunc(next, func(item frontend.RowOverride) bool { return sectionKey(item) == key })
			next = append(next, o)
		}
	}
	return next, nil
}

func (i *instance) replyProfileSectionSettings(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer, page frontend.RowPage, sections []projectedSection, overrides []frontend.RowOverride, ids map[string]string) {
	items := make([]map[string]any, 0, len(sections)+len(overrides))
	visible := make(map[string]bool, len(sections))
	for _, section := range sections {
		row := section.metadata
		row["hidden"], row["default_title"], row["position"], row["is_custom"] = false, row["title"], len(items), false
		visible[row["id"].(string)] = true
		items = append(items, row)
	}
	for _, o := range overrides {
		id := ids[sectionKey(o)]
		if o.Placement == nil || o.Placement.Mode != frontend.RowPlacementHide || visible[id] {
			continue
		}
		kind, title := i.host.ProfileRowPages.ViewerRowTitle(r.Context(), viewer, o.Hub, page.RowByID(o.Row))
		items = append(items, map[string]any{"id": id, "title": title, "default_title": title, "hidden": true,
			"section_type": siloSectionType(frontend.Row{Kind: kind}, false), "position": len(items),
			"item_limit": 24, "featured": false, "is_custom": false, "customized": true})
	}
	reply(w, 200, map[string]any{"items": items})
}
