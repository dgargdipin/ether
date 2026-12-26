package silo

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// Like Now Available, Catch-up is a virtual library with a reserved wire ID.
const catchUpLibraryWireID = "2147483647"

const (
	maxLayoutIncludedSections = 4
	maxSectionItemLimit       = 100
	maxCatalogRowItems        = 1000
)

func isCatchUpLibrary(id string) bool {
	return id == catchUpLibraryWireID || id == frontend.CatchUpLibraryID
}

func sectionLimits(r *http.Request, layout, home bool) (limit, include int, err error) {
	q := r.URL.Query()
	if raw, present := q["item_limit"]; present {
		if len(raw) != 1 {
			return 0, 0, fmt.Errorf("expected one item_limit")
		}
		limit, err = strconv.Atoi(raw[0])
		if err != nil || limit < 1 || limit > maxSectionItemLimit {
			return 0, 0, fmt.Errorf("item_limit must be between 1 and %d", maxSectionItemLimit)
		}
	}
	if raw, present := q["include_items"]; layout && home && present {
		if len(raw) != 1 {
			return 0, 0, fmt.Errorf("expected one include_items")
		}
		include, err = strconv.Atoi(raw[0])
		if err != nil || include < 0 || include > maxLayoutIncludedSections {
			return 0, 0, fmt.Errorf("include_items must be between 0 and %d", maxLayoutIncludedSections)
		}
	}
	return limit, include, nil
}

func sectionReadError(w http.ResponseWriter, err error) {
	if errors.Is(err, frontend.ErrNotFound) || errors.Is(err, frontend.ErrUnauthorized) {
		notFound(w)
		return
	}
	http.Error(w, "Unavailable", 503)
}

func (i *instance) sectionPlacement(r *http.Request, v *frontend.Viewer, wire string) (frontend.Placement, string, error) {
	if wire == "" || wire == nowAvailableLibraryID {
		return frontend.PlacementHome, wire, nil
	}
	native, err := i.nativeID(r.Context(), "library", wire)
	if err != nil {
		return "", "", frontend.ErrNotFound
	}
	views, err := i.host.Experience.Views(r.Context(), v)
	if err != nil {
		return "", "", err
	}
	for _, view := range views {
		if view.ID == native {
			return frontend.PlacementLibrary, native, nil
		}
	}
	return "", "", frontend.ErrNotFound
}

func (i *instance) sectionRows(r *http.Request, v *frontend.Viewer, placement frontend.Placement, native string, limit int) ([]frontend.Row, bool, error) {
	if native == nowAvailableLibraryID {
		rows, err := i.nowAvailableRows(r, v, limit)
		if err == nil && len(rows) == 0 {
			err = frontend.ErrNotFound
		}
		return rows, false, err
	}
	if rows, ok, err := i.pluginLibraryRows(r, v, placement, native, limit); ok {
		return rows.Rows, rows.ScanTruncated, err
	}
	rows, err := i.snapshotRows(r, frontend.RowRequest{Viewer: v, Device: device(r), Placement: placement, ViewID: native, Limit: limit})
	return rows, false, err
}

type projectedSection struct {
	row        frontend.Row
	metadata   map[string]any
	count      int
	collection bool
	more       bool
}

func projectSections(rows []frontend.Row, library bool, locale string) []projectedSection {
	out := make([]projectedSection, 0, len(rows))
	used := make(map[string]bool, len(rows))
	for _, row := range rows {
		if row.Layout.Present.Surface != nil {
			continue
		}
		collection := len(row.Entries) > 0 && row.Entries[0].Kind == frontend.RowEntryCollection
		kind := siloSectionType(row, library)
		if collection {
			kind = "collection_posters"
		}
		base := row.ID
		if base == "" {
			base = "row"
		}
		id := base
		for n := 1; used[id]; n++ {
			id = base + ":" + strconv.Itoa(n)
		}
		used[id] = true
		featured := row.Promoted && !library
		if row.Layout.Present.Layout != "" {
			featured = row.Layout.Present.Layout == "hero"
		}
		count := len(row.Entries)
		if count == 0 {
			count = len(row.Items)
		}
		if row.RankedTop10 {
			count = min(count, 10)
		}
		out = append(out, projectedSection{
			row: row, count: count, collection: collection,
			metadata: map[string]any{"id": id, "title": row.TitleMessage.Render(locale, row.Title), "section_type": kind, "customized": false,
				"featured": featured, "is_custom": kind == "custom", "item_limit": count},
		})
	}
	return out
}

func (s *projectedSection) trim(limit int) {
	s.more = s.count > limit
	s.row.Entries = s.row.Entries[:min(limit, len(s.row.Entries))]
	s.row.Items = s.row.Items[:min(limit, len(s.row.Items))]
}

func selectSection(sections []projectedSection, id string) []projectedSection {
	for _, section := range sections {
		if section.metadata["id"] == id {
			return []projectedSection{section}
		}
	}
	return nil
}

// liveSectionID reports whether id names a Home row of live channels.
func liveSectionID(id string) bool {
	return id == string(frontend.RowLive) || rowtext.LiveHomeTitle(id) != ""
}

// readProjectedSections preserves the original row and completeness flags after
// assigning the same section IDs used by the layout and section endpoints.
func (i *instance) readProjectedSections(r *http.Request, v *frontend.Viewer, placement frontend.Placement, native string, limit int, id string) ([]projectedSection, bool, error) {
	if placement == frontend.PlacementHome && native == "" && id == "home.continue" {
		rows, err := i.snapshotRows(r, frontend.RowRequest{Viewer: v, Device: device(r), Placement: frontend.PlacementHome, Purpose: frontend.RowContinue, Limit: limit})
		if err != nil {
			return nil, false, err
		}
		projected := projectSections(rows, false, rowtext.Locale(device(r).Language))
		return selectSection(projected, id), false, nil
	}
	// Live rows come from the channel list alone, so one opened by itself does
	// not wait for every other Home row. A row not found this way is looked for
	// in the whole page below.
	if placement == frontend.PlacementHome && liveSectionID(id) {
		rows, err := i.snapshotRows(r, frontend.RowRequest{Viewer: v, Device: device(r), Placement: placement, Purpose: frontend.RowLive, Limit: limit})
		if err == nil {
			if found := selectSection(projectSections(rows, false, rowtext.Locale(device(r).Language)), id); len(found) > 0 {
				return found, false, nil
			}
		}
	}
	rows, partial, err := i.sectionRows(r, v, placement, native, limit)
	if err != nil {
		return nil, partial, err
	}
	projected := projectSections(rows, native != "", rowtext.Locale(device(r).Language))
	if id != "" {
		projected = selectSection(projected, id)
	}
	return projected, partial, nil
}

// sectionTitleRow compacts title entries before paging so the window and
// displayed impressions use the same membership as the card renderer.
func sectionTitleRow(row frontend.Row) frontend.Row {
	row.Items = rowTitles(row)
	if len(row.Entries) != 0 {
		entries := make([]frontend.RowEntry, 0, len(row.Items))
		for _, entry := range row.Entries {
			if entry.Kind == frontend.RowEntryTitle && entry.Title != nil {
				entries = append(entries, entry)
			}
		}
		row.Entries = entries
	}
	if row.RankedTop10 {
		row.Items = row.Items[:min(10, len(row.Items))]
		row.Entries = row.Entries[:min(10, len(row.Entries))]
	}
	return row
}
