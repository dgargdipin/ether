package personalize

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/homefilter"
)

// The final, shared composition pass for every app: the page's rules
// applied to the rows the engine and the app built. Pinned rows always
// show when eligible. Unpinned rows fill the remaining slots.

type arrangeCandidate struct {
	r              core.HomeRow
	p              *rule
	rank           float64
	explicitAlways bool
}

// arrangePage arranges rows under a page plan. def is the length when the
// owner set none.
func arrangePage(rows []core.HomeRow, pl *pagePlan, user int64, hc core.HubContext, def int) []core.HomeRow {
	return arrangePageWithSkips(rows, pl, user, hc, def, nil)
}

// arrangePageWithSkips arranges rows like arrangePage. Up Next keeps shows
// that Continue Watching also lists: Vela reads the continuation from the
// Next Up row, so the two rows overlap by design.
func arrangePageWithSkips(rows []core.HomeRow, pl *pagePlan, user int64, hc core.HubContext, def int, _ core.RowPreviewObserver) []core.HomeRow {
	return arrangePageRows(rows, pl, user, hc, def)
}

func arrangePageRows(rows []core.HomeRow, pl *pagePlan, user int64, hc core.HubContext, def int) []core.HomeRow {
	maxRows := pl.maxRows(hc.Device, def)
	if maxRows <= 0 {
		maxRows = 14
	}
	var activeRows []core.HomeRow
	for _, row := range rows {
		p := pl.match(row)
		if p == nil || row.EmptyReason != "" || !rowHasItems(row) {
			continue
		}
		if code, _ := p.hiddenReason(user, hc); code != "" {
			continue
		}
		activeRows = append(activeRows, row)
	}
	availableWatchlists := visibleWatchlistCompanions(activeRows)
	var pool []arrangeCandidate
	hidden := []core.HomeRow{}
	counts := map[string]int{}
	for _, row := range rows {
		row = resetPlacement(row)
		p := matchPlacement(pl, row, availableWatchlists)
		if p == nil {
			continue
		}
		applyRule(&row, p)
		if code, why := p.hiddenReason(user, hc); why != "" {
			row.Hidden, row.HiddenCode, row.HiddenReason = true, code, why
			row.EmptyReason, row.EmptyCount, row.MinimumCount = "", 0, 0
			hidden = append(hidden, row)
			continue
		}
		if pl.onlyFixed() && p.Mode != core.PlacementPinned {
			row.Hidden, row.HiddenCode, row.HiddenReason = true, "only_fixed", "This page only shows rows you chose"
			hidden = append(hidden, row)
			continue
		}
		if row.DuplicateOf != "" {
			row.Hidden, row.HiddenCode, row.HiddenReason = true, "duplicate", duplicateRowReason
			hidden = append(hidden, row)
			continue
		}
		if row.EmptyReason != "" {
			row.Hidden = true
			hidden = append(hidden, row)
			continue
		}
		if !rowHasItems(row) {
			row.Hidden, row.HiddenCode, row.HiddenReason = true, "empty", "No titles right now"
			hidden = append(hidden, row)
			continue
		}
		pool = append(pool, arrangeCandidate{row, p, 0, p.Status == "always"})
	}
	compactMissingPins(pl, pool)
	// Give starter rows their usual order within the slots left by the
	// eligible fixed rows, after those rows have moved to close any gaps.
	eligible := make([]core.HomeRow, 0, len(pool))
	placements := make(map[string]*rule, len(pool))
	for _, c := range pool {
		eligible = append(eligible, c.r)
		if !pl.starterAuto(c.p) {
			placements[c.r.HubID] = c.p
		}
	}
	defaults := leadDefaults(eligible, placements, maxRows)
	for i := range pool {
		c := &pool[i]
		if fallback := defaults[c.r.HubID]; fallback != nil && pl.starterAuto(c.p) {
			c.p = fallback
			// Worded from its real neighbour once placed (etherPlacedWhy).
			c.r.Why = whyFitLeads
		}
	}
	// Explanation-only hidden rows are absent from the apps' candidate list.
	// Compute ranking from the eligible pool so their presence in a preview
	// cannot change the relative effect of owner priority weights.
	for i := range pool {
		c := &pool[i]
		c.rank = float64(len(pool) - i)
		if c.p != nil {
			if c.p.Priority > 0 {
				c.rank *= c.p.Priority
			}
			if c.p.Status == "always" {
				c.rank += 10000
			}
			if c.p.Slot > 0 && c.p.Layer == core.RowLayerViewer {
				c.rank += 100000
			}
		}
	}
	sort.SliceStable(pool, func(i, j int) bool { return pool[i].rank > pool[j].rank })
	out := []core.HomeRow{}
	var placed []*rule
	used := make([]bool, len(pool))
	needsExplicitAlways := func(c arrangeCandidate, tally map[string]int) bool {
		if !c.explicitAlways || c.p == nil {
			return false
		}
		if c.p.MaxPerPage > 0 && tally[c.p.Row] >= c.p.MaxPerPage {
			return false
		}
		if c.p.Slot > 0 && tally[c.p.Row] >= 1 {
			return false
		}
		return true
	}
	remainingAlways := func() int {
		sim := make(map[string]int, len(counts))
		for k, n := range counts {
			sim[k] = n
		}
		rem := 0
		for i, c := range pool {
			if used[i] || !needsExplicitAlways(c, sim) {
				continue
			}
			sim[c.p.Row]++
			rem++
		}
		return rem
	}
	for slot := 1; slot <= maxRows || remainingAlways() > 0; slot++ {
		remAlways := remainingAlways()
		allowOptional := slot <= maxRows && len(out)+remAlways < maxRows
		pick := -1
		displacedPick := false
		deadline := 101
		for i, c := range pool {
			if used[i] {
				continue
			}
			must := needsExplicitAlways(c, counts)
			if !must && !allowOptional {
				continue
			}
			p := c.p
			if p != nil {
				if p.MaxPerPage > 0 && counts[p.Row] >= p.MaxPerPage {
					continue
				}
				if p.Slot > 0 {
					if !must && p.Slot != slot {
						continue
					}
					if must && p.Slot > slot {
						continue
					}
				}
				if p.MinSlot > slot {
					continue
				}
				if p.MaxSlot > 0 && p.MaxSlot < slot && !must {
					continue
				}
				if p.Slot == slot {
					pick = i
					break
				}
				if must && p.Slot > 0 && p.Slot < slot {
					if !displacedPick {
						pick = i
						displacedPick = true
					}
					continue
				}
				if !displacedPick && p.MaxSlot > 0 && p.MaxSlot < deadline {
					pick = i
					deadline = p.MaxSlot
					continue
				}
			}
			if pick < 0 {
				pick = i
			}
		}
		if pick < 0 {
			if remAlways == 0 {
				break
			}
			bestTarget := 1000
			for i, c := range pool {
				if used[i] || !needsExplicitAlways(c, counts) {
					continue
				}
				target := max(c.p.Slot, c.p.MinSlot)
				if target == 0 {
					target = slot
				}
				if pick < 0 || target < bestTarget {
					pick = i
					bestTarget = target
				}
			}
			if pick < 0 {
				break
			}
		}
		used[pick] = true
		c := pool[pick]
		c.r.Slot = slot
		if c.p != nil {
			counts[c.p.Row]++
		}
		out = append(out, c.r)
		placed = append(placed, c.p)
	}
	orderFanOuts(out, placed)
	for i, p := range placed {
		if p != nil && p.Mode == core.PlacementPinned {
			if original := pl.byRow[p.RowID]; original != nil && original.Slot > 0 && original.Slot != i+1 {
				out[i].Why = pinMovedWhy(original, i+1, out)
			}
		}
	}
	etherPlacedWhy(out)
	for i, c := range pool {
		if !used[i] {
			c.r.Hidden = true
			c.r.HiddenCode = "page_full"
			c.r.HiddenReason = "May not show: the page is full"
			hidden = append(hidden, c.r)
		}
	}
	return append(out, hidden...)
}

func compactMissingPins(pl *pagePlan, pool []arrangeCandidate) {
	if pl == nil {
		return
	}
	present := map[int]bool{}
	for _, c := range pool {
		if c.explicitAlways && c.p.Slot > 0 {
			present[c.p.Slot] = true
		}
	}
	missing := unavailablePinSlots(pl, present)
	for i, c := range pool {
		if c.explicitAlways && c.p.Slot > 0 {
			shift := sort.SearchInts(missing, c.p.Slot)
			if shift == 0 {
				continue
			}
			p := *c.p
			p.Slot -= shift
			pool[i].p = &p
		}
	}
}

// A configured fixed spot takes space only when its row can show. Count
// those missing positions, without collapsing gaps left for automatic rows.
func unavailablePinSlots(pl *pagePlan, present map[int]bool) []int {
	missing := map[int]bool{}
	for _, p := range pl.rules {
		slot := p.Slot
		switch {
		case p.Mode == core.PlacementPinned:
		case p.Mode == core.PlacementHide && p.row != nil && p.row.Placement.Mode == core.PlacementPinned:
			slot = p.row.Placement.Position
		default:
			continue
		}
		if slot > 0 && !present[slot] {
			missing[slot] = true
		}
	}
	slots := make([]int, 0, len(missing))
	for slot := range missing {
		slots = append(slots, slot)
	}
	sort.Ints(slots)
	return slots
}

// A split watchlist occupies two slots only when both shelves have titles.
func visibleWatchlistCompanions(rows []core.HomeRow) map[string]struct{} {
	available := make(map[string]struct{})
	for _, row := range rows {
		if core.WatchlistHubAvailable(row.HubID) && !row.Hidden && rowHasItems(row) {
			available[strings.TrimSuffix(row.HubID, ".available")] = struct{}{}
		}
	}
	return available
}

func matchPlacement(pl *pagePlan, row core.HomeRow, availableWatchlists map[string]struct{}) *rule {
	p := pl.match(row)
	if p != nil && p.Slot > 0 && core.WatchlistHubComing(row.HubID) {
		if _, ok := availableWatchlists[strings.TrimSuffix(row.HubID, ".coming")]; ok {
			coming := *p
			coming.Slot++
			return &coming
		}
	}
	return p
}

// pinToPositions moves the rows pinned to a position onto it, counting every
// row shown (plugin surface rows too), lowest position first; the other
// rows keep their order around them.
func pinToPositions(rows []core.HomeRow, pl *pagePlan) []core.HomeRow {
	type pin struct {
		row core.HomeRow
		at  int
	}
	var pins []pin
	availableWatchlists := visibleWatchlistCompanions(rows)
	rest := make([]core.HomeRow, 0, len(rows))
	for _, r := range rows {
		at := 0
		if r.Present.Surface != nil {
			if p := pl.byRow[r.RowID]; p != nil && p.Mode == core.PlacementPinned {
				at = p.Slot
			}
		} else if p := matchPlacement(pl, r, availableWatchlists); p != nil && p.Mode == core.PlacementPinned && !r.Hidden {
			at = p.Slot
		}
		if at > 0 {
			pins = append(pins, pin{r, at})
			continue
		}
		rest = append(rest, r)
	}
	if len(pins) == 0 {
		return rows
	}
	sort.SliceStable(pins, func(i, j int) bool { return pins[i].at < pins[j].at })
	present := map[int]bool{}
	for _, p := range pins {
		present[p.at] = true
	}
	missing := unavailablePinSlots(pl, present)
	next := 0
	for _, p := range pins {
		slot := p.at - 1 - sort.SearchInts(missing, p.at)
		at := min(max(slot, next), len(rest))
		rest = append(rest[:at], append([]core.HomeRow{p.row}, rest[at:]...)...)
		next = at + 1
	}
	return rest
}

// whyFitLeads and whyFitAfter word where a row the page leaves to the
// viewer's taste landed, from the row really above it.
const (
	whyFitLeads = "First: the best fit for what this viewer plays"
	whyFitAfter = ": the next best fit for what this viewer plays"
)

// etherPlacedWhy rewords the "Why here" of rows placed by fit from their
// real neighbour, once the order is final.
func etherPlacedWhy(rows []core.HomeRow) {
	prev := ""
	for i := range rows {
		if rows[i].Hidden {
			continue
		}
		if rows[i].Why == whyFitLeads || strings.HasSuffix(rows[i].Why, whyFitAfter) {
			if prev == "" {
				rows[i].Why = whyFitLeads
			} else {
				rows[i].Why = "After " + prev + whyFitAfter
			}
		}
		prev = rows[i].Title
	}
}

// orderFanOuts keeps the rows of a one-row-per-library row in the order
// of its libraries, within the places the arrangement gave them.
func orderFanOuts(out []core.HomeRow, placed []*rule) {
	groups := map[string][]int{}
	for i, p := range placed {
		if p != nil && p.row != nil && p.row.Scope.PerLibrary && out[i].Library != 0 {
			groups[p.RowID] = append(groups[p.RowID], i)
		}
	}
	for _, idx := range groups {
		if len(idx) < 2 {
			continue
		}
		rows := make([]core.HomeRow, len(idx))
		rules := make([]*rule, len(idx))
		for j, i := range idx {
			rows[j], rules[j] = out[i], placed[i]
		}
		order := make([]int, len(idx))
		for j := range order {
			order[j] = j
		}
		row := rules[0].row
		sort.SliceStable(order, func(a, b int) bool {
			return fanOutIndex(row, rows[order[a]].Library) < fanOutIndex(row, rows[order[b]].Library)
		})
		for j, i := range idx {
			out[i], placed[i] = rows[order[j]], rules[order[j]]
			out[i].Slot = i + 1
		}
	}
}

// fanOutIndex is a library's place in a one-row-per-library row: its
// chosen order, or library order when the row draws from any library.
func fanOutIndex(row *core.Row, lib core.LibraryID) int {
	if len(row.Scope.Libraries) > 0 {
		if i := slices.Index(row.Scope.Libraries, lib); i >= 0 {
			return i
		}
		return len(row.Scope.Libraries) + int(lib)
	}
	return int(lib)
}

// pinMovedWhy explains a pinned row that isn't at its position: which row
// holds the place and why, or that the page has fewer rows above it.
func pinMovedWhy(p *rule, at int, rows []core.HomeRow) string {
	base := p.why(p.Slot)
	if p.Slot >= 1 && p.Slot <= len(rows) && p.Slot != at {
		taker := rows[p.Slot-1]
		switch {
		case taker.Pinned && taker.Layer == core.RowLayerViewer && p.Layer != core.RowLayerViewer:
			return fmt.Sprintf("%s; %s is pinned there just for this viewer, so it's at #%d", base, taker.Title, at)
		case taker.Pinned:
			return fmt.Sprintf("%s; %s is pinned there too, so it's at #%d", base, taker.Title, at)
		default:
			return fmt.Sprintf("%s; %s holds #%d, so it's at #%d", base, taker.Title, p.Slot, at)
		}
	}
	if at <= 1 {
		return fmt.Sprintf("%s; nothing else shows above it, so it's at #1", base)
	}
	return fmt.Sprintf("%s; only %d rows show above it, so it's at #%d", base, at-1, at)
}

func resetPlacement(row core.HomeRow) core.HomeRow {
	if row.EmptyReason == "" {
		row.Hidden, row.HiddenCode, row.HiddenReason = false, "", ""
	}
	row.Slot, row.Pinned = 0, false
	row.Layer, row.Mode, row.RowID, row.Why = core.RowLayerEther, "", "", "Fits what this viewer plays"
	return row
}

// applyRule stamps a page rule's look and placement onto a row.
func applyRule(row *core.HomeRow, p *rule) {
	if row.Kind == KindTop10 || row.Kind == KindTop10Today {
		row.Hub.RankedTop10 = true
	}
	row.Personal = personalBadge(row.Kind) || row.Present.Personal
	if p == nil {
		return
	}
	row.RowID, row.Library, row.Mode, row.Layer = p.RowID, p.Library, p.Mode, p.Layer
	row.Look = p.Look
	row.Why = p.why(p.Slot)
	if p.Slot > 0 && p.Status == "always" {
		row.Pinned = true
	}
	if p.Look.Trailer != nil {
		row.Hub.PreviewOnFocus = *p.Look.Trailer
	}
	if p.Look.Numbered != nil {
		row.Hub.RankedTop10 = *p.Look.Numbered
	}
	if p.Name != "" {
		// A fan-out rule carries the name's template on each derived row;
		// ordinary rows use the same owner-supplied name without expansion.
		if name := fillLibraryName(p.Name, p.libraryName); name != "" {
			row.Title = name
			row.Hub.Title = name
		}
	}
}

// SetExtraHomeRows supplies the additional production rows for owner previews.
// Wire once during startup, before serving requests.
func (e *Engine) SetExtraHomeRows(fn func(context.Context, *core.User, core.HubContext, string, int) []core.Hub) {
	e.extraHomeRows = fn
}

func hubKind(id string) string {
	switch {
	case strings.Contains(id, "continue"), strings.Contains(id, "inprogress"):
		return KindContinue
	case strings.Contains(id, "recentlyadded"):
		return KindRecentlyAdded
	case id == "home.ondeck":
		return KindUpNext
	case strings.Contains(id, "playlist"):
		return KindPlaylists
	}
	// An engine or collection row from before a restart ("movie.cluster.…", "collection.…").
	if k := parseHubKind(id); k != "other" && (strings.HasPrefix(id, "home.") || strings.HasPrefix(id, "movie.") || strings.HasPrefix(id, "tv.") || strings.HasPrefix(id, "collection.")) {
		return k
	}
	return id
}

func rowsFromHubs(hubs []core.Hub) []core.HomeRow {
	rows := make([]core.HomeRow, 0, len(hubs))
	for _, h := range hubs {
		rows = append(rows, core.HomeRow{HubID: h.ID, Title: h.Title, Kind: hubKind(h.ID), Source: core.RowSourcePlex, Items: h.Items, Hub: h})
	}
	return rows
}

// FinalizeHome arranges the complete Plex row list after all producers ran.
func (e *Engine) FinalizeHome(ctx context.Context, user *core.User, hc core.HubContext, section string, hubs []core.Hub) ([]core.Hub, error) {
	ctx = core.WithCatalogViewer(ctx, user)
	rows := rowsFromHubs(hubs)
	rows = e.finalizeHomeRows(ctx, user, hc, section, rows)
	out := make([]core.Hub, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.Hub)
	}
	return out, nil
}

// finalizeHomeRows is shared by both wire-shaped and neutral adapters.
func (e *Engine) finalizeHomeRows(ctx context.Context, user *core.User, hc core.HubContext, section string, rows []core.HomeRow) []core.HomeRow {
	return e.finalizeHomeRowsWithDefault(ctx, user, hc, section, rows, 0)
}

// pageSection resolves the section an app asks for: "" or "home", a
// library ("library:<id>", its first rows tab), a rows tab
// ("library:<id>/<tab>"), or a section the app knows only by id.
func (e *Engine) pageSection(section string, sectionID int) string {
	if section == "" || section == surfHome {
		if sectionID > 0 {
			return surfHome
		}
		return surfHome
	}
	if core.PageKey(section).Valid() {
		return section
	}
	if _, ok := parseLibrarySection(section); ok {
		return section
	}
	if sectionID > 0 {
		return librarySectionName(sectionID)
	}
	return surfHome
}

func (e *Engine) finalizeHomeRowsWithDefault(ctx context.Context, user *core.User, hc core.HubContext, section string, rows []core.HomeRow, defaultMaxRows int) []core.HomeRow {
	ctx = core.WithCatalogViewer(ctx, user)
	if user == nil {
		user = &core.User{}
	}
	if hc.Now.IsZero() {
		hc.Now = e.now()
	}
	hc.Now = hc.Now.In(e.loc)
	if section != "" && section != surfHome && !core.PageKey(section).Valid() && !strings.HasPrefix(section, "library:") {
		section = e.pageSection(section, hc.SectionID)
	}
	if hc.HomeScoped {
		section = surfHome
	}
	pl := e.planFor(ctx, user.ID, section)
	def := e.opts.MaxHomeRows
	if pl.key != core.PageHome {
		def = e.opts.MaxSectionRows
	}
	if defaultMaxRows > 0 {
		def = defaultMaxRows
	}
	pl = e.pluginDefaultPlan(pl, rows)
	for i := range rows {
		e.hubMu.RLock()
		kind := e.hubKinds[rows[i].HubID]
		e.hubMu.RUnlock()
		if kind != "" {
			rows[i].Kind = kind
		}
	}
	// Recently Added is the catalogue's newest additions, not picks: keep
	// only titles this viewer could plausibly want (toppicks.go), unless the
	// page pins it and so wants any available additions.
	var taste *Taste
	var model *userModel
	if strings.EqualFold(hc.Product, "Vela") && user.ID > 0 {
		if _, exclusions, err := e.exclusions(ctx, user); err == nil {
			model = e.velaModelFor(user, hc.Now, exclusions)
		}
	} else {
		model = e.modelFor(ctx, user, false)
	}
	if model != nil {
		taste = model.taste
	}
	kept := rows[:0]
	for _, r := range rows {
		if r.Kind == KindRecentlyAdded {
			p := pl.match(r)
			always := p != nil && p.Status == "always" && p.active(user.ID, hc)
			curated := curateFeed(r, taste)
			if curated.Hidden {
				if !always && len(curated.Items) > 0 {
					setMinimumDiagnostic(&curated, len(curated.Items), 3)
					kept = append(kept, curated)
				}
				if always {
					if len(curated.Items) > 0 {
						curated.Hidden = false
						curated.HiddenCode = ""
						curated.HiddenReason = ""
						curated.Hub.Items = curated.Items
						kept = append(kept, curated)
					} else if rowHasItems(r) {
						kept = append(kept, r)
					}
				}
				continue
			}
			r = curated
			r.Hub.Items = curated.Items
		}
		kept = append(kept, r)
	}
	rows = e.applyEtherCollections(ctx, pl, user, hc, kept)
	rows = e.skipHomeUtilityTitles(ctx, user, hc, pl, rows)
	out := []core.HomeRow{}
	for _, row := range arrangePageWithSkips(rows, pl, user.ID, hc, def, core.ObserveSkippedRowTitles(ctx)) {
		if !row.Hidden {
			out = append(out, row)
		} else if diagnostics, ok := ctx.Value(pageDiagnosticsKey{}).(*[]core.HomeRow); ok && row.EmptyReason != "" {
			*diagnostics = append(*diagnostics, row)
		}
	}
	return out
}

// pluginDefaultPlan is a plugin library page the owner never saved: its
// declared shelves (and Continue) in declared order.
func (e *Engine) pluginDefaultPlan(pl *pagePlan, rows []core.HomeRow) *pagePlan {
	if pl == nil || pl.saved {
		return pl
	}
	id, _, isLibrary := pl.key.Library()
	if !isLibrary || pl.libraries[id].Plugin == "" {
		return pl
	}
	page := core.RowPage{Key: pl.key, Rows: []core.Row{}}
	for _, r := range rows {
		src, param := sourceOf(r.HubID, r.Kind)
		switch src {
		case SourceShelf:
			page.Rows = append(page.Rows, core.Row{ID: stableRowID(pl.key, src+param), Source: core.RowSource{Kind: SourceShelf, Params: map[string]string{"shelf": param}},
				Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: len(page.Rows) + 1, Audience: core.Audience{Mode: core.AudienceEveryone}}})
		case KindContinue:
			page.Rows = append(page.Rows, core.Row{ID: stableRowID(pl.key, src), Source: core.RowSource{Kind: KindContinue},
				Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: len(page.Rows) + 1, Audience: core.Audience{Mode: core.AudienceEveryone}}})
		}
	}
	if len(page.Rows) == 0 {
		return pl
	}
	return compilePage(page, false, pl.viewer, pl.libraries)
}

// stableRowID derives a row id for a default page's row, so previews and
// apps see the same id until the owner saves the page.
func stableRowID(key core.PageKey, s string) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	var h uint64 = 1469598103934665603
	for _, c := range string(key) + "|" + s {
		h ^= uint64(c)
		h *= 1099511628211
	}
	out := []byte{'r'}
	for i := 0; i < 8; i++ {
		out = append(out, alphabet[h%32])
		h /= 32
	}
	return string(out)
}

// HomeRowBudget returns the Home page length for a viewer and device.
func (e *Engine) HomeRowBudget(ctx context.Context, user *core.User, hc core.HubContext) int {
	ctx = core.WithCatalogViewer(ctx, user)
	pl := e.planFor(ctx, userID(user), surfHome)
	maxRows := pl.maxRows(hc.Device, e.opts.MaxHomeRows)
	if maxRows <= 0 {
		maxRows = 20
	}
	return maxRows
}

// HomeRowEnabled checks whether Home shows an app-built row (Continue
// Watching) for the viewer now, without slot or length constraints.
func (e *Engine) HomeRowEnabled(ctx context.Context, user *core.User, hc core.HubContext, id string) bool {
	ctx = core.WithCatalogViewer(ctx, user)
	if user == nil {
		user = &core.User{}
	}
	if hc.Now.IsZero() {
		hc.Now = e.now()
	}
	hc.Now = hc.Now.In(e.loc)
	pl := e.planFor(ctx, user.ID, surfHome)
	row := core.HomeRow{HubID: id, Kind: hubKind(id)}
	p := pl.match(row)
	if p == nil {
		return false
	}
	return p.active(user.ID, hc)
}

func (e *Engine) FinalizeNeutralHome(ctx context.Context, user *core.User, situation core.HomeSituation, section string, candidates []core.NeutralHomeRow) ([]core.NeutralHomeRow, error) {
	return e.finalizeNeutralHome(ctx, user, situation, section, candidates, false)
}

// FinalizeNeutralHomeFill applies the page to a minimal hero fill. Shelf
// sparsity and taste curation must not discard the one or two missing slots.
func (e *Engine) FinalizeNeutralHomeFill(ctx context.Context, user *core.User, situation core.HomeSituation, section string, candidates []core.NeutralHomeRow) ([]core.NeutralHomeRow, error) {
	return e.finalizeNeutralHome(ctx, user, situation, section, candidates, true)
}

func (e *Engine) finalizeNeutralHome(ctx context.Context, user *core.User, situation core.HomeSituation, section string, candidates []core.NeutralHomeRow, fill bool) ([]core.NeutralHomeRow, error) {
	ctx = core.WithCatalogViewer(ctx, user)
	hc := core.HubContext{Device: situation.Device, Daypart: situation.Daypart, Weekend: situation.Weekend, Now: situation.Now, SectionID: situation.LibraryID, Product: situation.Product, Platform: situation.Platform, SessionID: situation.SessionID, ClientID: situation.ClientID}
	rows := make([]core.HomeRow, 0, len(candidates))
	byID := make(map[string]core.NeutralHomeRow, len(candidates))
	for _, candidate := range candidates {
		kind := candidate.Kind
		if kind == "" {
			kind = hubKind(candidate.ID)
		}
		h := core.Hub{ID: candidate.ID, CollectionEdited: candidate.CollectionEdited, Title: candidate.Title, Type: candidate.Type, Items: candidate.Items, ItemCount: candidate.ItemCount, PreviewOnFocus: candidate.PreviewOnFocus, RankedTop10: candidate.RankedTop10}
		rows = append(rows, core.HomeRow{HubID: candidate.ID, Title: candidate.Title, Kind: kind, Source: core.RowSourcePrecomposed, Items: candidate.Items, Hub: h})
		byID[candidate.ID] = candidate
	}
	var arranged []core.HomeRow
	if fill {
		if user == nil {
			return nil, core.ErrUnauthorized
		}
		hc.Now = hc.Now.In(e.loc)
		for _, row := range arrangePage(rows, e.planFor(ctx, user.ID, section), user.ID, hc, e.opts.MaxHomeRows) {
			if !row.Hidden {
				arranged = append(arranged, row)
			}
		}
	} else {
		arranged = e.finalizeHomeRowsWithDefault(ctx, user, hc, section, rows, situation.DefaultMaxRows)
	}
	libs := e.presentationLibraries(ctx)
	if !fill && user != nil {
		arranged = e.withSurfaceRows(ctx, arranged, e.planFor(ctx, user.ID, section), user.ID, hc, byID)
	}
	out := make([]core.NeutralHomeRow, 0, len(arranged))
	for _, row := range arranged {
		candidate, ok := byID[row.HubID]
		if !ok {
			if row.Kind != SourceSurface {
				continue
			}
			candidate = core.NeutralHomeRow{ID: row.HubID, Title: row.Title, Kind: SourceSurface}
		}
		if row.Hub.CollectionEdited || (row.Kind == KindContinue || row.Kind == KindRecentlyAdded) && len(candidate.Items) != len(row.Items) {
			candidate.Items, candidate.ItemCount = row.Items, row.Hub.ItemCount
			candidate.CollectionEdited = true
		}
		candidate.PreviewOnFocus = row.Hub.PreviewOnFocus
		candidate.PreviewOnFocusPolicy = row.Look.Trailer
		candidate.RankedTop10 = row.Hub.RankedTop10
		candidate.Always = row.Mode == core.PlacementPinned
		candidate.Style = row.Look.Style
		candidate.HideWatched = row.Look.HideWatched
		candidate.Title = row.Title
		own := candidate.Present
		candidate.Present = presentationFor(row, libs, situation.LibraryID)
		// The row's own default look (a plugin shelf's declared layout)
		// applies when the page leaves the look to the source.
		if candidate.Present.Layout == "" {
			candidate.Present.Layout = own.Layout
		}
		// A shelf that is the viewer's own (Jump back in, Liked, Recently
		// played) is personal whatever the page says.
		candidate.Present.Personal = candidate.Present.Personal || own.Personal || candidate.Purpose == core.PurposeRecentContexts || candidate.Purpose == core.PurposeLiked
		out = append(out, candidate)
	}
	return out, nil
}

// withSurfaceRows inserts the page's plugin surface rows (stubs Vela draws
// from the plugin's document) at their page positions. They are not
// counted toward the page length and nothing dedupes or filters them; the
// apps drop the ones a viewer or app may not see.
func (e *Engine) withSurfaceRows(ctx context.Context, rows []core.HomeRow, pl *pagePlan, user int64, hc core.HubContext, existing map[string]core.NeutralHomeRow) []core.HomeRow {
	if pl == nil || e.opts.Surfaces == nil || !pl.listed[SourceSurface] {
		return rows
	}
	byKey := map[string]core.SurfaceInfo{}
	for _, s := range e.opts.Surfaces(ctx) {
		byKey[s.Plugin+":"+s.ID] = s
	}
	for _, r := range pl.rules {
		if r.Source != SourceSurface || r.row == nil || !r.active(user, hc) || pl.onlyFixed() && r.Mode != core.PlacementPinned {
			continue
		}
		key := r.row.Source.Param("surface", "")
		info, ok := byKey[key]
		if !ok {
			continue
		}
		id := "surface:" + key
		if _, dup := existing[id]; dup {
			continue
		}
		title := r.Name
		if title == "" {
			title = info.Title
		}
		row := core.HomeRow{HubID: id, RowID: r.RowID, Kind: SourceSurface, Title: title, Source: core.RowSourceOwner,
			Layer: r.Layer, Mode: r.Mode, Look: r.Look, Why: r.why(r.Slot), Hub: core.Hub{ID: id, Title: title},
			Present: core.RowPresentation{RowID: r.RowID, Surface: &core.RowSurface{Plugin: info.Plugin, PluginName: info.PluginName, Surface: info.WireID}}}
		var at int
		switch {
		case r.Mode == core.PlacementPinned:
			at = min(max(r.Slot-1, 0), len(rows))
		default:
			at = min(1, len(rows))
		}
		rows = append(rows[:at], append([]core.HomeRow{row}, rows[at:]...)...)
	}
	// Pinned positions count the surface rows too.
	return pinToPositions(rows, pl)
}

func (e *Engine) presentationLibraries(ctx context.Context) map[core.LibraryID]core.PageLibrary {
	libs := map[core.LibraryID]core.PageLibrary{}
	for _, l := range e.pageLibraries(ctx) {
		libs[l.ID] = l
	}
	return libs
}

// presentationFor is how previews and apps should draw an arranged row.
func presentationFor(row core.HomeRow, libs map[core.LibraryID]core.PageLibrary, pageLibrary int) core.RowPresentation {
	if row.Present.Surface != nil {
		return row.Present
	}
	p := core.RowPresentation{RowID: row.RowID, Layout: row.Look.Style, Card: row.Look.Card, Personal: row.Personal,
		Library: row.Library, Numbered: row.Hub.RankedTop10, Trailer: row.Hub.PreviewOnFocus, HideWatched: row.Look.HideWatched}
	if p.Card == "" && (row.Kind == KindContinue || row.Kind == KindUpNext) &&
		slices.ContainsFunc(row.Items, func(item core.Title) bool { return item.Type == core.TypeEpisode }) {
		p.Card = "landscape"
	}
	lib := row.Library
	if lib == 0 {
		lib = core.LibraryID(pageLibrary)
	}
	if l, ok := libs[lib]; ok {
		p.Experience = l.Experience
		if p.Card == "" {
			p.Card = l.Card
		}
	}
	return p
}

var _ core.NeutralHomeLayoutSource = (*Engine)(nil)

func (e *Engine) HomeCandidatesFor(ctx context.Context, u *core.User, hc core.HubContext, limit int) ([]core.Hub, error) {
	return toHubs(e.home(ctx, u, hc, "", limit, false).Rows), nil
}

// HomeCandidatesWithPolicy applies per-request visibility before ranking.
func (e *Engine) HomeCandidatesWithPolicy(ctx context.Context, u *core.User, hc core.HubContext, limit int, allow func(context.Context, *core.User, *core.Title) bool) ([]core.Hub, error) {
	if allow == nil {
		return nil, errors.New("personalize: missing visibility policy")
	}
	p := e.homeWithPolicy(ctx, u, hc, "", limit, false, allow)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return toHubs(p.Rows), nil
}

// SectionCandidatesWithPolicy applies viewer visibility before section ranking.
func (e *Engine) SectionCandidatesWithPolicy(ctx context.Context, u *core.User, section core.MediaType, hc core.HubContext, limit int, allow func(context.Context, *core.User, *core.Title) bool) ([]core.Hub, error) {
	if allow == nil {
		return nil, errors.New("personalize: missing visibility policy")
	}
	p := e.homeWithPolicy(ctx, u, hc, section, limit, false, allow)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return append(toHubs(p.Rows), e.tvDiscoveryHubs(ctx, u, section, p.Context, limit)...), nil
}

var _ core.PolicyHomeCandidateSource = (*Engine)(nil)

func (e *Engine) SectionCandidatesFor(ctx context.Context, u *core.User, t core.MediaType, hc core.HubContext, limit int) ([]core.Hub, error) {
	p := e.home(ctx, u, hc, t, limit, false)
	return append(toHubs(p.Rows), e.tvDiscoveryHubs(ctx, u, t, p.Context, limit)...), nil
}

// LibraryUtilityHubs supplies library rows to apps that do not build their own
// Continue Watching and Recently Added shelves.
func (e *Engine) LibraryUtilityHubs(ctx context.Context, user *core.User, media core.MediaType, hc core.HubContext, limit int, allow func(context.Context, *core.User, *core.Title) bool) []core.Hub {
	pl := e.planFor(ctx, userID(user), e.sectionFor(media, hc))
	if user == nil || hc.HomeScoped || !pl.listed[KindContinue] && !pl.listed[KindRecentlyAdded] {
		return nil
	}
	var out []core.Hub
	for _, row := range e.libraryUtilityRows(ctx, user, media, hc.SectionID, max(1, limit), allow) {
		if p := pl.match(row); p != nil && p.active(user.ID, hc) {
			out = append(out, row.Hub)
		}
	}
	return out
}

func (e *Engine) LayoutDefaults() map[string]int {
	return map[string]int{"home": e.opts.MaxHomeRows, "library": e.opts.MaxSectionRows}
}

// HubItemsFor resolves a specific hub by identifier from the viewer's warm
// model, the generic model, or the page's owner rows when the active page no
// longer includes that row (e.g. a cold-start showcase row after the viewer's
// personal model finishes building, or a shelf dropped under a wider count).
func (e *Engine) HubItemsFor(ctx context.Context, u *core.User, hc core.HubContext, id string, limit int) (core.Hub, bool) {
	if limit <= 0 {
		limit = 12
	}
	if hc.Now.IsZero() {
		hc.Now = e.now().In(e.loc)
	}
	user := core.User{}
	if u != nil {
		user = *u
	}
	ctx = core.WithCatalogViewer(ctx, &user)
	excluded, exclusionSig, err := e.exclusions(ctx, &user)
	if err != nil {
		return core.Hub{}, false
	}
	var section core.MediaType
	switch {
	case strings.HasPrefix(id, "movie."):
		section = core.TypeMovie
	case strings.HasPrefix(id, "tv."):
		section = core.TypeShow
	}
	if section != "" && hc.SectionID == 0 {
		hc.SectionID = e.firstSectionID(ctx, section)
	}
	pl := e.planFor(ctx, user.ID, e.sectionFor(section, hc))
	var selected *userModel
	if strings.EqualFold(hc.Product, "Vela") && user.ID > 0 {
		selected = e.velaModelFor(&user, hc.Now, exclusionSig)
	}
	owner, _ := e.ownerRows(ctx, &user, hc, section, pl, false, selected)
	e.mu.Lock()
	m := e.models[user.ID]
	gm := e.models[genericID]
	e.mu.Unlock()
	models := []*userModel{}
	if m != nil {
		models = append(models, m)
	}
	if gm != nil && gm != m {
		models = append(models, gm)
	}
	if len(models) == 0 {
		if fm := e.modelFor(ctx, &user, false); fm != nil {
			models = append(models, fm)
		}
	}
	day := dayOf(hc.Now, e.loc)
	intent, _ := e.intentFor(user.ID, hc.Now)
	tune := resolveTuning(pl)
	allowed := e.allowedFor(&user)
	for _, mod := range models {
		a := &assembly{visit: int64(day), plan: pl, model: mod, user: user, hc: hc, section: section, limit: limit,
			owner:   append(append([]*candRow{}, owner...), e.pageRows(ctx, pl, mod, owner, &user, section)...),
			allowed: allowed, excluded: excluded, day: day, intent: intent, tune: &tune,
			metadataRows: func(kind string) bool { return e.metadataRowAvailable(kind, section) }}
		cands := append(append([]*candRow{}, mod.rows...), a.owner...)
		for _, c := range cands {
			if a.hubID(c) != id {
				continue
			}
			rule := pl.match(core.HomeRow{HubID: id, Kind: c.kind})
			if rule == nil || !rule.active(user.ID, hc) {
				continue
			}
			a.hidden = e.hubHiddenTitles(ctx, &user, c)
			items := a.contextItems(c)
			if len(items) == 0 {
				continue
			}
			if section != "" && hc.SectionID > 0 && e.opts.LibraryMembers != nil {
				keys := make([]core.RatingKey, len(items))
				for i, it := range items {
					keys[i] = it.t.Key
				}
				members, _, scoped, err := e.opts.LibraryMembers(ctx, core.LibraryID(hc.SectionID), keys)
				if err != nil {
					return core.Hub{}, false
				}
				if scoped {
					filtered := items[:0]
					for _, it := range items {
						if members[it.t.Key] {
							filtered = append(filtered, it)
						}
					}
					items = filtered
					if len(items) == 0 {
						continue
					}
				}
			}
			limitN := a.rowCap(c)
			if cs, ok := e.opts.Collections.(etherCollections); ok && ctx.Value(rawEtherRowsKey{}) == nil {
				if spec := e.editedEtherSpec(ctx, cs, pl, core.HomeRow{HubID: id, Kind: c.kind}); spec != nil {
					items = e.filterEtherCandidates(ctx, spec, &user, hc, items)
					a.etherSpecs = map[string]*core.CollectionSpec{id: spec}
					if spec.Limit > 0 {
						limitN = min(limit, spec.Limit)
					}
				}
			}
			more := len(items) > limitN
			if more {
				items = items[:limitN]
			}
			hr := a.homeRow(&rankedRow{c: c, items: items, hubID: id}, items, more)
			return hr.Hub, len(hr.Items) > 0
		}
	}
	return core.Hub{}, false
}

// AvailabilityRows returns the definitions for the viewer's Home, including
// unsaved preview edits and any legacy combined row split by the plan.
func (e *Engine) AvailabilityRows(ctx context.Context, viewer *core.User) []core.Row {
	pl := e.planFor(core.WithCatalogViewer(ctx, viewer), userID(viewer), surfHome)
	var rows []core.Row
	for _, rule := range pl.rules {
		if isAvailabilityKind(rule.Source) && rule.Gate != "audience" {
			rows = append(rows, *rule.row)
		}
	}
	return rows
}

// WatchlistRows returns the Home definitions that can bind this viewer's watchlist.
func (e *Engine) WatchlistRows(ctx context.Context, viewer *core.User) []core.Row {
	pl := e.planFor(core.WithCatalogViewer(ctx, viewer), userID(viewer), surfHome)
	var rows []core.Row
	for _, rule := range pl.rules {
		if rule.Source == KindWatchlist && rule.Gate != "audience" && rule.row != nil {
			rows = append(rows, *rule.row)
		}
	}
	return rows
}

// hubHiddenTitles applies availability and the viewer policy to the full
// fallback row before contextItems ranks and limits it.
func (e *Engine) hubHiddenTitles(ctx context.Context, viewer *core.User, row *candRow) map[core.RatingKey]bool {
	if e.opts.FilterAvailable == nil && e.opts.Allowed == nil {
		return nil
	}
	var pool []core.Title
	for _, item := range row.items {
		pool = append(pool, item.t)
	}
	for _, items := range row.typed {
		for _, item := range items {
			pool = append(pool, item.t)
		}
	}
	var available map[core.RatingKey]bool
	if e.opts.FilterAvailable != nil {
		available = homefilter.Allowed(ctx, pool, e.opts.FilterAvailable)
	}
	hidden := make(map[core.RatingKey]bool)
	for i := range pool {
		t := &pool[i]
		if (e.opts.FilterAvailable != nil && !available[t.Key]) || (e.opts.Allowed != nil && !e.opts.Allowed(viewer, t)) {
			hidden[t.Key] = true
		}
	}
	return hidden
}

// tvDiscoveryHubs loads only the rows configured on this exact TV library tab.
func (e *Engine) tvDiscoveryHubs(ctx context.Context, user *core.User, media core.MediaType, hc core.HubContext, limit int) []core.Hub {
	if e.opts.TVDiscoveryRows == nil || media != core.TypeShow || hc.HomeScoped || hc.SectionID <= 0 {
		return nil
	}
	pl := e.planFor(ctx, userID(user), e.sectionFor(media, hc))
	var rows []core.Row
	for _, rule := range pl.rules {
		if tvLibrarySource(rule.Source) && rule.row != nil {
			if _, reason := rule.hiddenReason(userID(user), hc); reason == "" {
				rows = append(rows, *rule.row)
			}
		}
	}
	if len(rows) == 0 {
		return nil
	}
	if limit <= 0 {
		limit = libraryCardWindow
	}
	return e.opts.TVDiscoveryRows(ctx, user, hc, limit, rows)
}
