package plex

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// sectionKindList serves /library/sections/{id}/{sub} for catalogue-backed
// custom libraries and plugin libraries through Experience.LibraryItems.
func (s *Server) sectionKindList(w http.ResponseWriter, r *http.Request, sec Section, sub string) {
	ctx := frontend.WithExactListingTotal(r.Context())
	pr := FromContext(ctx)
	ctx = s.withSectionVisibilityScope(ctx, sec, pr.User)
	localScope, local := localLibraryScope(ctx)
	q := r.URL.Query()
	_, allTitle := sectionTypeTitle(sec)
	mc := s.sectionContainer(sec)
	mc.Title2 = allTitle
	mc.ViewGroup = kindViewGroup(sec)
	mc.ViewMode = viewModeList

	switch sub {
	case "all", "allLeaves", "unwatched", "newest", "recentlyAdded", "recentlyViewedShows", "search", "autocomplete":
	default:
		// Facets, collections and prefs stay with their existing handlers; only
		// browse and section-scoped search listings dispatch here.
		mc.SetPage(0, 0)
		s.write(w, r, mc)
		return
	}

	if sub == "search" || sub == "autocomplete" {
		queryStr := q.Get("query")
		if queryStr == "" {
			queryStr = q.Get("title")
		}
		if queryStr == "" {
			queryStr = q.Get("title.query")
		}
		mc.Title2 = "Search for '" + queryStr + "'"
		trimmed := strings.TrimSpace(queryStr)
		r, leave := s.enterSearch(r, trimmed)
		defer leave()
		ctx = s.withSectionVisibilityScope(frontend.WithExactListingTotal(frontend.WithSearchClient(r.Context(), s.searchClientID(pr))), sec, pr.User)
		if trimmed == "" {
			mc.SetPage(0, 0)
			s.write(w, r, mc)
			return
		}
		limit := 0
		if n, _ := strconv.Atoi(q.Get("limit")); n > 0 {
			limit = n
		}
		offset, size := pr.pageOf(limit)
		iq := frontend.ItemQuery{
			Offset: offset,
			Limit:  max(size, 1),
			Filter: frontend.Filter{Query: trimmed},
		}
		searchType := sec.Type
		if local {
			iq.Filter.SaferPlexRating = s.plexMetaOn()
			if tp := typeFromParam(q.Get("type")); sec.Mixed && (tp == frontend.TypeMovie || tp == frontend.TypeShow) {
				iq.Types = []frontend.MediaType{tp}
				searchType = tp
				mc.ViewGroup = string(tp)
			}
		}
		if sec.PluginID != "" && pluginSectionRequestedType(sec, sub, q.Get("type")) == plexTypeClip {
			iq.Types = []frontend.MediaType{plexTypeClip}
			iq.Recursive = true
			searchType = plexTypeClip
			mc.ViewGroup = plexTypeClip
		}
		page, err := s.exp().LibraryItems(ctx, pr.User, plexDevice(pr), sec.IDString(), iq)
		if err != nil {
			s.writeSearchErr(w, r, err, mc)
			return
		}
		items := page.Items
		if size == 0 {
			items = nil
		}
		total := page.Total
		if limit > 0 && total > limit {
			total = limit
		}
		mc.Metadata = s.renderKindSectionItems(ctx, pr, sec, searchType, sub, q, items, local)
		mc.Size = len(mc.Metadata)
		mc.SetPage(offset, total)
		s.write(w, r, mc)
		return
	}

	isPlugin := sec.PluginID != ""
	t := sec.Type
	var pluginRequestedType frontend.MediaType
	var mixedExplicitType bool
	if isPlugin {
		if tp := pluginSectionRequestedType(sec, sub, q.Get("type")); tp != "" {
			if tp == "collection" {
				s.sectionCollections(w, r, sec, "collections")
				return
			}
			t = tp
			pluginRequestedType = tp
			mc.ViewGroup = string(tp)
			switch string(tp) {
			case plexBaseArtist:
				mc.Title2 = "All Artists"
			case plexBaseAlbum:
				mc.Title2 = "All Albums"
			case plexBaseTrack:
				mc.Title2 = "All Tracks"
			case plexTypeClip:
				mc.Title2 = musicVideoTitle(pr)
			case plexBasePhoto:
				mc.Title2 = "All Photos"
			case string(frontend.TypeSeason):
				mc.Title2 = "All Seasons"
			case string(frontend.TypeEpisode):
				mc.Title2 = "All Episodes"
			}
		}
	} else if sec.Mixed {
		if sub == "unwatched" && q.Has("type") {
			if _, err := strconv.ParseInt(q.Get("type"), 10, 32); err != nil {
				writeHTTPError(w, http.StatusInternalServerError)
				return
			}
		}
		if tp := typeFromParam(q.Get("type")); tp != "" {
			t = tp
			mixedExplicitType = true
		} else if sub == "allLeaves" {
			t = frontend.TypeMovie
		}
		if t == "collection" {
			s.sectionCollections(w, r, sec, "collections")
			return
		}
		switch t {
		case frontend.TypeMovie:
			if mixedExplicitType {
				mc.Title2 = "All Movies"
			}
			mc.ViewGroup = string(frontend.TypeMovie)
		case frontend.TypeShow:
			mc.Title2 = "All Shows"
			mc.ViewGroup = string(frontend.TypeShow)
		case frontend.TypeSeason:
			mc.Title2 = "All Seasons"
			mc.ViewGroup = string(frontend.TypeSeason)
		case frontend.TypeEpisode:
			mc.Title2 = "All Episodes"
			mc.ViewGroup = string(frontend.TypeEpisode)
		default:
			if sub == "unwatched" && q.Has("type") {
				mc.Title2 = "Unplayed"
				mc.ViewGroup = string(frontend.TypeMovie)
			}
			mc.SetPage(0, 0)
			s.write(w, r, mc)
			return
		}
		if !mixedExplicitType {
			mc.Mixed = model.Ptr(true)
		}
		if sub == "recentlyAdded" && !mixedExplicitType {
			activity, ok := s.exp().(frontend.MixedRecentlyAddedPager)
			if !ok {
				s.writeErr(w, r, frontend.ErrNotAvailable)
				return
			}
			offset, size := pr.pageOf(0)
			page, err := activity.MixedRecentlyAddedPage(ctx, pr.User, plexDevice(pr), sec.IDString(), offset, size)
			if err != nil {
				s.writeErr(w, r, err)
				return
			}
			mc.Title2 = "Recently Added"
			mc.Metadata = s.renderKindSectionItems(ctx, pr, sec, sec.Type, sub, q, page.Items, false)
			mc.Size = len(mc.Metadata)
			mc.SetPage(offset, page.Total)
			s.write(w, r, mc)
			return
		}
	} else {
		if sub == "unwatched" && q.Has("type") {
			if _, err := strconv.ParseInt(q.Get("type"), 10, 32); err != nil {
				writeHTTPError(w, http.StatusInternalServerError)
				return
			}
		}
		if tp := typeFromParam(q.Get("type")); tp != "" {
			t = tp
		} else if sub == "allLeaves" && sec.Type == frontend.TypeShow {
			t = frontend.TypeEpisode
		}
		if sub == "unwatched" && q.Has("type") && typeFromParam(q.Get("type")) != sec.Type {
			mc.Title2 = "Unplayed"
			mc.ViewGroup = string(frontend.TypeMovie)
			if sec.Type == frontend.TypeShow {
				mc.ViewGroup = string(frontend.TypeEpisode)
			}
			mc.SetPage(0, 0)
			s.write(w, r, mc)
			return
		}
		mc.ViewGroup = string(t)
		if t == "collection" {
			s.sectionCollections(w, r, sec, "collections")
			return
		}
		switch {
		case t == sec.Type:
		case sec.Type == frontend.TypeShow && t == frontend.TypeSeason:
			mc.Title2 = "All Seasons"
		case sec.Type == frontend.TypeShow && t == frontend.TypeEpisode:
			mc.Title2 = "All Episodes"
		default:
			mc.SetPage(0, 0)
			s.write(w, r, mc)
			return
		}
	}

	if sec.SpokenAudio && sec.AuthorFacet != "" && (t == plexBaseArtist) && sub == "all" {
		s.writeSpokenAuthors(w, r, pr, sec)
		return
	}

	br, title := s.sectionBrowseRequest(ctx, sec, t, pr.User, q, r.URL.RawQuery, sub)
	if title != "" {
		mc.Title2 = title
	}

	if br.policyErr != nil {
		s.writeErr(w, r, br.policyErr)
		return
	}
	if !isPlugin {
		if pr.User != nil && s.playback() != nil {
			for _, session := range s.playback().Sessions() {
				if session != nil && session.UserID == pr.User.ID {
					br.q.Filter.AvailabilityKeepKeys = append(br.q.Filter.AvailabilityKeepKeys, session.Key)
				}
			}
		}
		if pr.User != nil && t == frontend.TypeEpisode {
			policy, _, err := s.plexListingFilter(ctx, pr.User, frontend.Filter{}, frontend.TypeEpisode, true)
			if err != nil {
				s.writeErr(w, r, err)
				return
			}
			br.q.Filter.ChildVisibility = &policy
		}
		if br.invalidFilter {
			s.writeErr(w, r, fmt.Errorf("plex: unknown sort"))
			return
		}
		if br.none {
			offset, _ := pr.pageOf(br.limit)
			mc.SetPage(offset, 0)
			if q.Get("includeMeta") == "1" {
				mc.Meta = s.meta(sec, t, q.Get("sort"))
			}
			s.write(w, r, mc)
			return
		}
	}

	query, offset, size := s.browseItemQuery(pr, br)
	if local {
		query.Filter.Group = scopeResolutionGroup(query.Filter.Group, localScope.CatalogueSources)
	}
	if v := strings.TrimSpace(q.Get("query")); v != "" {
		query.Filter.Query = v
	}
	if isPlugin {
		if sub == "allLeaves" {
			query.Recursive = true
		}
		if pluginRequestedType != "" {
			query.Recursive = true
			query.Types = []frontend.MediaType{pluginRequestedType}
		}
		requestedSort := query.Sort
		query = sanitizePluginSectionQuery(sec, q, query)
		if q.Get("sort") != "" && requestedSort != "" && query.Sort == "" {
			s.log.DebugContext(ctx, "unsupported Plex plugin section sort, using default", "section", sec.ID)
		}
	} else if sec.Mixed {
		if mixedExplicitType {
			query.Types = []frontend.MediaType{t}
			if t == frontend.TypeSeason || t == frontend.TypeEpisode {
				query.Recursive = true
			}
		} else if sub == "allLeaves" {
			query.Recursive = true
			query.Types = []frontend.MediaType{frontend.TypeMovie, frontend.TypeEpisode}
		}
	} else if sec.Type == frontend.TypeShow && (t == frontend.TypeSeason || t == frontend.TypeEpisode) {
		query.Recursive = true
		query.Types = []frontend.MediaType{t}
	}
	query.Filter.LocalFileAdded = local && !query.Recursive && query.Sort == frontend.SortAdded

	page, err := s.exp().LibraryItems(frontend.WithPluginLibraryOpen(ctx), pr.User, plexDevice(pr), sec.IDString(), query)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	items := page.Items
	if size == 0 {
		items = nil
	}
	total := page.Total
	if br.limit > 0 && total > br.limit {
		total = br.limit
	}
	// The local root page has already applied membership, viewer policy and
	// Step Aside in LibraryItems. Render exactly that slice and its total.
	checked := local && !query.Recursive
	mc.Metadata = s.renderKindSectionItems(ctx, pr, sec, t, sub, q, items, checked)
	if !checked && !isPlugin && len(mc.Metadata) < len(items) && offset+len(items) >= total {
		total = max(offset+len(mc.Metadata), 0)
	}
	mc.Size = len(mc.Metadata)
	mc.SetPage(offset, total)
	if q.Get("includeMeta") == "1" {
		mc.Meta = s.meta(sec, t, q.Get("sort"))
	}
	s.write(w, r, mc)
}

// browseItemQuery translates a parsed Plex browseRequest into a neutral
// frontend.ItemQuery, preserving sort direction, every filter parseBrowse
// populates, watch-state predicates, limit, and paging.
func (s *Server) browseItemQuery(pr *Request, br browseRequest) (iq frontend.ItemQuery, offset, size int) {
	offset, size = pr.pageOf(br.limit)
	limit := size
	if limit == 0 {
		// Keep zero-size container probes on the indexed path; callers discard
		// the returned item while preserving the total.
		limit = 1
	}
	iq = frontend.ItemQuery{
		Offset: offset,
		Limit:  limit,
		Sort:   br.q.Sort,
		Desc:   br.q.Desc,
		Filter: br.q.Filter,
	}
	// Experience.LibraryItems resolves library and child types itself.
	iq.Filter.Type = ""
	if br.sortLastViewed {
		iq.Sort = frontend.SortPlayed
		iq.Desc = br.lastViewedDesc
	}
	if br.unwatched != nil {
		watched := !*br.unwatched
		iq.Watched = &watched
	}
	if br.inProgress != nil || br.lastViewedAfter > 0 || br.lastViewedBefore > 0 {
		var userID int64
		if pr != nil && pr.User != nil && s.state() != nil {
			userID = pr.User.ID
		}
		state := frontend.FilterGroup{
			UserID:           userID,
			InProgress:       br.inProgress,
			LastViewedAfter:  br.lastViewedAfter,
			LastViewedBefore: br.lastViewedBefore,
		}
		if iq.Filter.Group == nil {
			iq.Filter.Group = &state
		} else {
			iq.Filter.Group = &frontend.FilterGroup{
				Operator: "and",
				Children: []frontend.FilterGroup{*iq.Filter.Group, state},
			}
		}
	}
	return iq, offset, size
}

// pluginSectionRequestedType defaults leaf routes to the section's playable type.
func pluginSectionRequestedType(sec Section, sub, rawType string) frontend.MediaType {
	if sec.Type == plexBaseArtist && (rawType == strconv.Itoa(typeNumClip) || strings.EqualFold(rawType, plexTypeClip)) {
		return plexTypeClip
	}
	t := typeFromParam(rawType)
	if t == "" && sub == "allLeaves" {
		switch sec.Type {
		case frontend.MediaType(plexBaseArtist):
			return frontend.MediaType(plexBaseTrack)
		case frontend.TypeShow:
			return frontend.TypeEpisode
		}
	}
	return t
}

// sanitizePluginSectionQuery strips any sort or filter a plugin library did
// not declare so undeclared Plex parameters are ignored rather than failing or
// emptying the listing.
func sanitizePluginSectionQuery(sec Section, q url.Values, iq frontend.ItemQuery) frontend.ItemQuery {
	out := frontend.ItemQuery{
		Offset:    iq.Offset,
		Limit:     iq.Limit,
		Level:     iq.Level,
		Types:     append([]frontend.MediaType(nil), iq.Types...),
		Recursive: iq.Recursive,
	}
	if rawSort := strings.TrimSpace(q.Get("sort")); rawSort != "" {
		first, _, _ := strings.Cut(rawSort, ",")
		key, dir := parseSortTerm(strings.TrimSpace(first))
		if key == "index" {
			iq.Sort = frontend.SortIndex
			iq.Desc = dir == "desc"
		}
	}
	if iq.Sort == frontend.SortKey || iq.Sort != "" && slices.Contains(sec.PluginSorts, string(iq.Sort)) {
		out.Sort = iq.Sort
		out.Desc = iq.Desc
	}
	if v := strings.TrimSpace(q.Get("query")); v != "" {
		out.Filter.Query = v
	}
	if iq.Filter.Person != 0 && frontend.IsPluginPersonID(iq.Filter.Person) {
		out.Filter.Person = iq.Filter.Person
	}
	if len(sec.PluginFacets) == 0 {
		return out
	}
	declared := make(map[string]frontend.ViewFacet, len(sec.PluginFacets))
	for _, f := range sec.PluginFacets {
		declared[f.ID] = f
	}
	hasAny := func(keys ...string) bool {
		for _, k := range keys {
			if _, ok := declared[k]; ok {
				return true
			}
		}
		return false
	}
	var facets map[string][]string
	addFacet := func(id string, vals ...string) {
		for _, v := range vals {
			v = strings.TrimSpace(v)
			if v == "" {
				continue
			}
			if facets == nil {
				facets = make(map[string][]string)
			}
			facets[id] = append(facets[id], v)
		}
	}
	rawKeys := make([]string, 0, len(q))
	for k := range q {
		rawKeys = append(rawKeys, k)
	}
	sort.Strings(rawKeys)
	for _, rawKey := range rawKeys {
		for _, rawVal := range q[rawKey] {
			key, op, val := parseFilterKeyOp(rawKey, rawVal)
			if op != "=" && op != "==" {
				continue
			}
			switch {
			case key == "genre" && hasAny("genre", "genres", "tags"):
				for _, part := range strings.Split(val, ",") {
					if part = strings.TrimSpace(part); part != "" {
						out.Filter.Genres = append(out.Filter.Genres, part)
					}
				}
			case key == "studio" && hasAny("studio", "studios", "publisher", "author", "channel"):
				if v := strings.TrimSpace(val); v != "" && out.Filter.Studio == "" {
					out.Filter.Studio = v
				}
			default:
				vf, ok := declared[key]
				if !ok {
					continue
				}
				if vf.Multi {
					for _, part := range strings.Split(val, ",") {
						addFacet(vf.ID, part)
					}
				} else {
					addFacet(vf.ID, val)
				}
			}
		}
	}
	out.Filter.Facets = facets
	return out
}

func (s *Server) renderKindSectionItems(ctx context.Context, pr *Request, sec Section, t frontend.MediaType, sub string, q url.Values, items []frontend.Title, membershipChecked bool) []model.Metadata {
	if sec.PluginID != "" {
		rendered := s.renderTitles(ctx, pr, items, renderOpts{media: true, inSection: true, storedOnly: true})
		byKey := make(map[string]*frontend.Title, len(items))
		for i := range items {
			byKey[items[i].Key.String()] = &items[i]
		}
		for i := range rendered {
			rendered[i].Type = kindTypeForBase(string(sec.Type), rendered[i].Type, byKey[rendered[i].RatingKey])
		}
		return rendered
	}
	storedOnly := sub != "search" && sub != "autocomplete" || t == frontend.TypeSeason || t == frontend.TypeEpisode
	sqlAvailability, _ := s.catalog().(frontend.SQLAvailabilityCatalog)
	vis := s.sectionVisibility(ctx, sec)
	rendered := s.renderTitles(ctx, pr, items, renderOpts{
		membershipChecked: membershipChecked,
		media:             true,
		inSection:         true,
		guids:             q.Get("includeGuids") == "1",
		storedOnly:        storedOnly,
		availabilityInSQL: sqlAvailability != nil && sqlAvailability.BrowseAvailabilityInSQL(),
		vis:               &vis,
		section:           &sec,
	})
	if sub == "unwatched" {
		for i := range rendered {
			if rendered[i].Type == "show" || rendered[i].Type == "season" {
				rendered[i].Key += "?unwatched=1"
			}
		}
	}
	return rendered
}

// IDString is the library id as the Experience's View.ID string.
func (sec Section) IDString() string { return strconv.Itoa(sec.ID) }

// kindViewGroup is the Plex viewGroup for a kind section's root listing.
func kindViewGroup(sec Section) string {
	switch string(sec.Type) {
	case plexBaseArtist:
		return "artist"
	case plexBasePhoto:
		return "photo"
	default:
		return string(sec.Type)
	}
}

// plexDevice builds the neutral device identity for an Experience call.
func plexDevice(pr *Request) frontend.Device {
	if pr == nil {
		return frontend.Device{}
	}
	return frontend.Device{ID: pr.ClientID, Client: pr.Product, Product: pr.Product, Version: pr.Version, Platform: pr.Platform, DeviceName: pr.Device, Language: pr.Language}
}

// kindItem resolves one plugin item through the Experience, which authorizes
// the viewer against the item's owning library (spec §6.4). StoredItem is
// preferred so metadata and children lookups do not depend on user-data
// enrichment; test doubles without StoredItem fall back to Item.
func (s *Server) kindItem(ctx context.Context, pr *Request, k frontend.RatingKey) (*frontend.Title, error) {
	markHomePluginRead(ctx)
	var viewer *frontend.Viewer
	if pr != nil {
		viewer = pr.User
	}
	req := frontend.ItemRequest{Viewer: viewer, Device: plexDevice(pr), Key: k}
	type storedItemReader interface {
		StoredItem(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error)
	}
	var (
		detail frontend.ItemDetail
		err    error
	)
	if stored, ok := s.exp().(storedItemReader); ok {
		detail, err = stored.StoredItem(ctx, req)
	} else {
		detail, err = s.exp().Item(ctx, req)
	}
	if err != nil {
		return nil, err
	}
	if detail.Title.LibraryID != 0 {
		sec, ok := s.sectionForLibraryCtx(ctx, detail.Title.LibraryID)
		if !ok || !s.canSeeSection(viewer, sec.ID) {
			return nil, frontend.ErrNotFound
		}
	}
	t := detail.Title
	return &t, nil
}

// kindChildren lists one plugin item's children (artist -> album -> track,
// album -> photos) through the Experience.
func (s *Server) kindChildren(ctx context.Context, pr *Request, k frontend.RatingKey) ([]frontend.Title, error) {
	page, err := s.exp().Children(ctx, pr.User, plexDevice(pr), k, frontend.ItemQuery{})
	if err != nil {
		return nil, err
	}
	return page.Items, nil
}

// kindChildrenForParent lists one plugin container's children for Plex's
// primary child listing (e.g. albums under an artist, seasons under a show).
// For a branching container it requests the primary child level directly so
// secondary branches (such as video concerts) are neither mixed nor counted
// against the page budget.
func (s *Server) kindChildrenForParent(ctx context.Context, pr *Request, parent *frontend.Title) ([]frontend.Title, error) {
	if _, _, ok := parent.Key.PluginArtist(); ok {
		_, page, err := s.spokenAuthorAlbums(ctx, pr, parent.Key, frontend.ItemQuery{Limit: maxExpand})
		return page.Items, err
	}
	q := s.kindChildrenQuery(ctx, parent)
	page, err := s.exp().Children(ctx, pr.User, plexDevice(pr), parent.Key, q)
	if err != nil {
		return nil, err
	}
	base, _ := s.kindSectionBaseForTitle(ctx, parent)
	return filterKindChildren(parent, base, page.Items), nil
}

func (s *Server) kindChildrenQuery(ctx context.Context, parent *frontend.Title) frontend.ItemQuery {
	q := frontend.ItemQuery{SplitAudioChapters: s.isSpokenAlbum(ctx, parent), Filter: frontend.Filter{SaferPlexRating: s.plexMetaOn()}}
	if parent.Type == frontend.TypeShow && parent.PrimaryChildLevel != "" {
		q.Level = parent.PrimaryChildLevel
	}
	if parent.Type == frontend.TypeShow {
		if base, _ := s.kindSectionBaseForTitle(ctx, parent); base == plexBaseArtist {
			q.ExcludedTypes = []frontend.MediaType{frontend.MediaType(plexTypeClip)}
		}
	}
	return q
}

// filterKindChildren restricts a branching container's child list to its
// primary child level (or omits video branches under a music artist when
// PrimaryChildLevel was not populated).
func filterKindChildren(parent *frontend.Title, base string, kids []frontend.Title) []frontend.Title {
	if parent == nil || parent.Type != frontend.TypeShow || len(kids) == 0 {
		return kids
	}
	if parent.PrimaryChildLevel != "" {
		filtered := make([]frontend.Title, 0, len(kids))
		for _, k := range kids {
			if base == plexBaseArtist && k.MediaClass == frontend.MediaClassVideo {
				continue
			}
			if k.KindLevel == "" || k.KindLevel == parent.PrimaryChildLevel {
				filtered = append(filtered, k)
			}
		}
		return filtered
	}
	if base == plexBaseArtist {
		// Video children under a music artist are surfaced via Plex Extras
		// rather than mixed into the artist's album listing.
		filtered := make([]frontend.Title, 0, len(kids))
		for _, k := range kids {
			if k.MediaClass == frontend.MediaClassVideo {
				continue
			}
			filtered = append(filtered, k)
		}
		return filtered
	}
	return kids
}

// plexTypeFor is the Plex wire type of a title: the protocol-native base for a
// plugin item in a music/photo section, the projected type otherwise. It is
// the single mapping used by detail, children and listings.
func (s *Server) plexTypeFor(ctx context.Context, t *frontend.Title) string {
	if t == nil {
		return ""
	}
	if !t.Key.IsPluginKey() {
		return string(t.Type)
	}
	if base, ok := s.kindSectionBaseForTitle(ctx, t); ok {
		return kindTypeForBase(base, string(t.Type), t)
	}
	return string(t.Type)
}

// kindSectionBaseForTitle is the Plex base (movie/show/artist/photo) of the
// library a projected plugin title belongs to, from its LibraryID. The second
// value is false when the title is not a plugin item or its library is not
// Plex-published.
func (s *Server) kindSectionBaseForTitle(ctx context.Context, t *frontend.Title) (string, bool) {
	if t == nil || !t.Key.IsPluginKey() {
		return "", false
	}
	if t.LibraryID != 0 {
		if sec, ok := s.sectionForLibraryCtx(ctx, t.LibraryID); ok {
			if _, isKind := plexBaseForView(frontend.View{Native: string(sec.Type)}); isKind {
				return string(sec.Type), true
			}
		}
	}
	return "", false
}

// kindTypeForBase maps a projected plugin item's Plex type to the native type
// its section base implies (spec §6.4). The projector renders plugin items in
// the video hierarchy; the base recovers the protocol-native music/photo type.
// A KindLevel of artist/album/track wins when present, so a music library whose
// levels are named exactly that is typed from the declaration. The section
// listing, child and detail renderers share this one mapping.
func kindTypeForBase(base, projected string, t *frontend.Title) string {
	switch base {
	case plexBaseArtist:
		if t != nil && t.MediaClass == frontend.MediaClassVideo {
			// A video level inside a music library maps to a Plex clip
			// (listed on the artist as Extras and playable as video).
			return plexTypeClip
		}
		if t != nil && t.OrderedList {
			return "playlist"
		}
		if t != nil && t.SelfChild {
			// A flat playable album's own playable incarnation.
			return plexBaseTrack
		}
		if t != nil && spokenAudioClass(t.MediaClass) {
			switch t.MediaRole {
			case frontend.MediaRoleArtist:
				return plexBaseArtist
			case frontend.MediaRolePart, frontend.MediaRoleTrack, frontend.MediaRoleEpisode:
				return plexBaseTrack
			case frontend.MediaRoleAudiobook, frontend.MediaRoleAlbum, frontend.MediaRoleBook:
				return plexBaseAlbum
			}
			if projected == string(frontend.TypeMovie) || projected == string(frontend.TypeShow) && t.MBItemType == "MusicAlbum" {
				return plexBaseAlbum
			}
		}
		if t != nil && t.KindLevel != "" {
			switch t.KindLevel {
			case "artist", "album", "track":
				return t.KindLevel
			}
		}
		switch projected {
		case string(frontend.TypeShow):
			return plexBaseArtist
		case string(frontend.TypeSeason):
			return plexBaseAlbum
		case string(frontend.TypeEpisode):
			return plexBaseTrack
		case string(frontend.TypeMovie):
			// A flat single-level music kind lists its items as albums,
			// never as artists.
			return plexBaseAlbum
		}
		return plexBaseArtist
	case plexBasePhoto:
		if t != nil && t.MediaClass == frontend.MediaClassVideo && !t.KindLaunchable &&
			t.Type != frontend.TypeShow && t.Type != frontend.TypeSeason {
			return "clip"
		}
		return plexBasePhoto
	default:
		return projected
	}
}

// writeKindChildren renders one plugin item's children (artist -> album ->
// track, album -> photos) with the protocol-native Plex types its section base
// implies. It bypasses the catalogue/episode machinery handleChildren runs for
// TMDB titles, which does not know plugin keys.
func (s *Server) writeKindChildren(w http.ResponseWriter, r *http.Request, pr *Request, parent *frontend.Title, kids []frontend.Title) {
	s.writeKindChildPage(w, r, pr, parent, kids, nil)
}

func (s *Server) writeKindChildPage(w http.ResponseWriter, r *http.Request, pr *Request, parent *frontend.Title, kids []frontend.Title, total *int) {
	ctx := r.Context()
	mc := s.titleContainer(ctx, parent)
	if parent.LibraryID != 0 {
		if sec, ok := s.sectionForLibrary(parent.LibraryID); ok {
			mc.LibrarySectionID = model.Ptr(sec.ID)
			mc.LibrarySectionTitle = sec.Title
			mc.LibrarySectionUUID = sec.UUID
		}
	}
	mc.Key = parent.Key.String()
	mc.Nocache = model.Ptr(true)
	mc.Thumb = s.stampedThumbURLCtx(ctx, parent, imageStamp(parent))
	mc.Art = s.artURL(parent)
	base, _ := s.kindSectionBaseForTitle(ctx, parent)
	if total == nil {
		kids = filterKindChildren(parent, base, kids)
	}
	mc.ViewGroup = kindViewGroupForBase(base, parent.Type)
	if s.isSpokenAlbum(ctx, parent) {
		mc.ViewGroup = plexBaseTrack
	}
	mc.ViewMode = viewModeList
	count, lo, page := len(kids), 0, kids
	if total == nil {
		var hi int
		lo, hi = pr.window(count)
		page = kids[lo:hi]
	} else {
		count, lo = *total, min(pr.Start, *total)
	}
	rendered := s.renderTitles(ctx, pr, page, renderOpts{media: true, inSection: true, storedOnly: true})
	childrenByKey := make(map[string]*frontend.Title, len(page))
	for i := range page {
		childrenByKey[page[i].Key.String()] = &page[i]
	}
	for i := range rendered {
		child := childrenByKey[rendered[i].RatingKey]
		rendered[i].Type = kindTypeForBase(base, rendered[i].Type, child)
		if parent.OrderedList && child != nil && child.ItemIndex > 0 {
			rendered[i].Index = model.Ptr(child.ItemIndex)
			rendered[i].ParentIndex = nil
		}
	}
	mc.Metadata = rendered
	mc.Size = len(mc.Metadata)
	if pr.HasPage {
		mc.SetPage(lo, count)
	}
	s.write(w, r, mc)
}

// kindViewGroupForBase is the Plex viewGroup for a plugin section's child
// listing, keyed by the section base.
func kindViewGroupForBase(base string, parentType frontend.MediaType) string {
	switch base {
	case plexBaseArtist:
		if parentType == frontend.TypeShow {
			return "album"
		}
		return "track"
	case plexBasePhoto:
		return "photo"
	}
	switch parentType {
	case frontend.TypeShow:
		return "season"
	case frontend.TypeSeason:
		return "episode"
	}
	return string(parentType)
}
