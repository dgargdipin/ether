package personalize

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/homepublish"
	"github.com/braedonsaunders/ether/internal/store"
)

// Owner-facing API (internal/admin: viewers, Home Designer, insights).

// previewWait bounds how long an owner preview waits for a viewer's first
// model build.
const previewWait = 45 * time.Second

// PreviewHome returns exactly what the Plex front end would serve the
// viewer in this context (the same assembly as HomeHubsFor and
// SectionHubsFor), plus the rows the front end adds itself (Continue
// Watching and Recently Added in sections, Recent Playlists on Home),
// marked source "plex". Rows hidden by a layout policy or absent despite an
// "always" policy are included last with Hidden set; Plex never receives them.
//
// section is "" or "home", "library:<id>", or a library section id.
// The daypart and weekend flag are derived from hc.Now in server local
// time (hc.Device is kept as given).
func (e *Engine) PreviewHome(ctx context.Context, user *core.User, hc core.HubContext, sectionArg string, limit int) (*core.HomePreview, error) {
	ctx = core.WithCatalogViewer(ctx, user)
	if user == nil {
		return nil, fmt.Errorf("personalize: no user")
	}
	if e.opts.UserPolicy != nil {
		user = e.opts.UserPolicy(user)
	}
	sid, section, err := e.resolveSection(ctx, sectionArg)
	if err != nil {
		return nil, err
	}
	if hc.Now.IsZero() {
		hc.Now = e.now()
	}
	hc.Now = hc.Now.In(e.loc)
	hc.Daypart, hc.Weekend, hc.SectionID = core.DaypartAt(hc.Now), core.IsWeekend(hc.Now), sid
	inLibrary := section != "" || hc.SectionID > 0
	wctx, cancel := context.WithTimeout(ctx, previewWait)
	defer cancel()
	_, pagePreview := previewKey(ctx)
	p := e.home(wctx, user, hc, section, limit, !pagePreview)
	if limit <= 0 {
		limit = 12
	}
	if !inLibrary {
		for _, hub := range e.CollectionCardHubs(wctx, user, hc, limit) {
			p.Rows = append(p.Rows, core.HomeRow{HubID: hub.ID, Title: hub.Title, Kind: e.kindOfHub(hub.ID), Source: core.RowSourceOwner, Hub: hub})
		}
		// The front end puts Continue Watching first when the engine did
		// not place it, and appends Recent Playlists.
		hasCW := false
		for _, r := range p.Rows {
			if r.Kind == KindContinue {
				hasCW = true
			}
		}
		if !hasCW && e.HomeRowEnabled(ctx, user, hc, "home.continue") {
			items := e.continueItems(ctx, user, limit)
			p.Rows = append([]core.HomeRow{legacyRow("home.continue", "Continue Watching", KindContinue,
				"Titles you're part-way through (Plex's own row).", oneResumePerShow(items))}, p.Rows...)
		}
		if row, ok := e.playlistsRow(ctx, user); ok {
			p.Rows = insertBeforeHidden(p.Rows, row)
		}
	} else {
		p.Rows = append(e.libraryUtilityRows(ctx, user, section, hc, limit, nil), p.Rows...)
		p.Rows = append(p.Rows, rowsFromHubs(e.tvDiscoveryHubs(ctx, user, section, hc, limit))...)

	}
	if e.extraHomeRows != nil {
		p.Rows = append(p.Rows, rowsFromHubs(e.extraHomeRows(ctx, user, hc, sectionName(section), limit))...)
	}
	observe := core.ObserveSkippedRowTitles(ctx)
	emptiedByRestrictions := map[string]bool{}
	if e.opts.Allowed != nil {
		var page []core.Title
		for i := range p.Rows {
			page = append(page, p.Rows[i].Items...)
			page = append(page, p.Rows[i].Hub.Backfill...)
		}
		allowed := e.policyFor(ctx, user, page)
		kept := p.Rows[:0]
		for i := range p.Rows {
			row := p.Rows[i]
			before := len(row.Items)
			items := make([]core.Title, 0, len(row.Items))
			reasons := map[core.RatingKey]string{}
			for _, title := range row.Items {
				if title.Type == "playlist" || allowed(&title) {
					items = append(items, title)
					if reason, ok := row.ItemReasons[title.Key]; ok {
						reasons[title.Key] = reason
					}
				} else if observe != nil {
					observe(row.HubID, title, "restriction", "")
				}
			}
			row.Items = items
			row.Hub.Items = items
			row.Hub.Backfill = slices.DeleteFunc(slices.Clone(row.Hub.Backfill), func(title core.Title) bool {
				return !allowed(&title)
			})
			row.ItemReasons = reasons
			if before > 0 && len(items) == 0 && (inLibrary || row.Kind != KindContinue) && row.Kind != KindPlaylists {
				if row.Kind != "" {
					emptiedByRestrictions[row.Kind] = true
				}
				if row.HubID != "" {
					emptiedByRestrictions[row.HubID] = true
				}
				if !row.Hidden {
					continue
				}
			}
			kept = append(kept, row)
		}
		p.Rows = kept
	}
	def := legacyHomePicks
	if inLibrary {
		def = legacyLibraryPicks
	}
	pl := e.planFor(ctx, user.ID, e.sectionFor(section, hc))
	rows := arrangePageRows(e.applyEtherCollections(ctx, pl, user, hc, slices.Clone(p.Rows)), pl, user.ID, hc, def)
	previewWindow, _ := ctx.Value(previewCardWindowKey{}).(int)
	p.Rows = dedupeComposedRowsWithWindow(rows, observe, true, previewWindow)
	p.Rows = e.appendAbsentPageRows(ctx, p.Rows, pl, user, hc, section, emptiedByRestrictions)
	return &p, nil
}

func isPersonalKind(kind string) bool {
	switch kind {
	case KindFavorites, KindContinue, KindUpNext, KindTop10, KindBecause, KindPerson,
		KindBridge, KindTrendingTaste, KindCrowd, KindCrowdTrending, KindHiddenGems,
		KindNewThisWeek, KindComfort, KindDifferent, KindFranchise, KindLLM,
		KindTraktRecs, KindTraktWatch, KindPlaylists,
		KindTasteCluster, KindEra, KindWorld, KindOccasion, KindAcclaimed, KindTopGenre, KindStudio,
		KindNewSeasons, KindFinishShow, KindStartNew, KindAiringTaste, KindNetwork:
		return true
	}
	return false
}

// hasColdStartFill identifies built-in rows whose selection can adapt to a
// viewer but can also be built from the catalogue alone.
func hasColdStartFill(kind string) bool {
	switch kind {
	case KindAcclaimed, KindTopGenre, KindShowcase, KindTrendingTaste, KindHiddenGems,
		KindNewThisWeek, KindOccasion, KindStartNew, KindBinge, KindLimited,
		KindAiringTaste, KindSticksLanding, KindStandalone:
		return true
	}
	return false
}

// personalBadge reports a row whose titles differ per viewer, for the
// Personal/Shared badge: the personal kinds, plus rows Ether fits to the
// viewer's habits or taste that still serve cold viewers (so they aren't
// gated like isPersonalKind).
func personalBadge(kind string) bool {
	switch kind {
	case KindShortOnTime, KindBinge, KindLimited, KindSticksLanding, KindStandalone:
		return true
	}
	return isPersonalKind(kind)
}

// pageRowIdentity names a page row that isn't on the page, for the
// "Not shown right now" list: its hub id, kind, title and source.
func (e *Engine) pageRowIdentity(r *rule, user *core.User, hc core.HubContext, section core.MediaType, pl *pagePlan, spec *core.CollectionSpec) (hubID, kind, title, source string) {
	// An audience-gated row can coexist with the default hub in a preview.
	if r.Derived || r.Gate == "audience" {
		hubID = sectionPrefix(section) + "." + r.Row
		kind = planRowKind(r.row.Source)
		title = core.FillRowLibraryName(r.Name, r.libraryName)
		if title == "" {
			title = e.pickedSourceTitle(r, user, hc, pl, spec)
		}
		if title == "" {
			title = e.sourceTitle(r.Source)
		}
		return hubID, kind, title, core.RowSourceEngine
	}
	switch {
	case strings.HasPrefix(r.Source, "plugin:"):
		return r.Source, r.Source, e.pickedSourceTitle(r, user, hc, pl, spec), core.RowSourceOwner
	case r.Source == SourceCollection:
		collID := r.row.Source.Param("collection", "")
		kind, hubID, source, title = KindCollectionPrefix+collID, "collection."+collID, core.RowSourceOwner, collID
		if cr, ok := e.cachedOwnerCollection(user, hc, pl, collID); ok {
			if cr.Hub.Title != "" {
				title = cr.Hub.Title
			}
			if cr.Hub.ID != "" {
				hubID = cr.Hub.ID
			}
			return hubID, kind, title, source
		}
		if spec != nil && spec.Name != "" {
			title = spec.Name
		}
		return hubID, kind, title, source
	}
	kind = r.Source
	info := infoFor(kind)
	source, title = info.source, e.sourceTitle(kind)
	switch {
	case kind == KindPlaylists:
		hubID = "home.playlists"
	case kind == KindContinue && section == "" && hc.SectionID <= 0:
		hubID = "home.continue"
	default:
		hubID = sectionPrefix(section) + "." + info.slug
	}
	if name := core.FillRowLibraryName(r.Name, r.libraryName); name != "" {
		title = name
	}
	return hubID, kind, title, source
}

// pickedSourceTitle names a collection or plugin list row by what was
// picked, so a row built for the page isn't listed as "Collection"; ""
// for other sources.
func (e *Engine) pickedSourceTitle(r *rule, user *core.User, hc core.HubContext, pl *pagePlan, spec *core.CollectionSpec) string {
	switch {
	case strings.HasPrefix(r.Source, "plugin:"):
		var cachedTitle string
		if cr, ok := e.cachedOwnerCollection(user, hc, pl, core.PluginListRowID(r.Source, r.row.Source.Params)); ok {
			cachedTitle = cr.Hub.Title
		}
		return e.pluginListTitle(r.Source, cachedTitle)
	case r.Source == SourceCollection:
		collID := r.row.Source.Param("collection", "")
		if cr, ok := e.cachedOwnerCollection(user, hc, pl, collID); ok && cr.Hub.Title != "" {
			return cr.Hub.Title
		}
		if spec != nil {
			return spec.Name
		}
	}
	return ""
}

// collectionSpec reads just the descriptor behind a configured row.
func (e *Engine) collectionSpec(ctx context.Context, id string) *core.CollectionSpec {
	source, ok := e.opts.Collections.(interface {
		GetSpec(context.Context, string) (*core.CollectionSpec, error)
	})
	if !ok || id == "" {
		return nil
	}
	spec, _ := source.GetSpec(ctx, id)
	return spec
}

func (e *Engine) collectionSpecs(ctx context.Context) []core.CollectionSpec {
	source, ok := e.opts.Collections.(core.CollectionSpecSource)
	if !ok {
		return nil
	}
	if light, ok := e.opts.Collections.(lightCollectionSpecSource); ok {
		specs, _ := light.ListSpecsLight(ctx)
		return specs
	}
	specs, _ := source.ListSpecs(ctx)
	return specs
}

// appendAbsentPageRows adds the page's rows that aren't on the page for
// this viewer and moment, hidden, with the strongest reason ("Not shown
// right now" in the designer).
func (e *Engine) appendAbsentPageRows(ctx context.Context, rows []core.HomeRow, pl *pagePlan, user *core.User, hc core.HubContext, section core.MediaType, emptied map[string]bool) []core.HomeRow {
	if user == nil || pl == nil {
		return rows
	}
	present := map[string]bool{}
	for _, r := range rows {
		if r.RowID != "" {
			present[r.RowID] = true
		}
		if p := pl.match(r); p != nil {
			present[p.RowID] = true
		}
	}
	var model *userModel
	modelLoaded := false
	getModel := func() *userModel {
		if !modelLoaded {
			taste, shared := e.pageTasteModel(ctx, user, hc)
			model, _ = withSharedChart(taste, shared)
			modelLoaded = true
		}
		return model
	}
	for _, r := range pl.rules {
		if present[r.RowID] || r.Source == SourceSurface || r.Source == KindFeaturedBanner {
			continue
		}
		var spec *core.CollectionSpec
		if r.Source == SourceCollection {
			spec = e.collectionSpec(ctx, r.row.Source.Param("collection", ""))
		}
		hubID, kind, title, source := e.pageRowIdentity(r, user, hc, section, pl, spec)
		code, reason := e.absentReason(ctx, r, hubID, kind, user, hc, section, pl, spec, emptied, getModel)
		rows = append(rows, core.HomeRow{
			HubID: hubID, RowID: r.RowID, Title: title, Kind: kind, Source: source,
			Items: []core.Title{}, Hub: core.Hub{ID: hubID, Title: title},
			Hidden: true, HiddenCode: code, HiddenReason: reason, Reason: reason,
			Layer: r.Layer, Mode: r.Mode, Look: r.Look, Personal: personalBadge(kind), Why: r.why(r.Slot),
		})
	}
	return rows
}

func (e *Engine) absentReason(ctx context.Context, pol *rule, hubID, kind string, user *core.User, hc core.HubContext, section core.MediaType, pl *pagePlan, spec *core.CollectionSpec, emptied map[string]bool, getModel func() *userModel) (code, reason string) {
	if c, why := pol.hiddenReason(user.ID, hc); why != "" {
		return c, why
	}
	surf := sectionName(section)
	if collID := strings.TrimPrefix(kind, KindCollectionPrefix); collID != kind && collID != "" {
		cr, hasCR := e.cachedOwnerCollection(user, hc, pl, collID)
		if spec != nil {
			var targetUser *core.User
			if user != nil && user.ID > 0 {
				targetUser = user
			}
			if spec.OwnerUserID != 0 && (targetUser == nil || targetUser.ID != spec.OwnerUserID) {
				return "collection_not_shared", "Collection is not shared with this viewer"
			}
		}
		if hasCR {
			if len(cr.Hub.Items) > 0 {
				typed := cr.Hub.Items
				if section != "" {
					typed = make([]core.Title, 0, len(cr.Hub.Items))
					for _, it := range cr.Hub.Items {
						if it.Type == section {
							typed = append(typed, it)
						}
					}
					if len(typed) == 0 {
						return "no_matching_titles", "No matching titles for this library"
					}
				}
				libScoped := typed
				if hc.SectionID > 0 && e.opts.LibraryMembers != nil {
					keys := make([]core.RatingKey, len(typed))
					for i, it := range typed {
						keys[i] = it.Key
					}
					if members, _, scoped, err := e.opts.LibraryMembers(ctx, core.LibraryID(hc.SectionID), keys); err == nil && scoped {
						libScoped = make([]core.Title, 0, len(typed))
						for _, it := range typed {
							if members[it.Key] {
								libScoped = append(libScoped, it)
							}
						}
						if len(libScoped) == 0 {
							return "no_matching_titles", "No titles from this collection are in this library"
						}
					}
				}
				allowed := e.allowedFor(user)
				policy := e.policyFor(ctx, user, libScoped)
				restrictedOut := true
				for _, it := range libScoped {
					typ := it.Type
					if typ == core.TypeSeason || typ == core.TypeEpisode {
						typ = core.TypeShow
					}
					if allowed != nil && !allowed(typ) {
						continue
					}
					if user != nil && !contentrating.Allowed(it.ContentRating, user.MaxContentRating) {
						continue
					}
					if policy != nil && !policy(&it) {
						continue
					}
					restrictedOut = false
					break
				}
				if restrictedOut {
					return "filtered_by_restrictions", "No titles allowed for this viewer"
				}
				if e.opts.FilterAvailable != nil && len(e.opts.FilterAvailable(ctx, libScoped)) == 0 {
					return "filtered_by_availability", "No available titles right now"
				}
			}
		}
		if emptied[kind] || emptied[hubID] {
			return "filtered_by_restrictions", "No titles allowed for this viewer"
		}
		if !hasCR && spec != nil {
			if spec.LastBuiltAt == nil && spec.ItemCount == 0 && hasRemoteCollectionSource(spec.Sources) {
				return "collection_building", "Collection has not finished building yet"
			}
			if spec.ItemCount > 0 {
				if user != nil && !user.IsOwner && (user.MaxContentRating != "" || len(user.AllowedLibraries) > 0) {
					return "filtered_by_restrictions", "No titles allowed for this viewer"
				}
				return "no_matching_titles", "No matching titles for this viewer"
			}
		}
		return "collection_empty", "Collection has no titles for this viewer"
	}
	if _, knownKind := kindByName[kind]; knownKind && !fitsSurface(kind, surf) {
		return "wrong_surface", "Not available on this page"
	}
	if emptied[kind] || emptied[hubID] {
		return "filtered_by_restrictions", "No titles allowed for this viewer"
	}
	m := getModel()
	if m != nil && e.opts.FilterAvailable != nil {
		allowed := e.allowedFor(user)
		for _, c := range m.rows {
			if c.kind != kind {
				continue
			}
			var raw []core.Title
			src := c.items
			if section != "" && c.typed != nil {
				if typed, ok := c.typed[section]; ok {
					src = typed
				}
			}
			for _, it := range src {
				if section != "" && baseType(it.t.Type) != section {
					continue
				}
				if allowed != nil && !allowed(it.t.Type) {
					continue
				}
				if !contentrating.Allowed(it.t.ContentRating, user.MaxContentRating) {
					continue
				}
				raw = append(raw, it.t)
			}
			if len(raw) > 0 && len(e.opts.FilterAvailable(ctx, raw)) == 0 {
				return "filtered_by_availability", "No available titles right now"
			}
		}
	}
	if user.ID <= 0 && isPersonalKind(kind) && !hasColdStartFill(kind) {
		return "typical_viewer_personal", "Hidden for Typical viewer: personal row"
	}
	conf := 0.0
	if m != nil && m.taste != nil {
		conf = m.taste.Confidence
	}
	switch {
	case kind == KindTraktRecs || kind == KindTraktWatch:
		return "needs_trakt", "No Trakt titles for this viewer"
	case kind == KindLLM:
		if e.llm == nil {
			return "ai_unavailable", "AI recommendations are not configured"
		}
		if conf < minPersonalConfidence {
			return "needs_watch_history", "Needs more watch history for this viewer"
		}
		return "ai_unavailable", "No AI themed rows ready for this viewer"
	case kind == KindPlaylists:
		return "no_playlists", "Viewer has no playlists"
	case kind == KindFavorites:
		return "no_favorites", "Viewer has no favorites"
	case kind == KindUpNext:
		return "no_in_progress", "No next episodes are ready for this viewer"
	case kind == KindFinishShow:
		return "no_in_progress", "No stalled series in progress for this viewer"
	case kind == KindTop10 && conf < top10Confidence:
		return "needs_watch_history", "Needs more watch history for this viewer"
	case kind == KindDifferent && conf < 0.2:
		return "needs_watch_history", "Needs more watch history for this viewer"
	case isPersonalKind(kind) && !hasColdStartFill(kind) && conf < minPersonalConfidence:
		return "needs_watch_history", "Needs more watch history for this viewer"
	}
	if m != nil {
		for _, c := range m.rows {
			if c.kind != kind {
				continue
			}
			if code, reason, ok := filteredRowReason(c, section, pol.Slot > 0); ok {
				return code, reason
			}
		}
	}
	switch kind {
	case KindAcclaimed, KindShowcase, KindTopGenre:
		return "not_enough_acclaimed", "There are no unwatched titles with high enough ratings for this row."
	}

	return "no_matching_titles", "No matching titles for this viewer"
}

func hasRemoteCollectionSource(sources []core.CollectionSource) bool {
	for _, src := range sources {
		if src.Kind != "" && src.Kind != "catalog" && src.Kind != "titles" && !strings.HasPrefix(src.Kind, etherSourcePrefix) {
			return true
		}
	}
	return false
}

// resolveSection maps a preview section name ("home", "library:<id>", or "<id>")
// to a library section. Section-level "movies" and "shows" names are rejected.
func (e *Engine) resolveSection(ctx context.Context, name string) (int, core.MediaType, error) {
	secs := e.allSections(ctx)
	trimmed := strings.ToLower(strings.TrimSpace(name))
	switch trimmed {
	case "", "home", "foryou", "for-you":
		return 0, "", nil
	}
	if id, ok := parseLibrarySection(trimmed); ok {
		if t, found := secs[id]; found {
			return id, t, nil
		}
		return 0, "", &ValidationError{Problems: []Problem{{"section", "must be home or library:<id>"}}}
	}
	if id, err := strconv.Atoi(trimmed); err == nil && id > 0 {
		if t, ok := secs[id]; ok {
			return id, t, nil
		}
	}
	return 0, "", &ValidationError{Problems: []Problem{{"section", "must be home or library:<id>"}}}
}

func (e *Engine) filterLibraryCandItems(ctx context.Context, sectionID int, items []candItem) []candItem {
	if sectionID <= 0 || len(items) == 0 || e.opts.LibraryMembers == nil {
		return items
	}
	keys := make([]core.RatingKey, len(items))
	for i, it := range items {
		keys[i] = it.t.Key
	}
	members, _, scoped, err := e.opts.LibraryMembers(ctx, core.LibraryID(sectionID), keys)
	if err != nil {
		return nil
	}
	if !scoped {
		return items
	}
	out := make([]candItem, 0, len(items))
	for _, it := range items {
		if members[it.t.Key] {
			out = append(out, it)
		}
	}
	return out
}

// libraryUtilityRows supplies the same catalogue feeds to the console and
// the shared app candidate path.
func (e *Engine) libraryUtilityRows(ctx context.Context, user *core.User, section core.MediaType, hc core.HubContext, limit int, allow func(context.Context, *core.User, *core.Title) bool) []core.HomeRow {
	return e.utilityRowsForPlan(ctx, user, section, hc, limit, allow, nil)
}

// The owner preview includes hidden rows. App requests pass their plan so
// a row that won't be served needs no history, Home or catalogue reads.
func (e *Engine) utilityRowsForPlan(ctx context.Context, user *core.User, section core.MediaType, hc core.HubContext, limit int, allow func(context.Context, *core.User, *core.Title) bool, plan *pagePlan) []core.HomeRow {
	ctx = core.WithCatalogViewer(ctx, user)
	id := hc.SectionID
	prefix := sectionPrefix(section)
	suffix := fmt.Sprint(id)
	active := func(hubID, kind string) bool {
		if plan == nil {
			return true
		}
		// Checked before the row is built: match reads only HubID and Kind
		// for these rows (legacyRow leaves Present empty).
		rule := plan.match(core.HomeRow{HubID: hubID, Kind: kind})
		return rule != nil && rule.active(user.ID, hc)
	}
	var rows []core.HomeRow
	progressID := prefix + ".inprogress." + suffix
	if active(progressID, KindContinue) {
		var progress []candItem
		items := e.continueItems(ctx, user, max(50, limit))
		policyCtx := prepareCandidateItems(ctx, user, items)
		for _, it := range items {
			if (section == "" || (section == core.TypeMovie) == (it.t.Type == core.TypeMovie)) && (allow == nil || allow(policyCtx, user, &it.t)) {
				progress = append(progress, it)
			}
		}
		progress = oneResumePerShow(e.filterLibraryCandItems(ctx, id, progress))
		if len(progress) > 0 {
			rows = append(rows, legacyRow(progressID, "Continue Watching", KindContinue,
				"Titles you're part-way through in this library.", progress[:min(len(progress), limit)]))
		}
	}
	recentID := prefix + ".recentlyadded." + suffix
	if !active(recentID, KindRecentlyAdded) {
		return rows
	}
	pl := e.planFor(ctx, user.ID, e.sectionFor(section, hc))
	skip := e.recentlyAddedHomeKeys(ctx, user, hc, pl)
	recent := e.recentlyAddedForSection(ctx, user, section, id, limit, skip, allow)
	if len(recent) > 0 {
		rows = append(rows, legacyRow(recentID, "Recently Added", KindRecentlyAdded,
			"The newest additions to this library.", recent))
	}
	return rows
}

func legacyRow(hubID, title, kind, reason string, items []candItem) core.HomeRow {
	titles := make([]core.Title, len(items))
	reasons := map[core.RatingKey]string{}
	for i, it := range items {
		titles[i] = it.t
		if it.reason != "" {
			reasons[it.t.Key] = it.reason
		}
	}
	return core.HomeRow{HubID: hubID, Title: title, Kind: kind, Reason: reason, Source: core.RowSourcePlex,
		Items: titles, ItemReasons: reasons, Hub: core.Hub{ID: hubID, Title: title, TitleMessage: rowtext.Label(title), Items: titles}}
}

func insertBeforeHidden(rows []core.HomeRow, row core.HomeRow) []core.HomeRow {
	i := len(rows)
	for i > 0 && rows[i-1].Hidden {
		i--
	}
	rows = append(rows, core.HomeRow{})
	copy(rows[i+1:], rows[i:])
	rows[i] = row
	return rows
}

func (e *Engine) playlistsRow(ctx context.Context, user *core.User) (core.HomeRow, bool) {
	ctx = core.WithCatalogViewer(ctx, user)
	if e.opts.Playlists == nil {
		return core.HomeRow{}, false
	}
	pls, err := e.opts.Playlists.List(ctx, user.ID)
	if err != nil || len(pls) == 0 {
		return core.HomeRow{}, false
	}
	names := make([]string, 0, len(pls))
	for _, p := range pls {
		names = append(names, p.Title)
	}
	sort.Strings(names)
	r := legacyRow("home.playlists", "Recent Playlists", KindPlaylists,
		"The viewer's playlists (Plex's own row): "+strings.Join(names, ", ")+".", nil)
	return r, true
}

func prepareCandidateItems(ctx context.Context, user *core.User, items []candItem) context.Context {
	prepare := core.CandidateTitlePreparation(ctx)
	if prepare == nil {
		return ctx
	}
	titles := make([]core.Title, 0, len(items))
	for _, item := range items {
		titles = append(titles, item.t)
	}
	return prepare(ctx, user, titles)
}

func (e *Engine) recentlyAddedForSection(ctx context.Context, user *core.User, t core.MediaType, sectionID, limit int, skip map[core.RatingKey]bool, allow func(context.Context, *core.User, *core.Title) bool) []candItem {
	ctx = core.WithSearchLocalOnly(core.WithLocalResponse(core.WithCatalogViewer(ctx, user)))
	prefix := limit + len(skip)
	fetchLimit := prefix
	if sectionID > 0 && e.opts.LibraryMembers != nil {
		fetchLimit = max(prefix*4, libraryPoolPageSize)
	}
	var personal []core.Title
	if sectionID > 0 && e.opts.PersonalRecent != nil {
		var err error
		personal, err = e.opts.PersonalRecent(ctx, user, core.LibraryID(sectionID), fetchLimit)
		if err != nil {
			personal = nil
		}
	}
	if allow == nil && len(personal) == 0 && prefix > 0 && e.opts.BrowsePageLibrary != nil {
		// The catalogue already applies the library and rating predicates.
		// Only the known Home overlaps can consume positions in this window.
		fetchLimit = prefix
	}
	var page core.Page
	if t != core.TypeHomeVideo {
		q := core.BrowseQuery{Filter: core.Filter{Type: t, KnownAddedDate: true, MaxContentRating: user.MaxContentRating}, Sort: core.SortAdded, Desc: true, Limit: fetchLimit, NoTotal: true}
		var err error
		if sectionID > 0 && e.opts.BrowsePageLibrary != nil {
			page, err = e.opts.BrowsePageLibrary(ctx, core.LibraryID(sectionID), q)
		} else {
			page, err = e.catalog.Browse(ctx, q)
		}
		if err != nil {
			return nil
		}
	}
	out := make([]candItem, 0, len(page.Items))
	allowed := e.policyFor(ctx, user, page.Items)
	for _, it := range page.Items {
		if titleAllowedByRating(&it, user.MaxContentRating) && (allowed == nil || allowed(&it)) {
			out = append(out, candItem{t: it})
		}
	}
	out = e.filterLibraryCandItems(ctx, sectionID, out)
	if len(personal) > 0 {
		for _, it := range personal {
			out = append(out, candItem{t: it})
		}
		slices.SortStableFunc(out, func(a, b candItem) int { return b.t.AddedAt.Compare(a.t.AddedAt) })
	}
	removedOverlap := false
	policyCtx := prepareCandidateItems(ctx, user, out)
	out = slices.DeleteFunc(out, func(item candItem) bool {
		if allow != nil && !allow(policyCtx, user, &item.t) {
			return true
		}
		if skip[item.t.Key] {
			removedOverlap = true
			return true
		}
		return false
	})
	if removedOverlap && len(out) < min(recentlyAddedMinItems, limit) {
		return nil
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Refresh rebuilds a viewer's model now (and asks the LLM for fresh themed
// rows when it supports invalidation).
func (e *Engine) Refresh(ctx context.Context, user *core.User) error {
	ctx = core.WithCatalogViewer(ctx, user)
	if inv, ok := e.llm.(core.ViewerInvalidator); ok && e.llm != nil && user != nil {
		inv.Invalidate(user.ID)
	}
	e.mu.Lock()
	for k := range e.owner {
		if strings.HasPrefix(k, fmt.Sprint(user.ID)+"|") {
			delete(e.owner, k)
		}
	}
	e.mu.Unlock()
	e.rec.flush(ctx)
	e.invalidateStats()
	if err := e.Rebuild(ctx, user); err != nil {
		return err
	}
	// A taste correction saved just before queues its own background build,
	// and pages show the generic model while it is pending. Wait for it so
	// the refreshed viewer's next page uses their rebuilt model.
	e.mu.Lock()
	pending := e.flights[user.ID]
	e.mu.Unlock()
	if pending != nil {
		select {
		case <-pending.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	e.clearPageModel(user.ID)
	e.clearPresentation(user.ID)
	return nil
}

// Taste returns the viewer's taste profile (from the cached model when
// there is one).
func (e *Engine) Taste(ctx context.Context, user *core.User) (*core.TasteProfile, error) {
	ctx = withTasteDetail(core.WithCatalogViewer(ctx, user))
	if user == nil {
		return nil, fmt.Errorf("personalize: no user")
	}
	ts := e.detailedTaste(ctx, e.readyViewerModel(ctx, user))
	if ts == nil {
		e.ensureModel(user.ID)
		// The editor still needs the saved corrections to compute its
		// conditional-write token while the taste publication is pending.
		overrides, err := e.store.overrides(ctx, user.ID)
		if err != nil {
			return nil, err
		}
		ts = &Taste{UserID: user.ID, Overrides: overrides}
	}
	return ts.Profile(e.opts.ImageURL), nil
}

// SetTasteOverrides replaces the owner's corrections for a viewer and
// rebuilds their model so Plex reflects them on the next Home load.
func (e *Engine) SetTasteOverrides(ctx context.Context, user *core.User, os []core.TasteOverride) (*core.TasteProfile, error) {
	ctx = core.WithCatalogViewer(ctx, user)
	if user == nil {
		return nil, fmt.Errorf("personalize: no user")
	}
	ve := &ValidationError{}
	clean := make([]core.TasteOverride, 0, len(os))
	seen := map[string]int{}
	for i, o := range os {
		f := fmt.Sprintf("overrides[%d]", i)
		o.Kind = strings.ToLower(strings.TrimSpace(o.Kind))
		o.Value = strings.TrimSpace(o.Value)
		switch o.Kind {
		case "genre", "person", "keyword":
		default:
			ve.add(f+".kind", "must be genre, person or keyword")
		}
		if o.Value == "" {
			ve.add(f+".value", "is required")
		}
		if math.IsNaN(o.Weight) || o.Weight < -1 || o.Weight > 1 {
			ve.add(f+".weight", "must be between -1 and 1")
		}
		if o.Kind == "keyword" {
			o.Value = strings.ToLower(o.Value)
		}
		k := o.Kind + "\x00" + strings.ToLower(o.Value)
		if i, ok := seen[k]; ok {
			clean[i] = o // the last correction for a value wins
			continue
		}
		seen[k] = len(clean)
		clean = append(clean, o)
	}
	if err := ve.orNil(); err != nil {
		return nil, err
	}
	if err := e.store.replaceOverrides(ctx, user.ID, clean, e.now(), false); err != nil {
		return nil, err
	}
	e.notify("overrides:" + strconv.FormatInt(user.ID, 10))
	e.mu.Lock()
	cold := e.models[user.ID] == nil
	if cold {
		e.users[user.ID] = *user
	}
	e.mu.Unlock()
	if cold {
		// The response contains taste evidence, not Home rows. Build those
		// rows on the model worker and let the first Home use that flight.
		e.requestModel(user.ID, true)
		taste, _, err := e.buildTaste(ctx, *user)
		if err != nil {
			return nil, err
		}
		return taste.Profile(e.opts.ImageURL), nil
	}
	if err := e.Rebuild(ctx, user); err != nil {
		return nil, err
	}
	e.clearPageModel(user.ID)
	return e.Taste(ctx, user)
}

type lightCollectionSpecSource interface {
	ListSpecsLight(ctx context.Context) ([]core.CollectionSpec, error)
}

// ---- activity ----------------------------------------------------------------------

type activityResult struct {
	since time.Time
	users []core.User
	views map[int64][]viewing
}

// activityTTL caches server-wide activity for the owner dashboard.
const activityTTL = 2 * time.Minute

// activity returns every viewer's viewings since `since` (cached briefly).
func (e *Engine) activity(ctx context.Context, since time.Time) (*activityResult, error) {
	e.actMu.Lock()
	defer e.actMu.Unlock()
	if e.actRes != nil && !e.actRes.since.After(since) && e.now().Sub(e.actAt) < activityTTL {
		return e.actRes, nil
	}
	res, err := e.collectActivity(ctx, since)
	if err != nil {
		return nil, err
	}
	e.actRes, e.actAt = res, e.now()
	return res, nil
}

func (e *Engine) collectActivity(ctx context.Context, since time.Time) (*activityResult, error) {
	users, err := e.allUsers(ctx)
	if err != nil {
		return nil, err
	}
	res := &activityResult{since: since, users: users, views: map[int64][]viewing{}}
	plays, err := e.store.plays(ctx, 0, since)
	if err != nil {
		return nil, err
	}
	byUser := map[int64][]playRecord{}
	for _, p := range plays {
		byUser[p.userID] = append(byUser[p.userID], p)
	}
	many, hasMany := e.catalog.(interface {
		CachedGetMany(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	})
	for _, u := range users {
		if e.state == nil {
			break
		}
		hist, err := e.state.History(ctx, u.ID, since, 5000)
		if err != nil {
			return nil, err
		}
		if len(hist) == 0 {
			continue
		}
		in := tasteInput{loc: e.loc, history: hist, plays: byUser[u.ID], titles: map[core.RatingKey]core.Title{}}
		keys := make([]core.RatingKey, 0, len(hist))
		seen := map[core.RatingKey]bool{}
		for _, h := range hist {
			if !seen[h.Key] {
				seen[h.Key] = true
				keys = append(keys, h.Key)
			}
		}
		if in.statuses, err = e.state.GetMany(ctx, u.ID, keys); err != nil {
			return nil, err
		}
		var want []core.RatingKey
		wantSeen := map[core.RatingKey]bool{}
		for _, k := range keys {
			if in.statuses[k].Duration > 0 || len(want) >= 300 {
				continue
			}
			tk := tasteKey(k)
			if wantSeen[tk] {
				continue
			}
			wantSeen[tk] = true
			want = append(want, tk)
		}
		var batch map[core.RatingKey]core.Title
		if hasMany && len(want) > 0 {
			batch, _ = many.CachedGetMany(ctx, want)
		}
		for _, tk := range want {
			if bt, ok := batch[tk]; ok {
				in.titles[tk] = bt
			} else if t, err := e.catalog.Get(ctx, tk); err == nil && t != nil {
				in.titles[tk] = *t
			}
		}
		res.views[u.ID] = viewingsFrom(in)
	}
	return res, nil
}

func (e *Engine) allUsers(ctx context.Context) ([]core.User, error) {
	if e.opts.Users != nil {
		return e.opts.Users.Users(ctx)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]core.User, 0, len(e.users))
	for id, u := range e.users {
		if id != genericID {
			out = append(out, u)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Activity returns server-wide viewing per local day for the last `days`
// days, oldest first, including empty days.
func (e *Engine) Activity(ctx context.Context, days int) ([]core.ActivityDay, error) {
	if days <= 0 {
		days = 30
	}
	now := e.now().In(e.loc)
	start := dayTime(dayOf(now.AddDate(0, 0, -(days-1)), e.loc), e.loc)
	res, err := e.activity(ctx, start)
	if err != nil {
		return nil, err
	}
	type agg struct {
		plays   int
		minutes float64
		users   map[int64]bool
	}
	byDay := map[int]*agg{}
	for uid, views := range res.views {
		for _, v := range views {
			if v.at.Before(start) {
				continue
			}
			d := dayOf(v.at, e.loc)
			a := byDay[d]
			if a == nil {
				a = &agg{users: map[int64]bool{}}
				byDay[d] = a
			}
			a.plays++
			a.minutes += v.minutes
			a.users[uid] = true
		}
	}
	out := make([]core.ActivityDay, 0, days)
	for i := 0; i < days; i++ {
		t := start.AddDate(0, 0, i)
		d := dayOf(t, e.loc)
		ad := core.ActivityDay{Date: t.Format("2006-01-02")}
		if a := byDay[d]; a != nil {
			ad.Plays, ad.Hours, ad.UniqueViewers = a.plays, math.Round(a.minutes/60*10)/10, len(a.users)
		}
		out = append(out, ad)
	}
	return out, nil
}

// ViewerStats returns a snapshot for the requested viewers. Refreshing the
// aggregate never queries history on this path. A cold read signals the
// scheduler and returns the usual empty totals while the snapshot is built.
const viewerStatsOutputKind = "viewer-stats-v1"

// ViewerStats reads the last published aggregates by viewer. On first use,
// the scheduler refreshes missing or stale statistics off the request path.
func (e *Engine) ViewerStats(ctx context.Context, userIDs []int64) (map[int64]core.ViewerStats, error) {
	scopes := make([]string, len(userIDs))
	for i, id := range userIDs {
		scopes[i] = modelOutputScope(id)
	}
	// One statement reads the aggregate stamp and every requested viewer, so
	// a list of viewers costs the same number of queries at any size.
	var present bool
	stamp, published, err := homepublish.ReadScopes[bool, core.ViewerStats](ctx, e.opts.DB, viewerStatsOutputKind, scopes, &present)
	if err != nil {
		return nil, err
	}
	stale := !present || e.now().Sub(stamp.At) >= e.opts.RefreshEvery
	repair := stamp.Invalid
	out := make(map[int64]core.ViewerStats, len(userIDs))
	for i, id := range userIDs {
		stats := published[scopes[i]]
		stats.UserID = id
		out[id] = stats
	}
	if repair {
		e.viewerStatsRepair.Store(true)
	}
	if e.viewerStatsWake != nil && (stale || repair) {
		select {
		case e.viewerStatsWake <- struct{}{}:
		default:
		}
	}
	return out, nil
}

func (e *Engine) refreshViewerStats(ctx context.Context, first bool) error {
	ctx = homeBuildDB(ctx, first)
	unlock, acquired, err := store.TrySessionLock(ctx, e.opts.DB, "home-viewer-stats")
	if err != nil || !acquired {
		return err
	}
	if unlock != nil {
		defer unlock()
	}
	stats, err := e.collectViewerStats(ctx)
	if err != nil {
		return err
	}
	artifacts := make([]homepublish.Artifact, 0, len(stats)+1)
	artifacts = append(artifacts, homepublish.Artifact{Kind: viewerStatsOutputKind, Value: true})
	for id, snapshot := range stats {
		artifacts = append(artifacts, homepublish.Artifact{Kind: viewerStatsOutputKind, Scope: modelOutputScope(id),
			Value: snapshot, ViewerID: id})
	}
	_, err = homepublish.ReplaceKind(ctx, e.opts.DB, viewerStatsOutputKind, e.now(), artifacts...)
	return err
}

func (e *Engine) collectViewerStats(ctx context.Context) (map[int64]core.ViewerStats, error) {
	since := e.now().AddDate(0, 0, -30)
	res, err := e.collectActivity(ctx, since)
	if err != nil {
		return nil, err
	}
	seen, err := e.store.lastSeen(ctx)
	if err != nil {
		return nil, err
	}
	delivered, err := e.store.stremioTotals(ctx, since)
	if err != nil {
		return nil, err
	}
	ids := make(map[int64]bool, len(res.users))
	for _, user := range res.users {
		ids[user.ID] = true
	}
	for id := range seen {
		ids[id] = true
	}
	for id := range delivered {
		ids[id] = true
	}
	out := make(map[int64]core.ViewerStats, len(ids))
	for id := range ids {
		delivery := delivered[id]
		st := core.ViewerStats{UserID: id, LastActive: seen[id], Plays30d: delivery.plays}
		if delivery.last.After(st.LastActive) {
			st.LastActive = delivery.last
		}
		minutes := 0.0
		for _, v := range res.views[id] {
			if v.at.Before(since) {
				continue
			}
			st.Plays30d++
			minutes += v.minutes
			if v.at.After(st.LastActive) {
				st.LastActive = v.at
			}
		}
		if e.state != nil {
			if hist, err := e.state.History(ctx, id, time.Time{}, 1); err == nil && len(hist) > 0 && hist[0].ViewedAt.After(st.LastActive) {
				st.LastActive = hist[0].ViewedAt
			}
		}
		st.HoursWatched30d = math.Round(minutes/60*10) / 10
		if !st.LastActive.IsZero() {
			st.LastActive = st.LastActive.UTC()
		}
		out[id] = st
	}
	return out, nil
}

// RecentActivity lists a viewer's latest viewings, newest first.
func (e *Engine) RecentActivity(ctx context.Context, userID int64, limit int) ([]core.ViewerActivity, error) {
	if limit <= 0 {
		limit = 20
	}
	out := []core.ViewerActivity{}
	if e.state == nil {
		return out, nil
	}
	hist, err := e.state.History(ctx, userID, time.Time{}, limit*4)
	if err != nil {
		return nil, err
	}
	type entry struct {
		at           time.Time
		completed    bool
		deliveryOnly bool
	}
	var order []core.RatingKey
	byKey := map[core.RatingKey]*entry{}
	for _, h := range hist { // newest first
		en := byKey[h.Key]
		if en == nil {
			if len(order) >= limit {
				continue
			}
			en = &entry{at: h.ViewedAt}
			byKey[h.Key] = en
			order = append(order, h.Key)
		}
		en.completed = en.completed || h.Completed
	}
	// Plex records resume positions independently of completed viewing history.
	// Include those positions in owner activity without manufacturing a Plex
	// history event or marking the title watched.
	progressing, err := e.state.InProgress(ctx, userID, limit)
	if err != nil {
		return nil, err
	}
	for _, ws := range progressing {
		if ws.ViewOffset <= 0 {
			continue
		}
		en := byKey[ws.Key]
		if en == nil {
			en = &entry{}
			byKey[ws.Key] = en
			order = append(order, ws.Key)
		}
		if !ws.LastViewedAt.Before(en.at) {
			en.at = ws.LastViewedAt
			en.completed = false
		}
	}
	delivered, err := e.store.recentStremioTitles(ctx, userID, limit)
	if err != nil {
		return nil, err
	}
	for _, d := range delivered {
		if en := byKey[d.key]; en == nil {
			order = append(order, d.key)
		} else if !d.at.After(en.at) {
			continue
		}
		byKey[d.key] = &entry{at: d.at, deliveryOnly: true}
	}
	sort.Slice(order, func(i, j int) bool {
		a, b := byKey[order[i]].at, byKey[order[j]].at
		if a.Equal(b) {
			return order[i] < order[j]
		}
		return a.After(b)
	})
	if len(order) > limit {
		order = order[:limit]
	}
	statuses, err := e.state.GetMany(ctx, userID, order)
	if err != nil {
		return nil, err
	}
	// One batched read for the page's titles; a title it lacks is read alone.
	var batch map[core.RatingKey]core.Title
	if many, ok := e.catalog.(interface {
		CachedGetMany(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	}); ok {
		batch, _ = many.CachedGetMany(ctx, order)
	}
	for _, k := range order {
		var t *core.Title
		if bt, ok := batch[k]; ok {
			t = &bt
		} else if t, err = e.catalog.Get(ctx, k); err != nil {
			continue
		}
		if t == nil {
			continue
		}
		en := byKey[k]
		progress := 0.0
		ws := statuses[k]
		switch {
		case en.deliveryOnly:
		case en.completed && ws.ViewOffset == 0:
			progress = 1
		case ws.Duration > 0:
			progress = round3(float64(ws.ViewOffset) / float64(ws.Duration))
		}
		out = append(out, core.ViewerActivity{Title: *t, At: en.at, Completed: en.completed, Progress: progress})
	}
	return out, nil
}

// Flush writes queued impressions now (tests, shutdown hooks).
func (e *Engine) Flush(ctx context.Context) { e.rec.flush(ctx) }
