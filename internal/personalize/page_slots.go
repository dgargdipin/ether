package personalize

import (
	"cmp"
	"context"
	"database/sql"
	"maps"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

const KindPickedByEther = "picked-by-ether"
const FeaturedBannerMigration = "home-slots-featured-banner"

func migratePageSlots(ctx context.Context, tx *sql.Tx) error {
	return migratePageDocuments(ctx, tx, func(ctx context.Context, tx *sql.Tx, page *core.RowPage, _ string) (bool, error) {
		if page.ListOrder {
			return false, nil
		}
		if page.Key == core.PageHome {
			for _, row := range page.Rows {
				if row.Source.Kind != KindFeaturedBanner {
					continue
				}
				place := row.Placement
				hidden := place.Mode == core.PlacementHide ||
					place.Audience.Mode == core.AudienceOnly && len(place.Audience.Viewers) == 0
				for _, variant := range page.Variants {
					for _, override := range variant.Rows {
						if override.Row == row.ID && override.Placement != nil && override.Placement.Mode != core.PlacementHide && override.Placement.Audience.Includes(variant.Viewer) {
							hidden = false
						}
					}
				}
				if hidden {
					if _, err := tx.ExecContext(ctx, `INSERT INTO personalize_meta(k, v) VALUES(?, 'off') ON CONFLICT(k) DO NOTHING`, FeaturedBannerMigration); err != nil {
						return false, err
					}
				}
				break
			}
		}
		convertPageSlots(page)
		return true, nil
	})
}

func convertPageSlots(page *core.RowPage) {
	page.ListOrder = true
	banners := map[string]bool{}
	var fixed, other []core.Row
	customized := map[string]bool{}
	for _, v := range page.Variants {
		for _, o := range v.Rows {
			if o.Look != nil || o.Placement != nil && o.Placement.Mode == core.PlacementPinned {
				customized[o.Row] = true
			}
		}
	}
	for _, row := range page.Rows {
		if row.Source.Kind == KindFeaturedBanner {
			banners[row.ID] = true
			continue
		}
		if row.Placement.Mode == core.PlacementPinned {
			fixed = append(fixed, row)
			continue
		}
		if row.Placement.Mode == core.PlacementAuto && !customized[row.ID] && isUneditedSuggestion(page.Key, row) {
			row.Source = core.RowSource{Kind: KindPickedByEther}
			row.Name = ""
		}
		other = append(other, row)
	}
	page.Rows = placePinned(other, fixed, func(row core.Row) int { return max(0, row.Placement.Position-1) })
	for i := range page.Variants {
		variant := &page.Variants[i]
		variant.Rows = slices.DeleteFunc(variant.Rows, func(o core.RowOverride) bool { return banners[o.Row] })
		onlyFixed := fixedOnly(page.OnlyFixed)
		if variant.OnlyFixed != nil {
			onlyFixed = *variant.OnlyFixed
		}
		overrides := make(map[string]bool, len(variant.Rows))
		for j := range variant.Rows {
			override := &variant.Rows[j]
			if override.Placement == nil {
				continue
			}
			overrides[override.Row] = true
			place := *override.Placement
			if row := page.RowByID(override.Row); row != nil {
				place = listVisibility(row.Source.Kind, place, onlyFixed)
			} else {
				clearPosition(&place)
			}
			if override.Placement.Mode == core.PlacementPinned {
				place.Mode, place.Position = core.PlacementPinned, override.Placement.Position
			}
			override.Placement = &place
		}
		if onlyFixed == fixedOnly(page.OnlyFixed) {
			continue
		}
		for _, row := range page.Rows {
			if overrides[row.ID] || row.Source.Kind == KindPickedByEther || row.Placement.Mode != core.PlacementAuto {
				continue
			}
			place := listVisibility(row.Source.Kind, row.Placement, onlyFixed)
			variant.Rows = append(variant.Rows, core.RowOverride{Row: row.ID, Placement: &place})
		}
	}
	for i := range page.Rows {
		row := &page.Rows[i]
		row.Placement = listVisibility(row.Source.Kind, row.Placement, fixedOnly(page.OnlyFixed))
	}
}

func fixedOnly(value *bool) bool {
	return value != nil && *value
}

func listVisibility(kind string, place core.RowPlacement, onlyFixed bool) core.RowPlacement {
	if onlyFixed && place.Mode == core.PlacementAuto && kind != KindPickedByEther {
		place.Mode = core.PlacementHide
	}
	clearPosition(&place)
	return place
}

func clearPosition(place *core.RowPlacement) {
	if place.Mode == core.PlacementPinned {
		place.Mode = core.PlacementAuto
	}
	place.Position, place.NotAbove, place.NotBelow, place.Priority = 0, 0, 0, 0
}

// Viewer pins position rows within the served list. Other legacy slot
// settings are unnecessary because the page already has an explicit order.
func normalizeViewerListPlacement(place *core.RowPlacement) {
	mode, position := place.Mode, place.Position
	clearPosition(place)
	if mode == core.PlacementPinned {
		place.Mode, place.Position = mode, position
	}
}

func isUneditedSuggestion(key core.PageKey, row core.Row) bool {
	if core.IsLiveHomeSource(row.Source.Kind) {
		return false
	}
	if row.ID != starterRowID(key, row.Source.Kind) || row.Look != (core.RowLook{}) ||
		len(row.Scope.Libraries) > 0 || row.Scope.PerLibrary ||
		row.Source.CollectionID != "" {
		return false
	}
	switch row.Source.Kind {
	case KindContinue, KindUpNext, KindWatchlist, KindLive, SourceNetworks:
		return false
	}
	for _, template := range [][]templateRow{homeTemplate, moviesTemplate, showsTemplate} {
		for _, candidate := range template {
			if candidate.kind == row.Source.Kind && candidate.name == row.Name && maps.Equal(candidate.params, row.Source.Params) {
				return true
			}
		}
	}
	return false
}

func listRowIdentity(row core.HomeRow) string {
	if row.ProjectionID != "" {
		return row.ProjectionID
	}
	return row.HubID
}

func arrangeListRows(rows []core.HomeRow, pl *pagePlan, user int64, hc core.HubContext, unwatched map[string]int, observe core.RowPreviewObserver) []core.HomeRow {
	byRow := map[string][]core.HomeRow{}
	counts := map[string]int{}
	var suggestions [][]core.HomeRow
	suggestionGroups := map[string]int{}
	countedProducers := map[string]bool{}
	var hidden, out []core.HomeRow
	seen := map[string]bool{}
	for _, row := range rows {
		id := listRowIdentity(row)
		if seen[id] {
			continue
		}
		seen[id] = true
		p := pl.match(row)
		if p == nil {
			if !row.Hidden && row.EmptyReason == "" && row.DuplicateOf == "" && rowHasItems(row) && pl.canFillSuggestion(row, user, hc) {
				if row.ProjectionID == "" {
					suggestions = append(suggestions, []core.HomeRow{row})
				} else {
					stem := hubStem(row.HubID)
					index, ok := suggestionGroups[stem]
					if !ok {
						index = len(suggestions)
						suggestionGroups[stem] = index
						suggestions = append(suggestions, nil)
					}
					suggestions[index] = append(suggestions[index], row)
				}
			}
			continue
		}
		row = resetPlacement(row)
		applyRule(&row, p)
		if code, reason := p.hiddenReason(user, hc); code != "" {
			row.Hidden, row.HiddenCode, row.HiddenReason = true, code, reason
		}
		count, checked := unwatched[id]
		if row.Hidden || p.Look.HideWatched && checked && count == 0 || row.EmptyReason != "" || row.DuplicateOf != "" || !rowHasItems(row) {
			row.Hidden = true
			hidden = append(hidden, row)
			continue
		}
		producer := p.Row + "/" + hubStem(row.HubID)
		sameProducer := row.ProjectionID != "" && countedProducers[producer]
		if sameProducer || p.MaxPerPage <= 0 || counts[p.Row] < p.MaxPerPage {
			if !sameProducer {
				counts[p.Row]++
				countedProducers[producer] = true
			}
			byRow[p.RowID] = append(byRow[p.RowID], row)
		}
	}
	slots := 0
	for _, p := range pl.rules {
		chosen := byRow[p.RowID]
		if p.row != nil && p.row.Scope.PerLibrary {
			slices.SortStableFunc(chosen, func(a, b core.HomeRow) int {
				if order := cmp.Compare(pl.libraryIndex(p.row, a.Library), pl.libraryIndex(p.row, b.Library)); order != 0 {
					return order
				}
				return cmp.Compare(a.Library, b.Library)
			})
		}
		if p.Source == KindPickedByEther && p.active(user, hc) && !pl.onlyFixed() && len(suggestions) > 0 {
			for i, group := range suggestions {
				for _, row := range group {
					if count, checked := unwatched[listRowIdentity(row)]; p.Look.HideWatched && checked && count == 0 {
						continue
					}
					applyRule(&row, p)
					chosen = append(chosen, row)
				}
				if len(chosen) > 0 {
					suggestions = slices.Delete(suggestions, i, i+1)
					break
				}
			}
		}
		projectionSlots := map[string]int{}
		for _, row := range chosen {
			if row.ProjectionID != "" {
				stem := hubStem(row.HubID)
				slot := projectionSlots[stem]
				if slot == 0 {
					slots++
					slot = slots
					projectionSlots[stem] = slot
				}
				row.Slot = slot
				out = append(out, row)
			} else {
				slots++
				row.Slot = slots
				out = append(out, row)
			}
		}
	}
	// A viewer's own list positions reorder logical slots, keeping projections
	// of one row together on a shared slot.
	if variant := pl.page.VariantFor(user); variant != nil {
		out = applyViewerListPositions(out, variant)
	}
	return append(dedupeListTitles(out, observe), hidden...)
}

// Engine candidates are drafted before the frontend's own rows arrive.
// Apply the page's repeat policy in the final slot order, where fixed and
// suggested rows can both see the titles already on the page.
func dedupeListTitles(rows []core.HomeRow, observe core.RowPreviewObserver) []core.HomeRow {
	type titleClaim struct {
		hub  string
		slot int
	}
	claimed := make(map[core.RatingKey]titleClaim)
	claimTitles := func(row *core.HomeRow) {
		for _, title := range row.Items {
			if _, seen := claimed[title.Key]; !seen {
				claimed[title.Key] = titleClaim{row.HubID, row.Slot}
			}
		}
	}
	claimedElsewhere := func(row *core.HomeRow, title core.Title) bool {
		claim, seen := claimed[title.Key]
		// Multiple projections of one producer share a logical slot.
		return seen && claim.slot != row.Slot
	}
	// Reserve activity titles without changing the resume shelves. Then
	// preserve complete charts in their original rank when possible.
	for i := range rows {
		if activityRow(rows[i].Kind) {
			claimTitles(&rows[i])
		}
	}
	for i := range rows {
		row := &rows[i]
		if topTenRow(row.Kind) && len(row.Items) == 10 &&
			!slices.ContainsFunc(row.Items, func(title core.Title) bool { return claimedElsewhere(row, title) }) {
			claimTitles(row)
		}
	}
	for index := range rows {
		row := &rows[index]
		allowRepeats := !row.Look.SkipRepeats || activityRow(row.Kind)
		kept := withoutEarlierTitles(row, observe, func(title core.Title) string {
			if !allowRepeats && claimedElsewhere(row, title) {
				return claimed[title.Key].hub
			}
			return ""
		})
		if kept != nil {
			switch {
			case len(kept) == 0:
				row.Hidden, row.HiddenCode, row.HiddenReason = true, "duplicate", duplicateRowReason
				row.EmptyReason = "duplicate"
			case topTenRow(row.Kind) && len(kept) < 10:
				setMinimumDiagnostic(row, len(kept), 10)
			}
			row.Hub.ItemCount = max(len(kept), row.Hub.ItemCount-(len(row.Items)-len(kept)))
			row.Items, row.Hub.Items = kept, kept
			row.Hub.CollectionEdited = true
		}
		row.Hub.Backfill = nil
		if !row.Hidden {
			claimTitles(row)
		}
	}
	return rows
}

func activityRow(kind string) bool {
	return kind == KindContinue || kind == KindUpNext
}

func topTenRow(kind string) bool {
	return kind == KindTop10 || kind == KindTop10Today
}

func applyViewerListPositions(rows []core.HomeRow, variant *core.PageVariant) []core.HomeRow {
	if variant == nil || len(rows) == 0 {
		return rows
	}
	byRow, byHub := map[string]int{}, map[string]int{}
	for _, override := range variant.Rows {
		if p := override.Placement; p != nil && p.Mode == core.PlacementPinned && p.Position > 0 && p.Audience.Includes(variant.Viewer) {
			if override.Hub != "" {
				byHub[override.Hub] = p.Position
			} else {
				byRow[override.Row] = p.Position
			}
		}
	}
	if len(byRow) == 0 && len(byHub) == 0 {
		return rows
	}
	type slotGroup struct {
		rows []core.HomeRow
		pos  int
	}
	groups := make([]slotGroup, 0, len(rows))
	slotIdx := map[int]int{}
	for _, row := range rows {
		if row.Slot > 0 {
			if idx, ok := slotIdx[row.Slot]; ok {
				groups[idx].rows = append(groups[idx].rows, row)
				continue
			}
			slotIdx[row.Slot] = len(groups)
		}
		groups = append(groups, slotGroup{rows: []core.HomeRow{row}})
	}
	var pinned, ranked []slotGroup
	for _, g := range groups {
		first := g.rows[0]
		position := byRow[first.RowID]
		if position > 0 {
			// Keep successive shelves from one configured row in their list order.
			byRow[first.RowID]++
		} else {
			hub := core.RowPlacementHub(first.HubID)
			position = byHub[hub]
			if position > 0 {
				byHub[hub]++
			}
		}
		if position > 0 {
			g.pos = position - 1
			pinned = append(pinned, g)
		} else {
			ranked = append(ranked, g)
		}
	}
	ordered := placePinned(ranked, pinned, func(g slotGroup) int { return g.pos })
	out := make([]core.HomeRow, 0, len(rows))
	for i, g := range ordered {
		slot := i + 1
		for _, row := range g.rows {
			row.Slot = slot
			out = append(out, row)
		}
	}
	return out
}

// canFillSuggestion also protects the original hub ID used for loading more.
func (pl *pagePlan) canFillSuggestion(row core.HomeRow, user int64, hc core.HubContext) bool {
	if !pl.page.ListOrder || pl.onlyFixed() || !suggestionKind(row.Kind) {
		return false
	}
	src, _ := sourceOf(row.HubID, row.Kind)
	// Catalogue clients build their own Recently Added feed. It has a
	// dedicated source and should only take the slot chosen for that feed.
	if src == KindRecentlyAdded && !strings.HasPrefix(row.HubID, "library.recent.") {
		return false
	}
	hub := core.RowPlacementHub(row.HubID)
	if slices.ContainsFunc(pl.page.ExcludedPicks, func(pick core.PagePickExclusion) bool {
		return pick.Hub == hub && (pick.Viewer == 0 || pick.Viewer == user)
	}) {
		return false
	}
	if place, ok := pl.byHub[hub]; ok && place.Mode == core.PlacementHide && place.Audience.Includes(user) {
		return false
	}
	hasSlot := false
	for _, p := range pl.rules {
		if p.Gate == "audience" {
			continue
		}
		if p.Source == src && (p.row == nil || p.row.PickedHub == "" || core.RowPlacementHub(p.row.PickedHub) == hub) {
			return false
		}
		hasSlot = hasSlot || p.Source == KindPickedByEther && p.active(user, hc)
	}
	return hasSlot
}

func suggestionKind(kind string) bool {
	switch kind {
	case KindContinue, KindUpNext, KindWatchlist, KindFavorites, KindLive:
		return false
	}
	_, ok := kindByName[kind]
	return ok
}
