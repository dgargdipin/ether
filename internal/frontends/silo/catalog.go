package silo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
)

const maxCatalogBrowseOffset = 4000

func (i *instance) catalog(w http.ResponseWriter, r *http.Request) {
	v, token, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	q := r.URL.Query()
	source := q.Get("source")
	switch source {
	case "", "query", "person", "favorites", "watchlist", "history", "section", "user_collection", "library_collection":
	default:
		catalogValidation(w, r, "source", "Unknown catalog source.")
		return
	}
	if q.Get("group") != "" && q.Get("group") != "work" {
		catalogValidation(w, r, "group", "Unknown catalog grouping.")
		return
	}
	if q.Get("group") == "work" && !isCatchUpLibrary(q.Get("library_id")) {
		switch catalogMediaType(q.Get("type")) {
		case "movie", "series", "video":
		default:
			catalogUnsupported(w, "Literary work grouping is unavailable.")
			return
		}
	}
	limit := 50
	if q.Has("limit") {
		maxLimit := 100
		if r.Method == http.MethodGet && (source == "user_collection" || source == "library_collection") {
			maxLimit = 200
		}
		limit, err = catalogInt(q, "limit", 1, maxLimit)
		if err != nil {
			catalogValidation(w, r, "limit", err.Error())
			return
		}
	}
	seek, err := catalogInt(q, "seek", 0, maxCatalogWindowOffset)
	if err != nil {
		catalogValidation(w, r, "seek", err.Error())
		return
	}
	queryLimit, err := catalogInt(q, "query_limit", 0, maxCatalogWindowOffset)
	if err != nil {
		catalogValidation(w, r, "query_limit", err.Error())
		return
	}
	if q.Has("skip_total") && q.Get("skip_total") != "true" && q.Get("skip_total") != "false" {
		catalogValidation(w, r, "skip_total", "Expected a boolean.")
		return
	}
	if source == "user_collection" || source == "library_collection" || source == "section" {
		if seek > 0 || queryLimit > 0 || q.Get("q") != "" || q.Get("name_prefix") != "" || (q.Get("groups") != "" && q.Get("groups") != "[]") ||
			((q.Get("sort") != "" || q.Get("order") != "") && source == "section") {
			catalogUnsupported(w, "Catalog overlays for this source are unavailable.")
			return
		}
		if source != "section" {
			i.collectionItems(w, r)
			return
		}
	}
	query, err := catalogQueryOptions(q, v.ID)
	if err != nil {
		catalogValidation(w, r, "query", err.Error())
		return
	}
	scope := catalogWindowScope(q, v)
	window := catalogWindow{Scope: scope}
	offset := seek
	if raw := q.Get("cursor"); raw != "" {
		if cursor, ok := decodeCatalogWindow(raw, scope); ok && ((q.Has("seek") && cursor.Offset == 0 && cursor.After == 0) || (!q.Has("seek") && cursor.Offset > 0)) {
			if !q.Has("seek") {
				offset, window.After = cursor.Offset, cursor.After
			}
		} else if n, e := strconv.Atoi(raw); e == nil && n >= 0 && n <= maxCatalogWindowOffset && r.Method == http.MethodGet && !q.Has("seek") {
			offset = n
		} else {
			invalidCatalogCursor(w)
			return
		}
	}
	if source == "section" && q.Get("section_id") == "" {
		catalogValidation(w, r, "section_id", "A section id is required.")
		return
	}
	if source == "person" && q.Get("person_id") == "" {
		catalogValidation(w, r, "person_id", "A person id is required.")
		return
	}
	if queryLimit > 0 {
		limit = min(limit, max(0, queryLimit-offset))
	}
	if isCatchUpLibrary(q.Get("library_id")) && !(source == "section" && q.Get("scope") == "home") {
		switch source {
		case "", "query":
		case "section":
			if q.Get("section_id") != frontend.CatchUpLibraryID {
				notFound(w)
				return
			}
		default:
			catalogUnsupported(w, "This catalog source is unavailable for Catch-up.")
			return
		}
		if q.Get("person_id") != "" {
			catalogUnsupported(w, "Person filtering is unavailable for Catch-up.")
			return
		}
		if catchUpFiltered(q, query) {
			catalogUnsupported(w, "Filters are unavailable for Catch-up.")
			return
		}
		window.Offset = offset
		i.catchUpCatalog(w, r, v, token, window, limit, queryLimit, frontend.CatchUpSortFor(query.Sort, query.Desc))
		return
	}
	if source == "section" {
		if unsupportedRowFilters(q, query) {
			catalogUnsupported(w, "Catalog overlays for this source are unavailable.")
			return
		}
		if window.After != 0 {
			invalidCatalogCursor(w)
			return
		}
		i.sectionBrowse(w, r, v, token, query, offset, limit, scope)
		return
	}
	if q.Get("library_id") == nowAvailableLibraryID {
		if window.After != 0 {
			invalidCatalogCursor(w)
			return
		}
		if (source != "" && source != "query") || unsupportedRowFilters(q, query) {
			catalogUnsupported(w, "Catalog overlays for this source are unavailable.")
			return
		}
	}
	switch source {
	case "favorites", "watchlist", "history":
		state := frontend.FilterGroup{UserID: v.ID}
		yes := true
		switch source {
		case "favorites":
			state.Favorite = &yes
		case "watchlist":
			state.Watchlist = &yes
		case "history":
			state.History = &yes
		}
		if query.Filter.Group != nil {
			state = frontend.FilterGroup{Operator: "and", Children: []frontend.FilterGroup{state, *query.Filter.Group}}
		}
		query.Filter.Group = &state
	}
	if limit == 0 {
		reply(w, 200, map[string]any{"items": []any{}, "total": queryLimit, "total_exact": false, "window_cursor": catalogWindow{Scope: scope}.encode(), "page": map[string]any{"has_more": false}})
		return
	}
	query.Offset, query.Limit = offset, limit
	query.NoTotal = true
	query.CheapTotal = q.Get("skip_total") != "true"
	query.IndexedOnly = true
	query.PluginScanLimit = 500
	if personID := q.Get("person_id"); personID != "" {
		if _, peErr := ids.ParseGUID(ids.Person, personID); peErr == nil {
			reader, ok := i.host.Experience.(frontend.PeopleReader)
			if !ok {
				http.Error(w, "Unavailable", 503)
				return
			}
			person, e := reader.Person(r.Context(), v, device(r), personID, frontend.PersonReadOptions{})
			if e != nil || person.TMDB <= 0 {
				if errors.Is(e, frontend.ErrNotFound) || e == nil {
					notFound(w)
					return
				}
				http.Error(w, "Unavailable", 503)
				return
			}
			query.Filter.Person = person.TMDB
		} else {
			facetView := q.Get("library_id")
			if facetView != "" && facetView != nowAvailableLibraryID {
				facetView, err = i.nativeID(r.Context(), "library", facetView)
				if err != nil {
					notFound(w)
					return
				}
			} else {
				facetView = ""
			}
			facet, e := i.host.Experience.ResolveFacet(r.Context(), v, device(r), facetView, "person", personID)
			if e != nil {
				if errors.Is(e, frontend.ErrNotFound) {
					notFound(w)
					return
				}
				http.Error(w, "Bad Request", 400)
				return
			}
			n, e := strconv.ParseInt(facet.Key, 10, 64)
			if e != nil || n <= 0 {
				http.Error(w, "Bad Request", 400)
				return
			}
			query.Filter.Person = n
		}
	}
	var page frontend.Page
	var archive []frontend.CatchUpItem
	var exact bool
	more := false
	browseWindow := false
	keyset := false
	if term := q.Get("q"); term != "" && q.Get("library_id") != nowAvailableLibraryID && query.Sort == "" && query.Filter.Group == nil && source != "favorites" && source != "watchlist" && source != "history" && q.Get("name_prefix") == "" && !q.Has("genre") && !q.Has("year_min") && !q.Has("year_max") && !q.Has("content_rating") {
		// The global search window starts with matching Catch-up shows.
		// Offset the regular search by the length of that bounded prefix.
		archiveCount := 0
		if lib, ok := i.host.LiveTV.(frontend.CatchUpLibrary); ok && q.Get("library_id") == "" && query.Filter.Person == 0 && len(query.Types) == 0 && len(query.UnservedTypes) == 0 && strings.TrimSpace(term) != "" {
			matches, e := lib.CatchUpItems(r.Context(), v, frontend.CatchUpQuery{Search: term, Limit: 100})
			if e != nil {
				http.Error(w, "Unavailable", 503)
				return
			}
			archiveCount = len(matches.Items)
			archive = paging.Slice(matches.Items, offset, limit)
			query.Offset = max(0, offset-archiveCount)
			query.Limit = max(1, limit-len(archive))
		}
		if lib := q.Get("library_id"); lib != "" {
			// A search inside one library is ranked like the global one
			// (best match first), scoped to that library, instead of a
			// title-sorted browse that buries an exact match.
			view, e := i.nativeID(r.Context(), "library", lib)
			if e != nil {
				notFound(w)
				return
			}
			query.SearchView = view
		}
		result, e := i.host.Experience.Search(r.Context(), v, device(r), term, query)
		if e != nil {
			catalogReadError(w, e)
			return
		}
		page = result.Page
		more = result.Continuation == frontend.ContinuationMore
		room := limit - len(archive)
		if len(page.Items) > room {
			page.Items = page.Items[:room]
			more = true
		}
		page.Total += archiveCount
		exact = result.TotalExact
		more = more || offset+len(archive) < archiveCount
	} else if q.Get("library_id") == nowAvailableLibraryID {
		page, more, err = i.nowAvailablePage(r, v, query, offset, limit)
		if err != nil {
			sectionReadError(w, err)
			return
		}
		exact = page.TotalExact
	} else {
		view := q.Get("library_id")
		if view != "" {
			view, err = i.nativeID(r.Context(), "library", view)
			if err != nil {
				notFound(w)
				return
			}
		}
		query.Filter.Query = q.Get("q")
		if query.Sort == "" {
			query.Sort = frontend.SortTitle
		}
		query.Limit++
		browseWindow = true
		keyset = view != "" && !query.Recursive && query.UnservedTypes == nil && frontend.IndexedSortSeekable(query.Sort)
		if keyset {
			query.After = window.After
		}
		var letterTotal int
		var letterSeek bool
		if seek > 0 && query.Sort == frontend.SortTitle && query.Filter.Query == "" && query.Filter.NameStartsWith == "" {
			query.Filter, letterTotal, letterSeek, err = i.catalogLetterBoundary(r, v, view, query, seek)
			if err != nil {
				catalogReadError(w, err)
				return
			}
			if letterSeek {
				query.Offset, query.CheapTotal = 0, false
			}
		}
		if query.After == 0 && query.Offset > maxCatalogBrowseOffset {
			catalogUnsupported(w, "Deep catalog windows require a letter boundary or a continuation.")
			return
		}
		ctx := frontend.WithClientCatalogueCount(r.Context())
		if !letterSeek {
			ctx = frontend.WithPluginLibraryOpen(ctx)
		}
		page, err = i.host.Experience.LibraryItems(ctx, v, device(r), view, query)
		if err != nil {
			catalogReadError(w, err)
			return
		}
		if letterSeek {
			page.Total, page.TotalExact = letterTotal, true
		}
		exact = page.TotalExact || (query.Offset == 0 && query.After == 0 && page.Total == len(page.Items) && len(page.Items) <= limit && !page.ScanTruncated)
		more = len(page.Items) > limit || (page.TotalExact && offset+len(page.Items) < page.Total && len(page.Items) > 0)
		page.Items = page.Items[:min(limit, len(page.Items))]
	}
	if queryLimit > 0 {
		page.Total = min(page.Total, queryLimit)
		more = more && offset+len(page.Items)+len(archive) < queryLimit
	}
	keys := make([]frontend.RatingKey, 0, len(page.Items))
	for _, t := range page.Items {
		keys = append(keys, t.Key)
	}
	state, err := i.host.Experience.UserData(r.Context(), v, keys)
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	var cards map[frontend.RatingKey][]frontend.GrantedImage
	catalogPage := r.PathValue("id") == ""
	if catalogPage {
		cards = i.catalogPageArtwork(r, token, page.Items)
	} else {
		cards = i.catalogCards(r, v, token, page.Items)
	}
	editions, batched := i.pageEditions(r, v, keys)
	items := make([]any, 0, len(archive)+len(page.Items))
	for _, item := range archive {
		items = append(items, i.catchUpCard(r, token, item))
	}
	_, relatedArtwork := i.host.Experience.(frontend.RelatedArtworkProvider)
	for _, t := range page.Items {
		item := i.titleDTO(r, t, state[t.Key])
		if granted, ok := cards[t.Key]; ok {
			i.paintCatalogArtwork(r, granted, item)
			if t.Type == frontend.TypeEpisode && catalogPage {
				var seasonArt, showArt []frontend.GrantedImage
				if relatedArtwork {
					season, show := catalogEpisodeParents(t)
					seasonArt, showArt = cards[season], cards[show]
				}
				i.paintEpisodeArtwork(r, t, seasonArt, showArt, item)
			}
		} else {
			i.artwork(r, v, token, t.Key, item)
		}
		if batched {
			if summary := bestSiloOverlay(editions[t.Key]); len(summary) > 0 {
				item["overlay_summary"] = summary
			}
		} else {
			i.applyEditionOverlay(r, v, t.Key, item)
		}
		items = append(items, item)
	}
	var after frontend.RatingKey
	if keyset && len(page.Items) != 0 {
		after = page.Items[len(page.Items)-1].Key
	}
	cap := maxCatalogWindowOffset + 1
	if q.Get("library_id") == nowAvailableLibraryID {
		cap = maxCatalogRowItems
	} else if browseWindow && after == 0 {
		cap = maxCatalogBrowseOffset + 1
	}
	if more && offset+len(items) >= cap {
		exact = false
	}
	windowPage := pageWindow{offset: offset, consumed: len(items), cap: cap, total: page.Total, exact: exact, more: more}
	reply(w, 200, windowPage.catalogResponse(items, catalogWindow{Scope: scope}, after))
}
func (i *instance) childItems(w http.ResponseWriter, r *http.Request) {
	v, token, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	wire := r.PathValue("id")
	key, err := ids.ParseRatingKeyGUID(wire)
	if err != nil && !frontend.IsCatchUpGUID(wire) {
		http.NotFound(w, r)
		return
	}
	season := r.PathValue("season")
	episode := season != "" || r.PathValue("all") != ""
	params := r.URL.Query()
	// Season collections are finite. Continue to support the paging
	// extension for callers that explicitly request a limit or cursor.
	unpaginated := season != "" && params.Get("limit") == "" && params.Get("cursor") == ""
	limit, offset := 0, 0
	if episode && !unpaginated {
		n, e := paging.ParseLimit(params.Get("limit"), 50, 100)
		if e != nil {
			http.Error(w, "Bad Request", 400)
			return
		}
		limit = n
		n, e = decodeEpisodeCursor(params.Get("cursor"))
		if e != nil {
			http.Error(w, "Bad Request", 400)
			return
		}
		offset = n
	}
	query := frontend.ItemQuery{Limit: limit, Offset: offset}
	if season != "" {
		n, e := strconv.Atoi(season)
		if e != nil || n < 0 {
			http.Error(w, "Bad Request", 400)
			return
		}
		query.Season = &n
		query.Recursive = true
	}
	if episode {
		query.Types = []frontend.MediaType{"episode"}
	} else {
		query.Types = []frontend.MediaType{"season"}
	}
	if parent, kind := frontend.CatchUpGUIDGroup(wire); kind != "" {
		if query.Season != nil && *query.Season != 1 {
			reply(w, 200, childCollection([]any{}, unpaginated, map[string]any{"has_more": false}))
			return
		}
		if unpaginated {
			limit = -1
		}
		items, page, ok := i.catchUpPage(w, r, v, token, frontend.CatchUpQuery{Parent: parent, Recursive: episode, Offset: offset, Limit: limit, Sort: siloCatchUpSort(r)})
		if ok {
			reply(w, 200, childCollection(items, unpaginated, catchUpNext(page, offset, encodeEpisodeCursor)))
		}
		return
	}
	if frontend.IsCatchUpGUID(wire) {
		notFound(w)
		return
	}
	ctx := r.Context()
	var pending *frontend.DetailPending
	if offset == 0 && key.Kind() == core.KindShow {
		detailKey := key
		if query.Season != nil && !key.Allocated() && *query.Season < 1000 {
			detailKey = core.SeasonKey(key.TMDB(), *query.Season)
		}
		if !episode || detailKey != key {
			// Allow only this hierarchy page to fill missing catalogue data.
			ctx, pending = frontend.WithDetailPending(frontend.WithColdDetail(ctx, detailKey), detailKey)
		}
	}
	page, err := i.host.Experience.Children(ctx, v, device(r), key, query)
	if errors.Is(err, context.DeadlineExceeded) || (err == nil && len(page.Items) == 0 && pending != nil && len(pending.Fields()) > 0) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	if query.Season != nil {
		n := *query.Season
		kept := make([]frontend.Title, 0, len(page.Items))
		for _, t := range page.Items {
			if t.Type == frontend.MediaType("episode") && t.Season == n {
				kept = append(kept, t)
			}
		}
		if len(kept) != len(page.Items) {
			page.Items = kept
			if len(kept) == 0 {
				page.Total = 0
			}
		}
	}
	keys := make([]frontend.RatingKey, 0, len(page.Items))
	for _, t := range page.Items {
		keys = append(keys, t.Key)
	}
	states, err := i.host.Experience.UserData(r.Context(), v, keys)
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	overlays, batched := i.editionOverlays(r, v, keys)
	artworkBatch := 50
	if unpaginated {
		artworkBatch = frontend.MaxImagePageTitles
	}
	artwork := i.batchCardArtwork(r, v, token, page.Items, artworkBatch)
	seasonRollup := i.seasonWatchRollup(r, v, key, page.Items)
	items := make([]any, 0, len(page.Items))
	for _, t := range page.Items {
		item := i.titleDTO(r, t, states[t.Key])
		if t.Type == "season" {
			if data, ok := seasonRollup[t.Season]; ok {
				item["user_data"] = data
			}
		}
		item["season_number"] = t.Season
		item["episode_number"] = t.Episode
		item["is_specials"] = t.Season == 0
		if t.Type == "season" {
			item["episode_count"] = t.ChildCount
		} else {
			item["episode_count"] = t.LeafCount
		}
		i.paintCardArtwork(r, artwork[t.Key], item)
		if t.Type == "episode" {
			// The series page labels its next-up episode "Resume S4·E2" and
			// draws watched/progress state from each episode's user_data.
			st := states[t.Key]
			// The app decodes this as the watch rollup: the three counts are
			// required, and a missing one fails the whole episode list.
			played := st.ViewCount > 0
			inProgress := st.ViewOffset > 0 && !played
			watched, unplayed, progressing := 0, 1, 0
			if played {
				watched, unplayed = 1, 0
			}
			if inProgress {
				progressing = 1
			}
			data := map[string]any{"played": played, "is_in_progress": inProgress, "watched_count": watched, "unplayed_count": unplayed, "in_progress_count": progressing}
			if st.ViewOffset > 0 {
				data["position_seconds"] = st.ViewOffset.Seconds()
			}
			switch {
			case st.Duration > 0:
				data["duration_seconds"] = st.Duration.Seconds()
			case t.Runtime > 0:
				data["duration_seconds"] = t.Runtime.Seconds()
			}
			item["user_data"] = data
		}
		if t.Type == "episode" && (t.StillPath != "" || t.PosterPath != "" || t.BackdropPath != "") {
			item["poster_is_episode_still"] = t.StillPath != "" && t.PosterPath == t.StillPath
			item["backdrop_is_episode_still"] = t.StillPath != "" && t.BackdropPath == t.StillPath
		}
		if t.Type == "episode" {
			if still, ok := item["still_url"].(string); ok && still != "" {
				if _, hasPoster := item["poster_url"]; !hasPoster {
					item["poster_url"] = still
					item["poster_is_episode_still"] = true
				}
			}
		}
		if summary := overlays[t.Key]; len(summary) > 0 {
			item["overlay_summary"] = summary
		} else if !batched {
			i.applyEditionOverlay(r, v, t.Key, item)
		}
		items = append(items, item)
	}
	more := limit > 0 && page.Total > offset+limit
	info := map[string]any{"has_more": more}
	if more {
		info["next_cursor"] = encodeEpisodeCursor(offset + limit)
	}
	reply(w, 200, childCollection(items, unpaginated, info))
}

func childCollection(items []any, unpaginated bool, page map[string]any) map[string]any {
	body := map[string]any{"items": items}
	if !unpaginated {
		body["page"] = page
	}
	return body
}

func decodeEpisodeCursor(s string) (int, error) {
	if s == "" {
		return 0, nil
	}
	if n, err := strconv.Atoi(s); err == nil {
		if _, e := paging.ParseOffset(strconv.Itoa(n), 100); e != nil {
			return 0, errors.New("cursor")
		}
		return n, nil
	}
	raw, err := base64.RawStdEncoding.DecodeString(s)
	if err != nil {
		raw, err = base64.StdEncoding.DecodeString(s)
	}
	if err != nil {
		return 0, err
	}
	var c struct {
		Offset int `json:"offset"`
	}
	if json.Unmarshal(raw, &c) != nil || c.Offset < 0 || c.Offset > int(^uint(0)>>1)-100 {
		return 0, errors.New("cursor")
	}
	return c.Offset, nil
}

func encodeEpisodeCursor(offset int) string {
	raw, err := json.Marshal(struct {
		Offset int `json:"offset"`
	}{Offset: offset})
	if err != nil {
		return ""
	}
	return base64.RawStdEncoding.EncodeToString(raw)
}
func (i *instance) catalogRoutes() error {
	for _, e := range []struct {
		path string
		h    http.HandlerFunc
	}{{"/api/v2/catalog", i.catalog}, {"/api/v2/catalog/series/{id}/seasons", i.childItems}, {"/api/v2/catalog/series/{id}/seasons/{season}/episodes", i.childItems}} {
		if err := i.router.Handle("GET", e.path, e.h); err != nil {
			return err
		}
	}
	return i.catalogClientRoutes()
}

// catalogCards signs a catalogue page's movie and series artwork in one
// stateless pass, as the home rows do, instead of loading each title's
// detail and writing a grant per image. An episode, or a title the signer
// could not list, keeps the per-title path.
func (i *instance) catalogCards(r *http.Request, v *frontend.Viewer, token string, titles []frontend.Title) map[frontend.RatingKey][]frontend.GrantedImage {
	if _, ok := i.host.ImageGrants.(frontend.ImagePageSigner); !ok {
		return nil
	}
	cards := make([]frontend.Title, 0, len(titles))
	for _, t := range titles {
		if t.Type == "movie" || t.Type == "show" {
			cards = append(cards, t)
		}
	}
	return i.sectionArtwork(r, v, token, cards)
}

// catalogPageArtwork authorizes the page and its episode ancestors together.
// An authoritative empty artwork list also completes the lookup.
func (i *instance) catalogPageArtwork(r *http.Request, token string, titles []frontend.Title) map[frontend.RatingKey][]frontend.GrantedImage {
	signer, ok := i.host.ImageGrants.(frontend.ImagePageSigner)
	if !ok || len(titles) == 0 {
		return nil
	}
	targets := append([]frontend.Title(nil), titles...)
	if _, related := i.host.Experience.(frontend.RelatedArtworkProvider); related {
		for _, title := range titles {
			if title.Type != frontend.TypeEpisode {
				continue
			}
			season, show := catalogEpisodeParents(title)
			for _, key := range []frontend.RatingKey{season, show} {
				if key != 0 {
					targets = append(targets, frontend.Title{Key: key})
				}
			}
		}
	}
	page, err := signer.SignPage(r.Context(), frontend.ImagePageRequest{
		Credential: token, Device: device(r), Titles: targets,
		Kinds: []string{frontend.ImagePoster, frontend.ImageBackdrop, frontend.ImageLogo},
	})
	if err != nil {
		return nil
	}
	out := make(map[frontend.RatingKey][]frontend.GrantedImage, len(page))
	for _, item := range page {
		if item.Authoritative {
			out[item.Item] = item.Images
		}
	}
	return out
}

func catalogEpisodeParents(t frontend.Title) (season, show frontend.RatingKey) {
	season, show = t.ParentKey, t.ShowKey
	if season == 0 {
		season = t.Key.Parent()
	}
	if show == 0 {
		show = t.Key.Parent().Parent()
	}
	return
}

func (i *instance) paintEpisodeArtwork(r *http.Request, t frontend.Title, season, show []frontend.GrantedImage, out map[string]any) {
	if t.PosterPath != "" || t.BackdropPath != "" || t.StillPath != "" {
		out["poster_is_episode_still"] = t.StillPath != "" && t.PosterPath == t.StillPath
		out["backdrop_is_episode_still"] = t.StillPath != "" && t.BackdropPath == t.StillPath
	}
	prefix := i.pathPrefix(r)
	paint := func(grants []frontend.GrantedImage, kind, field string) {
		for _, grant := range grants {
			if grant.Image.Kind != kind || grant.Image.Path == "" || grant.Secret == "" {
				continue
			}
			out[field+"_url"] = siloImageURL(r, prefix+"/api/v2/images/"+grant.Secret, kind)
			if grant.Image.ThumbHash != "" {
				out[field+"_thumbhash"] = grant.Image.ThumbHash
			}
			return
		}
	}
	paint(season, frontend.ImagePoster, "season_poster")
	paint(show, frontend.ImagePoster, "series_poster")
	paint(show, frontend.ImageBackdrop, "series_backdrop")
}

// paintCatalogArtwork writes the fields artwork writes for a list card: the
// first signed image of each kind and its thumbhash.
func (i *instance) paintCatalogArtwork(r *http.Request, granted []frontend.GrantedImage, out map[string]any) {
	prefix := i.pathPrefix(r)
	fields := map[string]string{frontend.ImagePoster: "poster_url", frontend.ImageBackdrop: "backdrop_url", frontend.ImageLogo: "logo_url"}
	hashes := map[string]string{frontend.ImagePoster: "poster_thumbhash", frontend.ImageBackdrop: "backdrop_thumbhash"}
	for _, grant := range granted {
		field := fields[grant.Image.Kind]
		if field == "" || grant.Secret == "" || grant.Image.Path == "" {
			continue
		}
		if _, exists := out[field]; exists {
			continue
		}
		out[field] = siloImageURL(r, prefix+"/api/v2/images/"+grant.Secret, grant.Image.Kind)
		if hash := hashes[grant.Image.Kind]; hash != "" && grant.Image.ThumbHash != "" {
			out[hash] = grant.Image.ThumbHash
		}
	}
}

// pageEditions reads a page's editions in one batch when the host can.
func (i *instance) pageEditions(r *http.Request, v *frontend.Viewer, keys []frontend.RatingKey) (map[frontend.RatingKey][]frontend.Version, bool) {
	batch, ok := i.host.Editions.(frontend.EditionBatch)
	if !ok || len(keys) == 0 {
		return nil, false
	}
	versions, err := batch.EditionsMany(r.Context(), v, device(r), keys)
	if err != nil {
		return nil, false
	}
	return versions, true
}

// sectionBrowse serves the selected row's Explore all page.
func (i *instance) sectionBrowse(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, token string, query frontend.ItemQuery, offset, limit int, scope string) {
	q := r.URL.Query()
	view := q.Get("library_id")
	if q.Get("scope") == "home" {
		view = ""
	}
	placement, native, err := i.sectionPlacement(r, v, view)
	if err != nil {
		sectionReadError(w, err)
		return
	}
	var section projectedSection
	membership, exact, err := readCatalogRowWindow(offset, limit, func(fetch int) ([]frontend.Title, bool, error) {
		projected, partial, err := i.readProjectedSections(r, v, placement, native, fetch, q.Get("section_id"))
		if err != nil {
			return nil, false, err
		}
		if len(projected) == 0 {
			if partial {
				return nil, false, frontend.ErrNotAvailable
			}
			return nil, false, frontend.ErrNotFound
		}
		section = projected[0]
		row := section.row
		if section.collection || row.Purpose == frontend.RowLive {
			return nil, !partial && catalogRowExact(row, section.count), nil
		}
		titles := rowTitles(row)
		if row.RankedTop10 {
			titles = titles[:min(10, len(titles))]
		}
		return titles, !partial && catalogRowExact(row, len(titles)), nil
	}, query)
	if err != nil {
		sectionReadError(w, err)
		return
	}
	row := section.row
	if (section.collection || row.Purpose == frontend.RowLive) && rowHasTitleFilters(query) {
		catalogUnsupported(w, "Catalog overlays for this source are unavailable.")
		return
	}
	var items []any
	var total int
	switch {
	case section.collection:
		// Collection sections expose cards in the separate collections field.
		items = []any{}
	case row.Purpose == frontend.RowLive:
		row.Entries = liveChannelEntries(row)
		total = len(row.Entries)
		row.Entries = paging.Slice(row.Entries, offset, limit)
		items = i.buildLiveChannelCards(row, viewerZone(r))
		i.paintLiveCardArtwork(r, token, row, items)
	default:
		total = len(membership)
		row = sectionTitleRow(row)
		row.Items = paging.Slice(membership, offset, limit)
		if len(row.Entries) != 0 {
			entries := make([]frontend.RowEntry, 0, len(row.Items))
			for _, entry := range row.Entries {
				if rowTitleMatches(*entry.Title, query) {
					entries = append(entries, entry)
				}
			}
			row.Entries = paging.Slice(entries, offset, limit)
		}
		items, err = i.sectionCards(r, v, token, row, native == "")
		if err != nil {
			sectionReadError(w, err)
			return
		}
	}
	window := pageWindow{offset: offset, consumed: len(items), cap: maxCatalogRowItems, total: total, exact: exact, more: offset+len(items) < total}
	initial := catalogWindow{Scope: scope}
	reply(w, 200, window.catalogResponse(items, initial, 0))
	if row.Purpose != frontend.RowLive && len(items) > 0 {
		i.recordDeliveredRows(v, []frontend.NeutralImpression{deliveredSection(row, placement, row.Rank, len(items))})
	}
}

type captureWriter struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func (c *captureWriter) Header() http.Header         { return c.header }
func (c *captureWriter) Write(b []byte) (int, error) { return c.body.Write(b) }
func (c *captureWriter) WriteHeader(status int)      { c.status = status }

// catchUpFiltered reports a catalog request carrying a filter the
// Catch-up library cannot apply.
func catchUpFiltered(q url.Values, query frontend.ItemQuery) bool {
	return query.Filter.Group != nil || q.Get("name_prefix") != "" || q.Get("group") != "" ||
		q.Has("genre") || q.Has("content_rating") || q.Has("year_min") || q.Has("year_max")
}

const (
	seasonRollupPage  = 200
	seasonRollupPages = 50
)

// seasonWatchRollup reads the episodes of the rendered seasons and the viewer's
// watch state, so the season picker and its "mark season watched" action know
// which seasons are already watched. It pages to the end of the series: when
// the full list cannot be read, seasons go out without user_data rather than
// with a state judged on part of their episodes.
func (i *instance) seasonWatchRollup(r *http.Request, v *frontend.Viewer, show frontend.RatingKey, items []frontend.Title) map[int]map[string]any {
	rendered := map[int]bool{}
	for _, t := range items {
		if t.Type == "season" {
			rendered[t.Season] = true
		}
	}
	if len(rendered) == 0 {
		return nil
	}
	now := time.Now()
	seen := map[frontend.RatingKey]bool{}
	var episodes []frontend.Title
	q := frontend.ItemQuery{Recursive: true, Types: []frontend.MediaType{"episode"}, Limit: seasonRollupPage}
	for n := 0; ; n++ {
		if n == seasonRollupPages {
			return nil
		}
		page, err := i.host.Experience.Children(r.Context(), v, device(r), show, q)
		if err != nil || page.ScanTruncated {
			return nil
		}
		for _, t := range page.Items {
			// An episode that has not aired yet does not keep a season unwatched.
			if t.Type != "episode" || !rendered[t.Season] || seen[t.Key] || t.Released.After(now) {
				continue
			}
			seen[t.Key] = true
			episodes = append(episodes, t)
		}
		consumed := len(page.Items)
		if !page.TotalExact && page.Total >= q.Offset+q.Limit {
			// An indexed window can lose items to the final visibility check.
			consumed = max(consumed, q.Limit)
		}
		q.Offset += consumed
		if (page.TotalExact && q.Offset >= page.Total) || (!page.TotalExact && consumed < q.Limit) {
			break
		}
		if consumed == 0 {
			return nil
		}
	}
	if len(episodes) == 0 {
		return nil
	}
	states := make(map[frontend.RatingKey]frontend.WatchStatus, len(episodes))
	for batch := range slices.Chunk(episodes, seasonRollupPage) {
		keys := make([]frontend.RatingKey, 0, len(batch))
		for _, t := range batch {
			keys = append(keys, t.Key)
		}
		got, err := i.host.Experience.UserData(r.Context(), v, keys)
		if err != nil {
			return nil
		}
		maps.Copy(states, got)
	}
	return rollupSeasons(episodes, states)
}

func rollupSeasons(episodes []frontend.Title, states map[frontend.RatingKey]frontend.WatchStatus) map[int]map[string]any {
	type counts struct{ total, watched, progressing int }
	bySeason := map[int]*counts{}
	for _, t := range episodes {
		c := bySeason[t.Season]
		if c == nil {
			c = &counts{}
			bySeason[t.Season] = c
		}
		c.total++
		st := states[t.Key]
		switch {
		case st.ViewCount > 0:
			c.watched++
		case st.ViewOffset > 0:
			c.progressing++
		}
	}
	out := make(map[int]map[string]any, len(bySeason))
	for n, c := range bySeason {
		out[n] = map[string]any{
			"played":            c.watched == c.total,
			"is_in_progress":    c.progressing > 0,
			"watched_count":     c.watched,
			"unplayed_count":    c.total - c.watched,
			"in_progress_count": c.progressing,
		}
	}
	return out
}
