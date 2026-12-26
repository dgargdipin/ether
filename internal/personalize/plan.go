package personalize

import (
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
)

// A pagePlan is one Recommendations page (core.RowPage) resolved for one
// viewer: the viewer's variant applied, the audience gate applied, every
// row compiled into the rule the arrangement and assembly consult. Rules
// bind to served rows exactly: rows built for the page by their row id
// ("<rowID>" or "<rowID>@<library>"), and rows the engine or an app builds
// by their source ("trending", "collection|12", "shelf|charts").

// rule is one page row (or one library's row of a one-row-per-library row)
// as the arrangement sees it.
type rule struct {
	// Row is the tally key: "<rowID>" or "<rowID>@<library>".
	Row     string
	RowID   string
	Library core.LibraryID
	Source  string // the source kind
	Mode    string // pinned | auto | hide
	// Status is always (pinned), eligible (auto) or off (hide).
	Status         string
	Slot           int
	MinSlot        int
	MaxSlot        int
	Priority       float64 // ranking multiplier; 0 is 1
	MaxPerPage     int
	MaxDaysPerWeek int
	When           *core.Schedule
	Look           core.RowLook
	// Layer is everyone or viewer (who set the placement).
	Layer string
	// Gate is a reason the viewer never sees the row ("audience").
	Gate string
	// Order is the row's place in the page's own order.
	Order int
	// audience is who the row is for (the "Why here" wording).
	audience core.Audience
	// Name is the owner's row title ("" = the source's own).
	Name string
	// libraryName is the library name filled into Name's "{library}": the
	// fan-out library for per-library rows, the page library on library pages,
	// or the single selected library on Home.
	libraryName string
	// Derived rows are built for the page (parameters or libraries the
	// engine's own row doesn't have); bound by row id only.
	Derived            bool
	row                *core.Row
	seasonalCollection string
}

type pagePlan struct {
	key    core.PageKey
	page   core.RowPage // effective page with viewer overrides
	saved  bool
	viewer int64

	rules        []*rule
	byRow        map[string]*rule // "<rowID>" and "<rowID>@<lib>"
	byHub        map[string]core.RowPlacement
	picked       map[string]*rule
	bySrc        map[string]*rule // plain binding: sourceKey → rule
	listed       map[string]bool  // source kinds listed for this viewer
	derived      []*rule          // rules built as page rows
	seasonalOnly string           // collection loaded exclusively for the Seasonal slot
	// libraries are the page library's (or Home's) libraries, by id.
	libraries map[core.LibraryID]core.PageLibrary
}

// sourceKey identifies a source with the parameter that tells its rows
// apart ("collection|12", "shelf|charts", "trending").
func sourceKey(kind, param string) string {
	if param == "" {
		return kind
	}
	return kind + "|" + param
}

// planFor resolves the page for a viewer. section is an engine section
// ("home", "library:<id>", "library:<id>/<tab>").
func (e *Engine) planFor(ctx context.Context, viewer int64, section string) *pagePlan {
	key := e.pageKeyFor(ctx, section)
	if pk, ok := previewKey(ctx); ok && pk != key {
		// A preview of a library's other rows tab: same library, that tab.
		if want, _, okW := pk.Library(); okW {
			if have, _, okH := key.Library(); okH && have == want {
				key = pk
			}
		}
	}
	p, saved := e.pageForContext(ctx, key)
	return e.compilePlan(ctx, p, saved, viewer)
}

type draftPagesKey struct{}

// withDraftPage returns ctx carrying an unsaved page for previews.
func withDraftPage(ctx context.Context, p core.RowPage) context.Context {
	return context.WithValue(ctx, draftPagesKey{}, p)
}

// pageForContext returns the draft page in ctx when it is this page, else
// the saved page, else the default.
func (e *Engine) pageForContext(ctx context.Context, key core.PageKey) (core.RowPage, bool) {
	if d, ok := ctx.Value(draftPagesKey{}).(core.RowPage); ok && d.Key == key {
		return d, true
	}
	return e.Page(ctx, key)
}

// starterAuto keeps the engine's usual ranking and catalogue thresholds for
// a starter row while its placement is left on Auto.
func (pl *pagePlan) starterAuto(r *rule) bool {
	return r != nil && r.Status == "eligible" && r.Priority == 0 && !r.Derived &&
		r.MinSlot == 0 && r.MaxSlot == 0 && r.RowID == starterRowID(pl.key, r.Source)
}

// planRowKind maps a page row's source to the engine kind its served rows
// carry (for the bandit's priors and kind caps).
func planRowKind(src core.RowSource) string {
	switch src.Kind {
	case SourceCollection:
		return KindCollectionPrefix + src.Param("collection", "")
	}
	return src.Kind
}

// plainParams reports whether a row's parameters are ones the engine's own
// row already serves (so the row binds to it instead of being built).
func plainParams(src core.RowSource) bool {
	// The country source always uses the country selected in its collection.
	if src.Kind == KindCountry || src.Kind == core.RowSourceSeasonal {
		return false
	}
	for k, v := range src.Params {
		if v == "" {
			continue
		}
		switch {
		case k == "count", k == "collection", k == "shelf":
		case k == "window" && src.Kind == KindTrending && v == "week":
		case k == "window" && src.Kind == KindAiringToday && v == "day":
		case k == "window" && isAvailabilityKind(src.Kind):
		default:
			return false
		}
	}
	return true
}

func (e *Engine) compilePlan(ctx context.Context, p core.RowPage, saved bool, viewer int64) *pagePlan {
	libs := map[core.LibraryID]core.PageLibrary{}
	for _, l := range e.pageLibraries(ctx) {
		libs[l.ID] = l
	}
	return compilePage(e.resolveEtherOptions(ctx, p), saved, viewer, libs)
}

// compilePage compiles a page for a viewer (pure).
func compilePage(p core.RowPage, saved bool, viewer int64, libs map[core.LibraryID]core.PageLibrary) *pagePlan {
	p, _ = splitAvailabilityRows(p)
	pl := &pagePlan{key: p.Key, saved: saved, viewer: viewer, byRow: map[string]*rule{}, bySrc: map[string]*rule{}, picked: map[string]*rule{}, listed: map[string]bool{},
		libraries: libs}
	v := p.VariantFor(viewer)
	if v != nil {
		if v.OnlyFixed != nil {
			p.OnlyFixed = v.OnlyFixed
		}
	}
	if v != nil {
		pl.byHub = make(map[string]core.RowPlacement)
		for _, override := range v.Rows {
			if override.Hub != "" && override.Placement != nil {
				pl.byHub[core.RowPlacementHub(override.Hub)] = *override.Placement
			}
		}
	}
	pl.page = p
	pageLibID, _, isLibPage := p.Key.Library()
	for i := range p.Rows {
		row := p.Rows[i]
		look, place, layer := row.Look, row.Placement, core.RowLayerEveryone
		if viewer > 0 && pageRowScope(row) == viewer {
			layer = core.RowLayerViewer
		}
		if v != nil {
			for _, o := range v.Rows {
				if o.Row != row.ID {
					continue
				}
				if o.Look != nil {
					look = *o.Look
				}
				if o.Placement != nil {
					place = *o.Placement
				}
				layer = core.RowLayerViewer
			}
		}
		r := &rule{Row: row.ID, RowID: row.ID, Source: row.Source.Kind, Mode: place.Mode, Slot: place.Position,
			MinSlot: place.NotAbove, MaxSlot: place.NotBelow, MaxDaysPerWeek: place.DaysPerWeek, When: place.When,
			Look: look, Layer: layer, Order: i, Name: row.Name, row: &p.Rows[i], audience: place.Audience}
		if isLibPage {
			if lib, ok := libs[pageLibID]; ok {
				r.libraryName = lib.Name
			}
		} else if p.Key == core.PageHome && len(row.Scope.Libraries) == 1 && !row.Scope.PerLibrary {
			if lib, ok := libs[row.Scope.Libraries[0]]; ok {
				r.libraryName = lib.Name
			}
		}
		switch place.Mode {
		case core.PlacementPinned:
			r.Status = "always"
			if !p.ListOrder {
				r.MinSlot, r.MaxSlot, r.MaxDaysPerWeek = 0, 0, 0
			}
		case core.PlacementHide:
			r.Status = "off"
		default:
			r.Status = "eligible"
		}
		if p.ListOrder && r.Status != "off" && r.Source != KindPickedByEther {
			r.Status = "always"
			if r.Slot == 0 {
				r.Slot = i + 1
			}
		}
		switch place.Priority {
		case 1:
			r.Priority = 2
		case -1:
			r.Priority = 0.5
		}
		if n, err := fmtAtoi(row.Source.Param("count", "")); err == nil && n > 0 {
			r.MaxPerPage = n
		}
		// Keep the row addressable by ID for previews. Only rows in the
		// viewer's audience can bind or suppress an engine row by source.
		pl.rules = append(pl.rules, r)
		pl.byRow[row.ID] = r
		if !place.Audience.Includes(viewer) {
			r.Gate = "audience"
			continue
		}
		pl.listed[row.Source.Kind] = true
		if row.Source.Kind == KindPickedByEther {
			continue
		}
		if row.PickedHub != "" && len(row.Scope.Libraries) == 0 && !row.Scope.PerLibrary {
			pl.picked[core.RowPlacementHub(row.PickedHub)] = r
			continue
		}
		if row.Source.Kind == KindWatchlist {
			continue // produced from the watchlist membership, keyed by row ID
		}
		_, param := sourceParam(row.Source)
		skey := sourceKey(row.Source.Kind, param)
		plain := plainParams(row.Source) && len(row.Scope.Libraries) == 0 && !row.Scope.PerLibrary
		if strings.HasPrefix(row.Source.Kind, "plugin:") {
			// A plugin list row comes back from LayoutRow under its full row
			// id, options included ("plugin:x/y?genre=Action").
			skey = core.PluginListRowID(row.Source.Kind, row.Source.Params)
			plain = len(row.Scope.Libraries) == 0 && !row.Scope.PerLibrary
		}
		if p.Key == core.PageHome && p.ListOrder && row.Source.Kind == KindRecentlyAdded {
			r.Derived = true
			pl.derived = append(pl.derived, r)
		} else if plain && pl.bySrc[skey] == nil {
			pl.bySrc[skey] = r
		} else if !isPreparedHomeTitleSource(row.Source.Kind) {
			r.Derived = true
			pl.derived = append(pl.derived, r)
		}
	}
	return pl
}

// sourceParam returns the parameter that tells rows of a source apart.
func sourceParam(src core.RowSource) (string, string) {
	switch src.Kind {
	case SourceCollection:
		return "collection", src.Param("collection", "")
	case SourceShelf:
		return "shelf", src.Param("shelf", "")
	}
	return "", ""
}

func fmtAtoi(s string) (int, error) {
	var n int
	_, err := fmt.Sscanf(s, "%d", &n)
	return n, err
}

// pageRowID returns the page row id (and library) a served row was built
// for, from its hub id ("home.rabcdefgh@2" → "rabcdefgh", 2).
func pageRowID(hubID string) (string, core.LibraryID, bool) {
	stem := hubStem(hubID)
	if kind, _ := sourceOf(hubID, ""); isPreparedHomeTitleSource(kind) {
		stem = hubID[strings.LastIndexByte(hubID, '.')+1:]
	}
	return splitPageRowID(stem)
}

func splitPageRowID(stem string) (string, core.LibraryID, bool) {
	id, lib, _ := strings.Cut(stem, "@")
	if !core.ValidRowID(id) {
		return "", 0, false
	}
	var l core.LibraryID
	if lib != "" {
		n, err := fmtAtoi(lib)
		if err != nil {
			return "", 0, false
		}
		l = core.LibraryID(n)
	}
	return id, l, true
}

// match returns the rule a served row binds to, or nil for one of Ether's
// candidates. A row built for the page binds by its row id (a fan-out row gets
// its own rule, positioned after the row's first library).
func (pl *pagePlan) match(row core.HomeRow) *rule {
	base := pl.matchBase(row)
	// Explicit Recommendations page rows are edited by their design ID.
	if base == nil || pl.byHub == nil || base.Layer == core.RowLayerViewer || base.row != nil && base.row.PickedHub != "" {
		return base
	}
	if place, ok := pl.byHub[core.RowPlacementHub(row.HubID)]; ok && place.Mode == core.PlacementHide && place.Audience.Includes(pl.viewer) {
		hidden := *base
		hidden.Mode, hidden.Status, hidden.Layer = core.PlacementHide, "off", core.RowLayerViewer
		return &hidden
	}
	return base
}

func (pl *pagePlan) matchBase(row core.HomeRow) *rule {
	if pl == nil {
		return nil
	}
	if row.Present.RowID != "" && row.Present.Surface != nil {
		return pl.byRow[row.Present.RowID]
	}
	if stem, ok := strings.CutPrefix(row.HubID, "watchlist."); ok {
		stem, _, _ = strings.Cut(stem, ".")
		id, lib, ok := splitPageRowID(stem)
		if base := pl.byRow[id]; ok && base != nil && base.Source == KindWatchlist {
			rule := pl.libraryRule(base, lib)
			// Give the second half an independent placement within the same rule.
			if core.WatchlistHubComing(row.HubID) && base.row.Source.Param(core.WatchlistSplitParam, "false") == "true" {
				r := *rule
				r.Row = row.HubID
				return &r
			}
			return rule
		}
	}
	if id, lib, ok := pageRowID(row.HubID); ok {
		if base := pl.byRow[id]; base != nil {
			return pl.libraryRule(base, lib)
		}
		return nil
	}
	if r := pl.picked[core.RowPlacementHub(row.HubID)]; r != nil &&
		(r.Source == row.Kind || r.Source == KindPluginFacet && pluginFacetHub(row.HubID)) {
		return r
	}
	src, param := sourceOf(row.HubID, row.Kind)
	if r := pl.bySrc[sourceKey(src, param)]; r != nil {
		return r
	}
	// Home's native and fallback shelves use protocol-specific IDs.
	// Bind them to the unscoped Recently Added rule. Scoped rules are
	// served by their derived row IDs above.
	if strings.HasPrefix(core.RowPlacementHub(row.HubID), "library.recent.") {
		for _, r := range pl.derived {
			if r.Source == KindRecentlyAdded && len(r.row.Scope.Libraries) == 0 && !r.row.Scope.PerLibrary {
				return r
			}
		}
	}
	return nil
}

func (pl *pagePlan) libraryRule(base *rule, lib core.LibraryID) *rule {
	if lib == 0 {
		return base
	}
	key := base.RowID + "@" + fmt.Sprint(int64(lib))
	if r := pl.byRow[key]; r != nil {
		return r
	}
	r := *base
	r.Row, r.Library = key, lib
	r.libraryName = pl.libraries[lib].Name
	if r.Slot > 0 {
		r.Slot += pl.libraryIndex(base.row, lib)
	}
	pl.byRow[key] = &r
	return &r
}

// libraryIndex is a library's position in a one-row-per-library row.
func (pl *pagePlan) libraryIndex(row *core.Row, lib core.LibraryID) int {
	if row == nil {
		return 0
	}
	if i := slices.Index(row.Scope.Libraries, lib); i >= 0 {
		return i
	}
	return 0
}

func (pl *pagePlan) onlyFixed() bool {
	return pl != nil && pl.page.OnlyFixed != nil && *pl.page.OnlyFixed
}

// Native and stored catalogue rows have their own read paths.
func (pl *pagePlan) needsRecommendationModel(viewer int64, hc core.HubContext, directLibraryRating bool) bool {
	if !pl.saved {
		return true
	}
	for _, row := range pl.rules {
		if !row.active(viewer, hc) || isPreparedHomeTitleSource(row.Source) ||
			strings.HasPrefix(row.Source, "plugin:") {
			continue
		}
		switch row.Source {
		case SourceCollection, SourceShelf, core.RowSourceSeasonal, KindContinue,
			KindRecentlyAdded, KindWatchlist, KindLibraryPlaylists, KindLive, KindCountry,
			KindNewlyAvailMovies, KindNewlyAvailEpisodes:
			continue
		case KindUpNext:
			if hc.SectionID == 0 || hc.HomeScoped {
				continue
			}
		case KindTopRated:
			if directLibraryRating || row.Derived {
				continue
			}
		case KindTrending, KindPopular, KindAiringToday, KindNewReleases, KindUpcoming:
			// Parameterized catalogue rows have a bounded list fallback.
			if row.Derived {
				continue
			}
		}
		return true
	}
	return false
}

// usesSharedChart reports whether assembling the page can consult the
// shared Top 10 Today chart from the generic model.
func (pl *pagePlan) usesSharedChart(viewer int64, hc core.HubContext, section core.MediaType) bool {
	if pl == nil || !pl.saved {
		return true
	}
	if pl.canFillSuggestion(core.HomeRow{HubID: sectionPrefix(section) + ".top10.today", Kind: KindTop10Today}, viewer, hc) {
		return true
	}
	collID := etherRowCollectionID(KindTop10Today)
	for _, r := range pl.rules {
		if !r.active(viewer, hc) {
			continue
		}
		if r.Source == KindTop10Today {
			return true
		}
		if r.row != nil && r.row.Source.ReferencesCollection(func(id string) bool {
			return id == collID || strings.HasPrefix(id, collID+"--")
		}) {
			return true
		}
	}
	return false
}

// skipHome reports whether a library page keeps Home's titles off it.
func (pl *pagePlan) skipHome() bool {
	return pl == nil || pl.page.SkipHome == nil || *pl.page.SkipHome
}

// weekEligible spreads a row shown n days a week across the week.
func weekEligible(user int64, key string, hc core.HubContext, n int) bool {
	if n <= 0 || n >= 7 {
		return true
	}
	h := fnv.New32a()
	fmt.Fprintf(h, "%d:%s", user, key)
	day := (int(hc.Now.Weekday()) + 6) % 7
	return (day+int(h.Sum32()%7))%7 < n
}

// active reports whether a rule lets its row appear for this viewer
// and moment.
func (r *rule) active(user int64, hc core.HubContext) bool {
	code, _ := r.hiddenReason(user, hc)
	return code == ""
}

// hiddenReason explains, in plain words, why a rule keeps its row off the
// page right now ("" when it doesn't).
func (r *rule) hiddenReason(user int64, hc core.HubContext) (code, why string) {
	if r == nil {
		return "", ""
	}
	switch {
	case r.Gate == "audience":
		return "audience", "Not for this viewer"
	case r.Status == "off":
		if r.Layer == core.RowLayerViewer {
			return "hidden_viewer", "Hidden for this viewer"
		}
		return "hidden", "Hidden on this page"
	case !r.When.Allows(hc.Now):
		return "outside_schedule", "Outside its schedule (" + ScheduleSummary(r.When) + ")"
	case r.Source == core.RowSourceSeasonal && r.row.Source.Seasonal.Active(hc.Now).ID == "":
		return "outside_schedule", extend.T("No holiday is active").Source
	case !weekEligible(user, r.Row, hc, r.MaxDaysPerWeek):
		return "weekly_cap", fmt.Sprintf("Shown %d days a week; not today", r.MaxDaysPerWeek)
	}
	return "", ""
}

// why is the "Why here" line for a row a rule placed at slot.
func (r *rule) why(slot int) string {
	who := "for everyone"
	switch {
	case r.Layer == core.RowLayerViewer, r.audience.Mode == core.AudienceOnly && len(r.audience.Viewers) == 1:
		who = "just for this viewer"
	case r.audience.Mode == core.AudienceOnly:
		who = "for the chosen viewers"
	case r.audience.Mode == core.AudienceExcept:
		who = "for everyone but the viewers you left out"
	}
	switch r.Mode {
	case core.PlacementPinned:
		if r.Slot <= 0 {
			return "Pinned " + who
		}
		return fmt.Sprintf("Pinned to #%d %s", r.Slot, who)
	case core.PlacementAuto:
		return "Fits what this viewer plays"
	}
	return "Fits what this viewer plays"
}

// placedCollections lists the collections a page places for a viewer,
// whatever the hour (owner rows are fetched for this set, so a new daypart
// never finds its rows unfetched); live restricts it to the rows active now.
func (pl *pagePlan) placedCollections(user int64, hc *core.HubContext) []string {
	if pl == nil {
		return nil
	}
	var ids []string
	seen := map[string]bool{}
	for _, r := range pl.rules {
		if r.row == nil || r.Status == "off" || r.Gate != "" {
			continue
		}
		var id string
		switch {
		case r.Source == SourceCollection:
			id = r.row.Source.Param("collection", "")
		case strings.HasPrefix(r.Source, "plugin:"):
			id = core.PluginListRowID(r.Source, r.row.Source.Params)
		default:
			continue
		}
		if id == "" || seen[id] {
			continue
		}
		if hc != nil && !r.active(user, *hc) {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}
