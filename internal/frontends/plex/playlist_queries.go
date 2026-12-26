package plex

import (
	"cmp"
	"context"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

var playlistSortDefs = []sortDef{{"titleSort", "Name", "asc"}, {"addedAt", "Date Added", "desc"}, {"lastViewedAt", "Last Played", "desc"}, {"viewCount", "Play Count", "desc"}, {"duration", "Duration", "desc"}, {"mediaCount", "Item Count", "desc"}}

type playlistSort struct {
	key, dir string
	scope    frontend.MediaType
}

type playlistQuery struct {
	sorts []playlistSort
	limit int
}

func playlistSorts(active []playlistSort, enabled bool) []model.Sort {
	var primary playlistSort
	if len(active) > 0 {
		primary = active[0]
	}
	var out []model.Sort
	for _, d := range playlistSortDefs {
		row := model.Sort{Key: d.key, DescKey: d.key + ":desc", Title: d.title, DefaultDirection: d.defDir}
		if d.key == "titleSort" {
			row.Default = "asc"
		}
		row.Active = model.Ptr(enabled && (primary.key == d.key || primary.key == "" && d.key == "titleSort"))
		if *row.Active {
			row.ActiveDirection = cmp.Or(primary.dir, d.defDir)
		}
		out = append(out, row)
	}
	return out
}

func playlistMeta(r *http.Request, query playlistQuery) *model.Meta {
	q := r.URL.Query()
	keep := url.Values{}
	for _, key := range []string{"playlistType", "sectionID", "type"} {
		if q.Has(key) {
			keep[key] = q[key]
		}
	}
	key := r.URL.Path
	if enc := keep.Encode(); enc != "" {
		key += "?" + enc
	}
	return &model.Meta{Type: []model.MetaType{{Key: key, Type: "playlist", Title: "Playlists", Active: r.URL.Path == "/playlists", Sort: playlistSorts(query.sorts, r.URL.Path == "/playlists")}}}
}

func (s *Server) handlePlaylistSorts(w http.ResponseWriter, r *http.Request) {
	mc := &model.MediaContainer{}
	for _, d := range playlistSortDefs {
		mc.Directory = append(mc.Directory, model.Directory{Key: d.key, Title: d.title})
	}
	mc.Size = len(mc.Directory)
	s.write(w, r, mc)
}

func (s *Server) playlistListingMetadata(ctx context.Context, pl *frontend.Playlist) model.Metadata {
	var st frontend.WatchStatus
	var hasState bool
	pr := FromContext(ctx)
	if s.state() != nil && pr != nil && pr.User != nil {
		if loaded, err := s.state().Get(ctx, pr.User.ID, pl.Key); err == nil {
			st, hasState = loaded, true
		}
	}
	return s.playlistListingMetadataWithState(ctx, pl, s.playlistType(ctx, pl), st, hasState, s.playlistRuntimeRows(ctx, pl.Items))
}

func playlistHasWatchState(st frontend.WatchStatus, present bool) bool {
	return present && (!st.UpdatedAt.IsZero() || st.ViewCount > 0 || !st.LastViewedAt.IsZero())
}

func playlistLastViewed(pl frontend.Playlist, st frontend.WatchStatus, present bool) int64 {
	if playlistHasWatchState(st, present) {
		return unixOrZero(st.LastViewedAt)
	}
	if added := unixOrZero(pl.AddedAt); added != 0 {
		return added
	}
	return unixOrZero(pl.UpdatedAt)
}

func (s *Server) playlistListingMetadataWithState(ctx context.Context, pl *frontend.Playlist, playlistType string, st frontend.WatchStatus, hasState bool, known map[frontend.RatingKey]frontend.Title) model.Metadata {
	md := s.playlistMetadataOfType(ctx, pl, playlistType, known)
	applyPlaylistListingWatch(&md, pl, st, hasState)
	return md
}

func applyPlaylistListingWatch(md *model.Metadata, pl *frontend.Playlist, st frontend.WatchStatus, hasState bool) {
	md.ViewCount = 1
	md.LastViewedAt = playlistLastViewed(*pl, st, hasState)
	if playlistHasWatchState(st, hasState) {
		md.ViewCount = st.ViewCount
		md.ViewOffset = st.ViewOffset.Milliseconds()
		md.UserRating = st.UserRating
		md.LastRatedAt = unixOrZero(st.LastRatedAt)
	}
}

func parsePlaylistQuery(q url.Values, items bool) (playlistQuery, int) {
	var query playlistQuery
	if q.Has("parentIndex") {
		return query, 500
	}
	for _, key := range []string{"limit", "parent"} {
		if q.Has(key) {
			value, err := strconv.Atoi(q.Get(key))
			if err != nil {
				return query, 500
			}
			if key == "limit" {
				query.limit = max(value, 0)
			}
		}
	}
	if q.Has("resolution") {
		for _, v := range strings.Split(q.Get("resolution"), ",") {
			switch v {
			case "sd", "480", "576", "720", "1080", "2k", "4k", "8k":
			default:
				return query, 500
			}
		}
	}
	if q.Has("type") {
		if _, err := strconv.Atoi(q.Get("type")); err != nil {
			if items {
				return query, 400
			}
			return query, 500
		}
	}
	defs := playlistSortDefs
	if items {
		defs = slices.Concat(defs, sortDefs)
	}
	if v := q.Get("sort"); v != "" {
		for _, part := range strings.Split(v, ",") {
			key, dir := parseSortTerm(part)
			i := slices.IndexFunc(defs, func(d sortDef) bool { return d.key == key })
			if i < 0 {
				return query, 500
			}
			raw, _, _ := strings.Cut(strings.TrimSpace(part), ":")
			var scope frontend.MediaType
			if prefix, _, ok := strings.Cut(raw, "."); ok {
				scope = typeFromParam(prefix)
			}
			query.sorts = append(query.sorts, playlistSort{key: key, dir: cmp.Or(dir, defs[i].defDir), scope: scope})
		}
	}
	return query, 0
}

func (query playlistQuery) total(n int) int {
	if query.limit > 0 {
		return min(query.limit, n)
	}
	return n
}

func (s playlistSort) order(result int) int {
	if s.dir == "desc" {
		return -result
	}
	return result
}

func comparePlaylistHeaders(a, b model.Metadata, key string) int {
	switch key {
	case "mediaCount":
		var left, right int
		if a.LeafCount != nil {
			left = *a.LeafCount
		}
		if b.LeafCount != nil {
			right = *b.LeafCount
		}
		return cmp.Compare(left, right)
	case "duration":
		return cmp.Compare(a.Duration, b.Duration)
	case "addedAt":
		return cmp.Compare(a.AddedAt, b.AddedAt)
	case "lastViewedAt":
		return cmp.Compare(a.LastViewedAt, b.LastViewedAt)
	case "viewCount":
		return cmp.Compare(a.ViewCount, b.ViewCount)
	default:
		return strings.Compare(strings.ToLower(cmp.Or(a.TitleSort, a.Title)), strings.ToLower(cmp.Or(b.TitleSort, b.Title)))
	}
}

func (s *Server) writePlaylistListing(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pr := FromContext(ctx)
	q := r.URL.Query()
	query, status := parsePlaylistQuery(q, false)
	if status != 0 {
		writeHTTPError(w, status)
		return
	}
	mc := &model.MediaContainer{}
	if q.Get("includeMeta") == "1" {
		mc.Meta = playlistMeta(r, query)
	}
	var rows []model.Metadata
	durationSort := slices.ContainsFunc(query.sorts, func(sort playlistSort) bool { return sort.key == "duration" })
	staticPlaylists := map[string]*frontend.Playlist{}
	deferredSmart := map[string]*frontend.Playlist{}
	summarySort := durationSort || slices.ContainsFunc(query.sorts, func(sort playlistSort) bool { return sort.key == "mediaCount" })
	var pluginTitles map[frontend.RatingKey]frontend.Title
	allowedType := func(typ string) bool {
		return q.Get("playlistType") == "" || slices.Contains(strings.Split(q.Get("playlistType"), ","), typ)
	}
	allowedKind := !q.Has("type") || q.Get("type") == "15" || q.Get("type") == "-1"
	titleContains := func(title string) bool {
		return strings.Contains(strings.ToLower(title), strings.ToLower(q.Get("title")))
	}
	var pageMembers frontend.PlaylistMemberLoader
	if s.playlists() != nil && pr.User != nil {
		var pls []frontend.Playlist
		var err error
		headers, indexed := s.playlists().(frontend.PlaylistHeaderLister)
		loader, batch := s.playlists().(frontend.PlaylistMemberLoader)
		if indexed && batch && !summarySort && q.Get("playlistType") == "" && q.Get("sectionID") == "" {
			pls, err = headers.ListHeaders(ctx, pr.User.ID)
			pageMembers = loader
		} else {
			pls, err = s.playlists().List(ctx, pr.User.ID)
		}
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		// Resolve explicit playlist members in batches for section and type filters.
		var keys []frontend.RatingKey
		var playlistKeys []frontend.RatingKey
		for i := range pls {
			if pls[i].UserID == pr.User.ID {
				keys = append(keys, pls[i].Items...)
				playlistKeys = append(playlistKeys, pls[i].Key)
			}
		}
		pluginTitles = s.playlistPluginTitles(ctx, keys)
		var known map[frontend.RatingKey]frontend.Title
		if durationSort {
			known = s.playlistRuntimeRows(ctx, keys)
			if known == nil {
				known = make(map[frontend.RatingKey]frontend.Title, len(pluginTitles))
			}
			maps.Copy(known, pluginTitles)
		}
		var entrySecs map[frontend.RatingKey]Section
		if section := q.Get("sectionID"); section != "" {
			entrySecs = s.playlistEntrySections(withPreferredSections(ctx, sectionIDList(section)...), keys, pluginTitles)
		}
		tracks := s.playlistTrackTypes(ctx, pluginTitles)
		var states map[frontend.RatingKey]frontend.WatchStatus
		if len(playlistKeys) > 0 && s.state() != nil {
			states, _ = s.state().GetMany(ctx, pr.User.ID, playlistKeys)
		}
		for i := range pls {
			pl := &pls[i]
			if pl.UserID != pr.User.ID {
				continue
			}
			typ := playlistMembershipType(pl.Items, tracks)
			if smartAudioSection(pl.SmartURI) != 0 {
				typ = "audio"
			}
			if !allowedKind || !allowedType(typ) {
				continue
			}
			if q.Get("smart") == "1" && !pl.Smart || q.Get("smart") == "0" && pl.Smart {
				continue
			}
			if !titleContains(pl.Title) {
				continue
			}
			if section := q.Get("sectionID"); section != "" && !s.playlistInSection(pl, section, entrySecs) {
				continue
			}
			st, hasState := states[pl.Key]
			if !durationSort && pl.SmartURI == "" {
				staticPlaylists[pl.Key.String()] = pl
			}
			header := pl
			if !summarySort && pl.SmartURI != "" {
				// Header ordering and filters use the saved fields. Resolve
				// the smart membership only for headers on the response page.
				copy := *pl
				copy.SmartURI = ""
				header = &copy
				deferredSmart[pl.Key.String()] = pl
			}
			rows = append(rows, s.playlistListingMetadataWithState(ctx, header, typ, st, hasState, known))
		}
	}
	if allowedKind && allowedType("audio") && q.Get("smart") != "1" {
		sections := sectionIDList(q.Get("sectionID"))
		for _, sec := range s.userSections(pr.User) {
			if string(sec.Type) != plexBaseArtist || q.Get("sectionID") != "" && !slices.Contains(sections, sec.ID) {
				continue
			}
			for _, level := range sec.ListLevels {
				page, err := s.exp().LibraryItems(ctx, pr.User, plexDevice(pr), sec.IDString(), frontend.ItemQuery{
					Level: level, Limit: maxExpand, NoTotal: true, SuppressExpand: true, PluginScanLimit: maxExpand,
				})
				if err != nil {
					s.writeErr(w, r, err)
					return
				}
				for _, title := range page.Items {
					if kindTypeForBase(plexBaseArtist, string(title.Type), &title) == "playlist" && titleContains(title.Title) {
						rows = append(rows, s.metadata(ctx, pr, &title, renderOpts{storedOnly: true}))
					}
				}
			}
		}
	}
	slices.SortStableFunc(rows, func(a, b model.Metadata) int {
		if len(query.sorts) == 0 {
			aSmart, bSmart := a.Smart != nil && *a.Smart, b.Smart != nil && *b.Smart
			if aSmart != bSmart {
				if aSmart {
					return -1
				}
				return 1
			}
			if order := comparePlaylistHeaders(a, b, "titleSort"); order != 0 {
				return order
			}
		}
		for _, clause := range query.sorts {
			if order := clause.order(comparePlaylistHeaders(a, b, clause.key)); order != 0 {
				return order
			}
		}
		return cmp.Compare(a.RatingKey, b.RatingKey)
	})
	total := query.total(len(rows))
	lo, hi := pr.window(total)
	mc.Metadata = rows[lo:hi]
	for i := range mc.Metadata {
		row := &mc.Metadata[i]
		if pl := deferredSmart[row.RatingKey]; pl != nil {
			if total, seconds, err := s.smartPlaylistSummary(ctx, pr, pl.SmartURI); err == nil {
				row.LeafCount = model.Ptr(total)
				row.Duration = seconds * 1000
				if total > 0 {
					row.Composite = playlistComposite(pl)
				}
			}
		}
	}
	if len(staticPlaylists) > 0 {
		if pageMembers != nil {
			var headers []frontend.Playlist
			for _, row := range mc.Metadata {
				if pl := staticPlaylists[row.RatingKey]; pl != nil {
					headers = append(headers, *pl)
				}
			}
			loaded, err := pageMembers.LoadPlaylistMembers(ctx, pr.User.ID, headers)
			if err != nil {
				s.writeErr(w, r, err)
				return
			}
			for i := range loaded {
				pl := &loaded[i]
				staticPlaylists[pl.Key.String()] = pl
			}
		}
		var pageKeys []frontend.RatingKey
		for _, row := range mc.Metadata {
			if pl := staticPlaylists[row.RatingKey]; pl != nil {
				pageKeys = append(pageKeys, pl.Items...)
			}
		}
		if pageMembers != nil {
			pluginTitles = s.playlistPluginTitles(ctx, pageKeys)
		}
		tracks := s.playlistTrackTypes(ctx, pluginTitles)
		known := s.playlistRuntimeRows(ctx, pageKeys)
		if known == nil {
			known = make(map[frontend.RatingKey]frontend.Title)
		}
		for _, key := range pageKeys {
			if title, ok := pluginTitles[key]; ok {
				known[key] = title
			}
		}
		for n := range mc.Metadata {
			if pl := staticPlaylists[mc.Metadata[n].RatingKey]; pl != nil {
				mc.Metadata[n].Duration = s.playlistDurationFromRows(pl.Items, known)
				if pageMembers != nil {
					mc.Metadata[n].PlaylistType = playlistMembershipType(pl.Items, tracks)
					mc.Metadata[n].LeafCount = model.Ptr(len(pl.Items))
					if len(pl.Items) > 0 {
						mc.Metadata[n].Composite = playlistComposite(pl)
					}
				}
			}
		}
	}
	mc.Size = len(mc.Metadata)
	if pr.HasPage {
		mc.SetPage(lo, total)
	}
	s.write(w, r, mc)
}

func playlistKeyMediaType(key frontend.RatingKey) frontend.MediaType {
	if key.Kind() == frontend.KindMovie {
		return frontend.TypeMovie
	}
	return frontend.TypeShow
}

func playlistItemsMeta(r *http.Request, types map[frontend.MediaType]bool) *model.Meta {
	q := r.URL.Query()
	selected := q.Get("type")
	base := r.URL.Path
	out := &model.Meta{Type: []model.MetaType{{Key: base, Type: "mixed", Title: "All", Active: selected == "" || selected == "-1"}}}
	for _, tab := range []struct {
		t     frontend.MediaType
		title string
	}{{frontend.TypeMovie, "Movies"}, {frontend.TypeEpisode, "Episodes"}, {frontend.TypeSeason, "Seasons"}, {frontend.TypeShow, "TV Shows"}} {
		if !types[tab.t] {
			continue
		}
		number := strconv.Itoa(typeNumber(tab.t))
		out.Type = append(out.Type, model.MetaType{Key: base + "?type=" + number, Type: string(tab.t), Title: tab.title, Active: selected == number})
	}
	return out
}

// playlistRows is one page of a stored playlist's items: the window's
// rendered rows, and the totals the container reports for every item.
type playlistRows struct {
	rows         []model.Metadata
	total, lo    int
	durationSec  int64 // the sum of every item's duration in whole seconds
	types        map[frontend.MediaType]bool
	playlistType string
}

type playlistTitleRowsCatalog interface {
	PlaylistTitleRows(context.Context, []frontend.RatingKey, frontend.TitleFacts) (map[frontend.RatingKey]frontend.Title, error)
	frontend.CachedTitleBatchReader
}

func (s *Server) storedPlaylistTitles(ctx context.Context, pr *Request, keys []frontend.RatingKey, cat playlistTitleRowsCatalog) ([]frontend.Title, error) {
	var catalogue, plugin []frontend.RatingKey
	for _, key := range keys {
		if s.isExpKindKey(key) {
			plugin = append(plugin, key)
		} else {
			catalogue = append(catalogue, key)
		}
	}
	vis := s.visibilityCtx(ctx)
	rows, err := cat.PlaylistTitleRows(ctx, catalogue, vis.TitleFacts(pr.User))
	if err != nil {
		return nil, err
	}
	pluginRows := s.kindItemsBatch(ctx, pr, plugin)
	titles := make([]frontend.Title, 0, len(keys))
	for _, key := range keys {
		row, ok := rows[key]
		if s.isExpKindKey(key) {
			row, ok = pluginRows[key]
		}
		if ok {
			titles = append(titles, row)
		}
	}
	return s.visibleTitlesWithCtx(ctx, vis, pr.User, titles), nil
}

// writeStaticMoviePlaylistPage avoids loading membership on the ordinary
// ordered movie grid. A playlist with a plugin, unmatched, or unprobed entry
// still needs the full membership rules used by playlistItemRows.
func (s *Server) writeStaticMoviePlaylistPage(w http.ResponseWriter, r *http.Request, pr *Request, query playlistQuery) bool {
	reader, ok := s.catalog().(frontend.StaticMoviePlaylistPageCatalog)
	headers, hasHeaders := s.playlists().(frontend.PlaylistHeaderReader)
	q := r.URL.Query()
	if !ok || !hasHeaders || pr.User == nil || !pr.User.IsOwner || s.viewerRestricted(pr.User) || s.plexMetaOn() ||
		!pr.HasPage || pr.Size < 0 || len(query.sorts) != 0 || query.limit != 0 || playlistHasItemFilters(q) ||
		(q.Get("type") != "" && q.Get("type") != "-1" && typeFromParam(q.Get("type")) != frontend.TypeMovie) {
		return false
	}
	key, err := keyParam(r)
	if err != nil || key.Kind() != frontend.KindPlaylist {
		return false
	}
	ctx := frontend.WithCatalogViewer(r.Context(), pr.User)
	header, err := headers.GetHeader(ctx, pr.User.ID, key)
	if err != nil {
		s.writeErr(w, r, err)
		return true
	}
	if header.SmartURI != "" {
		return false
	}
	offset, limit := pr.pageOf(0)
	filter := frontend.Filter{Type: frontend.TypeMovie, MaxContentRating: pr.User.MaxContentRating}
	page, handled, err := reader.StaticMoviePlaylistPage(ctx, pr.User.ID, key, filter, offset, limit)
	if !handled {
		return false
	}
	if err != nil {
		s.writeErr(w, r, err)
		return true
	}
	// Check whether the fast page is complete before loading presentation
	// facts. A live visibility change can still require the general reader
	// to find the correct window, without rendering the rejected page first.
	ctx = withStoredPolicy(ctx)
	ctx, candidates, finish := s.prepareOpenableTitles(ctx, s.visibilityCtx(ctx), pr.User, page.Items)
	if !shelfContainsAll(ctx, page.Items) && len(candidates) > 0 {
		candidates = s.visibilityCtx(ctx).Available(ctx, pr.User, candidates)
	}
	items := finish(candidates)
	if len(items) != len(page.Items) {
		return false
	}
	rows := s.renderTitles(ctx, pr, items, renderOpts{media: true, membershipChecked: true})
	if page.Total > 0 && rows == nil {
		rows = []model.Metadata{}
	}
	duration := page.PlaylistDurationSec
	for i := range rows {
		rows[i].PlaylistItemID = page.PlaylistItemIDs[i]
		if rows[i].Duration > 0 {
			duration += rows[i].Duration/1000 - page.Items[i].Runtime.Milliseconds()/1000
		}
	}
	types := map[frontend.MediaType]bool{}
	if page.Total > 0 {
		types[frontend.TypeMovie] = true
	}
	s.writePlaylistItemRows(w, r, pr, header, playlistRows{
		rows: rows, total: page.Total, lo: min(offset, page.Total),
		durationSec: duration, types: types, playlistType: "video",
	})
	return true
}

// playlistItemRows lists a playlist's items and renders only the page the
// client asked for: a 3000-item playlist read 50 at a time renders 50 rows,
// not every item for each page.
func (s *Server) playlistItemRows(ctx context.Context, pr *Request, pl *frontend.Playlist, q url.Values, query playlistQuery, raw string) (playlistRows, error) {
	ctx = frontend.WithCatalogViewer(ctx, pr.User)
	var titles []frontend.Title
	catalogue, compact := s.catalog().(playlistTitleRowsCatalog)
	compact = compact && pl.SmartURI == ""
	if pl.SmartURI != "" {
		all := *pr
		all.HasPage, all.Start, all.Size = true, 0, maxExpand
		var err error
		titles, _, _, err = s.smartPlaylistBrowse(ctx, &all, pl.SmartURI)
		if err != nil {
			return playlistRows{}, err
		}
	} else if compact {
		var err error
		titles, err = s.storedPlaylistTitles(ctx, pr, pl.Items, catalogue)
		if err != nil {
			return playlistRows{}, err
		}
	} else {
		titles = s.visibleTitlesWithCtx(ctx, s.visibilityCtx(ctx), pr.User, s.getTitles(ctx, pl.Items))
	}
	types := map[frontend.MediaType]bool{}
	for _, t := range titles {
		typ := frontend.MediaType(s.plexTypeFor(ctx, &t))
		types[typ] = true
		if typ == frontend.TypeEpisode {
			types[frontend.TypeSeason] = true
			types[frontend.TypeShow] = true
		}
	}
	want := typeFromParam(q.Get("type"))
	unknown := q.Has("type") && want == "" && q.Get("type") != "-1"
	type playlistEntry struct {
		title frontend.Title
		id    int64
	}
	// Keep stored entry IDs attached as membership is filtered, sorted and paged.
	entries := make([]playlistEntry, 0, len(titles))
	if pl.SmartURI == "" {
		byKey := make(map[frontend.RatingKey]frontend.Title, len(titles))
		for _, title := range titles {
			byKey[title.Key] = title
		}
		for i, key := range pl.Items {
			title, ok := byKey[key]
			if !ok {
				continue
			}
			id := int64(i + 1) // Compatibility with playlist stores that do not expose entry IDs.
			if len(pl.ItemIDs) == len(pl.Items) {
				id = pl.ItemIDs[i]
			}
			entries = append(entries, playlistEntry{title: title, id: id})
		}
	} else {
		for _, title := range titles {
			entries = append(entries, playlistEntry{title: title})
		}
	}
	// Resolve each projected parent once, in order of first appearance.
	selected := entries[:0]
	seen := map[frontend.RatingKey]bool{}
	var parentKeys []frontend.RatingKey
	for _, entry := range entries {
		t := entry.title
		if unknown {
			continue
		}
		typ := frontend.MediaType(s.plexTypeFor(ctx, &t))
		if typ == frontend.TypeEpisode && (want == frontend.TypeShow || want == frontend.TypeSeason) {
			key := t.ShowKey
			if want == frontend.TypeSeason {
				key = titleParent(&t)
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			if compact && !s.isExpKindKey(key) {
				parentKeys = append(parentKeys, key)
				selected = append(selected, playlistEntry{title: frontend.Title{Key: key}})
				continue
			}
			if parent, err := s.metadataTitle(ctx, pr, key); err == nil {
				selected = append(selected, playlistEntry{title: *parent})
			}
		} else if want == "" || want == typ {
			selected = append(selected, entry)
		}
	}
	if len(parentKeys) > 0 {
		parents, err := catalogue.PlaylistTitleRows(ctx, parentKeys, s.visibilityCtx(ctx).TitleFacts(pr.User))
		if err != nil {
			return playlistRows{}, err
		}
		resolved := selected[:0]
		for _, entry := range selected {
			if entry.title.Type == "" {
				parent, ok := parents[entry.title.Key]
				if !ok {
					continue
				}
				entry.title = parent
			}
			resolved = append(resolved, entry)
		}
		selected = resolved
	}
	// Reuse SQL browse predicates with an explicit key bound. This cannot scan the
	// library; the stored list is the only candidate set, and its order is restored.
	filterQuery := url.Values{}
	for key, vals := range q {
		switch key {
		case "sort", "limit", "type", "includeMeta", "X-Plex-Container-Start", "X-Plex-Container-Size":
			continue
		}
		if !queryParamIgnored(key) {
			filterQuery[key] = vals
		}
	}
	if len(filterQuery) > 0 && len(selected) > 0 {
		allowed := map[frontend.RatingKey]bool{}
		groups := map[frontend.MediaType]map[frontend.RatingKey]struct{}{}
		for _, entry := range selected {
			t := entry.title
			if groups[t.Type] == nil {
				groups[t.Type] = map[frontend.RatingKey]struct{}{}
			}
			groups[t.Type][t.Key] = struct{}{}
		}
		for typ, keys := range groups {
			sec, ok := s.sectionFor(typ)
			if !ok {
				continue
			}
			br := s.parseBrowse(ctx, sec, typ, pr.User, filterQuery, raw)
			if br.none && br.policyErr == nil {
				continue
			}
			filter, err := s.browseSelection(ctx, pr, br)
			if err != nil {
				return playlistRows{}, err
			}
			br.q.Filter = filter
			br.q.SuppressExpand = true
			br.q.NoTotal = true
			for chunk := range slices.Chunk(slices.Collect(maps.Keys(keys)), 200) {
				br.q.Filter.IncludeKeys = chunk
				br.q.Limit = len(chunk)
				page, err := s.catalog().Browse(ctx, br.q)
				if err != nil {
					return playlistRows{}, err
				}
				for _, t := range page.Items {
					allowed[t.Key] = true
				}
			}
		}
		kept := selected[:0]
		for _, entry := range selected {
			if allowed[entry.title.Key] {
				kept = append(kept, entry)
			}
		}
		selected = kept
	}
	if len(query.sorts) > 0 {
		order := s.playlistTitleOrder(ctx, pr, query, func() []frontend.Title {
			members := make([]frontend.Title, len(selected))
			for i, entry := range selected {
				members[i] = entry.title
			}
			return members
		})
		slices.SortStableFunc(selected, func(a, b playlistEntry) int {
			return order(a.title, b.title)
		})
	}
	selected = selected[:query.total(len(selected))]
	playlistType := "video"
	if len(types) == 1 && types[plexBaseTrack] {
		playlistType = "audio"
	}
	out := playlistRows{total: len(selected), types: types, playlistType: playlistType}
	lo, hi := pr.window(len(selected))
	out.lo = lo
	window := frontend.Page{Items: make([]frontend.Title, hi-lo)}
	if pl.SmartURI == "" {
		window.PlaylistItemIDs = make([]int64, hi-lo)
	}
	for i, entry := range selected[lo:hi] {
		window.Items[i] = entry.title
		if window.PlaylistItemIDs != nil && want != frontend.TypeShow && want != frontend.TypeSeason {
			window.PlaylistItemIDs[i] = entry.id
		}
	}
	page := window.Items
	if compact && len(page) > 0 {
		// Membership decisions used partial rows. Only the page needs artwork,
		// credits and other presentation fields.
		details, err := catalogue.CachedGetMany(ctx, titleKeys(page))
		if err != nil {
			return playlistRows{}, err
		}
		for i := range page {
			if t, ok := details[page[i].Key]; ok {
				page[i] = t
			}
		}
	}
	if len(selected) > 0 {
		// As the full render was: an empty window of a non-empty list is an
		// empty, not absent, row list.
		out.rows = make([]model.Metadata, len(page))
	}
	state := s.stateFor(ctx, pr, page)
	// Each row's Playable check (resumed tracks) reads its series from one
	// batch of rows.
	ctx = s.withSeriesRows(ctx, pr.User, page)
	ctx = s.withCachedPlexMeta(ctx, page)
	ctx = s.host.WithReleaseSummaryPage(ctx, page, s.now())
	ctx = s.withHubVersionPage(ctx, pr, page)
	ctx = s.withOwnerArtworkPage(ctx, page)
	s.sectionsForTitles(ctx, page)
	s.preloadUltraBlur(ctx, page)
	ctx = s.preloadPageStreams(ctx, pr, page, renderOpts{media: true})
	var slotPage *slotMediaPage
	if len(page) > 1 {
		slotPage = &slotMediaPage{}
	}
	for i := range page {
		md := &out.rows[i]
		s.metadataInto(ctx, pr, &page[i], renderOpts{media: true, state: state, slotPage: slotPage}, md)
		if window.PlaylistItemIDs != nil {
			md.PlaylistItemID = window.PlaylistItemIDs[i]
		}
	}
	s.finishSlotPage(ctx, pr, slotPage)
	// Off-page entries contribute their stored runtime without loading media.
	for i, entry := range selected {
		title := entry.title
		if i >= lo && i < hi && out.rows[i-lo].Duration > 0 {
			out.durationSec += out.rows[i-lo].Duration / 1000
		} else if title.Runtime > 0 {
			out.durationSec += ms(title.Runtime) / 1000
		} else {
			out.durationSec += s.playlistDuration([]frontend.RatingKey{title.Key}) / 1000
		}
	}
	return out, nil
}

func (s *Server) sortPlaylistTitles(ctx context.Context, pr *Request, titles []frontend.Title, query playlistQuery) {
	if len(query.sorts) == 0 {
		return
	}
	slices.SortStableFunc(titles, s.playlistTitleOrder(ctx, pr, query, func() []frontend.Title { return titles }))
}

func (s *Server) playlistTitleOrder(ctx context.Context, pr *Request, query playlistQuery, titles func() []frontend.Title) func(frontend.Title, frontend.Title) int {
	var states map[frontend.RatingKey]frontend.WatchStatus
	if slices.ContainsFunc(query.sorts, func(sort playlistSort) bool { return sort.key == "viewCount" || sort.key == "lastViewedAt" }) {
		states = s.stateFor(ctx, pr, titles())
	}
	return func(a, b frontend.Title) int {
		for _, clause := range query.sorts {
			var order int
			switch clause.key {
			case "titleSort":
				order = strings.Compare(strings.ToLower(titleSortKey(a)), strings.ToLower(titleSortKey(b)))
			case "originallyAvailableAt":
				order = a.Released.Compare(b.Released)
			case "rating", "audienceRating":
				order = cmp.Compare(a.Rating, b.Rating)
			case "popularity":
				order = cmp.Compare(a.Popularity, b.Popularity)
			case "addedAt":
				order = cmp.Compare(cmp.Or(a.PluginAddedAt, unixOrZero(a.Released)), cmp.Or(b.PluginAddedAt, unixOrZero(b.Released)))
			case "duration":
				order = cmp.Compare(a.Runtime, b.Runtime)
			case "mediaCount":
				order = cmp.Compare(a.LeafCount, b.LeafCount)
			case "lastViewedAt":
				order = states[a.Key].LastViewedAt.Compare(states[b.Key].LastViewedAt)
			case "viewCount":
				order = cmp.Compare(states[a.Key].ViewCount, states[b.Key].ViewCount)
			}
			if order = clause.order(order); order != 0 {
				return order
			}
		}
		return cmp.Compare(a.Key, b.Key)
	}
}

func playlistHasItemFilters(q url.Values) bool {
	for key := range q {
		switch key {
		case "sort", "limit", "type", "includeMeta", "X-Plex-Container-Start", "X-Plex-Container-Size":
			continue
		default:
			if !queryParamIgnored(key) {
				return true
			}
		}
	}
	return false
}

func (s *Server) smartPlaylistSQLAvailable(pr *Request) bool {
	c, ok := s.catalog().(frontend.SQLPlaylistBrowseCatalog)
	return ok && c.BrowsePlaylistInSQL() && (s.policy() == nil || s.listingPolicy() != nil)
}

func (s *Server) smartPlaylistPage(ctx context.Context, pr *Request, source browseRequest, q url.Values, raw string, query playlistQuery) (frontend.Page, int, error) {
	if source.invalidSort || source.invalidFilter {
		return frontend.Page{}, 0, frontend.ErrBadPlaylist
	}
	filter, err := s.browseSelection(ctx, pr, source)
	if err != nil {
		return frontend.Page{}, 0, err
	}
	source.q.Filter = filter
	if source.sortLastViewed {
		source.q.SortLastViewed = true
		source.q.Desc = source.lastViewedDesc
		if pr.User != nil && s.state() != nil {
			source.q.SortViewerID = pr.User.ID
		}
	}
	if source.none {
		source.q.Filter.IncludeKeys = []frontend.RatingKey{}
	}
	typ := source.q.Filter.Type
	if q.Has("type") && q.Get("type") != "-1" {
		typ = typeFromParam(q.Get("type"))
		if typ == "" {
			return frontend.Page{}, 0, nil
		}
	}
	outer := browseRequest{q: frontend.BrowseQuery{Filter: frontend.Filter{Type: typ}}}
	if typ != source.q.Filter.Type || playlistHasItemFilters(q) {
		sec, _ := s.sectionFor(typ)
		filters := maps.Clone(q)
		filters.Del("sort")
		filters.Del("limit")
		outer = s.parseBrowse(ctx, sec, typ, pr.User, filters, raw)
		if outer.invalidSort || outer.invalidFilter {
			return frontend.Page{}, 0, frontend.ErrBadPlaylist
		}
	} else {
		outer.q.Filter, outer.none, outer.policyErr = s.plexListingFilter(ctx, pr.User, outer.q.Filter, typ, true)
	}
	offset, size := pr.pageOf(query.limit)
	if outer.none && outer.policyErr == nil {
		return frontend.Page{}, offset, nil
	}
	outer.q.Filter, err = s.browseSelection(ctx, pr, outer)
	if err != nil {
		return frontend.Page{}, offset, err
	}
	if len(outer.q.Filter.CatalogueSources) == 0 {
		// Projecting playlist membership does not change which library owns
		// the items. Keep the source when applying availability to the page.
		outer.q.Filter.CatalogueSources = source.q.Filter.CatalogueSources
	}
	outer.q.PlaylistSource = &source.q
	outer.q.PlaylistSourceLimit = source.limit
	outer.q.PlaylistLimit = query.limit
	for _, clause := range query.sorts {
		order, desc, lastViewed, _ := sortSpecFor(clause.key, clause.dir)
		switch {
		case clause.key == "mediaCount":
			order = frontend.SortPlaylistMediaCount
		case clause.key == "viewCount":
			order = frontend.SortPlaylistViewCount
		case lastViewed:
			order = frontend.SortLastViewed
		}
		scope := clause.scope
		if scope == typ {
			scope = ""
		}
		outer.q.SortTerms = append(outer.q.SortTerms, frontend.BrowseSortTerm{Sort: order, Scope: scope, Desc: desc})
	}
	outer.q.Offset, outer.q.Limit = offset, size
	outer.q.PlaylistSummaryOnly = size == 0
	page, err := s.catalog().Browse(ctx, outer.q)
	return page, offset, err
}

func playlistRuntimeSeconds(titles []frontend.Title) int64 {
	var duration int64
	for _, t := range titles {
		duration += int64(t.Runtime / time.Second)
	}
	return duration
}

func (s *Server) smartPlaylistSummary(ctx context.Context, pr *Request, uri string) (int, int64, error) {
	all := *pr
	all.HasPage, all.Start, all.Size = true, 0, maxExpand
	if smartAudioSection(uri) == 0 && s.smartPlaylistSQLAvailable(pr) {
		source, err := s.smartPlaylistRequest(ctx, pr, uri)
		if err != nil {
			return 0, 0, err
		}
		all.Size = 0
		page, _, err := s.smartPlaylistPage(ctx, &all, source, nil, "", playlistQuery{})
		return page.Total, page.PlaylistDurationSec, err
	}
	titles, total, _, err := s.smartPlaylistBrowse(ctx, &all, uri)
	return total, playlistRuntimeSeconds(titles), err
}

func (s *Server) writeSmartPlaylistItems(w http.ResponseWriter, r *http.Request, pl *frontend.Playlist, query playlistQuery) {
	ctx := r.Context()
	pr := FromContext(ctx)
	q := r.URL.Query()
	source, err := s.smartPlaylistRequest(ctx, pr, pl.SmartURI)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if source.invalidSort || source.invalidFilter {
		writeHTTPError(w, 500)
		return
	}
	page, offset, err := s.smartPlaylistPage(ctx, pr, source, q, r.URL.RawQuery, query)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	titles, total := page.Items, page.Total
	storedOnly := len(titles) > 0 && titles[0].Type == frontend.TypeEpisode
	sqlAvailability, _ := s.catalog().(frontend.SQLAvailabilityCatalog)
	rows := s.renderTitles(ctx, pr, titles, renderOpts{media: true, storedOnly: storedOnly, availabilityInSQL: sqlAvailability != nil && sqlAvailability.BrowseAvailabilityInSQL()})
	mc := &model.MediaContainer{RatingKey: pl.Key.String(), Title1: pl.Title, PlaylistType: "video", Smart: model.Ptr(true), LeafCount: model.Ptr(total), Metadata: rows, Size: len(rows)}
	if total > 0 || pl.PosterTag != "" {
		mc.Composite = playlistComposite(pl)
	}
	mc.Duration = page.PlaylistDurationSec
	if q.Get("includeMeta") == "1" {
		types := map[frontend.MediaType]bool{source.q.Filter.Type: true}
		if source.q.Filter.Type == frontend.TypeEpisode {
			types[frontend.TypeShow] = true
			types[frontend.TypeSeason] = true
		}
		mc.Meta = playlistItemsMeta(r, types)
	}
	if pr.HasPage {
		mc.SetPage(offset, total)
	}
	s.write(w, r, mc)
}
