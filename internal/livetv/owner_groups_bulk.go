package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

type GuideTabSelection struct {
	SourceID string   `json:"sourceId"`
	Names    []string `json:"names"`
	All      bool     `json:"all,omitempty"`
	AutoAdd  *bool    `json:"autoAdd,omitempty"`
}

type GuideTabResult struct {
	Added   int          `json:"added"`
	Skipped int          `json:"skipped"`
	Groups  []OwnerGroup `json:"groups"`
	AutoAdd bool         `json:"autoAdd"`
}

type OwnerGroupBatch struct {
	IDs    []string `json:"ids"`
	Action string   `json:"action"`
	App    string   `json:"app,omitempty"`
}

func (s *Service) beginOwnerGroupWrite(ctx context.Context) (*sql.Tx, error) {
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if err := s.lockChannelWriter(ctx, tx); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func writeOwnerGroups(ctx context.Context, tx *sql.Tx, groups []OwnerGroup) error {
	normalized, err := validateAndNormalizeOwnerGroups(groups)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO livetv_owner_groups(id,data) VALUES(1,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, raw); err != nil {
		return err
	}
	return saveGroupVisibility(ctx, tx, normalized)
}

func linkedProviderNames(groups []OwnerGroup, sourceID string) map[string]bool {
	linked := map[string]bool{}
	for _, group := range groups {
		for _, member := range group.Groups {
			if member.SourceID == sourceID {
				linked[normGroup(member.Name)] = true
			}
		}
	}
	return linked
}

// guideTabCandidates walks the provider catalogue, so request order cannot
// change tab order. Import exclusions still govern which channels are visible.
func guideTabCandidates(src Source, selected, linked map[string]bool) (add []SourceGroup, skipped int) {
	for _, group := range src.Groups {
		key := normGroup(group.Name)
		if !selected[key] {
			continue
		}
		if linked[key] {
			skipped++
		} else {
			add = append(add, group)
		}
	}
	return add, skipped
}

func appendGuideTabs(groups []OwnerGroup, src *Source, candidates []SourceGroup) []OwnerGroup {
	added := make(map[string]bool, len(candidates))
	for _, group := range candidates {
		members := []OwnerGroupSource{{SourceID: src.ID, Name: group.Name}}
		for _, label := range group.ProviderNames {
			members = append(members, OwnerGroupSource{SourceID: src.ID, Name: label})
		}
		groups = append(groups, OwnerGroup{ID: randomID(), Name: group.Name, Groups: members})
		added[normGroup(group.Name)] = true
	}
	for i := range src.Groups {
		if added[normGroup(src.Groups[i].Name)] {
			src.Groups[i].NewGuideTab = false
		}
	}
	return groups
}

// AddGuideTabs commits both the tabs and the optional source preference under
// the same writer lock used by playlist refresh.
func (s *Service) AddGuideTabs(ctx context.Context, req GuideTabSelection) (GuideTabResult, error) {
	var result GuideTabResult
	if req.SourceID == "" || (len(req.Names) == 0 && !req.All && req.AutoAdd == nil) {
		return result, fmt.Errorf("select provider groups or change auto-add")
	}
	if req.All && len(req.Names) > 0 {
		return result, fmt.Errorf("select all or supply group names")
	}
	s.ownerGroupWriteMu.Lock()
	defer s.ownerGroupWriteMu.Unlock()
	tx, err := s.beginOwnerGroupWrite(ctx)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	var raw []byte
	err = tx.QueryRowContext(ctx, `SELECT data FROM livetv_sources WHERE id=?`, req.SourceID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return result, core.ErrNotFound
	}
	if err != nil {
		return result, err
	}
	var src Source
	if err := json.Unmarshal(raw, &src); err != nil {
		return result, err
	}
	if len(src.Groups) == 0 {
		return result, fmt.Errorf("refresh the playlist to load its provider groups")
	}

	known := make(map[string]bool, len(src.Groups))
	for _, group := range src.Groups {
		if key := normGroup(group.Name); key != "" {
			known[key] = true
		}
	}
	selected := make(map[string]bool, len(req.Names))
	for _, name := range req.Names {
		key := normGroup(name)
		if !known[key] {
			return result, fmt.Errorf("unknown provider group %q", name)
		}
		selected[key] = true
	}
	if req.All {
		selected = known
	}
	groups, err := readOwnerGroups(tx.QueryRowContext(ctx, `SELECT data FROM livetv_owner_groups WHERE id=1`))
	if err != nil {
		return result, err
	}
	add, skipped := guideTabCandidates(src, selected, linkedProviderNames(groups, src.ID))
	if remaining := max(0, MaxOwnerGroups-len(groups)); len(add) > remaining {
		return result, fmt.Errorf("the %d-group limit leaves room for %d more groups", MaxOwnerGroups, remaining)
	}
	preferenceChanged := req.AutoAdd != nil && src.AutoAddGuideTabs != *req.AutoAdd
	if preferenceChanged {
		src.AutoAddGuideTabs = *req.AutoAdd
	}
	if len(add) > 0 {
		groups = appendGuideTabs(groups, &src, add)
		if err := writeOwnerGroups(ctx, tx, groups); err != nil {
			return result, err
		}
	}
	if preferenceChanged || len(add) > 0 {
		// Patch only the fields owned by this action and keep sealed fields intact.
		var stored map[string]json.RawMessage
		if err := json.Unmarshal(raw, &stored); err != nil {
			return result, err
		}
		b, err := json.Marshal(src.Groups)
		if err != nil {
			return result, err
		}
		stored["groups"] = b
		if src.AutoAddGuideTabs {
			stored["autoAddGuideTabs"] = json.RawMessage("true")
		} else {
			delete(stored, "autoAddGuideTabs")
		}
		b, err = json.Marshal(stored)
		if err != nil {
			return result, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE livetv_sources SET data=? WHERE id=?`, b, src.ID); err != nil {
			return result, err
		}
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	s.forgetSourceAuth(src.ID)
	if len(add) > 0 {
		s.bumpLineup()
	} else if preferenceChanged {
		s.notifySourcesChanged()
	}
	return GuideTabResult{Added: len(add), Skipped: skipped, Groups: groups, AutoAdd: src.AutoAddGuideTabs}, nil
}

// refreshGuideTabs preserves pending discoveries across refreshes. Automatic
// adds use the new snapshot only and leave the entire batch pending at the cap.
func refreshGuideTabs(ctx context.Context, tx *sql.Tx, old Source, src *Source) error {
	src.AutoAddGuideTabs = old.AutoAddGuideTabs
	if len(old.Groups) == 0 || len(src.Groups) == 0 {
		return nil
	}
	previous := make(map[string]bool, len(old.Groups))
	for _, group := range old.Groups {
		previous[normGroup(group.Name)] = group.NewGuideTab
	}
	newNames := map[string]bool{}
	for i := range src.Groups {
		group := &src.Groups[i]
		key := normGroup(group.Name)
		pending, known := previous[key]
		group.NewGuideTab = key != "" && (pending || !known)
		if key != "" && !known {
			newNames[key] = true
		}
	}
	if !src.AutoAddGuideTabs || len(newNames) == 0 {
		return nil
	}
	groups, err := readOwnerGroups(tx.QueryRowContext(ctx, `SELECT data FROM livetv_owner_groups WHERE id=1`))
	if err != nil {
		return err
	}
	add, _ := guideTabCandidates(*src, newNames, linkedProviderNames(groups, src.ID))
	if len(add) == 0 || len(groups)+len(add) > MaxOwnerGroups {
		return nil
	}
	return writeOwnerGroups(ctx, tx, appendGuideTabs(groups, src, add))
}

func (s *Service) UpdateOwnerGroups(ctx context.Context, req OwnerGroupBatch) ([]OwnerGroup, error) {
	switch req.Action {
	case "delete", "top", "bottom":
		if req.App != "" {
			return nil, fmt.Errorf("app only applies to visibility changes")
		}
	case "show", "hide":
		if req.App != "" && !slices.Contains(Apps, req.App) {
			return nil, fmt.Errorf("unknown Live TV app %q", req.App)
		}
	default:
		return nil, fmt.Errorf("unknown group action %q", req.Action)
	}
	if len(req.IDs) == 0 || len(req.IDs) > MaxOwnerGroups {
		return nil, fmt.Errorf("select your groups")
	}
	s.ownerGroupWriteMu.Lock()
	defer s.ownerGroupWriteMu.Unlock()
	tx, err := s.beginOwnerGroupWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	groups, err := readOwnerGroups(tx.QueryRowContext(ctx, `SELECT data FROM livetv_owner_groups WHERE id=1`))
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool, len(req.IDs))
	for _, id := range req.IDs {
		ids[id] = true
	}
	var picked, rest []OwnerGroup
	for i := range groups {
		g := &groups[i]
		if !ids[g.ID] {
			rest = append(rest, *g)
			continue
		}
		if req.Action == "show" || req.Action == "hide" {
			show := req.Action == "show"
			if req.App == "" {
				g.Hidden = !show
			} else {
				if g.Apps == nil {
					g.Apps = map[string]bool{}
				}
				g.Apps[req.App] = show
				g.HiddenApps = slices.DeleteFunc(g.HiddenApps, func(app string) bool { return app == req.App })
			}
		}
		picked = append(picked, *g)
	}
	if len(picked) != len(ids) {
		return nil, core.ErrNotFound
	}
	switch req.Action {
	case "delete":
		groups = rest
	case "top":
		groups = append(picked, rest...)
	case "bottom":
		groups = append(rest, picked...)
	}
	if groups == nil {
		groups = []OwnerGroup{}
	}
	if err := writeOwnerGroups(ctx, tx, groups); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.bumpLineup()
	return groups, nil
}

func (s *Service) addGuideTabsRoute(w http.ResponseWriter, r *http.Request) {
	var req GuideTabSelection
	if ownerBody(w, r, &req) {
		result, err := s.AddGuideTabs(r.Context(), req)
		ownerResult(w, result, err)
	}
}

func (s *Service) ownerGroupBatchRoute(w http.ResponseWriter, r *http.Request) {
	var req OwnerGroupBatch
	if ownerBody(w, r, &req) {
		groups, err := s.UpdateOwnerGroups(r.Context(), req)
		ownerResult(w, map[string]any{"groups": groups}, err)
	}
}

// GuideTabSources returns only group discovery data for MCP, with no source
// credentials, URLs, or provider account information.
func (s *Service) GuideTabSources(ctx context.Context) ([]Source, error) {
	sources, err := s.Sources(ctx)
	if err != nil {
		return nil, err
	}
	out := []Source{}
	for _, src := range sources {
		if slices.ContainsFunc(src.Groups, func(group SourceGroup) bool { return strings.TrimSpace(group.Name) != "" }) {
			out = append(out, Source{ID: src.ID, Name: src.Name, Groups: src.Groups, AutoAddGuideTabs: src.AutoAddGuideTabs})
		}
	}
	return out, nil
}
