package personalize

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// Rows built for a page: a page row whose source the engine's own rows
// don't serve as asked (another window, a pinned genre) or whose titles
// come from chosen libraries (a combined row over some libraries, or one
// row per library). They are built from the viewer's model rows, owner
// rows and cached TMDB lists, so a request does no more work than the
// page asks for, bounded by the row count and MaxRowsPerLibraryRow.

// pageRowListLen is how many titles a chart row built for a page reads
// from a TMDB list per media type.
const pageRowListLen = 120

// pageRowBase is the pool a page row draws from before its libraries.
type pageRowBase struct {
	kind, title, reason string
	items               []candItem
	typed               map[core.MediaType][]candItem
	keepOrder           bool
	source              string
	hub                 *core.Hub
	scoped              *core.ScopedCollectionItems
	genre               string
}

// Rows that can only be built from an upstream chart. Rows with independent
// local or Trakt inputs continue working without a metadata provider.
func metadataRowList(kind string) string {
	switch kind {
	case KindTrending, KindTrendingTaste:
		return "trending_week"
	case KindPopular:
		return "popular"
	case KindAiringToday:
		return "airing_today"
	case KindUpcoming:
		return "upcoming"
	}
	return ""
}

func (e *Engine) metadataRowAvailable(kind string, typ core.MediaType) bool {
	list := metadataRowList(kind)
	if list == "" {
		return true
	}
	cat, ok := e.catalog.(interface {
		SupportsMetadataList(string, core.MediaType) bool
	})
	return !ok || cat.SupportsMetadataList(list, typ)
}

// pageRows builds the page's derived rows for this viewer. owner holds the
// placed collections and lists, m the viewer's model rows.
func (e *Engine) pageRows(ctx context.Context, pl *pagePlan, m *userModel, owner []*candRow, user *core.User, section core.MediaType, scopedLibrary ...core.LibraryID) (out []*candRow) {
	if pl == nil {
		return nil
	}
	plugin := e.pluginRowsMemo(user)
	// Recently Added rows browse each library on its own. Their series'
	// episode and season counts are read once for the whole page, after
	// every such row is built, instead of once for each library that brings
	// a series the request has not counted yet.
	addedCtx, completeAddedCounts := e.deferShowCounts(ctx)
	var library core.LibraryID
	if len(scopedLibrary) > 0 {
		library = scopedLibrary[0]
	}
	batchRecent := ctx.Value(libraryRowFactBatchKey{}) == true || core.LiveApp(ctx) == "vela" || core.LiveApp(ctx) == "plex"
	var recent map[*rule][]homeRecentWindow
	var addedRows []*candRow
	defer func() {
		out = e.completeShowCounts(completeAddedCounts, out, addedRows)
	}()
	// Scoped Plex Home already supplies the plugin library's own painted
	// rows. A bare Home or the Designer preview needs their placed picks
	// from the same candidate producer.
	if pl.key == core.PageHome && (len(scopedLibrary) == 0 || scopedLibrary[0] == 0) {
		out = append(out, homePluginFacetPicks(pl, user, func(id core.LibraryID) []core.HomeRow {
			return plugin(ctx, id)
		})...)
	}
	for _, r := range pl.derived {
		if r.Status == "off" || r.Gate != "" || r.row == nil {
			continue
		}
		row := r.row
		if !e.metadataRowAvailable(row.Source.Kind, section) {
			continue
		}
		if row.Source.Kind == SourceShelf && pl.key == core.PageHome {
			out = append(out, e.homeShelfRows(ctx, pl, r, user, plugin)...)
			continue
		}
		if pl.key == core.PageHome && row.Source.Kind == KindRecentlyAdded {
			readCtx := core.WithLocalResponse(core.WithCatalogViewer(addedCtx, user))
			var windows []homeRecentWindow
			if batchRecent {
				if recent == nil {
					recent = e.prepareHomeRecentlyAdded(readCtx, pl, user, library)
				}
				windows = recent[r]
			} else {
				windows = e.homeRecentWindows(readCtx, pl, r, user, library)
			}
			rows := e.homeRecentlyAdded(core.WithLocalResponse(core.WithCatalogViewer(ctx, user)), r, windows, plugin)
			addedRows = append(addedRows, rows...)
			out = append(out, rows...)
			continue
		}
		fill := row
		if row.Source.Kind == core.RowSourceSeasonal {
			if r.seasonalCollection == "" {
				continue
			}
			resolved := *row
			resolved.Source = core.RowSource{Kind: SourceCollection, Params: map[string]string{"collection": r.seasonalCollection}}
			fill = &resolved
		}
		base := e.pageRowBase(ctx, fill, m, owner, r.Look.HideWatched)
		if base == nil {
			continue
		}
		if pl.key != core.PageHome || len(row.Scope.Libraries) == 0 && !row.Scope.PerLibrary {
			// A library page's rows draw from that library (the assembly's
			// library gate); a Home row over "any library" is the pool.
			out = append(out, pageCandRow(r, base, base.items, "", row.ID, e.sourceTitle(row.Source.Kind)))
			continue
		}
		libs := pl.scopeLibraries(row, user, e.sourceNeeds(row.Source.Kind))
		if row.Scope.PerLibrary {
			for i, lib := range libs {
				if i >= core.MaxRowsPerLibraryRow {
					break
				}
				if len(scopedLibrary) > 0 && scopedLibrary[0] != 0 && scopedLibrary[0] != lib.ID {
					continue
				}
				items := e.libraryItems(ctx, base, lib, row.Source.Kind, plugin)
				if len(items) == 0 {
					continue
				}
				out = append(out, pageCandRow(r, base, items, lib.Name, row.ID+"@"+strconv.FormatInt(int64(lib.ID), 10), e.sourceTitle(row.Source.Kind)))
			}
			continue
		}
		var items []candItem
		seen := map[core.RatingKey]bool{}
		for _, lib := range libs {
			for _, it := range e.libraryItems(ctx, base, lib, row.Source.Kind, plugin) {
				if !seen[it.t.Key] {
					seen[it.t.Key] = true
					items = append(items, it)
				}
			}
		}
		if base.source == core.RowSourceOwner && base.keepOrder {
			ordered := make([]candItem, 0, len(items))
			if base.scoped != nil {
				for _, title := range base.scoped.Titles {
					if seen[title.Key] {
						delete(seen, title.Key)
						ordered = append(ordered, candItem{t: title})
					}
				}
			}
			for _, pool := range [][]candItem{base.items, items} {
				for _, item := range pool {
					if seen[item.t.Key] {
						delete(seen, item.t.Key)
						ordered = append(ordered, item)
					}
				}
			}
			items = ordered
		}
		if len(items) > 0 {
			out = append(out, pageCandRow(r, base, items, "", row.ID, e.sourceTitle(row.Source.Kind)))
		}
	}
	return out
}

type libraryRowFactBatchKey struct{}

// WithLibraryRowFactBatch lets a library visit batch the native Recently
// Added windows it reads while applying Home overlap rules.
func WithLibraryRowFactBatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, libraryRowFactBatchKey{}, true)
}

type homeRecentWindow struct {
	library core.PageLibrary
	titles  []core.Title
}

// prepareHomeRecentlyAdded gathers the native windows before any rule merges
// or ranks them. Each rule keeps its original library selection and order.
func (e *Engine) prepareHomeRecentlyAdded(browseCtx context.Context, pl *pagePlan, user *core.User, library core.LibraryID) map[*rule][]homeRecentWindow {
	load := func(readCtx context.Context) (map[*rule][]homeRecentWindow, [][]core.Title) {
		windows := make(map[*rule][]homeRecentWindow)
		var pages [][]core.Title
		for _, r := range pl.derived {
			if r.Status == "off" || r.Gate != "" || r.row == nil || r.row.Source.Kind != KindRecentlyAdded {
				continue
			}
			windows[r] = e.homeRecentWindows(readCtx, pl, r, user, library)
			for _, window := range windows[r] {
				if len(window.titles) != 0 {
					pages = append(pages, window.titles)
				}
			}
		}
		return windows, pages
	}
	readCtx := browseCtx
	var complete func([][]core.Title) error
	if batch, ok := e.catalog.(interface {
		DeferLibraryRowFacts(context.Context) (context.Context, func([][]core.Title) error)
	}); ok {
		readCtx, complete = batch.DeferLibraryRowFacts(browseCtx)
	}
	windows, pages := load(readCtx)
	if complete != nil && complete(pages) != nil {
		// The separate reads preserve any windows that can still load.
		windows, _ = load(browseCtx)
	}
	return windows
}

func (e *Engine) homeRecentWindows(ctx context.Context, pl *pagePlan, r *rule, user *core.User, library core.LibraryID) []homeRecentWindow {
	libs := pl.scopeLibraries(r.row, user, e.sourceNeeds(KindRecentlyAdded))
	scope := r.row.Scope
	if scope.PerLibrary {
		libs = libs[:min(len(libs), core.MaxRowsPerLibraryRow)]
	}
	dedicated := scope.PerLibrary || len(scope.Libraries) == 1
	var windows []homeRecentWindow
	for _, lib := range libs {
		if library != 0 && library != lib.ID {
			continue
		}
		window := homeRecentWindow{library: lib}
		if lib.MediaType == core.TypeHomeVideo && lib.Plugin == "" {
			// Decide from the row's configuration. A shared row can appear
			// to have one library left after applying the viewer's grants.
			if !dedicated || e.opts.PersonalRecent == nil {
				continue
			}
			titles, err := e.opts.PersonalRecent(ctx, user, lib.ID, pageRowListLen)
			if err != nil {
				if e.log != nil {
					e.log.WarnContext(ctx, "read personal recently added shelf", "library_id", lib.ID, "err", err)
				}
				continue
			}
			window.titles = titles
		} else if lib.Plugin == "" {
			window.titles = e.browseHomeRecentlyAdded(ctx, lib)
		}
		windows = append(windows, window)
	}
	return windows
}

func (e *Engine) browseHomeRecentlyAdded(ctx context.Context, lib core.PageLibrary) []core.Title {
	q := core.BrowseQuery{Filter: core.Filter{Type: lib.MediaType, KnownAddedDate: true, LocalOnly: true}, Sort: core.SortAdded, Desc: true, Limit: pageRowListLen, NoTotal: true}
	var page core.Page
	var err error
	if e.opts.BrowsePageLibrary != nil {
		page, err = e.opts.BrowsePageLibrary(ctx, lib.ID, q)
	} else {
		page, err = e.catalog.Browse(ctx, q)
	}
	if err != nil {
		return nil
	}
	return page.Items
}

func (e *Engine) homeRecentlyAdded(ctx context.Context, r *rule, windows []homeRecentWindow, plugin func(context.Context, core.LibraryID) []core.HomeRow) []*candRow {
	base := &pageRowBase{kind: KindRecentlyAdded, keepOrder: true}
	title := e.sourceTitle(base.kind)
	var rows []*candRow
	var merged []candItem
	seen := map[core.RatingKey]bool{}
	for _, window := range windows {
		lib := window.library
		var items []candItem
		if lib.Plugin != "" {
			items = e.libraryItems(ctx, base, lib, base.kind, plugin)
		}
		for _, t := range window.titles {
			items = append(items, candItem{t: t})
		}
		if len(items) == 0 {
			continue
		}
		if r.row.Scope.PerLibrary {
			id := r.RowID + "@" + strconv.FormatInt(int64(lib.ID), 10)
			rows = append(rows, pageCandRow(r, base, items, lib.Name, id, title))
			continue
		}
		for _, item := range items {
			if !seen[item.t.Key] {
				seen[item.t.Key] = true
				merged = append(merged, item)
			}
		}
	}
	if len(merged) > 0 {
		slices.SortStableFunc(merged, func(a, b candItem) int { return b.t.AddedAt.Compare(a.t.AddedAt) })
		rows = append(rows, pageCandRow(r, base, merged, "", r.RowID, title))
	}
	return rows
}

// pageCandRow makes the candidate row for a page row (or one library of it).
func pageCandRow(r *rule, base *pageRowBase, items []candItem, library, id, sourceTitle string) *candRow {
	if base.source == core.RowSourceOwner && base.title != "" {
		// A picked collection or plugin list is named by what was picked
		// ("Marvel Cinematic Universe Movies"), as the designer's
		// placeholder shows, not by its source kind ("Collection Movies").
		sourceTitle = base.title
	}
	nameLibrary := library
	if nameLibrary == "" {
		nameLibrary = r.libraryName
	}
	title := sourceTitle
	if r.Name != "" {
		title = core.FillRowLibraryName(r.Name, nameLibrary)
	} else if library != "" {
		title = sourceTitle + " " + library
	}
	title = strings.TrimSpace(title)
	if title == "" {
		title = sourceTitle
	}
	info := infoFor(base.kind)
	c := &candRow{kind: base.kind, id: id, title: title, reason: base.reason, context: info.context, source: base.source,
		items: items, minItems: 1, scale: 1, keepOrder: base.keepOrder}
	if r.Name == "" && base.source != core.RowSourceOwner && base.kind != SourceShelf {
		label := sourceTitle
		if base.kind == KindTrending && r.row != nil {
			label = "Trending This Week"
			if r.row.Source.Param("window", "week") == "day" {
				label = "Trending Today"
			}
		}
		c.titleMessage = rowtext.Label(label)
		if library != "" {
			c.titleMessage = rowtext.Template("{row} {library}", "row", label, "library", library)
		} else if base.kind == KindTopRated && r.row != nil {
			if genre := r.row.Source.Param("genre", ""); genre != "" {
				c.titleMessage = rowtext.Template("Top Rated {genre}", "genre", genre)
			}
		}
	}
	if r.Name == "" && r.Source == core.RowSourceSeasonal && strings.HasPrefix(r.seasonalCollection, seasonalTemplateRef) {
		c.titleMessage = rowtext.Label(title)
	}
	if base.hub != nil {
		if r.row == nil || !r.row.Scope.PerLibrary && len(r.row.Scope.Libraries) == 0 {
			c.collKey = base.hub.Key
		}
		if r.Status == "always" && r.Source != core.RowSourceSeasonal && strings.HasPrefix(base.kind, KindCollectionPrefix) {
			c.minItems = collectionMinItems
		}
	}
	if c.source == "" {
		c.source = core.RowSourceEngine
	}
	return c
}

// scopeLibraries are the libraries a Home row draws from: the row's own
// choice in its order, or every library the viewer can see that has what
// the source needs, in library order.
func (pl *pagePlan) scopeLibraries(row *core.Row, user *core.User, needs []string) []core.PageLibrary {
	var ids []core.LibraryID
	if len(row.Scope.Libraries) > 0 {
		ids = row.Scope.Libraries
	} else {
		for id := range pl.libraries {
			ids = append(ids, id)
		}
		slices.Sort(ids)
	}
	var out []core.PageLibrary
	for _, id := range ids {
		lib, ok := pl.libraries[id]
		if !ok || user != nil && !user.AllowsLibrary(id) || !hasCaps(lib.Caps, needs) {
			continue
		}
		out = append(out, lib)
	}
	return out
}

// libraryItems keeps a pool's titles that belong to a library: its media
// type's list, then the library's own membership (a rule-split catalogue
// library), checked over at most the pool's few hundred keys.
func (e *Engine) libraryItems(ctx context.Context, base *pageRowBase, lib core.PageLibrary, kind string, plugin func(context.Context, core.LibraryID) []core.HomeRow) []candItem {
	if lib.Plugin != "" {
		// A plugin library's titles are its own: the matching row of its
		// page (Newest, Recently added, Continue), never catalogue films
		// and series.
		for _, cand := range plugin(ctx, lib.ID) {
			if src, _ := sourceOf(cand.HubID, cand.Kind); src != kind {
				continue
			}
			items := make([]candItem, 0, len(cand.Items))
			for i, t := range cand.Items {
				items = append(items, candItem{t: t, base: 1 - float64(i)/float64(len(cand.Items)+1)})
			}
			return items
		}
		return nil
	}
	if base.scoped != nil {
		if keys, ok := base.scoped.Libraries[lib.ID]; ok {
			members := make(map[core.RatingKey]bool, len(keys))
			for _, key := range keys {
				members[key] = true
			}
			items := make([]candItem, 0, len(keys))
			for _, title := range base.scoped.Titles {
				if members[title.Key] && (base.genre == "" || genreMatches(&title, base.genre)) {
					items = append(items, candItem{t: title})
				}
			}
			return items
		}
	}
	var pool []candItem
	if lib.MediaType != "" {
		if typed := base.typed[lib.MediaType]; len(typed) > 0 {
			pool = typed
		} else {
			for _, it := range base.items {
				if baseType(it.t.Type) == lib.MediaType {
					pool = append(pool, it)
				}
			}
		}
	} else {
		pool = base.items
	}
	keys := make([]core.RatingKey, 0, len(pool))
	byKey := make(map[core.RatingKey]candItem, len(pool))
	for _, item := range pool {
		keys = append(keys, item.t.Key)
		byKey[item.t.Key] = item
	}
	scope := e.rowLibraryScope(lib, 0, func(key core.RatingKey) core.MediaType { return baseType(byKey[key].t.Type) })
	selected, err := core.WalkRowKeys(ctx, keys, []core.RowKeyScope{scope})
	if err != nil {
		return nil
	}
	out := make([]candItem, 0, len(selected.Keys))
	for _, key := range selected.Keys {
		out = append(out, byKey[key])
	}
	return out
}

// pageRowBase finds or builds the pool for a page row's source and options.
func (e *Engine) pageRowBase(ctx context.Context, row *core.Row, m *userModel, owner []*candRow, hideWatched bool) *pageRowBase {
	src := row.Source
	genre := src.Param("genre", "")
	fromModel := func(kind string) *pageRowBase {
		if m == nil {
			return nil
		}
		var base *pageRowBase
		var seen map[core.RatingKey]bool
		for _, c := range m.rows {
			if c.kind == kind && (row.PickedHub == "" || hubStem(row.PickedHub) == c.id) {
				items, typed := c.items, c.typed
				if c.relaxed != nil {
					// A row the owner placed: the language gate only re-ranks it.
					items, typed = c.relaxed, c.relaxedTyped
				}
				if !row.Scope.PerLibrary || !infoFor(kind).dynamic || row.PickedHub != "" {
					return &pageRowBase{kind: kind, title: c.title, reason: c.reason, items: items, typed: typed, keepOrder: c.keepOrder, source: c.source}
				}
				if base == nil {
					base = &pageRowBase{kind: kind, reason: c.reason, keepOrder: c.keepOrder, source: c.source}
					seen = make(map[core.RatingKey]bool)
				}
				for _, item := range items {
					if !seen[item.t.Key] {
						seen[item.t.Key] = true
						base.items = append(base.items, item)
					}
				}
			}
		}
		return base
	}
	fromList := func(kind, list, reason string, types ...core.MediaType) *pageRowBase {
		b := &pageRowBase{kind: kind, reason: reason, typed: map[core.MediaType][]candItem{}, keepOrder: true}
		for _, t := range types {
			titles, err := e.catalog.List(ctx, list, t, pageRowListLen)
			if err != nil {
				continue
			}
			for i, ti := range titles {
				it := candItem{t: ti, base: 1 - float64(i)/float64(len(titles)+1), qual: quality(&ti), reason: reason}
				b.typed[t] = append(b.typed[t], it)
			}
		}
		b.items = mixDiscoveryTypes(append(append([]candItem{}, b.typed[core.TypeMovie]...), b.typed[core.TypeShow]...))
		return b
	}
	var base *pageRowBase
	switch src.Kind {
	case KindTrending:
		if src.Param("window", "week") == "day" {
			base = fromList(KindTrending, "trending_day", "Trending today", core.TypeMovie, core.TypeShow)
		} else if base = fromModel(KindTrending); base == nil {
			base = fromList(KindTrending, "trending_week", "Trending this week", core.TypeMovie, core.TypeShow)
		}
	case KindPopular:
		if base = fromModel(KindPopular); base == nil {
			base = fromList(KindPopular, "popular", "Popular right now", core.TypeMovie, core.TypeShow)
		}
	case KindTopRated:
		if base = fromModel(KindTopRated); base == nil {
			base = fromList(KindTopRated, "top_rated", "Top rated on TMDB", core.TypeMovie, core.TypeShow)
		}
	case KindNewReleases:
		if base = fromModel(KindNewReleases); base == nil {
			base = fromList(KindNewReleases, "now_playing", "New release", core.TypeMovie)
		}
	case KindAiringToday:
		if src.Param("window", "day") == "week" {
			base = fromList(KindAiringToday, "on_the_air", "New episode this week", core.TypeShow)
		} else if base = fromModel(KindAiringToday); base == nil {
			base = fromList(KindAiringToday, "airing_today", "New episode today", core.TypeShow)
		}
	case KindLibraryPlaylists:
		base = &pageRowBase{kind: src.Kind, keepOrder: true}
	case KindCountry:
		base = e.originRow(ctx, src)
	case KindWorld:
		if src.Param("language", "") == "" {
			base = fromModel(KindWorld)
		} else {
			base = e.originRow(ctx, src)
		}
	case KindUpcoming:
		base = fromList(KindUpcoming, "upcoming", "Coming soon", core.TypeMovie)
	case SourceCollection:
		want := KindCollectionPrefix + src.Param("collection", "")
		for _, c := range owner {
			if c.kind == want {
				if hideWatched && c.unwatched != nil {
					c = c.unwatched
				}
				base = &pageRowBase{kind: c.kind, title: c.title, reason: c.reason, items: c.items, typed: splitTyped(c.items, 200), keepOrder: true, source: core.RowSourceOwner, hub: c.hub, scoped: c.scoped}
			}
		}
	default:
		if strings.HasPrefix(src.Kind, "plugin:") {
			want := core.PluginListRowID(src.Kind, src.Params)
			for _, c := range owner {
				if c.kind == want {
					base = &pageRowBase{kind: c.kind, title: c.title, reason: c.reason, items: c.items, typed: splitTyped(c.items, 200), keepOrder: true, source: core.RowSourceOwner, scoped: c.scoped}
				}
			}
		} else {
			base = fromModel(src.Kind)
		}
	}
	if base == nil || genre == "" {
		return base
	}
	keep := func(items []candItem) []candItem {
		var out []candItem
		for _, it := range items {
			if genreMatches(&it.t, genre) {
				out = append(out, it)
			}
		}
		return out
	}
	filtered := &pageRowBase{kind: base.kind, title: base.title, reason: base.reason, items: keep(base.items), typed: map[core.MediaType][]candItem{}, keepOrder: base.keepOrder, source: base.source, hub: base.hub, scoped: base.scoped, genre: genre}
	for t, items := range base.typed {
		filtered.typed[t] = keep(items)
	}
	return filtered
}

// GenreAnime is the genre choice for Ether's anime classification (the
// catalogue's anime keyword), offered beside the catalogue's genres.
const GenreAnime = "anime"

// genreMatches reports whether a title is in a row's chosen genre.
func genreMatches(t *core.Title, genre string) bool {
	if strings.EqualFold(genre, GenreAnime) {
		for _, kw := range t.Keywords {
			if strings.EqualFold(kw, GenreAnime) {
				return true
			}
		}
	}
	for _, g := range t.Genres {
		if strings.EqualFold(g, genre) {
			return true
		}
	}
	return false
}

func (e *Engine) sourceTitle(kind string) string {
	if strings.HasPrefix(kind, "plugin:") {
		return e.pluginListTitle(kind, "")
	}
	if s, ok := e.sourceInfo(kind); ok {
		return s.Title
	}
	return kind
}

// pluginListTitle prefers the live declaration over a cached collection hub.
func (e *Engine) pluginListTitle(id, cachedTitle string) string {
	kind, _, _ := strings.Cut(id, "?")
	if s, ok := e.sourceInfo(kind); ok {
		return extend.ResolvePluginRowTitle(kind, s.Title, nil)
	}
	return extend.ResolvePluginRowTitle(kind, cachedTitle, nil)
}

func (e *Engine) sourceNeeds(kind string) []string {
	if s, ok := e.sourceInfo(kind); ok {
		return s.Needs
	}
	return nil
}

// pluginRowsMemo reads each plugin library's candidate rows at most once
// per page build.
func (e *Engine) pluginRowsMemo(user *core.User) func(context.Context, core.LibraryID) []core.HomeRow {
	seen := map[core.LibraryID][]core.HomeRow{}
	return func(ctx context.Context, id core.LibraryID) []core.HomeRow {
		if e.opts.PageCandidates == nil {
			return nil
		}
		rows, ok := seen[id]
		if !ok {
			rows = e.opts.PageCandidates(ctx, user, id, "")
			seen[id] = rows
		}
		return rows
	}
}

func homePluginFacetPicks(pl *pagePlan, user *core.User, plugin func(core.LibraryID) []core.HomeRow) []*candRow {
	var out []*candRow
	for _, r := range pl.rules {
		if r.Source != KindPluginFacet || r.Status == "off" || r.Gate != "" || r.row == nil {
			continue
		}
		hubID := r.row.PickedHub
		if !pluginFacetHub(hubID) {
			continue
		}
		viewID, _, _ := strings.Cut(strings.TrimPrefix(hubID, "plugin:"), ":")
		id, _ := strconv.ParseInt(viewID, 10, 64)
		library := core.LibraryID(id)
		if !user.AllowsLibrary(library) {
			continue
		}
		for _, cand := range plugin(library) {
			if cand.HubID != hubID || len(cand.Items) == 0 {
				continue
			}
			items := make([]candItem, 0, len(cand.Items))
			for _, title := range cand.Items {
				items = append(items, candItem{t: title, base: 1})
			}
			base := &pageRowBase{
				kind: KindPluginFacet, reason: cand.Title, keepOrder: true,
				source: core.RowSourceOwner,
			}
			row := pageCandRow(r, base, items, "", r.RowID, cand.Title)
			row.hub = &cand.Hub
			out = append(out, row)
			break
		}
	}
	return out
}

// homeShelfRows builds a plugin shelf placed on Home from its library's
// candidate shelves (the same rows the library's own page arranges): one
// row, or one per library when the row asks for it.
func (e *Engine) homeShelfRows(ctx context.Context, pl *pagePlan, r *rule, user *core.User, plugin func(context.Context, core.LibraryID) []core.HomeRow) []*candRow {
	if e.opts.PageCandidates == nil {
		return nil
	}
	key := r.row.Source.Param("shelf", "")
	var out []*candRow
	var merged []candItem
	seen := map[core.RatingKey]bool{}
	var title string
	libs := pl.scopeLibraries(r.row, user, []string{core.CapShelves})
	if r.row.Scope.PerLibrary {
		libs = libs[:min(len(libs), core.MaxRowsPerLibraryRow)]
	}
	for _, lib := range libs {
		for _, cand := range plugin(ctx, lib.ID) {
			if src, param := sourceOf(cand.HubID, cand.Kind); src != SourceShelf || param != key {
				continue
			}
			items := make([]candItem, 0, len(cand.Items))
			for i, t := range cand.Items {
				items = append(items, candItem{t: t, base: 1 - float64(i)/float64(len(cand.Items)+1)})
			}
			base := &pageRowBase{kind: SourceShelf, reason: cand.Title, keepOrder: true, source: core.RowSourceOwner}
			if r.row.Scope.PerLibrary {
				out = append(out, pageCandRow(r, base, items, lib.Name, r.RowID+"@"+strconv.FormatInt(int64(lib.ID), 10), cand.Title))
				continue
			}
			for _, it := range items {
				if !seen[it.t.Key] {
					seen[it.t.Key] = true
					merged = append(merged, it)
				}
			}
			if title == "" {
				title = cand.Title
			}
		}
	}
	if len(merged) > 0 {
		out = append(out, pageCandRow(r, &pageRowBase{kind: SourceShelf, keepOrder: true, source: core.RowSourceOwner}, merged, "", r.RowID, title))
	}
	return out
}

// HomeTitleScope describes one output of a Home row supplied by an external
// producer. A zero Library combines titles from the selected libraries.
type HomeTitleScope struct {
	Library core.LibraryID
	Name    string
	Filter  func([]core.Title) []core.Title
}

// HomeTitleScopes applies the same library choices and membership as model rows.
func (e *Engine) HomeTitleScopes(ctx context.Context, viewer *core.User, row core.Row) []HomeTitleScope {
	if !row.Scope.PerLibrary && len(row.Scope.Libraries) == 0 {
		return []HomeTitleScope{{}}
	}
	ctx = core.WithCatalogViewer(ctx, viewer)
	pl := e.planFor(ctx, userID(viewer), surfHome)
	libs := pl.scopeLibraries(&row, viewer, e.sourceNeeds(row.Source.Kind))
	if row.Scope.PerLibrary {
		libs = libs[:min(len(libs), core.MaxRowsPerLibraryRow)]
	}
	filter := func(libs []core.PageLibrary) func([]core.Title) []core.Title {
		return func(titles []core.Title) []core.Title {
			base := pageRowBase{items: make([]candItem, 0, len(titles))}
			for _, title := range titles {
				base.items = append(base.items, candItem{t: title})
			}
			members := make(map[core.RatingKey]bool, len(titles))
			for _, lib := range libs {
				for _, item := range e.libraryItems(ctx, &base, lib, row.Source.Kind, e.pluginRowsMemo(viewer)) {
					members[item.t.Key] = true
				}
			}
			var out []core.Title
			for _, title := range titles {
				if members[title.Key] {
					out = append(out, title)
				}
			}
			return out
		}
	}
	if !row.Scope.PerLibrary {
		return []HomeTitleScope{{Filter: filter(libs)}}
	}
	out := make([]HomeTitleScope, 0, len(libs))
	for _, lib := range libs {
		out = append(out, HomeTitleScope{Library: lib.ID, Name: lib.Name, Filter: filter([]core.PageLibrary{lib})})
	}
	return out
}

type showCountDeferral interface {
	DeferSearchShowCounts(context.Context) (context.Context, func([]core.Title) error)
}

// deferShowCounts lets several browses share one series count read.
func (e *Engine) deferShowCounts(ctx context.Context) (context.Context, func([]core.Title) error) {
	if catalog, ok := e.catalog.(showCountDeferral); ok {
		return catalog.DeferSearchShowCounts(ctx)
	}
	return ctx, nil
}

// completeShowCounts fills the deferred counts of the given rows' titles in
// one read. If that read fails the rows are left out, as a failed browse
// leaves its row out.
func (e *Engine) completeShowCounts(complete func([]core.Title) error, out, rows []*candRow) []*candRow {
	if complete == nil || len(rows) == 0 {
		return out
	}
	var titles []core.Title
	for _, row := range rows {
		for _, item := range row.items {
			titles = append(titles, item.t)
		}
	}
	if err := complete(titles); err != nil {
		return slices.DeleteFunc(out, func(row *candRow) bool { return slices.Contains(rows, row) })
	}
	n := 0
	for _, row := range rows {
		for i := range row.items {
			row.items[i].t = titles[n]
			n++
		}
	}
	return out
}
