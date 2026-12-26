package vela

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

func hasOfferedSort(sorts []object, id string) bool {
	for _, s := range sorts {
		if s["id"] == id {
			return true
		}
	}
	return false
}

func allowedSortDirection(sorts []object, sort, direction string) bool {
	for _, candidate := range sorts {
		if candidate["id"] == sort {
			for _, d := range candidate["directions"].([]string) {
				if direction == d {
					return true
				}
			}
		}
	}
	return false
}

func defaultDirectionForSort(sorts []object, sort, preferred string) string {
	if preferred != "" && allowedSortDirection(sorts, sort, preferred) {
		return preferred
	}
	def := "desc"
	switch sort {
	case "server", "title", "index":
		def = "asc"
	default:
		if strings.HasPrefix(sort, "field:") {
			def = "asc"
		}
	}
	if allowedSortDirection(sorts, sort, def) {
		return def
	}
	if allowedSortDirection(sorts, sort, "asc") {
		return "asc"
	}
	return "desc"
}

func (i *instance) offeredLibraryWire(view frontend.View) object {
	wire := libraryWire(view)
	if !i.offersFavorites() {
		delete(wire["browse"].(object)["filters"].(object), "favorite")
	}
	return wire
}

func libraryWire(view frontend.View) object {
	kind := "mixed"
	root := ""
	switch view.Type {
	case frontend.TypeMovie:
		kind, root = "movies", "movie"
	case frontend.TypeShow:
		kind, root = "shows", "show"
	}
	isPlugin := view.PluginID != "" || view.KindKey != ""
	card := "poster"
	if view.Card == "landscape" || view.Card == "square" {
		card = view.Card
	}
	sorts := []object{{"id": "server", "directions": []string{"asc"}}}
	filters := object{}
	defaultSort := "server"
	defaultDirection := "asc"
	if root != "" {
		filters["kind"] = []string{root}
	} else if !isPlugin {
		filters["kind"] = []string{"movie", "show"}
	}
	if !isPlugin {
		defaultSort = "title"
		for _, sort := range []string{"title", "added", "released", "year", "rating", "duration", "popularity", "lastViewed"} {
			sorts = append(sorts, object{"id": sort, "directions": []string{"asc", "desc"}})
		}
		filters["genre"], filters["year"], filters["favorite"], filters["collectionId"] = true, true, true, true
		if root == "movie" || root == "" {
			filters["played"] = true
		}
	} else {
		if len(view.Sorts) > 0 {
			sorts = make([]object, 0, len(view.Sorts)+1)
			for _, s := range view.Sorts {
				option := object{"id": s, "directions": []string{"asc", "desc"}}
				if label := view.SortLabels[s]; label != "" {
					option["label"] = label
				}
				sorts = append(sorts, option)
			}
			defaultSort = view.Sorts[0]
			defaultDirection = defaultDirectionForSort(sorts, defaultSort, "")
		}
		if !hasOfferedSort(sorts, "lastViewed") {
			sorts = append(sorts, object{"id": "lastViewed", "directions": []string{"asc", "desc"}})
		}
		if len(view.Facets) > 0 {
			facetWires := make([]object, 0, len(view.Facets))
			for _, f := range view.Facets {
				facetWires = append(facetWires, object{
					"id":    f.ID,
					"label": f.Label,
					"type":  f.Type,
					"multi": f.Multi,
				})
			}
			filters["facets"] = facetWires
		}
	}
	var tabs []object
	if !isPlugin && len(view.Tabs) == 0 {
		tabs = []object{
			{"id": "recommended", "label": "Recommendations", "kind": "recommended"},
			{"id": "library", "label": "Library", "kind": "library"},
		}
		if kind == "movies" || kind == "shows" {
			tabs = append(tabs, object{"id": "collections", "label": "Collections", "kind": "collections"})
		}
	} else {
		srcTabs := view.Tabs
		if len(srcTabs) == 0 {
			srcTabs = []frontend.ViewTab{
				{ID: "recommended", Label: "Recommendations", Kind: "recommended"},
				{ID: "library", Label: "Library", Kind: "library", Search: true},
			}
		}
		tabs = make([]object, 0, len(srcTabs))
		appliedLibrarySort := false
		for _, t := range srcTabs {
			tab := object{"id": t.ID, "label": t.Label, "kind": t.Kind}
			if t.Level != "" {
				tab["level"] = t.Level
			}
			if t.Kind == "collections" || t.Kind == "people" || t.Kind == "view" || t.Kind == "live" {
				tab["search"] = t.Search
				if t.Search && t.SearchPlaceholder != "" {
					tab["searchPlaceholder"] = t.SearchPlaceholder
				}
			} else if t.Kind == "library" && t.Search && t.SearchPlaceholder != "" {
				tab["searchPlaceholder"] = t.SearchPlaceholder
			}
			switch {
			case t.Kind == "live":
				tabCard := "landscape"
				if t.Card == "poster" || t.Card == "square" || t.Card == "landscape" {
					tabCard = t.Card
				}
				tab["card"] = tabCard
			case t.Kind == "recommended":
				if t.Card == "poster" || t.Card == "square" || t.Card == "landscape" {
					tab["card"] = t.Card
				}
			case t.Kind == "collections" && t.Facet != "":
				tab["facet"] = t.Facet
				effOrder := t.Order
				if effOrder == "" {
					effOrder = "count"
				}
				tab["order"] = effOrder
				effSort := t.Sort
				if effSort == "" {
					if hasOfferedSort(sorts, "released") {
						effSort = "released"
					} else {
						effSort = defaultSort
					}
				}
				effDir := defaultDirectionForSort(sorts, effSort, t.Direction)
				tab["sort"] = effSort
				tab["direction"] = effDir
			case t.Kind == "people" && t.Facet != "":
				tab["facet"] = t.Facet
				effOrder := t.Order
				if effOrder == "" {
					effOrder = "name"
				}
				tab["order"] = effOrder
			case t.Kind == "view" || t.Kind == "library":
				if t.Kind == "view" {
					tabLayout := "grid"
					if t.Layout == "list" || t.Layout == "timeline" || t.Layout == "grid" {
						tabLayout = t.Layout
					}
					tab["layout"] = tabLayout
				}
				if t.Sort != "" && hasOfferedSort(sorts, t.Sort) {
					effSort := t.Sort
					effDir := defaultDirectionForSort(sorts, effSort, t.Direction)
					tab["sort"] = effSort
					tab["direction"] = effDir
					if t.Kind == "library" && !appliedLibrarySort {
						defaultSort = effSort
						defaultDirection = effDir
						appliedLibrarySort = true
					}
				}
			}
			tabs = append(tabs, tab)
		}
	}
	dateDisplay := "year"
	if view.DateDisplay == "date" {
		dateDisplay = "date"
	}
	wire := object{
		"id":           view.ID,
		"name":         view.Name,
		"kind":         kind,
		"artwork":      []object{},
		"dateDisplay":  dateDisplay,
		"presentation": object{"card": card},
		"experience":   view.EffectiveExperience(),
		"tabs":         tabs,
		"browse":       object{"sorts": sorts, "defaultSort": defaultSort, "defaultDirection": defaultDirection, "filters": filters},
	}
	if len(view.KindLevels) > 0 {
		wire["levels"] = view.KindLevels
	}
	if view.Media != "" {
		wire["media"] = string(view.Media)
	}
	return wire
}

func (i *instance) libraries(w http.ResponseWriter, r *http.Request) {
	v, token, err := i.viewer(r)
	if err != nil {
		fail(w, err, r)
		return
	}
	views, err := i.host.Experience.Views(r.Context(), v)
	if err != nil {
		fail(w, err, r)
		return
	}
	views, err = i.navigationLibraries(r, v, views)
	if err != nil {
		fail(w, err, r)
		return
	}
	scope, err := i.livePageScope(r, v, token)
	if err != nil {
		fail(w, err, r)
		return
	}
	c, err := i.readLiveCursor(r, scope, hashJSON([]any{"libraries", limit(r)}))
	if err != nil {
		fail(w, err, r)
		return
	}
	snapshot := hashJSON(views)
	if c.Snapshot != "" && c.Snapshot != snapshot {
		fail(w, frontend.ErrLiveGuideStale)
		return
	}
	start := min(c.Offset, len(views))
	end := min(start+limit(r), len(views))
	items := []object{}
	for _, view := range views[start:end] {
		wire := i.offeredLibraryWire(view)
		i.addGenreNames(r, v, view, wire)
		items = append(items, wire)
	}
	page := object{"items": items, "continuation": "exhausted"}
	if end < len(views) {
		next, e := i.nextLiveCursor(c, end, snapshot)
		if e != nil {
			fail(w, e, r)
			return
		}
		page["continuation"], page["nextCursor"] = "more", next
	}
	w.Header().Set("Vary", "Authorization, X-Vela-Device-Id, X-Vela-Screen-Renderer, X-Vela-Screen-Preview")
	cache(w, r, page)
}

// navigationLibraries filters the tab list before pagination. Other library
// reads still use the complete set of views.
func (i *instance) navigationLibraries(r *http.Request, v *frontend.Viewer, views []frontend.View) ([]frontend.View, error) {
	client := screenClient(r)
	if client.Renderer >= screenLibrarySlotRenderer {
		return views, nil
	}
	if client.Renderer == 0 {
		// Vela 0.2.90 declares renderer 26 on bootstrap only. Use its
		// renderer here to find the screens that can replace a library tab.
		client.Renderer = screenLibrarySlotRenderer - 1
	}
	navigation, err := i.screenNavigation(r.Context(), v, client)
	if err != nil {
		return nil, err
	}
	replaced := make(map[string]bool)
	for _, entry := range navigation {
		if library, ok := entry["library"].(string); ok && library != "" {
			replaced[library] = true
		}
	}
	if len(replaced) == 0 {
		return views, nil
	}
	return slices.DeleteFunc(slices.Clone(views), func(view frontend.View) bool {
		return replaced[view.ID]
	}), nil
}

func offeredFacet(filters object, field string) bool {
	if field == "" {
		return false
	}
	facets, _ := filters["facets"].([]object)
	for _, f := range facets {
		if f["id"] == field {
			return true
		}
	}
	return false
}

// Use the same sort IDs and directions as the library grid, with the
// authored collection order as the default.
func collectionBrowseOptions(library object) object {
	sorts := append([]object(nil), library["sorts"].([]object)...)
	sorts[0] = object{"id": "server", "directions": []string{"asc", "desc"}}
	return object{"sorts": sorts, "defaultSort": "server", "defaultDirection": "asc"}
}

func requestedBrowseSort(values url.Values, sorts []object, defaultSort, defaultDirection string) (string, string, bool) {
	sort, direction := values.Get("sort"), values.Get("direction")
	if sort == "" {
		sort = defaultSort
	} else if frontend.IsLastViewedSort(sort) {
		sort = string(frontend.SortLastViewed)
	}
	if direction == "" {
		if sort == defaultSort {
			direction = defaultDirection
		} else {
			direction = defaultDirectionForSort(sorts, sort, "")
		}
	}
	return sort, direction, allowedSortDirection(sorts, sort, direction)
}

func libraryQuery(r *http.Request, view frontend.View, library object) (frontend.ItemQuery, string, string, int) {
	q := frontend.ItemQuery{Limit: limit(r), NoTotal: true, CheapTotal: true}
	options := library["browse"].(object)
	sorts := options["sorts"].([]object)
	filters := options["filters"].(object)
	isPlugin := view.PluginID != "" || view.KindKey != ""
	values := r.URL.Query()
	for name, entries := range values {
		if strings.HasPrefix(name, "facet.") {
			continue
		}
		switch name {
		case "cursor", "limit", "sort", "direction", "kind", "genre", "year", "played", "favorite", "collectionId", "query", "tab", "level", "from":
		default:
			return q, "", "", 400
		}
		if len(entries) != 1 {
			return q, "", "", 400
		}
	}

	var activeTab *frontend.ViewTab
	if tabKey := values.Get("tab"); tabKey != "" {
		if len(view.Tabs) > 0 {
			for idx := range view.Tabs {
				t := &view.Tabs[idx]
				if t.ID == tabKey && (t.Kind == "view" || t.Kind == "library") {
					activeTab = t
					break
				}
			}
		} else if tabKey == "library" {
			activeTab = &frontend.ViewTab{ID: "library", Kind: "library", Search: true}
		}
		if idx := slices.IndexFunc(view.HiddenBrowseTabs, func(tab frontend.ViewTab) bool { return tab.ID == tabKey }); idx >= 0 {
			activeTab = &view.HiddenBrowseTabs[idx]
		}
		if activeTab == nil {
			return q, "", "", 404
		}
	} else if len(view.Tabs) > 0 {
		for idx := range view.Tabs {
			if view.Tabs[idx].Kind == "library" {
				activeTab = &view.Tabs[idx]
				break
			}
		}
	}
	if activeTab == nil && values.Get("tab") == "" && len(view.HiddenBrowseTabs) > 0 {
		activeTab = &view.HiddenBrowseTabs[0]
	}

	if reqLevel := strings.TrimSpace(values.Get("level")); reqLevel != "" {
		if (!isPlugin && len(view.KindLevels) == 0) || len(reqLevel) > 64 {
			return q, "", "", 400
		}
		if activeTab != nil && activeTab.Level != "" && activeTab.Level != reqLevel {
			return q, "", "", 400
		}
		q.Level = reqLevel
	} else if activeTab != nil && activeTab.Level != "" {
		q.Level = activeTab.Level
	}

	defSort := options["defaultSort"].(string)
	defDir := options["defaultDirection"].(string)
	if activeTab != nil && activeTab.Sort != "" && hasOfferedSort(sorts, activeTab.Sort) {
		defSort = activeTab.Sort
		defDir = defaultDirectionForSort(sorts, defSort, activeTab.Direction)
	} else if activeTab != nil && activeTab.Direction != "" && allowedSortDirection(sorts, defSort, activeTab.Direction) {
		defDir = activeTab.Direction
	}

	if !isPlugin && values.Get("collectionId") != "" {
		options = collectionBrowseOptions(options)
		sorts = options["sorts"].([]object)
		defSort, defDir = "server", "asc"
	}
	sort, direction, ok := requestedBrowseSort(values, sorts, defSort, defDir)
	if !ok {
		return q, sort, direction, 400
	}
	if sort != "server" {
		q.Sort = frontend.SortOrder(sort)
	}
	q.Desc = direction == "desc"

	if activeTab != nil && activeTab.Filters != nil {
		q.Filter.TabRules, q.Filter.TabFallback = activeTab.Filters.ToPolicy(view.Type)
	}

	for name, entries := range values {
		if !strings.HasPrefix(name, "facet.") {
			continue
		}
		field := strings.TrimPrefix(name, "facet.")
		if len(entries) == 0 {
			return q, sort, direction, 400
		}
		var bucketIDs []string
		seen := make(map[string]bool, len(entries))
		for _, raw := range entries {
			if raw == "" || len(raw) > 256 {
				return q, sort, direction, 400
			}
			if !seen[raw] {
				seen[raw] = true
				bucketIDs = append(bucketIDs, raw)
			}
		}
		if isPlugin {
			if !offeredFacet(filters, field) {
				return q, sort, direction, 400
			}
			if q.Filter.Facets == nil {
				q.Filter.Facets = make(map[string][]string)
			}
			q.Filter.Facets[field] = bucketIDs
			continue
		}
		if !(frontend.CatalogueFacetFilter{Facet: field, BucketIDs: bucketIDs}).Apply(&q.Filter) {
			return q, sort, direction, 400
		}
	}

	if rawQuery := strings.TrimSpace(values.Get("query")); rawQuery != "" {
		if len(rawQuery) > 256 || (activeTab != nil && activeTab.Kind == "view" && !activeTab.Search) {
			return q, sort, direction, 400
		}
		q.Filter.Query = rawQuery
	}
	if kind := values.Get("kind"); kind != "" {
		ok := false
		kinds, _ := filters["kind"].([]string)
		for _, offered := range kinds {
			if kind == offered {
				ok = true
			}
		}
		if !ok {
			return q, sort, direction, 400
		}
		q.Types = []frontend.MediaType{frontend.MediaType(kind)}
	}
	if genre := values.Get("genre"); genre != "" {
		if filters["genre"] != true || len(genre) > 256 {
			return q, sort, direction, 400
		}
		q.Filter.Genres = append(q.Filter.Genres, genre)
	}
	if year := values.Get("year"); year != "" {
		n, e := strconv.Atoi(year)
		if filters["year"] != true || e != nil || n < 1 || n > 9999 {
			return q, sort, direction, 400
		}
		q.Filter.Years = append(q.Filter.Years, n)
	}
	if colID := values.Get("collectionId"); colID != "" {
		if isPlugin && strings.HasPrefix(colID, "facet:") {
			field, bucketID, ok := strings.Cut(strings.TrimPrefix(colID, "facet:"), ":")
			if !ok || !offeredFacet(filters, field) || bucketID == "" || len(bucketID) > 256 {
				return q, sort, direction, 400
			}
			if q.Filter.Facets == nil {
				q.Filter.Facets = make(map[string][]string)
			}
			if !slices.Contains(q.Filter.Facets[field], bucketID) {
				q.Filter.Facets[field] = append(q.Filter.Facets[field], bucketID)
			}
		} else {
			if filters["collectionId"] != true {
				return q, sort, direction, 400
			}
			colKey, e := ids.ParseRatingKeyGUID(colID)
			if e != nil || (colKey.Kind() != frontend.KindCollection && colKey.Kind() != frontend.KindSmart) {
				return q, sort, direction, 400
			}
			q.CollectionKey = colKey
		}
	}
	for _, name := range []string{"played", "favorite"} {
		if raw, exists := values[name]; exists {
			if filters[name] != true || (raw[0] != "true" && raw[0] != "false") {
				return q, sort, direction, 400
			}
			yes := raw[0] == "true"
			if name == "played" {
				q.Watched = &yes
			} else {
				q.Favorite = &yes
			}
		}
	}
	if values.Has("from") {
		// Only a whole title-ascending listing starts at a bucket, and only
		// from indexes: a filter could leave the read walking the library.
		bound, ok := jumpBucketStart(values.Get("from"))
		if !ok || isPlugin || q.Sort != frontend.SortTitle || q.Desc || q.Level != "" || q.CollectionKey != 0 || !unfilteredListing(values, q) {
			return q, sort, direction, 400
		}
		q.Filter.NameStartsWithOrGreater = bound
		q.IndexedOnly = true
	}
	return q, sort, direction, 0
}

// jumpBuckets are the library jump index's bucket keys in title-ascending
// order: '#' sorts before "a", '~' from "{" (past "z"), the catalogue's
// firstCharacter buckets.
const jumpBuckets = "#ABCDEFGHIJKLMNOPQRSTUVWXYZ~"

// unfilteredListing reports whether a listing request carries no search,
// filter or tab filter.
func unfilteredListing(values url.Values, q frontend.ItemQuery) bool {
	for name := range values {
		switch name {
		case "cursor", "limit", "sort", "direction", "tab", "from":
		default:
			return false
		}
	}
	return q.Filter.TabRules == nil && q.Filter.TabFallback == ""
}

// jumpBucketStart is the sort-title bound a listing starts at for a jump
// bucket key: '#' is the start of the list, a letter its lower case and
// '~' the first sort title past "z".
func jumpBucketStart(key string) (string, bool) {
	switch {
	case key == "#":
		return "", true
	case key == "~":
		return "{", true
	case len(key) == 1 && key[0] >= 'A' && key[0] <= 'Z':
		return strings.ToLower(key), true
	}
	return "", false
}

func markLandscapeTitles(ts []frontend.Title, view frontend.View) {
	if view.Card == "" {
		return
	}
	landscape := view.Card == "landscape"
	for i := range ts {
		if ts[i].KindPresentation == nil || ts[i].KindPresentation.CardShape == "" {
			ts[i].LandscapeCard = landscape
		}
	}
}

func libraryRowsTab(view frontend.View, requested string) (*frontend.ViewTab, error) {
	for j := range view.Tabs {
		tab := &view.Tabs[j]
		if requested == "" && tab.Kind == "recommended" {
			return tab, nil
		}
		if requested != "" && requested == tab.ID {
			if tab.Kind != "recommended" {
				return nil, frontend.ErrInvalidPreferences
			}
			return tab, nil
		}
	}
	if requested == "" || (len(view.Tabs) == 0 && requested == "recommended") {
		return nil, nil
	}
	return nil, frontend.ErrNotFound
}

func rowsTabView(view frontend.View, tab *frontend.ViewTab) frontend.View {
	if tab != nil && (tab.Card == "poster" || tab.Card == "landscape" || tab.Card == "square") {
		view.Card = tab.Card
	}
	return view
}

func markLandscapeRows(rows []frontend.Row, view frontend.View) {
	if view.Card == "" {
		return
	}
	landscape := view.Card == "landscape"
	for i := range rows {
		markLandscapeTitles(rows[i].Items, view)
		for j := range rows[i].Entries {
			if t := rows[i].Entries[j].Title; t != nil && (t.KindPresentation == nil || t.KindPresentation.CardShape == "") {
				t.LandscapeCard = landscape
			}
		}
	}
}

func (i *instance) libraryItems(w http.ResponseWriter, r *http.Request) {
	// Keep the grant record shared by the cursor and artwork checks for the
	// duration of this page. Each check still validates its own scope.
	r = r.WithContext(reqmemo.WithPageSnapshot(r.Context()))
	v, token, err := i.viewer(r)
	if err != nil {
		fail(w, err, r)
		return
	}
	from, startsAtBucket := r.URL.Query()["from"]
	if startsAtBucket && v.MaxContentRating != "" {
		if _, err := i.livePageScope(r, v, token); err != nil {
			fail(w, err, r)
			return
		}
		problem(w, 400, "request", "unsupported_library_query")
		return
	}
	views, err := i.host.Experience.Views(r.Context(), v)
	if err != nil {
		fail(w, err, r)
		return
	}
	id := r.PathValue("id")
	var view frontend.View
	found := false
	for _, candidate := range views {
		if candidate.ID == id {
			view = candidate
			found = true
			break
		}
	}
	// Even collection libraries must be published before Vela will browse them.
	if !found {
		problem(w, 404, "not-found", "not_found")
		return
	}
	library := i.offeredLibraryWire(view)
	q, sort, direction, errCode := libraryQuery(r, view, library)
	if errCode == 404 {
		problem(w, 404, "not-found", "not_found")
		return
	}
	if errCode != 0 {
		problem(w, 400, "request", "unsupported_library_query")
		return
	}
	scope, err := i.livePageScope(r, v, token)
	if err != nil {
		fail(w, err, r)
		return
	}
	cursorQuery := []any{"library-items", id, r.URL.Query().Get("tab"), q, q.Filter.TabRules, q.Filter.TabFallback}
	if startsAtBucket {
		// A listing starts at a bucket exactly where the jump index counts:
		// elsewhere its total would count the library's members.
		counter, ok := i.host.Experience.(frontend.LibraryJumpCounter)
		if ok {
			ok, err = counter.LibraryJumpScope(r.Context(), v, id)
			if err != nil {
				fail(w, err, r)
				return
			}
		}
		if !ok {
			problem(w, 400, "request", "unsupported_library_query")
			return
		}
		// '#' sets no bound, so the key itself binds the cursor.
		cursorQuery = append(cursorQuery, from)
	}
	c, err := i.readLiveCursor(r, scope, hashJSON(cursorQuery))
	if err != nil {
		fail(w, err, r)
		return
	}
	const offsetLimit = 10_000
	const seekLimit = 10_000_000
	seekable := view.PluginID == "" && view.KindKey == "" && q.Level == "" &&
		!startsAtBucket && r.URL.Query().Get("collectionId") == "" &&
		(view.Type == frontend.TypeMovie || view.Type == frontend.TypeShow || len(q.Types) == 1) &&
		frontend.IndexedSortSeekable(q.Sort)
	snapshot := hashJSON(views)
	if (c.After != 0 && !seekable) ||
		(c.PersonalAfter == 0 && c.Offset > offsetLimit && (c.After == 0 || c.Offset > seekLimit)) || (c.Snapshot != "" && c.Snapshot != snapshot) {
		fail(w, frontend.ErrLiveGuideStale)
		return
	}
	q.Offset = c.Offset
	if c.PersonalAfter != 0 {
		q.After, q.Offset = c.PersonalAfter, 0
	} else if c.After != 0 {
		q.After = c.After
		q.IndexedOnly = c.Offset > offsetLimit
	}
	if startsAtBucket {
		r = r.WithContext(frontend.WithLibraryJumpRead(r.Context()))
	}
	r = r.WithContext(frontend.WithLibraryCardPage(frontend.WithClientCatalogueCount(r.Context())))
	// Read the continuation alongside ordinary catalogue pages. A small
	// library can have an exact cheap total while a large one does not.
	// Both should use the same indexed read for the page boundary.
	readQuery := q
	inPageLookahead := seekable && c.Offset+q.Limit <= offsetLimit
	if inPageLookahead {
		readQuery.Limit++
	}
	page, err := i.host.Experience.LibraryItems(frontend.WithPluginLibraryOpen(r.Context()), v, requestDevice(r), id, readQuery)
	if c.After != 0 && errors.Is(err, frontend.ErrSeekUnavailable) {
		fail(w, frontend.ErrLiveGuideStale, r)
		return
	}
	if startsAtBucket && errors.Is(err, frontend.ErrNotAvailable) {
		// A bucket start is read from indexes or not at all.
		problem(w, 400, "request", "unsupported_library_query")
		return
	}
	if err != nil {
		fail(w, err, r)
		return
	}
	hasExtra := len(page.Items) > q.Limit
	if hasExtra {
		page.Items = page.Items[:q.Limit]
	}
	markLandscapeTitles(page.Items, view)
	converted, err := i.titles(r, v, token, page.Items)
	if err != nil {
		fail(w, err, r)
		return
	}
	entries := []object{}
	for _, title := range converted {
		entries = append(entries, object{"id": title["id"], "kind": "title", "title": title, "receiptToken": ""})
	}
	out := object{"library": library, "items": entries, "sort": sort, "direction": direction, "continuation": "exhausted"}
	if page.TotalExact && page.Total >= 0 {
		out["total"] = page.Total
	}
	expanding := page.Expanding
	more := len(page.Items) == q.Limit
	var lastKey frontend.RatingKey
	personal := false
	if more {
		lastKey = page.Items[len(page.Items)-1].Key
		indexedSort := q.Sort == "" || (q.Sort == frontend.SortTitle && !q.Desc) || (q.Sort == frontend.SortAdded && q.Desc)
		personal = lastKey.IsLocalPersonalKey() && (q.Level == "video" || q.Level == "folder") &&
			indexedSort && q.Favorite == nil && q.Watched == nil && q.Filter.Query == "" && len(q.Filter.TitleFilters) == 0
	}
	// Only indexed catalogue and local personal cursors can continue by key.
	nextOffset := c.Offset + len(page.Items)
	if more && !personal && (((!seekable || lastKey == 0) && nextOffset > offsetLimit) || nextOffset > seekLimit) {
		more = false
	}
	if more {
		exact := page.TotalExact && page.Total >= 0
		hasMore := hasExtra || (exact && nextOffset < page.Total)
		deepSeek := !personal && nextOffset > offsetLimit
		if (!exact && !inPageLookahead) || (hasMore && deepSeek) {
			// A total can prove there are more items without proving that
			// the indexed reader can continue from this boundary.
			nextQuery := q
			nextQuery.Offset = nextOffset
			if personal {
				nextQuery.After, nextQuery.Offset = lastKey, 0
			} else if seekable {
				nextQuery.After = lastKey
				nextQuery.IndexedOnly = nextOffset > offsetLimit
			}
			nextQuery.Limit = 1
			nextQuery.CheapTotal = false
			more, e := i.host.Experience.LibraryItems(r.Context(), v, requestDevice(r), id, nextQuery)
			if deepSeek && (errors.Is(e, frontend.ErrSeekUnavailable) || errors.Is(e, frontend.ErrNotAvailable)) {
				more, e = frontend.Page{}, nil
			}
			if seekable && errors.Is(e, frontend.ErrSeekUnavailable) {
				fail(w, frontend.ErrLiveGuideStale, r)
				return
			}
			if startsAtBucket && errors.Is(e, frontend.ErrNotAvailable) {
				problem(w, 400, "request", "unsupported_library_query")
				return
			}
			if e != nil {
				fail(w, e, r)
				return
			}
			// The one-item lookahead never reports a fill: the first page already
			// waited for it, and a flag here would make the client reload the list.
			hasMore = len(more.Items) > 0
		}
		if hasMore {
			c.After, c.PersonalAfter = 0, 0
			if personal {
				c.PersonalAfter = lastKey
			} else if seekable {
				c.After = lastKey
			}
			next, e := i.nextLiveCursor(c, nextOffset, snapshot)
			if e != nil {
				fail(w, e, r)
				return
			}
			out["continuation"], out["nextCursor"] = "more", next
		}
	}
	if expanding {
		out["expanding"] = true
	}
	varyLanguage(w)
	cache(w, r, out)
}

// libraryJump is a title-ascending listing's jump index: how many titles
// each first-character bucket holds, in listing order. The counts come from
// one read of the catalogue's maintained tally, so a request costs the same
// however large the library is. Libraries the tally cannot count (plugin,
// owned, collection or rule-restricted libraries, restricted viewers, tab
// filters) and a tally that cannot answer within its budget answer no
// buckets.
func (i *instance) libraryJump(w http.ResponseWriter, r *http.Request) {
	v, token, err := i.viewer(r)
	if err != nil {
		fail(w, err, r)
		return
	}
	for name, entries := range r.URL.Query() {
		if (name != "tab" && name != "sort" && name != "direction") || len(entries) != 1 {
			problem(w, 400, "request", "unsupported_library_query")
			return
		}
	}
	// The same grant checks as the listing.
	if _, err := i.livePageScope(r, v, token); err != nil {
		fail(w, err, r)
		return
	}
	empty := object{"buckets": []object{}, "total": 0}
	if v.MaxContentRating != "" {
		// A rating-limited viewer's library list probes each library;
		// the tally does not count for that viewer anyway, so every
		// library answers no buckets once the order is title ascending.
		values := r.URL.Query()
		if (values.Has("sort") && values.Get("sort") != string(frontend.SortTitle)) || (values.Has("direction") && values.Get("direction") != "asc") {
			problem(w, 400, "request", "unsupported_library_query")
			return
		}
		cache(w, r, empty)
		return
	}
	id := r.PathValue("id")
	view, err := i.loadRowLibrary(r, v, id)
	if errors.Is(err, frontend.ErrNotFound) {
		problem(w, 404, "not-found", "not_found")
		return
	}
	if err != nil {
		fail(w, err, r)
		return
	}
	q, _, _, errCode := libraryQuery(r, view, i.offeredLibraryWire(view))
	if errCode == 404 {
		problem(w, 404, "not-found", "not_found")
		return
	}
	if errCode != 0 || q.Sort != frontend.SortTitle || q.Desc {
		problem(w, 400, "request", "unsupported_library_query")
		return
	}
	counter, ok := i.host.Experience.(frontend.LibraryJumpCounter)
	if !ok || view.PluginID != "" || view.KindKey != "" || q.Level != "" || q.Filter.TabRules != nil || q.Filter.TabFallback != "" {
		cache(w, r, empty)
		return
	}
	counts, ok, err := counter.LibraryJumpCounts(r.Context(), v, id)
	if err != nil {
		fail(w, err, r)
		return
	}
	byKey := make(map[string]int, len(counts))
	for _, c := range counts {
		if !strings.Contains(jumpBuckets, c.Key) || len(c.Key) != 1 || c.Count < 0 {
			ok = false
		}
		byKey[c.Key] += c.Count
	}
	if !ok {
		cache(w, r, empty)
		return
	}
	buckets, total := []object{}, 0
	for _, key := range jumpBuckets {
		count := byKey[string(key)]
		if count == 0 {
			continue
		}
		label := string(key)
		if key == '~' {
			label = "…"
		}
		buckets = append(buckets, object{"key": string(key), "label": label, "count": count})
		total += count
	}
	cache(w, r, object{"buckets": buckets, "total": total})
}

func (i *instance) libraryFacets(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(i.host.Experience.NoProviderWait(r.Context()))
	v, token, err := i.viewer(r)
	if err != nil {
		fail(w, err, r)
		return
	}
	values := r.URL.Query()
	for name, entries := range values {
		switch name {
		case "cursor", "limit", "query", "level", "tab":
		default:
			problem(w, 400, "request", "unsupported_library_query")
			return
		}
		if len(entries) != 1 {
			problem(w, 400, "request", "unsupported_library_query")
			return
		}
	}
	query := strings.TrimSpace(values.Get("query"))
	if len(query) > 256 {
		problem(w, 400, "request", "unsupported_library_query")
		return
	}
	level := strings.TrimSpace(values.Get("level"))
	if len(level) > 64 {
		problem(w, 400, "request", "unsupported_library_query")
		return
	}
	tabKey := strings.TrimSpace(values.Get("tab"))
	views, err := i.host.Experience.Views(r.Context(), v)
	if err != nil {
		fail(w, err, r)
		return
	}
	id := r.PathValue("id")
	field := r.PathValue("field")
	var view frontend.View
	found := false
	for _, candidate := range views {
		if candidate.ID == id {
			view = candidate
			found = true
			break
		}
	}
	if !found {
		problem(w, 404, "not-found", "not_found")
		return
	}
	if tabKey != "" {
		matchedTab := false
		for _, t := range view.Tabs {
			if t.ID == tabKey {
				matchedTab = true
				if level != "" && t.Level != "" && level != t.Level {
					problem(w, 400, "request", "unsupported_library_query")
					return
				}
				if level == "" {
					level = t.Level
				}
				break
			}
		}
		if !matchedTab {
			problem(w, 404, "not-found", "not_found")
			return
		}
	}
	declared := false
	for _, f := range view.Facets {
		if f.ID == field {
			declared = true
			break
		}
	}
	bucketReader, hasBuckets := i.host.Experience.(frontend.LibraryFacetBuckets)
	if !declared || !hasBuckets {
		problem(w, 404, "not-found", "not_found")
		return
	}
	pageLimit := limit(r)
	scope, err := i.livePageScope(r, v, token)
	if err != nil {
		fail(w, err, r)
		return
	}
	c, err := i.readLiveCursor(r, scope, hashJSON([]any{"library-facets", id, field, level, query, pageLimit}))
	if err != nil {
		fail(w, err, r)
		return
	}
	snapshot := hashJSON(views)
	if c.Offset > 10000 || (c.Snapshot != "" && c.Snapshot != snapshot) {
		fail(w, frontend.ErrLiveGuideStale)
		return
	}
	var buckets []frontend.FacetBucket
	if level != "" {
		if levelReader, ok := i.host.Experience.(frontend.LibraryFacetBucketsAtLevel); ok {
			buckets, err = levelReader.LibraryFacetBucketsAtLevel(r.Context(), v, requestDevice(r), id, level, field)
		} else {
			buckets, err = bucketReader.LibraryFacetBuckets(r.Context(), v, requestDevice(r), id, field)
		}
	} else {
		buckets, err = bucketReader.LibraryFacetBuckets(r.Context(), v, requestDevice(r), id, field)
	}
	if err != nil {
		fail(w, err, r)
		return
	}
	incomplete := slices.ContainsFunc(buckets, func(b frontend.FacetBucket) bool {
		return b.CountLowerBound
	})
	if query != "" {
		needle := strings.ToLower(query)
		filtered := buckets[:0]
		for _, b := range buckets {
			if strings.Contains(strings.ToLower(b.Label), needle) || strings.Contains(strings.ToLower(b.ID), needle) {
				filtered = append(filtered, b)
			}
		}
		buckets = filtered
	}
	start := min(c.Offset, len(buckets))
	end := min(start+pageLimit, len(buckets))
	items := make([]object, 0, end-start)
	for _, b := range buckets[start:end] {
		item := object{"id": b.ID, "label": b.Label, "count": b.Count}
		if b.CountLowerBound {
			item["countLowerBound"] = true
		}
		items = append(items, item)
	}
	out := object{"items": items, "continuation": "exhausted"}
	if incomplete {
		out["continuation"] = "unknown"
	}
	if end < len(buckets) {
		next, e := i.nextLiveCursor(c, end, snapshot)
		if e != nil {
			fail(w, e, r)
			return
		}
		out["continuation"], out["nextCursor"] = "more", next
	}
	cache(w, r, out)
}

func (i *instance) libraryRows(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(i.host.Experience.NoProviderWait(r.Context()))
	v, token, err := i.viewer(r)
	if err != nil {
		fail(w, err, r)
		return
	}
	for name, entries := range r.URL.Query() {
		switch name {
		case "cursor", "limit", "tab":
		default:
			problem(w, 400, "request", "unsupported_library_query")
			return
		}
		if len(entries) != 1 {
			problem(w, 400, "request", "unsupported_library_query")
			return
		}
	}
	id := r.PathValue("id")
	view, err := i.loadRowLibrary(r, v, id)
	if errors.Is(err, frontend.ErrNotFound) {
		problem(w, 404, "not-found", "not_found")
		return
	}
	if err != nil {
		fail(w, err, r)
		return
	}
	tabID := strings.TrimSpace(r.URL.Query().Get("tab"))
	activeTab, err := libraryRowsTab(view, tabID)
	if errors.Is(err, frontend.ErrInvalidPreferences) {
		problem(w, 400, "request", "unsupported_library_query")
		return
	}
	if err != nil {
		problem(w, 404, "not-found", "not_found")
		return
	}
	if view.PluginID != "" || view.KindKey != "" {
		reader, ok := i.host.Experience.(frontend.PluginLibraryRowsReader)
		if !ok {
			if !noCursor(w, r) {
				return
			}
			cache(w, r, object{"items": []object{}, "continuation": "exhausted"})
			return
		}
		pageLimit := limit(r)
		scope, err := i.livePageScope(r, v, token)
		if err != nil {
			fail(w, err, r)
			return
		}
		c, err := i.readLiveCursor(r, scope, hashJSON([]any{"library-rows", id, tabID, pageLimit}))
		if err != nil {
			fail(w, err, r)
			return
		}
		// Plugin cursors use the complete library publication revision.
		views, err := i.host.Experience.Views(r.Context(), v)
		if err != nil {
			fail(w, err, r)
			return
		}
		snapshot := hashJSON(views)
		if c.Offset > 10000 || (c.Snapshot != "" && c.Snapshot != snapshot) {
			fail(w, frontend.ErrLiveGuideStale)
			return
		}
		ctx := r.Context()
		if c.Offset == 0 {
			ctx = frontend.WithPluginLibraryOpen(ctx)
		}
		result, err := reader.PluginLibraryRows(ctx, v, requestDevice(r), id, tabID)
		if err != nil {
			fail(w, err, r)
			return
		}
		srcRows := slices.Clone(result.Rows)
		locale := rowtext.Locale(requestDevice(r).Language)
		for n := range srcRows {
			srcRows[n].Title = srcRows[n].TitleMessage.Render(locale, srcRows[n].Title)
		}
		assignRowKeys(srcRows)
		start := min(c.Offset, len(srcRows))
		end := min(start+pageLimit, len(srcRows))
		pageRows := srcRows[start:end]
		effectiveView := rowsTabView(view, activeTab)
		markLandscapeRows(pageRows, effectiveView)
		rows, err := i.rowsToWire(r, v, token, pageRows, &effectiveView, nil, false, DefaultRowItemLimit)
		if err != nil {
			fail(w, err, r)
			return
		}
		out := object{"items": rows, "continuation": "exhausted"}
		if end < len(srcRows) {
			next, e := i.nextLiveCursor(c, end, snapshot)
			if e != nil {
				fail(w, e, r)
				return
			}
			out["continuation"], out["nextCursor"] = "more", next
		} else if result.ScanTruncated {
			out["continuation"] = "unknown"
		}
		varyLanguage(w)
		if result.ScanTruncated || result.Pending {
			send(w, http.StatusOK, out)
			return
		}
		cache(w, r, out)
		return
	}
	if !noCursor(w, r) {
		return
	}
	sub := r.Clone(context.WithValue(r.Context(), rowLibraryViewKey{}, view))
	sub.SetPathValue("id", "")
	q := url.Values{}
	q.Set("placement", string(frontend.PlacementLibrary))
	q.Set("libraryId", id)
	if activeTab != nil {
		tabID = activeTab.ID
	}
	if tabID != "" {
		q.Set("tab", tabID)
	}
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		q.Set("limit", rawLimit)
	}
	subURL := *r.URL
	subURL.RawQuery = q.Encode()
	sub.URL = &subURL
	rows, more, err := i.home(sub, v, token)
	if err != nil {
		fail(w, err, r)
		return
	}
	continuation := "exhausted"
	if more {
		continuation = "unknown"
	}
	varyLanguage(w)
	cache(w, r, object{"items": rows, "continuation": continuation})
}

func collectionNeedsLogo(c frontend.Collection) bool {
	return c.Key.IsHomeNetwork() || c.BrandColor != "" || c.LogoIsWordmark
}

func (i *instance) collectionsWire(r *http.Request, v *frontend.Viewer, token string, cols []frontend.Collection) ([]object, error) {
	art := map[frontend.RatingKey][]object{}
	if len(cols) > 0 && i.host.ImageGrants != nil {
		kinds := []string{frontend.ImagePoster, frontend.ImageBackdrop}
		if slices.ContainsFunc(cols, collectionNeedsLogo) {
			kinds = append(kinds, frontend.ImageLogo)
		}
		if signer, ok := i.host.ImageGrants.(frontend.ImagePageSigner); ok {
			titles := make([]frontend.Title, 0, len(cols))
			seen := make(map[frontend.RatingKey]bool, len(cols))
			for _, col := range cols {
				if !seen[col.Key] {
					seen[col.Key] = true
					titles = append(titles, frontend.Title{Key: col.Key})
				}
			}
			images, err := signer.SignPage(r.Context(), frontend.ImagePageRequest{
				Credential: token,
				Device:     requestDevice(r),
				Titles:     titles,
				Kinds:      kinds,
			})
			if err != nil {
				return nil, err
			}
			for _, item := range images {
				for _, g := range item.Images {
					im := g.Image
					if im.Path == "" || g.Secret == "" {
						continue
					}
					art[item.Item] = append(art[item.Item], object{
						"id":        hash(im.Path),
						"kind":      im.Kind,
						"tag":       im.Tag,
						"sizes":     []object{imageSize(im, g.Secret)},
						"blurHash":  im.BlurHash,
						"thumbHash": im.ThumbHash,
					})
				}
			}
		} else if artReader, hasArt := i.host.Experience.(frontend.ItemArtwork); hasArt {
			seen := make(map[frontend.RatingKey]bool, len(cols))
			for _, col := range cols {
				if seen[col.Key] {
					continue
				}
				seen[col.Key] = true
				imgs, ok, err := artReader.ItemArtwork(r.Context(), v, requestDevice(r), col.Key)
				if err != nil || !ok {
					continue
				}
				for _, im := range imgs {
					if !slices.Contains(kinds, im.Kind) || im.Path == "" {
						continue
					}
					secret, err := i.host.ImageGrants.Issue(r.Context(), frontend.ImageGrantRequest{
						Credential: token,
						Device:     requestDevice(r),
						Item:       col.Key,
						Image:      im,
					})
					if err != nil || secret == "" {
						continue
					}
					art[col.Key] = append(art[col.Key], object{
						"id":        hash(im.Path),
						"kind":      im.Kind,
						"tag":       im.Tag,
						"sizes":     []object{imageSize(im, secret)},
						"blurHash":  im.BlurHash,
						"thumbHash": im.ThumbHash,
					})
				}
			}
		}
	}
	out := make([]object, 0, len(cols))
	for _, col := range cols {
		colID := ids.RatingKeyGUID(col.Key)
		images := art[col.Key]
		if images == nil {
			images = []object{}
		}
		entry := object{
			"id":          colID,
			"name":        col.Title,
			"summary":     col.Summary,
			"defaultSort": "server",
			"artwork":     images,
		}
		if !col.Key.IsHomeNetwork() {
			entry["itemCount"] = col.ChildCount
		}
		setNetworkCardBrand(entry, col.BrandColor, col.LogoIsWordmark)
		if col.SortTitle != "" {
			entry["sortTitle"] = col.SortTitle
		}
		out = append(out, entry)
	}
	return out, nil
}

func setNetworkCardBrand(card object, color string, wordmark bool) {
	if color != "" {
		card["brandColor"] = color
	}
	if color != "" || wordmark {
		card["logoIsWordmark"] = wordmark
	}
}

func (i *instance) facetCollectionsWire(r *http.Request, v *frontend.Viewer, token, facetField string, view frontend.View, items []frontend.FacetCollection) ([]object, error) {
	var newest []frontend.Title
	seen := make(map[frontend.RatingKey]bool, len(items))
	for _, fc := range items {
		if fc.NewestItem != nil && !seen[fc.NewestItem.Key] {
			seen[fc.NewestItem.Key] = true
			t := *fc.NewestItem
			if view.Card != "" {
				if t.KindPresentation == nil || t.KindPresentation.CardShape == "" {
					t.LandscapeCard = view.Card == "landscape"
				}
			}
			newest = append(newest, t)
		}
	}
	art, err := i.titleArtworkBatch(r, v, token, newest)
	if err != nil {
		return nil, err
	}
	entries := make([]object, 0, len(items))
	for _, fc := range items {
		colID := "facet:" + facetField + ":" + fc.ID
		images := []object{}
		if fc.NewestItem != nil {
			if a := art[fc.NewestItem.Key]; a != nil {
				images = a
			}
		}
		col := object{
			"id":        colID,
			"name":      fc.Name,
			"summary":   "",
			"itemCount": fc.ItemCount,
			"artwork":   images,
		}
		if network := fc.NetworkArtwork; network.BrandColor != "" {
			setNetworkCardBrand(col, network.BrandColor, network.LogoIsWordmark)
			if network.LogoURL != "" {
				col["artwork"] = append([]object{{
					"id":    hash(network.LogoURL),
					"kind":  frontend.ImageLogo,
					"tag":   hash(network.LogoURL),
					"sizes": []object{{"url": network.LogoURL, "width": 0, "height": 0}},
				}}, images...)
			}
		}
		if fc.CountLowerBound {
			col["countLowerBound"] = true
		}
		entry := object{
			"id":           colID,
			"kind":         "collection",
			"collection":   col,
			"receiptToken": "",
		}
		setNetworkCardBrand(entry, fc.NetworkArtwork.BrandColor, fc.NetworkArtwork.LogoIsWordmark)
		entries = append(entries, entry)
	}
	return entries, nil
}

func (i *instance) libraryCollections(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(i.host.Experience.NoProviderWait(r.Context()))
	v, token, err := i.viewer(r)
	if err != nil {
		fail(w, err, r)
		return
	}
	values := r.URL.Query()
	for name, entries := range values {
		switch name {
		case "cursor", "limit", "tab", "query":
		default:
			problem(w, 400, "request", "unsupported_library_query")
			return
		}
		if len(entries) != 1 {
			problem(w, 400, "request", "unsupported_library_query")
			return
		}
	}
	tabKey := values.Get("tab")
	query := strings.TrimSpace(values.Get("query"))
	if utf8.RuneCountInString(query) > 100 {
		problem(w, 400, "request", "unsupported_library_query")
		return
	}
	views, err := i.host.Experience.Views(r.Context(), v)
	if err != nil {
		fail(w, err, r)
		return
	}
	id := r.PathValue("id")
	var view frontend.View
	found := false
	for _, candidate := range views {
		if candidate.ID == id {
			view = candidate
			found = true
			break
		}
	}
	if !found {
		problem(w, 404, "not-found", "not_found")
		return
	}

	isPlugin := view.PluginID != "" || view.KindKey != ""
	var selectedTab frontend.ViewTab
	hasSelected := false
	if isPlugin || len(view.Tabs) > 0 {
		if tabKey != "" {
			for _, t := range view.Tabs {
				if t.ID == tabKey && (t.Kind == "collections" || t.Kind == "people") {
					hasSelected = true
					selectedTab = t
					break
				}
			}
			if !hasSelected {
				problem(w, 404, "not-found", "not_found")
				return
			}
		} else {
			for _, t := range view.Tabs {
				if isPlugin {
					if (t.Kind == "collections" || t.Kind == "people") && t.Facet != "" {
						hasSelected = true
						selectedTab = t
						break
					}
				} else if t.Kind == "collections" || t.Kind == "people" {
					hasSelected = true
					selectedTab = t
					break
				}
			}
		}
		if query != "" && (!hasSelected || !selectedTab.Search) {
			problem(w, 400, "request", "unsupported_library_query")
			return
		}
	} else {
		if tabKey != "" && tabKey != "collections" {
			problem(w, 404, "not-found", "not_found")
			return
		}
		if query != "" {
			problem(w, 400, "request", "unsupported_library_query")
			return
		}
	}

	pageLimit := limit(r)
	scope, err := i.livePageScope(r, v, token)
	if err != nil {
		fail(w, err, r)
		return
	}
	c, err := i.readLiveCursor(r, scope, hashJSON([]any{"library-collections", id, tabKey, query, pageLimit}))
	if err != nil {
		fail(w, err, r)
		return
	}
	snapshot := hashJSON(views)
	if c.Offset > 10000 || (c.Snapshot != "" && c.Snapshot != snapshot) {
		fail(w, frontend.ErrLiveGuideStale)
		return
	}

	if hasSelected && selectedTab.Kind == "people" {
		peopleReader, hasPeople := i.host.Experience.(frontend.LibraryFacetPeople)
		if selectedTab.Facet == "" || !hasPeople {
			cache(w, r, object{"items": []object{}, "continuation": "exhausted"})
			return
		}
		fpPage, err := peopleReader.LibraryFacetPeople(r.Context(), v, requestDevice(r), id, selectedTab.Facet, selectedTab.Order, frontend.PageQuery{
			Offset: c.Offset,
			Limit:  pageLimit,
			Query:  query,
			Level:  selectedTab.Level,
		})
		if err != nil {
			fail(w, err, r)
			return
		}
		entries, err := i.facetPeopleWire(r, token, fpPage.Items)
		if err != nil {
			fail(w, err, r)
			return
		}
		out := object{"items": entries, "continuation": "exhausted"}
		if fpPage.More {
			next, err := i.nextLiveCursor(c, c.Offset+len(fpPage.Items), snapshot)
			if err != nil {
				fail(w, err, r)
				return
			}
			out["continuation"], out["nextCursor"] = "more", next
		}
		cache(w, r, out)
		return
	}

	if hasSelected && selectedTab.Kind == "collections" && selectedTab.Facet != "" {
		colReader, hasCols := i.host.Experience.(frontend.LibraryFacetCollections)
		if !hasCols {
			cache(w, r, object{"items": []object{}, "continuation": "exhausted"})
			return
		}
		facetField := selectedTab.Facet
		if !isPlugin {
			if canon, ok := frontend.NormalizeCatalogueTabFacet(frontend.TabCollections, facetField); ok && canon != "" {
				facetField = canon
			}
		}
		fcPage, err := colReader.LibraryFacetCollections(r.Context(), v, requestDevice(r), id, facetField, selectedTab.Order, frontend.PageQuery{
			Offset: c.Offset,
			Limit:  pageLimit,
			Query:  query,
			Level:  selectedTab.Level,
		})
		if err != nil {
			fail(w, err, r)
			return
		}
		entries, err := i.facetCollectionsWire(r, v, token, facetField, view, fcPage.Items)
		if err != nil {
			fail(w, err, r)
			return
		}
		out := object{"items": entries, "continuation": "exhausted"}
		if fcPage.Incomplete {
			out["continuation"] = "unknown"
		}
		if fcPage.More {
			next, err := i.nextLiveCursor(c, c.Offset+len(fcPage.Items), snapshot)
			if err != nil {
				fail(w, err, r)
				return
			}
			out["continuation"], out["nextCursor"] = "more", next
		}
		cache(w, r, out)
		return
	}

	if isPlugin {
		cache(w, r, object{"items": []object{}, "continuation": "exhausted"})
		return
	}

	var colTypes []frontend.MediaType
	if view.Type != "" {
		colTypes = []frontend.MediaType{view.Type}
	}
	colPage, err := i.host.Experience.Collections(r.Context(), v, requestDevice(r), frontend.CollectionQuery{
		NoTotal:  true,
		Revision: c.CollectionRevision,
		After:    c.CollectionAfter,
		ViewID:   id,
		Query:    query,
		Types:    colTypes,
		Offset:   c.Offset,
		Limit:    pageLimit + 1,
	})
	if err != nil {
		fail(w, err, r)
		return
	}
	if c.Offset > 0 && c.CollectionRevision != colPage.Revision {
		fail(w, frontend.ErrRowViewStale, r)
		return
	}
	c.CollectionRevision = colPage.Revision
	items := colPage.Items
	hasMore := false
	if len(items) > pageLimit {
		items = items[:pageLimit]
		hasMore = true
	} else if c.Offset+len(items) < colPage.Total {
		hasMore = true
	}
	converted, err := i.collectionsWire(r, v, token, items)
	if err != nil {
		fail(w, err, r)
		return
	}
	entries := make([]object, 0, len(converted))
	for _, col := range converted {
		entries = append(entries, object{
			"id":           col["id"],
			"kind":         "collection",
			"collection":   col,
			"receiptToken": "",
		})
	}
	out := object{"items": entries, "continuation": "exhausted"}
	if hasMore {
		if len(items) > 0 {
			c.CollectionAfter = items[len(items)-1].Key
		}
		next, err := i.nextLiveCursor(c, c.Offset+len(items), snapshot)
		if err != nil {
			fail(w, err, r)
			return
		}
		out["continuation"], out["nextCursor"] = "more", next
	}
	cache(w, r, out)
}

// addGenreNames lists a library's genres (server order) in
// browse.filters.genres, so a client can offer a Genres view. A library
// whose genres cannot be listed keeps the plain genre filter.
func (i *instance) addGenreNames(r *http.Request, v *frontend.Viewer, view frontend.View, wire object) {
	browse, _ := wire["browse"].(object)
	filters, _ := browse["filters"].(object)
	if filters == nil || filters["genre"] != true {
		return
	}
	values, err := i.host.Experience.Facets(r.Context(), v, requestDevice(r), view.ID, "genre")
	if err != nil {
		return
	}
	names := make([]string, 0, len(values))
	for _, f := range values {
		if f.Title != "" {
			names = append(names, f.Title)
		}
	}
	filters["genres"] = names
}
