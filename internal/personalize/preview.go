package personalize

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// Owner previews of Recommendations pages: the same assembly and
// arrangement the apps get, for a viewer (or the typical viewer)
// and a moment, under the saved page or an unsaved draft. Nothing is
// persisted or recorded as an impression.

type previewPageKey struct{}
type pageDiagnosticsKey struct{}
type previewVariantsKey struct{}

// previewKey returns the page a preview asks for, when it is a rows tab of
// the section's library (a library's second rows tab is not its default).
func previewKey(ctx context.Context) (core.PageKey, bool) {
	k, ok := ctx.Value(previewPageKey{}).(core.PageKey)
	return k, ok
}

// PreviewPage assembles a page for a viewer at a moment under a draft (or
// the saved page), without changing anything persisted.
func (e *Engine) PreviewPage(ctx context.Context, viewer *core.User, key core.PageKey, req core.PagePreviewRequest) (*core.PagePreview, error) {
	if !key.Valid() {
		return nil, &ValidationError{Problems: []Problem{{"page", "must be home or library:<id>/<tab>"}}}
	}
	// Like the apps, take the published availability. Judging each stored
	// release here took 45 s after an update that changed the verdicts.
	ctx = reqmemo.With(core.WithPublishedAvailability(core.WithLocalResponse(ctx)))
	ctx, user, hc, err := e.previewContext(ctx, viewer, key, req.Page, req.At)
	if err != nil {
		return nil, err
	}
	count := req.Count
	if count <= 0 {
		count = 12
	}
	variants := make(map[string]string)
	ctx = context.WithValue(ctx, previewVariantsKey{}, variants)
	ctx = context.WithValue(ctx, previewCardWindowKey{}, count)
	skipped := make(map[string][]core.SkippedRowTitle)
	ctx = core.WithRowPreviewObserver(ctx, func(hub string, title core.Title, reason, earlier string) {
		if user.ID == 0 && reason == "restriction" {
			return
		}
		const maxSkippedPerRow = 100
		if len(skipped[hub]) < maxSkippedPerRow {
			skipped[hub] = append(skipped[hub], core.SkippedRowTitle{RatingKey: title.Key, Title: title.Title, Reason: reason, EarlierRowHubID: earlier})
		}
	})
	var personalPicksPending atomic.Bool
	ctx = context.WithValue(ctx, pageFallbackObserverKey{}, &personalPicksPending)
	rows, err := e.previewRows(ctx, user, hc, key, count)
	if err != nil {
		return nil, err
	}
	pl := e.planFor(ctx, user.ID, sectionOfKey(key))
	library, tab, _ := key.Library()
	libs := e.presentationLibraries(ctx)
	out := &core.PagePreview{Rows: []core.HomeRow{}, GeneratedAt: e.now(), Context: hc}
	if personalPicksPending.Load() {
		out.PersonalPicksPendingFor = firstNonEmptyString(user.Title, user.Username)
	}
	skippedByRow := make(map[string][]core.SkippedRowTitle)
	for _, hub := range slices.Sorted(maps.Keys(skipped)) {
		titles := skipped[hub]
		stem, _, _ := strings.Cut(hub, "@")
		kind := hubKind(stem)
		e.hubMu.RLock()
		if registered := e.hubKinds[hub]; registered != "" {
			kind = registered
		}
		e.hubMu.RUnlock()
		if rule := pl.match(core.HomeRow{HubID: hub, Kind: kind}); rule != nil {
			skippedByRow[rule.RowID] = append(skippedByRow[rule.RowID], titles...)
		}
	}

	hasHistory := sync.OnceValue(func() bool {
		if user.ID == 0 {
			return false
		}
		if e.state == nil {
			return true
		}
		history, err := e.state.History(ctx, user.ID, time.Time{}, 1)
		if err != nil || len(history) > 0 {
			return true
		}
		progress, err := e.state.InProgress(ctx, user.ID, 1)
		return err != nil || len(progress) > 0
	})
	rows = e.withAbsentSurfacePreviews(ctx, rows, pl, user.ID, hc)
	visibleNames := make(map[string]string, len(rows))
	for _, row := range rows {
		if !row.Hidden {
			visibleNames[row.HubID] = row.Title
		}
	}
	personalRows := make(map[string]bool)
	for _, r := range rows {
		kind := e.previewSourceKind(r.HubID, r.Kind)
		info, _ := e.sourceInfo(kind)
		rule := pl.byRow[r.RowID]
		// The neutral model can fill a slot without using anyone's watch history.
		picked := rule != nil && (rule.Source == KindPickedByEther || rule.row != nil && rule.row.PickedHub != "")
		if user.ID == 0 && !picked && (r.Personal || info.Personal) && !hasColdStartFill(kind) {
			if rule == nil || personalRows[r.RowID] {
				continue
			}
			personalRows[r.RowID] = true
			if gate, _ := rule.hiddenReason(0, hc); gate == "" {
				out.Rows = append(out.Rows, core.HomeRow{
					HubID: "preview-personal:" + r.RowID, RowID: r.RowID,
					Title: firstNonEmptyString(rule.Name, info.Title, r.Title),
					Mode:  r.Mode, Look: r.Look, Kind: kind, Source: r.Source,
					Personal: true, Ghost: true, EmptyReason: "personal",
				})
				continue
			}
		}
		if user.ID == 0 {
			switch r.HiddenCode {
			case "restricted", "filtered_by_restrictions", "collection_not_shared", "filtered_by_language":
				r.HiddenCode, r.HiddenReason = "", ""
			}
		}
		if (r.Why == whyFitLeads || strings.HasSuffix(r.Why, whyFitAfter) || r.Why == "Fits what this viewer plays") && !hasHistory() {
			r.Why = "Picked for this page"
		}
		observed := skipped[r.HubID]
		if len(observed) == 0 && r.Hidden && r.Library == 0 {
			observed = skippedByRow[r.RowID]
		}
		r.SkippedTitles = mergeSkippedTitles(r, observed)
		for i := range r.SkippedTitles {
			skip := &r.SkippedTitles[i]
			skip.EarlierRowTitle = visibleNames[skip.EarlierRowHubID]
		}
		switch kind {
		case KindShowcase, KindBecause:
			var name string
			if rule := pl.byRow[r.RowID]; rule != nil {
				name = rule.Name
			}
			r.DisplayName = firstNonEmptyString(name, e.sourceTitle(kind))
			if !r.Hidden {
				label := r.Title
				if r.Source != core.RowSourcePrecomposed {
					label = firstNonEmptyString(variants[r.HubID], label)
				}
				if label != r.DisplayName {
					r.VariantLabel = label
				}
			}
		}
		switch {
		case !r.Hidden:
			if r.Source != core.RowSourcePrecomposed {
				r.Present = presentationFor(r, libs, int(library), tab)
			}
			r = e.withAccessFlags(ctx, r, user)
			r.Kind = e.previewSourceKind(r.HubID, r.Kind)
			if r.RowID != "" || r.Source == core.RowSourcePrecomposed {
				out.Rows = append(out.Rows, r)
			}
		case r.RowID != "":
			rr := pl.byRow[r.RowID]
			if rr == nil {
				continue
			}
			r.Ghost = true
			gate, _ := rr.hiddenReason(user.ID, hc)
			switch {
			case r.EmptyReason != "": // Shared assembly already recorded the cause.
			case r.HiddenCode == "only_fixed":
				r.EmptyReason = "not-now"
			case len(r.SkippedTitles) > 0:
				r.EmptyReason = "no-titles"
				switch r.SkippedTitles[0].Reason {
				case "watched":
					r.HiddenCode, r.HiddenReason = "watched", "This viewer has already watched these titles"
				case "restriction":
					r.HiddenCode, r.HiddenReason = "restricted", "These titles are unavailable to this viewer"
				}

			case r.DuplicateOf != "":
				r.EmptyReason = "duplicate"
			case gate != "":
				r.EmptyReason = "not-now"
			case (rr.Source == KindContinue || rr.Source == KindUpNext || rr.Source == KindBecause) && !hasHistory():
				r.EmptyReason = "no-history"
			default:
				r.EmptyReason = "no-titles"
			}
			r.Kind = e.previewSourceKind(r.HubID, r.Kind)
			r.HubID = "preview-ghost:" + r.RowID + ":" + r.HubID
			r.Items, r.Hub, r.ItemReasons = nil, core.Hub{}, nil
			notShownHint(&r, rr, hc)
			out.Rows = append(out.Rows, r)
		}
	}
	for _, r := range out.Rows {
		if r.Ghost {
			continue
		}
		// Report app-only rows separately.
		if r.Present.Surface != nil || r.Kind == KindFeaturedBanner {
			out.Summary.AppOnly++
			continue
		}
		out.Summary.Rows++
		switch r.Mode {
		case core.PlacementPinned:
			out.Summary.Pinned++
		default:
			out.Summary.Auto++
		}
	}
	e.applyEpisodePreviewArtwork(core.WithCatalogViewer(ctx, user), out.Rows)
	out.Access = e.viewerAccess(ctx, viewer)
	return out, nil
}

// applyEpisodePreviewArtwork supplies both shapes used by the console.
// Catalogue episodes store their still in PosterPath, but a portrait card
// should use the parent show's poster. Landscape cards prefer the still.
func (e *Engine) applyEpisodePreviewArtwork(ctx context.Context, rows []core.HomeRow) {
	shows := make(map[core.RatingKey]core.Title)
	var showKeys []core.RatingKey
	for i := range rows {
		row := &rows[i]
		if !usesEpisodePreviewPoster(row) {
			continue
		}
		for _, item := range row.Items {
			key := episodePreviewShow(item)
			if _, seen := shows[key]; key != 0 && !seen {
				shows[key] = core.Title{}
				showKeys = append(showKeys, key)
			}
		}
	}
	if len(showKeys) == 0 {
		return
	}
	for key, show := range mirroredTitles(ctx, e.catalog, showKeys) {
		shows[key] = show
	}
	for _, key := range showKeys {
		if shows[key].Key == 0 {
			if show, err := e.catalog.Get(ctx, key); err == nil && show != nil {
				shows[key] = *show
			}
		}
	}
	for i := range rows {
		row := &rows[i]
		if !usesEpisodePreviewPoster(row) {
			continue
		}
		cloned := false
		for j, original := range row.Items {
			if key := episodePreviewShow(original); key != 0 {
				if !cloned {
					row.Items = slices.Clone(row.Items)
					cloned = true
				}
				item := &row.Items[j]
				item.PosterPath = shows[key].PosterPath
				if row.Kind == KindContinue && item.StillPath != "" {
					item.BackdropPath = item.StillPath
				}
			}
		}
	}
}

func usesEpisodePreviewPoster(row *core.HomeRow) bool {
	if row.Kind == KindContinue {
		return true
	}
	return row.Present.Card == "poster" ||
		(row.Present.Card == "" && row.Kind != KindUpNext &&
			(row.Present.Layout == "" || row.Present.Layout == "standard"))
}

func episodePreviewShow(item core.Title) core.RatingKey {
	if item.Type != core.TypeEpisode || (item.MediaClass != "" && item.MediaClass != core.MediaClassVideo) {
		return 0
	}
	return item.EpisodeShowKey()
}

// previewContext prepares a preview: the draft page (validated), the page
// key, the viewer (nil is the typical viewer) and the request context.
func (e *Engine) previewContext(ctx context.Context, viewer *core.User, key core.PageKey, draft *core.RowPage, at time.Time) (context.Context, *core.User, core.HubContext, error) {
	if draft != nil {
		p := clonePage(*draft)
		if p.Key == "" {
			p.Key = key
		}
		if p.Key != key {
			return ctx, nil, core.HubContext{}, &ValidationError{Problems: []Problem{{"page.key", "doesn't match the page"}}}
		}
		saved, _ := e.pageForContext(ctx, key)
		hideNewSharedRows(saved, &p)
		norm, err := e.NormalizePage(ctx, p)
		if err != nil {
			return ctx, nil, core.HubContext{}, err
		}
		if err := e.rebindEtherOptionEdits(ctx, &norm, saved, true); err != nil {
			return ctx, nil, core.HubContext{}, err
		}
		ctx = withDraftPage(ctx, norm)
	}
	ctx = context.WithValue(ctx, previewPageKey{}, key)
	user := viewer
	if user == nil {
		user = &core.User{}
	}
	if at.IsZero() {
		at = e.now()
	}
	at = at.In(e.loc)
	hc := core.HubContext{Now: at, Daypart: core.DaypartAt(at), Weekend: core.IsWeekend(at)}
	return ctx, user, hc, nil
}

// previewSourceKind names a previewed row by the page source the console
// opens, keeps, hides or pins it as. Rows Ether adds itself (Newly available,
// Watchlist, Live, Rediscover…) are served under their hub id
// ("availability.movies"), which is no source; a row whose source needs a
// parameter (a collection, a shelf) keeps its kind.
func (e *Engine) previewSourceKind(hubID, kind string) string {
	src, param := sourceOf(hubID, kind)
	if src == kind || param != "" {
		return kind
	}
	if _, ok := e.sourceInfo(src); !ok {
		return kind
	}
	return src
}

// previewRows are the page's rows for the preview: served rows in order,
// then the hidden ones with reasons. Plugin library pages arrange the
// library's candidate shelves.
func (e *Engine) previewRows(ctx context.Context, user *core.User, hc core.HubContext, key core.PageKey, count int) ([]core.HomeRow, error) {
	var served []core.HomeRow
	var available bool
	var err error
	if e.opts.AppPageRows != nil && ctx.Value(rawEtherRowsKey{}) == nil {
		var suppressed []core.HomeRow
		served, available, err = e.opts.AppPageRows(context.WithValue(ctx, pageDiagnosticsKey{}, &suppressed), user, key, hc, count)
		served = append(served, suppressed...)
		if err != nil {
			return nil, err
		}
	}
	id, tab, isLib := key.Library()
	if isLib {
		lib, ok := e.pageLibraryFor(ctx, id)
		if ok && lib.Plugin != "" {
			var cands []core.HomeRow
			if e.opts.PageCandidates != nil {
				cands = e.opts.PageCandidates(ctx, user, id, tab)
			}
			pl := e.pluginDefaultPlan(e.planFor(ctx, user.ID, string(key)), cands)
			hc.SectionID = int(id)
			rows := arrangePage(e.applyEtherCollections(ctx, pl, user, hc, cands), pl, user.ID, hc, legacyLibraryPicks)
			diagnostics := e.appendAbsentPageRows(ctx, rows, pl, user, hc, "", nil)
			if available {
				return e.describeServedPage(ctx, user, key, served, diagnostics), nil
			}
			return diagnostics, nil
		}
	}
	if available {
		ctx = core.WithRowPreviewObserver(ctx, nil)
		ctx = context.WithValue(ctx, pageFallbackObserverKey{}, (*atomic.Bool)(nil))
	}
	p, err := e.PreviewHome(ctx, user, hc, sectionOfKey(key), count)
	if err != nil {
		return nil, err
	}
	if available {
		return e.describeServedPage(ctx, user, key, served, p.Rows), nil
	}
	if key == core.PageHome {
		pl := e.planFor(ctx, user.ID, surfHome)
		var visible []core.HomeRow
		for _, r := range p.Rows {
			if !r.Hidden {
				visible = append(visible, r)
			}
		}
		withStubs := e.withSurfaceRows(ctx, visible, pl, user.ID, hc, map[string]core.NeutralHomeRow{})
		hidden := []core.HomeRow{}
		for _, r := range p.Rows {
			if r.Hidden {
				hidden = append(hidden, r)
			}
		}
		for i := range withStubs {
			withStubs[i].Slot = i + 1
		}
		return append(withStubs, hidden...), nil
	}
	return p.Rows, nil
}

// describeServedPage adds the Designer's placement explanations to the
// runtime rows. Candidate diagnostics never add a visible row to the visit.
func (e *Engine) describeServedPage(ctx context.Context, user *core.User, key core.PageKey, served, preview []core.HomeRow) []core.HomeRow {
	byHub := make(map[string]core.HomeRow, len(preview))
	for _, row := range preview {
		byHub[row.HubID] = row
	}
	pl := e.planFor(ctx, user.ID, sectionOfKey(key))
	shown := make(map[string]bool, len(served))
	watchlists := visibleWatchlistCompanions(served)
	visibleSlot := 0
	for i := range served {
		row := &served[i]
		previous := byHub[row.HubID]
		row.Why, row.Note, row.ItemReasons = previous.Why, previous.Note, previous.ItemReasons
		if len(row.SkippedTitles) == 0 {
			row.SkippedTitles = previous.SkippedTitles
		}
		rule := pl.byRow[row.RowID]
		if row.RowID == "" {
			rule = matchPlacement(pl, *row, watchlists)
		}
		if rule != nil {
			row.RowID, row.Look, row.Mode = rule.RowID, rule.Look, rule.Mode
		}
		row.Slot = 0
		if !row.Hidden {
			visibleSlot++
			row.Slot = visibleSlot
		}
		shown[row.HubID] = true
		if row.RowID != "" {
			shown[row.RowID] = true
		}
	}
	for _, row := range preview {
		if shown[row.HubID] || row.RowID != "" && shown[row.RowID] {
			continue
		}
		if row.DuplicateOf != "" && !shown[row.DuplicateOf] {
			row.DuplicateOf = ""
		}
		if !row.Hidden {
			if row.RowID == "" {
				continue
			}
			row.Hidden, row.HiddenCode, row.HiddenReason = true, "empty", "No titles right now"
		}
		served = append(served, row)
	}
	return served
}

func sectionOfKey(key core.PageKey) string {
	if id, _, ok := key.Library(); ok {
		return librarySectionName(int(id))
	}
	return surfHome
}

func (e *Engine) pageLibraryFor(ctx context.Context, id core.LibraryID) (core.PageLibrary, bool) {
	for _, l := range e.pageLibraries(ctx) {
		if l.ID == id {
			return l, true
		}
	}
	return core.PageLibrary{}, false
}

// Surface stubs bypass the shelf arranger, so explain missing ones here.
func (e *Engine) withAbsentSurfacePreviews(ctx context.Context, rows []core.HomeRow, pl *pagePlan, viewer int64, hc core.HubContext) []core.HomeRow {
	present := make(map[string]bool, len(rows))
	for _, row := range rows {
		present[row.RowID] = true
	}
	var titles map[string]string
	for _, r := range pl.rules {
		if r.Source != SourceSurface || present[r.RowID] {
			continue
		}
		if titles == nil {
			titles = map[string]string{}
			if e.opts.Surfaces != nil {
				for _, info := range e.opts.Surfaces(ctx) {
					titles[info.Plugin+":"+info.ID] = info.Title
				}
			}
		}
		key := r.row.Source.Param("surface", "")
		code, reason := r.hiddenReason(viewer, hc)
		if reason == "" {
			code, reason = "wrong_surface", "Not available on this page"
		}
		rows = append(rows, core.HomeRow{
			HubID: "surface:" + key, RowID: r.RowID, Kind: SourceSurface, Source: core.RowSourceOwner,
			Title: firstNonEmptyString(r.Name, titles[key], key), Mode: r.Mode, Look: r.Look,
			Hidden: true, HiddenCode: code, HiddenReason: reason,
		})
	}
	return rows
}

// notShownHint points at where a not-shown row would show: a schedule's
// next matching day, or a viewer the row is for.
func notShownHint(row *core.HomeRow, r *rule, hc core.HubContext) {
	if r.Gate == "audience" && r.audience.Mode == core.AudienceOnly && len(r.audience.Viewers) > 0 {
		row.PreviewAs = r.audience.Viewers[0]
		return
	}
	if r.When.IsZero() || r.When.Allows(hc.Now) {
		return
	}
	// The next moment within a year (checked at 9 PM each day) the
	// schedule lets the row show.
	for d := 1; d <= 366; d++ {
		t := time.Date(hc.Now.Year(), hc.Now.Month(), hc.Now.Day()+d, 21, 0, 0, 0, hc.Now.Location())
		if r.When.Allows(t) {
			row.PreviewAt = &t
			return
		}
	}
}

// withAccessFlags flags a row the previewed viewer's limits can't vouch
// for: unrated titles, a plugin surface's declared rating.
func (e *Engine) withAccessFlags(ctx context.Context, r core.HomeRow, user *core.User) core.HomeRow {
	if user == nil || user.MaxContentRating == "" {
		return r
	}
	if r.Present.Surface != nil {
		rating := ""
		if e.opts.Surfaces != nil {
			for _, s := range e.opts.Surfaces(ctx) {
				if s.WireID == r.Present.Surface.Surface {
					rating = s.ContentRating
				}
			}
		}
		if rating == "" {
			r.Flags = append(r.Flags, "Rating not known: the plugin declares none")
		} else {
			r.Flags = append(r.Flags, r.Title+" · "+rating+" (declared by the plugin)")
		}
		return r
	}
	unrated := 0
	for _, t := range r.Items {
		if t.ContentRating == "" {
			unrated++
		}
	}
	if unrated > 0 {
		r.Flags = append(r.Flags, fmt.Sprintf("%d unrated %s", unrated, map[bool]string{true: "title", false: "titles"}[unrated == 1]))
	}
	return r
}

// viewerAccess is the Viewer access strip for a viewer with limits.
func (e *Engine) viewerAccess(ctx context.Context, viewer *core.User) *core.ViewerAccess {
	if viewer == nil || viewer.ID <= 0 || viewer.IsOwner || viewer.MaxContentRating == "" && len(viewer.AllowedLibraries) == 0 {
		return nil
	}
	libs := e.pageLibraries(ctx)
	a := &core.ViewerAccess{Viewer: viewer.ID, Name: firstNonEmptyString(viewer.Title, viewer.Username), AgeLimit: viewer.MaxContentRating, Unrated: "shown", LibrariesTotal: len(libs)}
	if viewer.MaxContentRating != "" && !contentrating.Allowed("", viewer.MaxContentRating) {
		a.Unrated = "hidden"
	}
	for _, l := range libs {
		if viewer.AllowsLibrary(l.ID) {
			a.LibrariesSeen++
		} else {
			a.HiddenLibraries = append(a.HiddenLibraries, l.Name)
		}
	}
	return a
}

// PreviewPageRow returns one draft row's titles (one entry per library for
// a one-row-per-library row) for the drawer's Content tab.
func (e *Engine) PreviewPageRow(ctx context.Context, viewer *core.User, key core.PageKey, req core.RowPreviewRequest) (*core.RowPreview, error) {
	if !key.Valid() {
		return nil, &ValidationError{Problems: []Problem{{"page", "must be home or library:<id>/<tab>"}}}
	}
	base, _ := e.pageForContext(ctx, key)
	row := req.Row
	if row.ID == "" {
		row.ID = stableRowID(key, "preview")
	}
	// The row alone, pinned first on a copy of the page.
	probe := core.RowPage{Key: key, SkipHome: base.SkipHome}
	row.Placement = core.RowPlacement{Mode: core.PlacementPinned, Position: 1, Audience: core.Audience{Mode: core.AudienceEveryone}}
	if viewer != nil && viewer.ID > 0 {
		row.Placement.Audience = core.Audience{Mode: core.AudienceOnly, Viewers: []int64{viewer.ID}}
	}
	probe.Rows = []core.Row{row}
	page := probe
	if req.Page != nil && !req.CollectionPage {
		page = clonePage(*req.Page)
		row = req.Row
		row.ID = probe.Rows[0].ID
		i := slices.IndexFunc(page.Rows, func(r core.Row) bool { return r.ID == row.ID })
		if i >= 0 {
			page.Rows[i] = row
		} else {
			page.Rows = append(page.Rows, row)
		}
	}
	pp, err := e.PreviewPage(ctx, viewer, key, core.PagePreviewRequest{Page: &page, At: req.At, Count: max(req.Count, 24)})
	if err != nil {
		return nil, err
	}
	out := &core.RowPreview{Rows: []core.HomeRow{}}
	for _, r := range pp.Rows {
		if r.RowID == row.ID && (req.Page != nil || !r.Ghost || (!req.CollectionPage && (hasColdStartFill(r.Kind) || isPersonalKind(r.Kind)))) {
			out.Rows = append(out.Rows, r)
			out.Total += len(r.Items) + len(r.Hub.Collections)
		}
	}
	if req.CollectionPage && row.CollectionPage != nil {
		req.Row = clonePage(probe).Rows[0]
		if err := normalizeCollectionPage(key, &req.Row); err != nil {
			return nil, err
		}
		out.CollectionPage, err = e.previewCollectionPage(ctx, viewer, req, out.Rows)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// PageImpact counts the viewers a draft page changes and the viewers who
// have changes of their own in it. A change to the page itself reaches
// every viewer its rows' audiences include; a change made just for one
// viewer reaches only that viewer.
func (e *Engine) PageImpact(ctx context.Context, key core.PageKey, draft core.RowPage) (core.PageImpact, error) {
	if !key.Valid() {
		return core.PageImpact{}, &ValidationError{Problems: []Problem{{"page", "must be home or library:<id>/<tab>"}}}
	}
	if e.opts.Users == nil {
		return core.PageImpact{}, nil
	}
	users, err := e.opts.Users.Users(ctx)
	if err != nil {
		return core.PageImpact{}, err
	}
	saved, _ := e.pageForContext(ctx, key)
	shared := func(p core.RowPage) string {
		p.Variants, p.Revision, p.UpdatedAt, p.Offered = nil, 0, time.Time{}, nil
		p.ScopeRevisions, p.ScopeBaseRevision = nil, 0
		b, _ := json.Marshal(p)
		return string(b)
	}
	baseChanged := shared(saved) != shared(draft)
	variant := func(p core.RowPage, viewer int64) string {
		v := p.VariantFor(viewer)
		if v == nil || len(v.Rows) == 0 && v.OnlyFixed == nil {
			return ""
		}
		b, _ := json.Marshal(v)
		return string(b)
	}
	out := core.PageImpact{}
	var added []core.Row
	for _, row := range draft.Rows {
		if row.ID != "" && newSharedRow(saved, row) {
			added = append(added, row)
		}
	}
	effective := draft
	hideNewSharedRows(saved, &effective)
	for i := range users {
		id := users[i].ID
		mine := variant(draft, id)
		if mine != "" {
			out.WithChanges++
			if len(added) > 0 {
				plan := compilePage(effective, true, id, nil)
				viewer, v := users[i], draft.VariantFor(id)
				curatedHome := key == core.PageHome && v.OnlyFixed != nil && *v.OnlyFixed
				change := core.ViewerChanges{ID: id, Name: firstNonEmptyString(viewer.Title, viewer.Username), Changes: len(v.Rows)}
				for _, row := range added {
					rule := plan.byRow[row.ID]
					if curatedHome && row.Placement.Mode != core.PlacementHide && rule != nil && rule.Status == "off" {
						if out.NotAddedRowViewers == nil {
							out.NotAddedRowViewers = make(map[string][]core.ViewerChanges)
						}
						out.NotAddedRowViewers[row.ID] = append(out.NotAddedRowViewers[row.ID], change)
					}
					if rule == nil || rule.Gate != "" || rule.Status == "off" || (plan.onlyFixed() && rule.Mode != core.PlacementPinned && rule.Source != KindFeaturedBanner) {
						continue
					}
					if out.SharedRowViewers == nil {
						out.SharedRowViewers = make(map[string][]core.ViewerChanges)
					}
					out.SharedRowViewers[row.ID] = append(out.SharedRowViewers[row.ID], change)
				}
			}
		}
		if baseChanged || mine != variant(saved, id) {
			out.Viewers++
		}
	}
	return out, nil
}

// defaultPage is the page served before the owner saves one: Home places
// the published plugin Home-row surfaces from position 2, as before.
func (e *Engine) defaultPage(ctx context.Context, key core.PageKey) core.RowPage {
	p := DefaultPage(key)
	if id, _, ok := key.Library(); ok {
		lib, found := e.pageLibraryFor(ctx, id)
		if !found {
			lib.MediaType, _ = e.sectionMediaType(ctx, int(id))
		}
		if lib.Plugin == "" {
			p.Rows = defaultListRows(key, libraryTemplate(lib.MediaType))
		}
		return p
	}
	if key != core.PageHome || e.opts.Surfaces == nil {
		return p
	}
	for i, s := range e.opts.Surfaces(ctx) {
		id := s.Plugin + ":" + s.ID
		row := core.Row{ID: stableRowID(key, "surface:"+id), Source: core.RowSource{Kind: SourceSurface, Params: map[string]string{"surface": id}},
			Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 2 + i, Audience: core.Audience{Mode: core.AudienceEveryone}}}
		if p.ListOrder {
			// List order ignores positions: the slot in the list is the position.
			clearPosition(&row.Placement)
			p.Rows = slices.Insert(p.Rows, min(1+i, len(p.Rows)), row)
		} else {
			p.Rows = append(p.Rows, row)
		}
		p.Offered = append(p.Offered, "surface:"+id)
	}
	return p
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// PreviewRevision allows the admin endpoint to reuse a preview within a
// minute while invalidating it on page, model, watch or catalogue policy changes.
func (e *Engine) PreviewRevision(ctx context.Context, viewer *core.User, at time.Time) (string, error) {
	var policy, watch int64
	var pending uint64
	if id := userID(viewer); id > 0 && e.state != nil {
		if source, ok := e.state.(interface{ PendingWatchRevision(int64) uint64 }); ok {
			pending = source.PendingWatchRevision(id)
		}
		// The (user_id, updated_at) index serves this without walking watch rows.
		if err := e.store.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(updated_at),0) FROM state_watch WHERE user_id=?`, id).Scan(&watch); err != nil {
			return "", err
		}
	}
	if e.opts.CatalogRulesRevision != nil && viewer != nil {
		policy = e.opts.CatalogRulesRevision(viewer)
	}
	return fmt.Sprintf("%d/%d/%s/%d/%d/%d", e.LayoutVersion(), e.ownerVersion(), e.PageListingRevision(userID(viewer), at), policy, watch, pending), nil
}

type previewCardWindowKey struct{}
