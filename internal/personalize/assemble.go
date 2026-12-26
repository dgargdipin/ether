package personalize

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// assembly turns a precomputed userModel into the rows one request
// receives. It is pure: same inputs, same rows. Everything time-dependent
// (rotation, exploration) is seeded by the local date.
type assembly struct {
	visit       int64 // stable sample for the viewer, page and time bucket
	observe     core.RowPreviewObserver
	hidden      map[core.RatingKey]bool
	excluded    excludedTitles
	previous    []presentedRow // currently browsed positions; never bypass eligibility
	model       *userModel
	owner       []*candRow // owner collection rows for this context
	cw          []candItem // live Continue Watching items (Home only)
	user        core.User  // the requesting viewer
	hc          core.HubContext
	section     core.MediaType // "" = Home or mixed library (when hc.SectionID > 0)
	limit       int            // items per row during the draft
	outputLimit int            // library card window requested by the caller
	plan        *pagePlan      // the page, resolved for this viewer
	global      map[string]arm // server-wide evidence by prior kind
	arms        map[string]arm // this viewer's evidence by kind
	allowed     func(core.MediaType) bool
	maxRows     int
	explore     float64
	day         int
	intent      *intentSnapshot // live session intent (#32); nil = none

	metadataRows func(string) bool
	etherSpecs   map[string]*core.CollectionSpec
	etherFilter  func(*core.CollectionSpec, []candItem) []candItem

	// Surfaces, dials and cross-surface dedupe (surfaces.go, tuning.go,
	// homelead.go).
	tune *tuning // the page's resolved dials; nil = defaults
	// pageLen bounds the legacy automatic layout
	// (0 = unknown: every selected row drafts titles as equals).
	pageLen int
	// lead is what the viewer's Home leads with (library pages with
	// DedupeHome); nil = no dedupe.
	lead    *homeLead
	weights map[*candRow]float64 // surface prior weight of admitted rows
	demoted map[*candRow]bool    // rows kept despite repeating the Home
	// held collects, per row, the Home lead titles kept off it that it
	// would have shown (homeDeduped).
	held        map[*candRow][]core.RatingKey
	homeDeduped int
	rk          *rankPass // learned ranker (ranker.go); nil = hand-tuned only
	minRow      int       // fewest titles an engine row may show (Options.MinRowItems)
}

func (a *assembly) inLibrary() bool {
	return a.section != "" || a.hc.SectionID > 0
}

// rankedRow is a candidate row during assembly.
type rankedRow struct {
	c            *candRow
	items        []candItem
	hubID        string
	score        float64
	d            decision
	strength     float64
	coldSlot     bool
	slotFallback bool
}

// mmrLambda trades relevance against redundancy inside a row.
const mmrLambda = 0.75

// maxOwnerRows caps owner collection rows on one screen.
const maxOwnerRows = 4

// A library chooses its shelves at the same card window for every client.
// The caller's count only changes how many cards those shelves return.
const libraryCardWindow = 12

func (a *assembly) run() []core.HomeRow {
	var rows []*rankedRow
	cands := append([]*candRow{}, a.model.rows...)
	cands = append(cands, a.owner...)
	// New viewers get the curated cold-start rows (Top 10 today, genre
	// showcases) and acclaimed section rows on Home: there is little
	// personal to put there yet.
	newViewer := a.newViewer()
	a.weights = map[*candRow]float64{}
	a.demoted = map[*candRow]bool{}
	a.held = map[*candRow][]core.RatingKey{}
	for _, c := range cands {
		hubID := a.hubID(c)
		if a.plan != nil && a.plan.seasonalOnly != "" &&
			c.kind == KindCollectionPrefix+a.plan.seasonalOnly && !core.ValidRowID(c.id) {
			continue // the collection is an input to the Seasonal slot only
		}
		identity := core.HomeRow{HubID: hubID, Kind: c.kind}
		slot := a.plan != nil && a.plan.page.ListOrder && a.plan.match(identity) == nil
		if slot && !a.plan.canFillSuggestion(identity, a.user.ID, a.hc) {
			continue
		}
		if c.coldOnly && !newViewer && !a.ownerPlaced(c, hubID) && !a.ownerAlways(c, hubID) {
			continue
		}
		if !a.dedupeExempt(c) && !smallPersonalRow(c.kind) && a.inLibrary() && a.lead != nil && a.lead.rows[c.id] && infoFor(c.kind).dynamic && !a.ownerPlaced(c, hubID) && !a.ownerAlways(c, hubID) {
			continue // the Home already shows this very row (same seed)
		}
		w, ok := a.admit(c, hubID, newViewer)
		coldSlot := slot && !a.inLibrary() && newViewer &&
			(!isPersonalKind(c.kind) || hasColdStartFill(c.kind))
		// A new viewer can use catalog rows normally offered on another
		// tab when the usual Home suggestions run out.
		if !ok && !(coldSlot && len(infoFor(c.kind).surfaces) > 0 && fitsSurface(c.kind, surfHome)) {
			continue
		}
		if !ok {
			w = 1
		}
		a.weights[c] = w
		if c.kind == KindContinue {
			if a.inLibrary() {
				continue
			}
			live := *c
			live.items = a.cw
			c = &live
			a.weights[c] = w
		}
		items := a.contextItems(c)
		if sp := a.etherSpecs[hubID]; sp != nil {
			items = a.etherFilter(sp, items)
			copy := *c
			copy.minItems = 1
			copy.keepOrder = sp.Sort != "source" || c.keepOrder
			if sp.Limit > 0 {
				copy.maxItems = sp.Limit
			}
			a.weights[&copy] = w
			c = &copy
		}
		if len(items) == 0 && c.kind != KindContinue {
			continue
		}
		rr := &rankedRow{c: c, items: items, hubID: hubID, coldSlot: coldSlot, d: decision{repeats: true}}
		// Retaining a sparse shelf must not promote it ahead of full shelves.
		rr.slotFallback = coldSlot && (!ok || len(items) < a.editorialMinimum(rr))
		if p := a.plan.match(core.HomeRow{HubID: rr.hubID, Kind: c.kind}); p != nil {
			rr.d.hidden = !p.active(a.user.ID, a.hc)
			rr.d.pinned = !rr.d.hidden && p.Status == "always"
			rr.d.repeats = !p.Look.SkipRepeats
			if p.Slot > 0 {
				rr.d.position = p.Slot - 1
			}
		}
		rr.score, rr.strength = a.rowScore(c, items)
		// Live session intent also reorders rows, not just items.
		rr.score *= a.intent.liftFor(items)
		rows = append(rows, rr)
	}

	var visible, pinned, hidden []*rankedRow
	for _, r := range rows {
		switch {
		case r.d.hidden:
			hidden = append(hidden, r)
		case r.d.pinned:
			pinned = append(pinned, r)
		default:
			visible = append(visible, r)
		}
	}
	sort.SliceStable(visible, func(i, j int) bool {
		if visible[i].score != visible[j].score {
			return visible[i].score > visible[j].score
		}
		return visible[i].hubID < visible[j].hubID
	})
	a.spreadRows(visible) // Variety dial: page-level genre spread
	a.retainRowOrder(visible)
	// Keep discovery defaults in the candidate window before row limits and
	// deduplication. Explicit layout policies still control final placement.
	var headlines []core.HomeRow
	for _, r := range visible {
		if !a.ownerPlaced(r.c, r.hubID) {
			headlines = append(headlines, core.HomeRow{HubID: r.hubID, Kind: r.c.kind, Hub: core.Hub{ItemCount: len(r.items)}})
		}
	}
	defaults := leadDefaults(headlines, nil)
	priority := func(r *rankedRow) int {
		if p := defaults[r.hubID]; p != nil && p.Slot > 0 {
			return p.Slot
		}
		if a.section == core.TypeShow && (r.c.kind == KindUpNext || r.c.kind == KindAiringTaste) {
			return a.maxRows + 1
		}
		return a.maxRows + 2
	}
	sort.SliceStable(visible, func(i, j int) bool {
		if visible[i].slotFallback != visible[j].slotFallback {
			return !visible[i].slotFallback
		}
		return priority(visible[i]) < priority(visible[j])
	})
	var catalogRows []*rankedRow
	for _, row := range visible {
		if row.coldSlot {
			catalogRows = append(catalogRows, row)
		}
	}
	var tooSmall []core.HomeRow
	visible = slices.DeleteFunc(visible, func(r *rankedRow) bool {
		minimum := a.minItemsFor(r)
		if !behaviorForRowSource(r.c.source).requiresMinimum || len(r.items) >= minimum {
			return false
		}
		if len(r.items) > 0 {
			tooSmall = append(tooSmall, a.minimumDiagnostic(r, len(r.items), minimum))
		}
		return true
	})
	out := a.fill(visible, pinned)
	a.countHeld(out)
	out = a.appendColdSlotRows(out, catalogRows)
	out = append(out, tooSmall...)
	for _, r := range hidden {
		items := r.items
		limit := a.limit
		if a.outputLimit > 0 {
			limit = a.itemCap(r.c, a.outputLimit)
		}
		items = items[:min(len(items), limit)]
		hr := a.homeRow(r, items, len(r.items) > len(items))
		hr.Hidden = true
		out = append(out, hr)
	}
	return out
}

// Keep real catalog shelves in reserve for slots the regular draft cannot
// fill. The final layout uses these only after the drafted rows, and still
// applies the page's placement and title deduplication.
func (a *assembly) appendColdSlotRows(rows []core.HomeRow, candidates []*rankedRow) []core.HomeRow {
	if len(candidates) == 0 {
		return rows
	}
	hubs := make(map[string]bool)
	titles := make(map[string]bool)
	for _, row := range rows {
		if !row.Hidden && row.EmptyReason == "" {
			hubs[row.HubID], titles[row.Title] = true, true
		}
	}
	var reserve []core.HomeRow
	recovered := make(map[string]bool)
	for _, candidate := range candidates {
		if hubs[candidate.hubID] || recovered[candidate.hubID] {
			continue
		}
		count := min(a.rowCap(candidate.c), len(candidate.items))
		if topTenRow(candidate.c.kind) && count < 10 {
			continue
		}
		row := a.homeRow(candidate, candidate.items[:count], count < len(candidate.items))
		if titles[row.Title] {
			continue
		}
		titles[row.Title] = true
		recovered[row.HubID] = true
		reserve = append(reserve, row)
	}
	rows = slices.DeleteFunc(rows, func(row core.HomeRow) bool { return recovered[row.HubID] })
	return append(rows, reserve...)
}

// applyRowCaps admits the best remaining rows under the variety caps. When a
// shelf is dropped during drafting, its place is available to another shelf.
func (a *assembly) applyRowCaps(visible, pinned []*rankedRow, excluded map[*rankedRow]bool) []*rankedRow {
	// Per-kind caps (pinned rows count but are never dropped).
	perKind := map[string]int{}
	groups := map[string]bool{}
	owners := 0
	for _, r := range pinned {
		perKind[r.c.kind]++
		if r.c.group != "" {
			groups[r.c.kind+"/"+r.c.group] = true
		}
		if r.c.source == core.RowSourceOwner {
			owners++
		}
	}
	capped := make([]*rankedRow, 0, len(visible))
	for _, r := range visible {
		if excluded[r] {
			continue
		}
		if perKind[r.c.kind] >= a.kindCap(r.c.kind) {
			continue
		}
		if r.c.group != "" {
			if groups[r.c.kind+"/"+r.c.group] {
				continue // one showcase per genre family
			}
			groups[r.c.kind+"/"+r.c.group] = true
		}
		if r.c.source == core.RowSourceOwner && owners >= maxOwnerRows {
			continue
		}
		perKind[r.c.kind]++
		if r.c.source == core.RowSourceOwner {
			owners++
		}
		capped = append(capped, r)
	}
	return capped
}

// anchored rows are defined by their exact titles (a franchise's
// remaining films, the next episodes, an owner's collection, the viewer's
// own watchlist): they keep their titles and similarity-driven rows give
// way.
// minRowItems keeps discovery shelves full on wide desktop and TV layouts.
// Sparse candidates are omitted and their titles redrafted into fuller rows.
const minRowItems = 12

// Progress rows remain useful with a single title.
func smallPersonalRow(kind string) bool {
	switch kind {
	case KindContinue, KindUpNext, KindNewSeasons, KindFinishShow, KindFavorites, KindAiringTaste:
		return true
	default:
		return false
	}
}

func (a *assembly) editorialMinimum(r *rankedRow) int {
	minimum := r.c.minItems
	// A top-rated movie genre is a full shelf at its own five-title minimum.
	movieGenre := a.section == core.TypeMovie && r.c.kind == KindTopGenre
	if smallPersonalRow(r.c.kind) {
		minimum = 1
	} else if !movieGenre && !r.slotFallback && a.etherSpecs[r.hubID] == nil && r.c.source != core.RowSourceOwner && !a.ownerPlaced(r.c, r.hubID) {
		floor := a.minRow
		if cap := a.rowCap(r.c); floor > cap {
			floor = cap
		}
		minimum = max(minimum, floor)
	}
	if pinnedCollection(r) {
		minimum = min(minimum, len(r.items))
	} else if r.d.pinned && minimum > 1 {
		minimum = 1
	}
	// A client's card window can be smaller than the candidate's
	// editorial minimum. A full window is still a useful shelf.
	if cap := a.rowCap(r.c); minimum > cap {
		minimum = cap
	}
	return minimum
}

func (a *assembly) minItemsFor(r *rankedRow) int {
	minimum := a.editorialMinimum(r)
	// A shelf already shown in the active browsing presentation
	// with a smaller card window (e.g. /hubs/promoted followed by
	// /hubs/items with count=50) must not be dropped when higher
	// rows expand to a wider window.
	if prev := a.previousCount(r.hubID); prev > 0 && minimum > prev {
		minimum = prev
	}
	return minimum
}

func pinnedCollection(r *rankedRow) bool {
	return r.d.pinned && strings.HasPrefix(r.c.kind, KindCollectionPrefix)
}

func anchored(c *candRow) bool { return c.keepOrder && c.kind != KindContinue }

// draftsFirst reports rows that take their titles before the round-robin:
// anchored rows, and the top picks that open the page (toppicks.go), so the
// page's best titles lead a fresh draft. An active presentation first keeps
// still-eligible cards in the shelves where the viewer already saw them.
func draftsFirst(c *candRow) bool {
	return anchored(c) || c.kind == KindTop10 || c.kind == KindTop10Today
}

// Keep the same cards during a browsing visit even when session intent
// changes the personalized ranking. Exempt rows may retain overlapping cards.
func (a *assembly) retainCardOrder(r *rankedRow) []candItem {
	for _, previous := range a.previous {
		if previous.id != r.hubID {
			continue
		}
		positions := make(map[core.RatingKey]int, len(previous.keys))
		for i, key := range previous.keys {
			positions[key] = i + 1
		}
		items := slices.Clone(r.items)
		sort.SliceStable(items, func(i, j int) bool {
			p, q := positions[items[i].t.Key], positions[items[j].t.Key]
			return p != 0 && (q == 0 || p < q)
		})
		return items
	}
	return r.items
}

func (a *assembly) dedupeExempt(c *candRow) bool {
	switch c.kind {
	case KindTop10Today, KindTop10, KindContinue, KindUpNext, KindFinishShow, KindFavorites:
		return true
	}
	if p := a.plan.match(core.HomeRow{HubID: a.hubID(c), Kind: c.kind}); p != nil && p.Look.Numbered != nil {
		return *p.Look.Numbered
	}
	return c.hub != nil && c.hub.RankedTop10
}

// fill picks each row's items. Rows that allow repeats keep their
// titles and can claim them ahead of later rows that opt into deduplication.
// Rows that skip repeats draft in these stages:
//
//  1. The front end's own rows keep their items.
//  2. Anchored rows keep their titles (the first anchored row wins a
//     title they share).
//  3. The other rows draft the remaining titles in turns, in display
//     order: each round, every row takes its best title nobody has taken.
//     Higher rows pick first, but no row is starved by a greedy one above
//     it (Top 10 cannot swallow every Because-you-watched title).
//
// Only rows that will render (survivors: the same layout
// pass the front end runs, arrangeLayout) claim titles in steps 2–3; rows
// the page will cut draft afterwards from what is left, so a row nobody
// sees never takes a title from one they do.
//
// Surviving rows left with fewer than their minimum are dropped and the
// draft is rerun without them, so their titles go back to the others and
// the next row moves up. Pinned collections can repeat titles to reach their
// minimum. Other pinned rows can reclaim one title to avoid going empty.
// Legacy pages can also limit the pool of automatically selected rows.
func (a *assembly) fill(visible, pinned []*rankedRow) []core.HomeRow {
	excluded := map[*rankedRow]bool{}
	reserved := map[*rankedRow]core.RatingKey{}
	maxAttempts := (len(visible)+len(pinned))*2 + 8
	order := func() []*rankedRow {
		capped := a.applyRowCaps(visible, pinned, excluded)
		return placePinned(capped, pinned, func(r *rankedRow) int { return r.d.position })
	}
	ordered := order()
	var duplicates []*rankedRow
	var tooSmall []core.HomeRow
	for attempt := 0; ; attempt++ {
		var sel []*rankedRow
		counted := 0
		for _, r := range ordered {
			if excluded[r] {
				continue
			}
			if behaviorForRowSource(r.c.source).countsInBudget {
				if a.maxRows > 0 && counted >= a.maxRows && !r.d.pinned && (a.plan == nil || !a.plan.page.ListOrder) {
					continue
				}
				counted++
			}
			sel = append(sel, r)
		}
		head := a.survivors(sel)
		picked := make(map[*rankedRow][]candItem, len(sel))
		claimed := map[core.RatingKey]bool{}
		for _, r := range sel {
			if behaviorForRowSource(r.c.source).claimsFirst {
				items := r.items
				if n := a.rowCap(r.c); len(items) > n {
					items = items[:n]
				}
				picked[r] = items
				for _, it := range items {
					claimed[it.t.Key] = true
				}
			}
		}
		// Resume rows, ranked charts and favorites keep their full order
		// even when another visible row already contains the same titles.
		for _, r := range sel {
			if !a.dedupeExempt(r.c) || behaviorForRowSource(r.c.source).claimsFirst {
				continue
			}
			items := r.items
			if !r.c.keepOrder {
				items = a.retainCardOrder(r)
			}
			for _, it := range items {
				if len(picked[r]) >= a.rowCap(r.c) {
					break
				}
				picked[r] = append(picked[r], it)
				claimed[it.t.Key] = true
			}
		}
		// Rows that allow repeats claim their titles ahead of later rows
		// that skip repeats.
		for _, r := range sel {
			if !r.d.repeats || a.dedupeExempt(r.c) || behaviorForRowSource(r.c.source).claimsFirst {
				continue
			}
			items := r.items
			if r.c.source == core.RowSourceEngine && !r.c.keepOrder {
				items = a.retainCardOrder(r)
			}
			if n := a.rowCap(r.c); len(items) > n {
				items = items[:n]
			}
			picked[r] = items
		}
		wholeClaims, rowOrder := a.wholeRowClaims(sel, picked, head)
		wholeAbove := func(r *rankedRow, key core.RatingKey) bool {
			pos := wholeClaims[key]
			return pos > 0 && pos < rowOrder[r]
		}
		blocked := func(r *rankedRow, key core.RatingKey) bool {
			return claimed[key] || wholeAbove(r, key)
		}
		// Pinned ("always") rows rescued from dedupe starvation claim their
		// reserved title before greedy/round-robin rows draft.
		for _, r := range sel {
			key, ok := reserved[r]
			if !ok || !r.d.pinned || len(picked[r]) >= a.rowCap(r.c) {
				continue
			}
			for _, it := range r.items {
				if it.t.Key == key && !blocked(r, key) {
					claimed[key] = true
					picked[r] = append(picked[r], it)
					break
				}
			}
		}
		draftOrder := append([]*rankedRow(nil), sel...)
		sort.SliceStable(draftOrder, func(i, j int) bool { return anchored(draftOrder[i].c) && !anchored(draftOrder[j].c) })
		// Draft the usual visible rows, then visible fallback rows, then
		// the candidates the final layout might need if a producer is absent.
		for phase := range 3 {
			inPhase := func(r *rankedRow) bool {
				switch {
				case head == nil:
					return phase == 0
				case head[r] == 0:
					return phase == 2
				case r.slotFallback:
					return phase == 1
				default:
					return phase == 0
				}
			}
			// Ordered utility/collection rows retain their live order and priority.
			if len(a.previous) > 0 {
				for _, r := range sel {
					if a.dedupeExempt(r.c) || r.d.repeats || !behaviorForRowSource(r.c.source).participatesInDraft || (r.c.source == core.RowSourceEngine && !r.c.keepOrder) || !draftsFirst(r.c) || !inPhase(r) {
						continue
					}
					for _, it := range r.items {
						if len(picked[r]) >= a.rowCap(r.c) {
							break
						}
						if !blocked(r, it.t.Key) {
							claimed[it.t.Key] = true
							picked[r] = append(picked[r], it)
						}
					}
				}
				a.retainItems(sel, picked, claimed, blocked, inPhase)
			}
			for _, r := range draftOrder {
				if a.dedupeExempt(r.c) || r.d.repeats || !behaviorForRowSource(r.c.source).participatesInDraft || !draftsFirst(r.c) || !inPhase(r) {
					continue
				}
				for _, it := range r.items {
					if len(picked[r]) >= a.rowCap(r.c) {
						break
					}
					if !blocked(r, it.t.Key) {
						claimed[it.t.Key] = true
						picked[r] = append(picked[r], it)
					}
				}
			}
			cursor := make(map[*rankedRow]int, len(sel))
			for progress := true; progress; {
				progress = false
				for _, r := range sel {
					if r.d.repeats || !behaviorForRowSource(r.c.source).participatesInDraft || draftsFirst(r.c) || !inPhase(r) || len(picked[r]) >= a.rowCap(r.c) {
						continue
					}
					for cursor[r] < len(r.items) {
						it := r.items[cursor[r]]
						cursor[r]++
						if blocked(r, it.t.Key) {
							continue
						}
						claimed[it.t.Key] = true
						picked[r] = append(picked[r], it)
						progress = true
						break
					}
				}
			}
			if head == nil {
				break
			}
		}
		if attempt < maxAttempts {
			claimedBy := map[core.RatingKey]*rankedRow{}
			for _, r := range sel {
				if r.d.repeats {
					continue // its titles stay available to every other row
				}
				for _, it := range picked[r] {
					if claimedBy[it.t.Key] == nil {
						claimedBy[it.t.Key] = r
					}
				}
			}
			rescued := false
			for _, r := range sel {
				if !r.d.pinned || pinnedCollection(r) || len(picked[r]) > 0 || len(r.items) == 0 || (head != nil && head[r] == 0) {
					continue
				}
				if _, already := reserved[r]; already {
					continue
				}
				var pickKey core.RatingKey
				var found bool
				for _, it := range r.items {
					owner := claimedBy[it.t.Key]
					if owner != nil && !owner.d.pinned && !behaviorForRowSource(owner.c.source).claimsFirst && !a.dedupeExempt(owner.c) {
						pickKey, found = it.t.Key, true
						break
					}
				}
				if !found {
					for _, it := range r.items {
						owner := claimedBy[it.t.Key]
						if owner != nil && owner != r && owner.d.pinned && len(picked[owner]) > 1 && !behaviorForRowSource(owner.c.source).claimsFirst && !a.dedupeExempt(owner.c) {
							pickKey, found = it.t.Key, true
							break
						}
					}
				}
				if found {
					reserved[r] = pickKey
					rescued = true
					break
				}
			}
			if rescued {
				continue
			}
		}
		keptRepeats := make(map[*rankedRow]int)
		for _, r := range sel {
			if head != nil && head[r] == 0 {
				continue
			}
			if pinnedCollection(r) || (a.section == core.TypeShow && smallPersonalRow(r.c.kind)) {
				if n := restoreDraftMinimum(r, picked, a.minItemsFor(r)); n > 0 && pinnedCollection(r) {
					keptRepeats[r] = n
				}
			}
		}
		for _, r := range sel {
			if r.d.pinned && len(picked[r]) == 0 && len(r.items) > 0 && (head == nil || head[r] > 0) {
				for _, item := range r.items {
					if !wholeAbove(r, item.t.Key) {
						picked[r] = []candItem{item}
						break
					}
				}
			}
		}
		short := map[*rankedRow]bool{}
		var drop *rankedRow
		for _, r := range sel {
			if !behaviorForRowSource(r.c.source).requiresMinimum {
				continue
			}
			min := a.minItemsFor(r)
			if n := len(picked[r]); n == 0 || n < min {
				short[r] = true
				if head == nil || head[r] > 0 {
					drop = r // the lowest-placed surviving row too thin to show
				}
			}
		}
		// Drop one thin row at a time, lowest first, and redraft: its titles
		// go back to the rows above, which may then be full enough to stay.
		if drop != nil && attempt < maxAttempts {
			excluded[drop] = true
			if len(picked[drop]) == 0 && len(drop.items) > 0 {
				duplicates = append(duplicates, drop)
			} else if count := len(picked[drop]); count > 0 {
				tooSmall = append(tooSmall, a.minimumDiagnostic(drop, count, a.minItemsFor(drop)))
			}
			ordered = order()
			continue
		}
		kept := slices.DeleteFunc(sel, func(r *rankedRow) bool {
			return behaviorForRowSource(r.c.source).requiresMinimum && (len(picked[r]) == 0 || short[r])
		})
		if a.outputLimit > a.limit {
			a.extendLibraryCards(kept, picked, head)
		}
		if a.observe != nil {
			a.observeDraftSkips(kept, duplicates, picked, head)
		}
		out := make([]core.HomeRow, 0, len(kept))
		for _, r := range kept {
			items := picked[r]
			row := a.homeRow(r, items, len(r.items) > len(items))
			if a.plan != nil && a.plan.page.ListOrder && !a.dedupeExempt(r.c) &&
				a.etherSpecs[r.hubID] == nil && supportsPosterBackfill(row) && len(r.items) > len(items) {
				used := make(map[core.RatingKey]bool, len(items))
				for _, item := range items {
					used[item.t.Key] = true
				}
				for _, item := range r.items {
					if !used[item.t.Key] {
						row.Hub.Backfill = append(row.Hub.Backfill, item.t)
					}
				}
			}
			row.KeptRepeats = keptRepeats[r]
			out = append(out, row)
		}
		return append(a.describeDuplicates(out, duplicates), tooSmall...)
	}
}

// restoreDraftMinimum fills a deduped row back to its floor in source order.
func restoreDraftMinimum(row *rankedRow, picked map[*rankedRow][]candItem, minimum int) int {
	need := minimum - len(picked[row])
	if need <= 0 {
		return 0
	}
	kept := make(map[core.RatingKey]bool, minimum)
	for _, item := range picked[row] {
		kept[item.t.Key] = true
	}
	restored := 0
	items := make([]candItem, 0, minimum)
	for _, item := range row.items {
		if kept[item.t.Key] {
			items = append(items, item)
		} else if restored < need {
			items = append(items, item)
			kept[item.t.Key] = true
			restored++
		}
	}
	picked[row] = items
	return restored
}

func (a *assembly) minimumDiagnostic(r *rankedRow, count, minimum int) core.HomeRow {
	row := a.homeRow(r, nil, false)
	setMinimumDiagnostic(&row, count, minimum)
	return row
}

func setMinimumDiagnostic(row *core.HomeRow, count, minimum int) {
	row.Hidden, row.HiddenCode, row.EmptyReason = true, "minimum-size", "minimum-size"
	row.EmptyCount, row.MinimumCount = count, minimum
	row.HiddenReason = fmt.Sprintf("Only %d titles. Ether shows rows with %d or more here. Give this row a fixed spot to show it.", count, minimum)
}

var duplicateRowReason = extend.T("These titles already show in other rows").Source

// describeDuplicates preserves the cause of a fully drafted-away shelf.
func (a *assembly) describeDuplicates(out []core.HomeRow, duplicates []*rankedRow) []core.HomeRow {
	if a.plan == nil || len(duplicates) == 0 {
		return out
	}
	type claim struct {
		id       string
		position int
	}
	claims := map[core.RatingKey]claim{}
	for i, row := range out {
		rule := a.plan.match(row)
		if rule == nil {
			continue
		}
		for _, title := range row.Items {
			if _, seen := claims[title.Key]; !seen {
				claims[title.Key] = claim{rule.RowID, i}
			}
		}
	}
	for _, dropped := range duplicates {
		row := a.homeRow(dropped, nil, false)
		rule := a.plan.match(row)
		if rule == nil {
			continue
		}
		earliest := claim{position: len(out)}
		for _, item := range dropped.items {
			owner, found := claims[item.t.Key]
			if !found {
				earliest.id = ""
				break
			}
			if owner.position < earliest.position {
				earliest = owner
			}
		}
		if earliest.id != "" && earliest.id != rule.RowID {
			row.Hidden, row.HiddenCode, row.HiddenReason = true, "duplicate", duplicateRowReason
			row.DuplicateOf = earliest.id
			out = append(out, row)
		}
	}
	return out
}

// extendLibraryCards fills a larger card window after the draft has locked
// shelf membership and the first cards. Rows cut by layout fill last.
func (a *assembly) extendLibraryCards(rows []*rankedRow, picked map[*rankedRow][]candItem, head map[*rankedRow]int) {
	claimed := make(map[core.RatingKey]bool)
	for _, r := range rows {
		if !r.d.repeats {
			for _, item := range picked[r] {
				claimed[item.t.Key] = true
			}
		}
	}
	whole, order := a.wholeRowClaims(rows, picked, head)
	orderForFill := rows
	if whole != nil {
		orderForFill = slices.Clone(rows)
		sort.SliceStable(orderForFill, func(i, j int) bool { return orderForFill[i].d.repeats && !orderForFill[j].d.repeats })
	}
	for _, phase := range []bool{true, false} {
		for _, r := range orderForFill {
			if head != nil && (head[r] > 0) != phase {
				continue
			}
			i := order[r]
			limit := a.itemCap(r.c, a.outputLimit)
			if len(picked[r]) >= limit {
				continue
			}
			canRepeat := r.d.repeats || a.dedupeExempt(r.c) || behaviorForRowSource(r.c.source).claimsFirst
			onRow := make(map[core.RatingKey]bool, len(picked[r]))
			for _, item := range picked[r] {
				onRow[item.t.Key] = true
			}
			// Keep the displayed prefix while filling a wider request.
			for _, item := range r.items {
				if len(picked[r]) >= limit {
					break
				}
				index, keptWhole := whole[item.t.Key]
				if !onRow[item.t.Key] && (canRepeat || !claimed[item.t.Key] && (!keptWhole || index >= i)) {
					picked[r] = append(picked[r], item)
					onRow[item.t.Key] = true
					if !r.d.repeats {
						claimed[item.t.Key] = true
					} else if whole != nil && (!keptWhole || i < index) {
						whole[item.t.Key] = i
					}
				}
			}
		}
		if head == nil {
			break
		}
	}
}

func (a *assembly) wholeRowClaims(rows []*rankedRow, picked map[*rankedRow][]candItem, positions map[*rankedRow]int) (map[core.RatingKey]int, map[*rankedRow]int) {
	if !slices.ContainsFunc(rows, func(r *rankedRow) bool { return r.d.repeats }) {
		return nil, nil
	}
	claims := make(map[core.RatingKey]int)
	order := make(map[*rankedRow]int, len(rows))
	afterPlaced := a.pageLen
	for _, pos := range positions {
		if pos > afterPlaced {
			afterPlaced = pos
		}
	}
	for i, row := range rows {
		position := i + 1
		if positions != nil {
			position = positions[row]
			if position == 0 {
				position = afterPlaced + i + 1
			}
		}
		order[row] = position
		if !row.d.repeats || positions != nil && positions[row] == 0 {
			continue
		}
		for _, item := range picked[row] {
			if before := claims[item.t.Key]; before == 0 || position < before {
				claims[item.t.Key] = position
			}
		}
	}
	return claims, order
}

// survivors predicts which selected rows the page keeps: the layout pass
// the front end runs (arrangeLayout), over these rows plus the front
// end's own rows above a section's (Continue Watching, Recently Added).
// nil means unknown (every row is a survivor).
func (a *assembly) survivors(sel []*rankedRow) map[*rankedRow]int {
	if a.pageLen <= 0 && (a.plan == nil || !a.plan.page.ListOrder) {
		return nil
	}
	rows := make([]core.HomeRow, 0, len(sel)+2)
	if a.inLibrary() && !a.hc.HomeScoped {
		prefix := sectionPrefix(a.section)
		sid := fmt.Sprint(a.hc.SectionID)
		rows = append(rows,
			core.HomeRow{HubID: prefix + ".inprogress." + sid, Kind: KindContinue, Source: core.RowSourcePlex, Hub: core.Hub{ItemCount: 1}},
			core.HomeRow{HubID: prefix + ".recentlyadded." + sid, Kind: KindRecentlyAdded, Source: core.RowSourcePlex, Hub: core.Hub{ItemCount: 1}})
	}
	byID := make(map[string]*rankedRow, len(sel))
	for _, r := range sel {
		rows = append(rows, core.HomeRow{HubID: r.hubID, Kind: r.c.kind, Source: r.c.source, Hub: core.Hub{ItemCount: len(r.items)}})
		byID[r.hubID] = r
	}
	out := make(map[*rankedRow]int, len(sel))
	for _, hr := range arrangePage(rows, a.plan, a.user.ID, a.hc, a.pageLen) {
		if r := byID[hr.HubID]; r != nil && !hr.Hidden {
			out[r] = hr.Slot
		}
	}
	return out
}

// rowCap is the most items a row shows on this screen.
func (a *assembly) rowCap(c *candRow) int {
	return a.itemCap(c, a.limit)
}

func (a *assembly) itemCap(c *candRow, limit int) int {
	if c.maxItems > 0 {
		return min(c.maxItems, limit)
	}
	return limit
}

// newViewer reports whether the viewer's taste is still too thin for a
// personal Home.
func (a *assembly) newViewer() bool {
	return a.model.taste == nil || a.model.taste.Confidence < coldStartConfidence
}

// coldBoost lifts the curated cold-start rows on a new viewer's Home so
// it leads with Top 10 today, genre showcases and new releases.
func coldBoost(kind string) float64 {
	switch kind {
	case KindTop10Today:
		return 1.8
	case KindShowcase:
		return 1.5
	case KindNewReleases:
		return 1.6
	}
	return 1
}

// typeOK reports whether an item belongs on this screen.
func (a *assembly) typeOK(t *core.Title, libraryScoped bool) bool {
	switch a.section {
	case core.TypeMovie:
		if t.Type != core.TypeMovie {
			return false
		}
	case core.TypeShow:
		if t.Type != core.TypeShow && t.Type != core.TypeSeason && t.Type != core.TypeEpisode {
			return false
		}
	}
	if a.allowed != nil && !libraryScoped {
		typ := t.Type
		if typ == core.TypeSeason || typ == core.TypeEpisode {
			typ = core.TypeShow
		}
		if !a.allowed(typ) {
			return false
		}
	}
	return contentrating.Allowed(t.ContentRating, a.user.MaxContentRating)
}

// contextItems filters a row's items for this screen and viewer, scores
// them for the context and orders them (MMR-diversified unless the row's
// order is meaningful).
func (a *assembly) contextItems(c *candRow) []candItem {
	if a.metadataRows != nil && !a.metadataRows(c.kind) {
		return nil
	}
	if c.relaxed != nil && a.ownerAlways(c, a.hubID(c)) {
		// The owner placed this row: the language gate re-ranks it, never
		// empties it.
		relaxed := *c
		relaxed.items, relaxed.typed, relaxed.relaxed, relaxed.relaxedTyped = c.relaxed, c.relaxedTyped, nil, nil
		c = &relaxed
	}
	target := a.model.taste.targetMinutes(a.hc)
	src := c.items
	if l, ok := c.typed[a.section]; ok && a.section != "" {
		src = l // type-native list for a Movies / TV Shows page
	}
	if a.section == "" && discoveryPriority(c.kind) < 5 && c.kind != KindContinue && len(c.typed) > 0 {
		// Full type-native pools prevent one type from exhausting the mixed
		// pool before context filtering and the page's deduplication draft.
		src = append(append([]candItem(nil), c.typed[core.TypeMovie]...), c.typed[core.TypeShow]...)
	}
	preferFamily := false
	switch c.kind {
	case KindShortOnTime, KindAcclaimed, KindShowcase:
		level := contentrating.LevelOf(a.user.MaxContentRating)
		preferFamily = level >= contentrating.AllAges && level <= contentrating.Parental
	}
	// Home Recently Added already selected libraries authorized for the
	// viewer, including plugin kinds absent from the video sections map.
	libraryScoped := c.kind == KindRecentlyAdded && a.plan != nil && a.plan.key == core.PageHome
	out := make([]candItem, 0, len(src))
	for _, it := range src {
		if a.hidden[it.t.Key] || !a.typeOK(&it.t, libraryScoped) {
			if a.observe != nil {
				a.observe(a.hubID(c), it.t, "restriction", "")
			}
			continue
		}
		if c.kind != KindContinue && c.kind != KindUpNext && c.kind != KindFavorites && c.source == core.RowSourceEngine && a.excluded.contains(&it.t) {
			continue
		}
		if c.kind == KindShortOnTime && !isShort(&it.t) {
			continue // the context target orders the row (adjust), isShort bounds it
		}
		if !c.keepOrder {
			if preferFamily && anyShared(normGenres(it.t.Genres), []string{"Family", "Animation", "Kids"}) {
				it.base += 0.3
			}
			it.base += a.adjust(c, &it, target)
		}
		out = append(out, it)
	}
	if c.kind == KindContinue {
		out = oneResumePerShow(out)
	}
	if c.keepOrder {
		// Ordered engine rows hold the Home's titles back too (a stalled
		// series the Home's Up Next already offers), but never reorder:
		// one too thin without them stays as it is. Rows a collection
		// defines (a franchise, an owner collection) keep their titles.
		if c.collKey == 0 && c.source == core.RowSourceEngine {
			if kept, _, demoted := a.holdBackHomeLead(c, out); !demoted {
				return kept
			}
		}
		return out
	}
	sortItems(out)
	n := a.limit
	if c.maxItems > 0 && c.maxItems < n {
		n = c.maxItems
	}
	// Movies / TV pages hold back what the Home leads with; a row too thin
	// without those titles keeps them, after its own.
	out, held, demoted := a.holdBackHomeLead(c, out)
	// Diversify the head; the tail is slack for cross-row dedupe.
	eligible := append([]candItem(nil), out...)
	if demoted {
		eligible = append(eligible, held...)
	}
	window := min(len(out), 3*n+6)
	if a.etherSpecs[a.hubID(c)] != nil {
		window = len(out)
	}
	if a.section == "" && discoveryPriority(c.kind) < 5 {
		window = len(out)
	}
	out = mmr(out, window, a.dials().lambda())
	if demoted {
		out = append(out, mmr(held, len(held), a.dials().lambda())...)
	}
	if a.section == "" && discoveryPriority(c.kind) < 5 {
		out = mixDiscoveryTypes(out)
	}
	ranked := out
	if !a.dedupeExempt(c) {
		ranked = a.keepPreviouslyShown(c, eligible, out)
	}
	if len(ranked) < len(eligible) {
		used := make(map[core.RatingKey]bool, len(ranked))
		for _, item := range ranked {
			used[item.t.Key] = true
		}
		for _, item := range eligible {
			if !used[item.t.Key] {
				ranked = append(ranked, item)
			}
		}
	}
	return ranked
}

// adjust is the context-dependent part of an item's score.
func (a *assembly) adjust(c *candRow, it *candItem, target float64) float64 {
	t := &it.t
	adj := 0.0
	// Shown repeatedly without a play: demote so Home never goes stale.
	adj -= 0.12 * a.model.fatigue[t.Key]
	// What this viewer watches in this context (sub-persona mode).
	if gs := normGenres(t.Genres); len(gs) > 0 {
		adj += 0.08 * a.model.taste.ContextGenreLift(a.hc, gs)
	}
	// Runtime fit to the time the viewer has.
	if m := minutes(t); m > 0 && target > 0 {
		fitR := 1.0
		if m > target {
			d := (m - target) / target
			fitR = math.Exp(-2 * d * d)
		}
		switch {
		case c.kind == KindShortOnTime:
			adj += 0.35 * fitR
			// Films or episodes, as this viewer watches in this context.
			share := 2*a.model.taste.movieShareFor(a.hc) - 1
			if t.Type == core.TypeMovie {
				adj += 0.1 * share
			} else {
				adj -= 0.1 * share
			}
		case c.kind == KindTop10:
			adj += 0.08 * fitR
			adj -= 0.04 * a.model.fatigue[t.Key]
		case !a.hc.Weekend && a.hc.Daypart == core.DaypartLate:
			adj += 0.05 * fitR
		}
	}
	// Top 10 for You: a modest freshness term from trend momentum (buzz.go),
	// 0.04 × buzz at the default Freshness, none at 0, double at 1.
	if c.kind == KindTop10 {
		adj += 0.04 * (2 * a.dials().freshness) * a.model.buzz[tasteKey(t.Key)]
	}
	// What the viewer is browsing tonight (session intent, #32): a
	// bounded lift for matching genres/decades/people. Never a vetoed
	// title; restrictions were already applied by typeOK.
	if a.intent.active() && !genreVetoed(a.model.taste, t) {
		adj += a.intent.boostFor(t)
	}
	// Daily rotation: a small, stable-per-day nudge so near-ties reorder.
	adj += 0.06 * (unit(a.user.ID, a.day, t.Key) - 0.5)
	adj += a.tuneItem(it) // owner's page dials (tuning.go)
	// Learned ranker: bounded model blend + exploration (ranker.go).
	adj += a.rankerItem(c, it, adj)
	return adj
}

// rowScore predicts the row's engagement for this viewer and context:
//
//	score = bandit play rate × context multiplier × content strength
//	        × row scale × daily rotation
func (a *assembly) rowScore(c *candRow, items []candItem) (score, strength float64) {
	rng := seeded("row", a.user.ID, a.day, a.visit, a.hc.Bucket(), c.kind)
	rate := a.banditRate(c, rng) // (surface, kind) arm with kind fallback (surfaces.go)

	strength = 0.8
	if c.kind != KindContinue && c.kind != KindUpNext {
		n := min(5, len(items))
		if n > 0 {
			sum := 0.0
			for _, it := range items[:n] {
				sum += 0.7*it.fit + 0.3*it.qual
			}
			strength = clamp(sum/float64(n), 0, 1)
		}
	}
	if c.kind == KindContinue && len(items) == 0 {
		return 0, 0
	}
	mult := editorialBoost(c.kind) * ctxMult(c.kind, a.hc) * a.typeMix(items) * (0.7 + 0.6*strength)
	mult *= a.surfaceMult(c) // surface priors, dials, Home-lead demotion (surfaces.go)
	if a.newViewer() {
		mult *= coldBoost(c.kind)
	} else {
		switch c.kind {
		case KindTop10:
			mult *= 1.35
		case KindBecause:
			mult *= 1.25
		case KindTop10Today:
			mult *= 0.72
		case KindCrowd:
			mult *= 1.2
		case KindCrowdTrending:
			mult *= 1.15
		case KindTrending:
			// Personal trending (KindCrowdTrending, KindTrendingTaste) ranks
			// above the generic feed for viewers the engine knows.
			mult *= 0.8
		}
	}
	// Learned ranker: bounded row multiplier (ranker.go).
	mult *= a.rankerRow(c, items)
	scale := c.scale
	if scale <= 0 {
		scale = 1
	}
	// Rotation between same-kind rows (which Because-you-watched rows show
	// today) and among close rows.
	rot := 1 + 0.16*(unit("rot", a.user.ID, a.day, a.visit, c.id)-0.5)
	return rate * mult * scale * rot, strength
}

// ctxMult adjusts a row kind for the request context.
func ctxMult(kind string, hc core.HubContext) float64 {
	m := 1.0
	weeknight := !hc.Weekend
	switch kind {
	case KindShortOnTime:
		if weeknight {
			m *= 1.3
		}
		if weeknight && hc.Daypart == core.DaypartLate {
			m *= 1.15
		}
		if hc.Weekend && hc.Daypart == core.DaypartEvening {
			m *= 0.55
		}
	case KindComfort:
		if hc.Daypart == core.DaypartLate {
			m *= 1.3
		}
		if hc.Weekend && hc.Daypart == core.DaypartMorning {
			m *= 1.15
		}
	case KindNewThisWeek, KindHiddenGems:
		if hc.Weekend {
			m *= 1.15
		}
	case KindDifferent:
		if hc.Weekend {
			m *= 1.2
		}
		if hc.Daypart == core.DaypartLate {
			m *= 0.8
		}
	case KindTop10:
		if hc.Daypart == core.DaypartEvening {
			m *= 1.1
		}
	case KindUpNext:
		if weeknight && (hc.Daypart == core.DaypartEvening || hc.Daypart == core.DaypartLate) {
			m *= 1.15
		}
	}
	return m
}

// typeMix favours film-heavy rows where this viewer watches films in this
// context, with extra weight for films on weekend evenings and episodes
// on late weeknights.
func (a *assembly) typeMix(items []candItem) float64 {
	n := min(10, len(items))
	if n == 0 {
		return 1
	}
	movies := 0
	for _, it := range items[:n] {
		if it.t.Type == core.TypeMovie {
			movies++
		}
	}
	dm := 2*float64(movies)/float64(n) - 1 // -1 all episodes/shows … +1 all films
	s := a.model.taste.movieShareFor(a.hc)
	m := 1 + 0.2*dm*(2*s-1)
	switch {
	case a.hc.Weekend && a.hc.Daypart == core.DaypartEvening:
		m *= 1 + 0.25*dm
	case !a.hc.Weekend && a.hc.Daypart == core.DaypartLate:
		m *= 1 - 0.1*dm
	}
	return m
}

// hubID is the row's Plex hub identifier on this screen.
func (a *assembly) hubID(c *candRow) string {
	if c.hub != nil && c.hub.ID != "" {
		return c.hub.ID
	}
	if c.kind == KindContinue {
		return "home.continue"
	}
	return sectionPrefix(a.section) + "." + c.id
}

func (a *assembly) homeRow(r *rankedRow, items []candItem, more bool) core.HomeRow {
	c := r.c
	prefix := sectionPrefix(a.section)
	title := c.title
	titleMessage := c.titleMessage
	if st := c.sectionTitles[a.section]; st != "" && a.section != "" {
		title = st
		titleMessage = rowtext.Label(st)
	}
	h := core.Hub{ID: r.hubID, Title: title, TitleMessage: titleMessage, Context: "hub." + prefix + "." + c.context, Style: "shelf", Promoted: true, More: more, Key: c.collKey}
	if c.hub != nil {
		if c.hub.Context != "" {
			h.Context = c.hub.Context
		}
		if c.hub.Style != "" {
			h.Style = c.hub.Style
		}
		if c.hub.Key != 0 {
			h.Key = c.hub.Key
		}
		h.More = h.More || c.hub.More
	}
	// Source limits define the row's membership. A smaller client window
	// can continue up to that limit, but never into the reserve candidates.
	if c.maxItems > 0 && len(items) >= c.maxItems {
		h.More = false
	}
	titles := make([]core.Title, len(items))
	reasons := make(map[core.RatingKey]string, len(items))
	for i, it := range items {
		titles[i] = it.t
		if it.reason != "" {
			reasons[it.t.Key] = it.reason
		}
	}
	h.CollectionEdited = a.etherSpecs[r.hubID] != nil
	h.Items = titles
	h.Type = rowType(titles, a.section)
	return core.HomeRow{
		HubID: r.hubID, Title: title, Kind: c.kind, Reason: c.reason, Score: round3(r.score),
		Pinned: r.d.pinned, Source: c.source, Items: titles, ItemReasons: reasons, Hub: h,
	}
}

// rowType is the hub's item type: the common type of its items, or mixed
// ("") on Home.
func rowType(items []core.Title, section core.MediaType) core.MediaType {
	if len(items) == 0 {
		return section
	}
	t := items[0].Type
	for _, it := range items[1:] {
		if it.Type != t {
			if section != "" {
				return section
			}
			return ""
		}
	}
	return t
}

// ---- MMR ------------------------------------------------------------------

// features are the parts of a title MMR compares.
type features struct {
	genres    map[string]bool
	coll      int64
	directors map[int64]bool
	typ       core.MediaType
}

func featuresOf(t *core.Title) features {
	f := features{genres: map[string]bool{}, coll: t.CollectionID, directors: map[int64]bool{}, typ: t.Type}
	for _, g := range normGenres(t.Genres) {
		f.genres[g] = true
	}
	for _, d := range t.Directors {
		if d.TMDB != 0 {
			f.directors[d.TMDB] = true
		}
	}
	return f
}

// similarity is redundancy between two titles, 0..1: genre overlap
// (Jaccard), same franchise, same director.
func similarity(a, b features) float64 {
	inter := 0
	for g := range a.genres {
		if b.genres[g] {
			inter++
		}
	}
	union := len(a.genres) + len(b.genres) - inter
	s := 0.0
	if union > 0 {
		s = 0.6 * float64(inter) / float64(union)
	}
	if a.coll != 0 && a.coll == b.coll {
		s += 0.5
	}
	for d := range a.directors {
		if b.directors[d] {
			s += 0.25
			break
		}
	}
	return math.Min(s, 1)
}

// mmr reorders the best k items by Maximal Marginal Relevance: each pick
// maximises λ·relevance − (1−λ)·max similarity to the items already
// picked, so a row is not one franchise or one genre wall-to-wall.
// Deterministic: ties break by score, then key.
func mmr(items []candItem, k int, lambda float64) []candItem {
	if k <= 0 || len(items) == 0 {
		return nil
	}
	if k > len(items) {
		k = len(items)
	}
	// Consider a bounded window beyond k so diversity can pull in slightly
	// lower-scored items without scanning everything.
	window := min(len(items), 2*k+10)
	cand := append([]candItem(nil), items[:window]...)
	lo, hi := cand[0].base, cand[0].base
	for _, c := range cand {
		lo, hi = math.Min(lo, c.base), math.Max(hi, c.base)
	}
	// Relevance is normalised over at least half the score scale, so a
	// narrow band of near-equal scores does not turn tiny gaps into
	// decisive ones.
	span := math.Max(hi-lo, 0.5)
	feats := make([]features, len(cand))
	for i := range cand {
		feats[i] = featuresOf(&cand[i].t)
	}
	maxSim := make([]float64, len(cand))
	used := make([]bool, len(cand))
	out := make([]candItem, 0, k)
	for len(out) < k {
		best, bestVal := -1, math.Inf(-1)
		for i := range cand {
			if used[i] {
				continue
			}
			v := lambda*(cand[i].base-lo)/span - (1-lambda)*maxSim[i]
			if best < 0 || v > bestVal || (v == bestVal && (cand[i].base > cand[best].base ||
				(cand[i].base == cand[best].base && cand[i].t.Key < cand[best].t.Key))) {
				best, bestVal = i, v
			}
		}
		if best < 0 {
			break
		}
		used[best] = true
		out = append(out, cand[best])
		for i := range cand {
			if !used[i] {
				if s := similarity(feats[i], feats[best]); s > maxSim[i] {
					maxSim[i] = s
				}
			}
		}
	}
	return out
}

// A useful first screen balances current releases, broad discovery and taste.
// These are priors: engagement and explicit owner placement still take priority.
func editorialBoost(kind string) float64 {
	switch kind {
	case KindNewReleases:
		return 1.8
	case KindCrowdTrending:
		return 1.7
	case KindTrending:
		return 1.65
	case KindPopular:
		return 1.45
	case KindTop10Today, KindTop10:
		return 1.25
	case KindFranchise:
		return .65
	case KindComfort:
		return .8
	}
	return 1
}
