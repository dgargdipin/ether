package silo

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
)

func (i *instance) collectionRoutes() error {
	for _, e := range []struct {
		path string
		h    http.HandlerFunc
	}{
		{"/calendar", i.calendar},
		{"/collections/capabilities", i.collectionCapabilities},
		{"/collections", i.personalCollections},
		{"/collections/server", i.serverCollections},
		{"/collections/{id}", i.personalCollection},
		{"/collections/{id}/items", i.collectionItems},
		{"/library/{id}/collections", i.libraryCollections},
		{"/library/{id}/user-collections", i.libraryUserCollections},
		{"/library/{id}/collections/{collection_id}/items", i.collectionItems},
	} {
		if err := i.router.Handle("GET", "/api/v2"+e.path, e.h); err != nil {
			return err
		}
	}
	return nil
}

func (i *instance) collectionCapabilities(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	_, allowed := i.host.Experience.(frontend.CollectionReads)
	state := "unsupported"
	if allowed {
		state = "available"
	}
	reply(w, 200, map[string]any{
		"revision": "ether-collection-reads-1", "state": state, "allowed": allowed,
		"groups": false, "login_sharing": false, "imports": false, "import_sources": []string{},
		"artwork": false, "item_reorder": false, "display_filter_fields": []string{},
		"display_filter_presets":  map[string]any{"watched": []string{}, "media": []string{}},
		"collection_default_sort": false, "collection_sort_preferences": false, "effective_collection_sort": false,
		"sort_preference_kinds": []string{}, "create_description": false, "mdblist_search": false,
		"mdblist_account_lists": false, "mdblist_account_lists_connectable": false,
		"schedule_time_zone":     map[string]string{"utc_offset": "+00:00", "abbreviation": "UTC", "name": "UTC"},
		"sync_schedule_editable": false, "contains_item": false, "preview_posters": false, "poster_collages": false,
	})
}

func (i *instance) collectionUnavailable(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, frontend.ErrNotFound) {
		notFound(w)
		return
	}
	if i.host.Log != nil {
		i.host.Log.WarnContext(r.Context(), "silo collection data unavailable", "path", r.URL.Path, "err", err)
	}
	problem(w, 503, "https://siloserver.org/docs/api/v2/problems/dependency_unavailable", "Dependency unavailable", "Collection data is unavailable.")
}

func (i *instance) collectionReader(w http.ResponseWriter, r *http.Request) (*frontend.Viewer, string, frontend.CollectionReads) {
	v, token, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return nil, "", nil
	}
	if r.Header.Get("X-Profile-Id") == "" {
		validationFailure(w, "header.x-profile-id", "required", "The X-Profile-Id header is required.")
		return nil, "", nil
	}
	reader, ok := i.host.Experience.(frontend.CollectionReads)
	if !ok {
		i.collectionUnavailable(w, r, frontend.ErrNotAvailable)
		return nil, "", nil
	}
	return v, token, reader
}

func collectionTime(t time.Time) string {
	if t.IsZero() {
		t = time.Unix(0, 0)
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

func collectionType(c frontend.Collection) string {
	if c.Kind == "franchise" {
		return "manual"
	}
	return "smart"
}

func (i *instance) collectionArtwork(r *http.Request, v *frontend.Viewer, token string, cols []frontend.Collection) map[frontend.RatingKey][]frontend.GrantedImage {
	titles := make([]frontend.Title, 0, len(cols))
	for _, c := range cols {
		titles = append(titles, frontend.Title{Key: c.Key, Type: "boxset"})
	}
	return i.sectionArtwork(r, v, token, titles)
}

func (i *instance) personalCollectionDTO(r *http.Request, v *frontend.Viewer, col frontend.Collection, art []frontend.GrantedImage) map[string]any {
	profile := i.viewerWireID(r.Context(), v.ID)
	out := map[string]any{
		"id": ids.RatingKeyGUID(col.Key), "name": col.Title, "description": col.Summary, "collection_type": collectionType(col),
		"profile_id": profile, "creator_profile_id": profile, "is_shared": false,
		"query_definition": map[string]any{}, "sort_config": map[string]any{}, "sort_order": 0, "group_id": nil,
		"source_url": "", "sync_schedule": "", "sync_cadence": "", "next_sync_at": nil, "last_sync_at": nil,
		"last_sync_status": "", "last_sync_message": "", "item_count": col.ChildCount, "include_in_server_collections": false,
		"poster_is_collage": false, "created_at": collectionTime(col.CreatedAt), "updated_at": collectionTime(col.UpdatedAt),
	}
	i.paintCatalogArtwork(r, art, out)
	delete(out, "backdrop_url")
	delete(out, "backdrop_thumbhash")
	delete(out, "logo_url")
	for _, field := range []string{"poster_url", "poster_thumbhash"} {
		if out[field] == nil {
			out[field] = ""
		}
	}
	return out
}

func (i *instance) personalCollections(w http.ResponseWriter, r *http.Request) {
	v, token, reader := i.collectionReader(w, r)
	if reader == nil {
		return
	}
	if r.URL.Query().Has("contains_item") {
		invalidQuery(w, "contains_item", "collection membership filtering is unsupported")
		return
	}
	limit, cursor, ok := collectionListWindow(w, r, v)
	if !ok {
		return
	}
	var cols []frontend.Collection
	var next any
	var err error
	if pager, ok := reader.(interface {
		PersonalCollectionWindow(context.Context, *frontend.Viewer, int64, int) ([]frontend.Collection, int64, error)
	}); ok {
		var after int64
		cols, after, err = pager.PersonalCollectionWindow(r.Context(), v, int64(cursor.After), limit)
		if after != 0 {
			next = (catalogWindow{Scope: cursor.Scope, Offset: cursor.Offset + limit, After: frontend.RatingKey(after)}).encode()
		}
	} else if cursor.Offset == 0 && !r.URL.Query().Has("limit") {
		var more bool
		cols, more, err = reader.PersonalCollectionList(r.Context(), v, limit)
		if more && err == nil {
			err = frontend.ErrNotAvailable
		}
	} else {
		err = frontend.ErrNotAvailable
	}

	if err != nil {
		i.collectionUnavailable(w, r, err)
		return
	}
	art := i.collectionArtwork(r, v, token, cols)
	items := make([]map[string]any, 0, len(cols))
	for _, c := range cols {
		items = append(items, i.personalCollectionDTO(r, v, c, art[c.Key]))
	}
	out := map[string]any{"items": items, "groups": []any{}}
	out["page"] = map[string]any{"has_more": next != nil, "next_cursor": next}
	reply(w, 200, out)
}

func (i *instance) personalCollection(w http.ResponseWriter, r *http.Request) {
	v, _, reader := i.collectionReader(w, r)
	if reader == nil {
		return
	}
	k, err := ids.ParseRatingKeyGUID(r.PathValue("id"))
	if err != nil {
		notFound(w)
		return
	}
	col, err := reader.CollectionRead(r.Context(), v, k, true)
	if err != nil {
		i.collectionUnavailable(w, r, err)
		return
	}
	// The editor representation has no signed artwork so the ETag is stable.
	dto := i.personalCollectionDTO(r, v, col, nil)
	raw, _ := json.Marshal(dto)
	etag := fmt.Sprintf("\"%x\"", sha256.Sum256(raw))
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	reply(w, 200, dto)
}

func (i *instance) collectionLibrary(r *http.Request, v *frontend.Viewer, id string) (frontend.View, error) {
	viewID, err := i.nativeID(r.Context(), "library", id)
	if err != nil {
		return frontend.View{}, frontend.ErrNotFound
	}
	views, err := i.host.Experience.Views(r.Context(), v)
	if err != nil {
		return frontend.View{}, err
	}
	for _, view := range views {
		if view.ID == viewID {
			return view, nil
		}
	}
	return frontend.View{}, frontend.ErrNotFound
}

func (i *instance) libraryCollectionCards(r *http.Request, v *frontend.Viewer, token, id string, view frontend.View, limit int, cursor catalogWindow) ([]map[string]any, []map[string]any, int, bool, error) {
	curated, cards := []map[string]any{}, []map[string]any{}
	if view.PluginID != "" || (view.Type != frontend.TypeMovie && view.Type != frontend.TypeShow) {
		return curated, cards, 0, false, nil
	}
	page, err := i.host.Experience.Collections(r.Context(), v, device(r), frontend.CollectionQuery{ViewID: view.ID, Limit: limit + 1, Offset: cursor.Offset, After: cursor.After, NoTotal: true, ServerOnly: true, IndexedOnly: true})
	if err != nil {
		return nil, nil, 0, false, err
	}
	more := len(page.Items) > limit
	page.Items = page.Items[:min(limit, len(page.Items))]
	art := i.collectionArtwork(r, v, token, page.Items)
	for _, c := range page.Items {
		if c.OwnerUserID != 0 || c.Key.IsEphemeral() {
			continue
		}
		card := map[string]any{"id": ids.RatingKeyGUID(c.Key), "title": c.Title, "item_count": c.ChildCount, "poster_is_collage": false}
		if c.SortTitle != "" {
			card["sort_title"] = c.SortTitle
		}
		i.paintCatalogArtwork(r, art[c.Key], card)
		if card["poster_url"] == nil {
			card["poster_url"] = ""
		}
		backdrop := card["backdrop_url"]
		if backdrop == nil {
			backdrop = ""
		}
		full := map[string]any{
			"library_id": id, "library_ids": []string{id}, "slug": "", "description": c.Summary,
			"collection_type": collectionType(c), "visibility": "visible", "sort_order": cursor.Offset + len(curated), "group_id": nil,
			"featured": false, "source_url": "", "query_definition": nil, "sort_config": nil, "source_config": nil,
			"management_mode": "manual", "management_source": "", "management_key": "", "last_sync_status": "",
			"last_sync_message": "", "created_at": collectionTime(c.CreatedAt), "updated_at": collectionTime(c.UpdatedAt),
			"backdrop_url": backdrop,
		}
		if hash := card["backdrop_thumbhash"]; hash != nil {
			full["backdrop_thumbhash"] = hash
		}
		delete(card, "backdrop_url")
		delete(card, "backdrop_thumbhash")
		delete(card, "logo_url")
		for k, value := range card {
			full[k] = value
		}
		if folder := strings.TrimSpace(c.Folder); folder != "" {
			sum := sha256.Sum256([]byte(id + ":" + strings.ToLower(folder)))
			full["group_id"] = base64.RawURLEncoding.EncodeToString(sum[:16])
			full["folder_name"] = folder
		}
		cards, curated = append(cards, card), append(curated, full)
	}
	return curated, cards, page.Total, more, nil
}

func (i *instance) libraryCollections(w http.ResponseWriter, r *http.Request) {
	v, token, reader := i.collectionReader(w, r)
	if reader == nil {
		return
	}
	id := r.PathValue("id")
	view, err := i.collectionLibrary(r, v, id)
	if err != nil {
		i.collectionUnavailable(w, r, err)
		return
	}
	limit, cursor, ok := collectionListWindow(w, r, v)
	if !ok {
		return
	}
	curated, cards, _, more, err := i.libraryCollectionCards(r, v, token, id, view, limit, cursor)
	if err != nil {
		i.collectionUnavailable(w, r, err)
		return
	}
	groups, ungrouped := collectionTabGroups(curated, cards)
	if source, ok := i.host.Experience.CollectionsSource().(frontend.CollectionTabOrderSource); ok {
		mode, err := source.CollectionTabOrder(r.Context())
		if err != nil {
			i.collectionUnavailable(w, r, err)
			return
		}
		if mode != frontend.CollectionOrderExisting {
			// The grouped presentation moves the entire folder as a unit.
			// The ordered tab uses a flat list so rows can cross folders.
			groups, ungrouped = []map[string]any{}, cards
		}
	}
	out := map[string]any{"library_id": id, "collections": curated, "groups": groups, "page": collectionListPage(cards, cursor, more)}
	if len(ungrouped) != 0 {
		out["ungrouped"] = map[string]any{"sort_order": 9999, "collections": ungrouped}
	}
	reply(w, 200, out)
}

func (i *instance) libraryUserCollections(w http.ResponseWriter, r *http.Request) {
	v, _, reader := i.collectionReader(w, r)
	if reader == nil {
		return
	}
	if _, err := i.collectionLibrary(r, v, r.PathValue("id")); err != nil {
		i.collectionUnavailable(w, r, err)
		return
	}
	// Ether's personal collections stay on the profile. The store has no
	// Silo-style opt-in for syndicating them to a server library tab.
	reply(w, 200, map[string]any{"items": []any{}})
}

func (i *instance) serverCollections(w http.ResponseWriter, r *http.Request) {
	v, token, reader := i.collectionReader(w, r)
	if reader == nil {
		return
	}
	limit, cursor, ok := collectionListWindow(w, r, v)
	if !ok {
		return
	}
	library := r.URL.Query().Get("library_id")
	if cursor.Offset != 0 && library == "" {
		invalidQuery(w, "library_id", "Select a library when continuing its collection list.")
		return
	}
	views, err := i.host.Experience.Views(r.Context(), v)
	if err != nil {
		i.collectionUnavailable(w, r, err)
		return
	}
	// Each library is read on its own and the reads do not depend on one
	// another, so list them side by side (bounded) and keep the view order.
	// A server with many filtered or collection libraries otherwise answers
	// one library after the other, long enough for clients to give up.
	type libraryEntry struct {
		id    string
		view  frontend.View
		cards []map[string]any
		total int
		more  bool
		err   error
	}
	var entries []*libraryEntry
	for _, view := range views {
		if view.PluginID != "" || (view.Type != frontend.TypeMovie && view.Type != frontend.TypeShow) {
			continue
		}
		id, err := i.wireID(r.Context(), "library", view.ID)
		if err != nil {
			i.collectionUnavailable(w, r, err)
			return
		}
		if library != "" && id != library {
			continue
		}
		entries = append(entries, &libraryEntry{id: id, view: view})
	}
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	for _, e := range entries {
		wg.Add(1)
		sem <- struct{}{}
		go func(e *libraryEntry) {
			defer wg.Done()
			defer func() { <-sem }()
			_, e.cards, e.total, e.more, e.err = i.libraryCollectionCards(r, v, token, e.id, e.view, limit, cursor)
		}(e)
	}
	wg.Wait()
	out := []map[string]any{}
	for _, e := range entries {
		if e.err != nil {
			i.collectionUnavailable(w, r, e.err)
			return
		}
		pageCursor := cursor
		query := r.URL.Query()
		query.Set("library_id", e.id)
		query.Set("collection_list_path", r.URL.Path)
		pageCursor.Scope = catalogWindowScope(query, v)
		out = append(out, map[string]any{"library_id": e.id, "library_name": e.view.Name, "total_count": e.total, "collections": e.cards, "page": collectionListPage(e.cards, pageCursor, e.more)})
	}
	if library != "" && len(out) == 0 {
		notFound(w)
		return
	}
	reply(w, 200, map[string]any{"libraries": out})
}

func collectionListWindow(w http.ResponseWriter, r *http.Request, v *frontend.Viewer) (int, catalogWindow, bool) {
	q := r.URL.Query()
	limit := 499
	if q.Has("limit") {
		var err error
		limit, err = catalogInt(q, "limit", 1, 499)
		if err != nil {
			invalidQuery(w, "limit", err.Error())
			return 0, catalogWindow{}, false
		}
	}
	// Bind a continuation to its route and viewer, as well as its parameters.
	q.Set("collection_list_path", r.URL.Path)
	scope := catalogWindowScope(q, v)
	if raw := q.Get("cursor"); raw != "" {
		if cursor, ok := decodeCatalogWindow(raw, scope); ok && cursor.Offset > 0 && cursor.After > 0 {
			return limit, cursor, true
		}
		invalidQuery(w, "cursor", "Invalid collection continuation.")
		return 0, catalogWindow{}, false
	}
	return limit, catalogWindow{Scope: scope}, true
}

func collectionListPage(cards []map[string]any, cursor catalogWindow, more bool) map[string]any {
	var next any
	if more && len(cards) != 0 {
		cursor.Offset += len(cards)
		if key, err := ids.ParseRatingKeyGUID(cards[len(cards)-1]["id"].(string)); err == nil {
			cursor.After = key
		}
		next = cursor.encode()
	}
	return map[string]any{"has_more": next != nil, "next_cursor": next}
}

func collectionTabGroups(curated, cards []map[string]any) ([]map[string]any, []map[string]any) {
	groups, ungrouped := []map[string]any{}, []map[string]any{}
	index := map[string]int{}
	for n, c := range curated {
		id, grouped := c["group_id"].(string)
		if !grouped {
			ungrouped = append(ungrouped, cards[n])
			continue
		}
		name := c["folder_name"]
		delete(c, "folder_name")
		pos, found := index[id]
		if !found {
			pos = len(groups)
			index[id] = pos
			groups = append(groups, map[string]any{"id": id, "name": name, "kind": "admin", "sort_mode": "manual", "sort_order": c["sort_order"], "collections": []map[string]any{}})
		}
		groups[pos]["collections"] = append(groups[pos]["collections"].([]map[string]any), cards[n])
	}
	return groups, ungrouped
}

type collectionCursor struct {
	Scope    string
	Revision string
	Offset   int
	After    int64
}

func (i *instance) collectionItems(w http.ResponseWriter, r *http.Request) {
	v, token, reader := i.collectionReader(w, r)
	if reader == nil {
		return
	}
	q := r.URL.Query()
	catalog := r.PathValue("id") == ""
	personal := q.Get("source") == "user_collection" || r.PathValue("collection_id") == "" && !catalog
	id, library := r.PathValue("collection_id"), r.PathValue("id")
	if catalog {
		id, library = q.Get("collection_id"), q.Get("library_id")
	} else if personal {
		id, library = r.PathValue("id"), ""
	}
	key, err := ids.ParseRatingKeyGUID(id)
	if err != nil {
		notFound(w)
		return
	}
	viewID := ""
	if library != "" {
		view, err := i.collectionLibrary(r, v, library)
		if err != nil {
			i.collectionUnavailable(w, r, err)
			return
		}
		if view.PluginID != "" || (!key.IsHomeNetwork() && view.Type != frontend.TypeMovie && view.Type != frontend.TypeShow) {
			notFound(w)
			return
		}
		viewID = view.ID
	}
	limit := 50
	if raw := q.Get("limit"); raw != "" {
		limit, err = paging.ParseLimit(raw, limit, 200)
		if err != nil {
			invalidQuery(w, "limit", "expected a page size from 1 through 200")
			return
		}
	}
	scope := fmt.Sprintf("%d:%t:%s:%s:%t:%s:%s:%s", v.ID, personal, viewID, key, catalog, q.Get("sort"), q.Get("order"), q.Get("type"))
	cursor := collectionCursor{Scope: scope, After: -1}
	if raw := q.Get("cursor"); raw != "" {
		b, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil || json.Unmarshal(b, &cursor) != nil || cursor.Scope != scope || cursor.Offset < 1 || cursor.Offset > 1_000_000 || cursor.After < -1 {
			invalidQuery(w, "cursor", "invalid collection cursor")
			return
		}
	}
	start := cursor.Offset
	var col frontend.Collection
	var titles []frontend.Title
	var more bool
	sorted := catalog && (q.Get("sort") != "" || q.Get("type") != "")
	sortedTotal := 0
	if sorted {
		want, err := collectionTypeFilter(q.Get("type"))
		if err != nil {
			invalidQuery(w, "type", err.Error())
			return
		}
		all, c, revision, err := i.allCollectionTitles(r, v, reader, key, personal, viewID, want)
		if err != nil {
			i.collectionUnavailable(w, r, err)
			return
		}
		if cursor.Offset > 0 && cursor.Revision != revision {
			invalidQuery(w, "cursor", "collection changed; restart paging")
			return
		}
		all, err = sortCollectionTitles(all, q.Get("sort"), q.Get("order"))
		if err != nil {
			invalidQuery(w, "sort", err.Error())
			return
		}
		col, sortedTotal = c, len(all)
		end := min(len(all), start+limit)
		if start < end {
			titles = all[start:end]
		}
		more = end < len(all)
		cursor.Offset, cursor.After, cursor.Revision = end, -1, revision
	}
	for remaining := limit; !sorted && remaining > 0; remaining -= 100 {
		size := min(100, remaining)
		page, err := reader.CollectionReadItems(r.Context(), v, key, personal, cursor.After, cursor.Offset, size)
		if err != nil {
			i.collectionUnavailable(w, r, err)
			return
		}
		if cursor.Offset > 0 && cursor.Revision != page.Revision {
			invalidQuery(w, "cursor", "collection changed; restart paging")
			return
		}
		col, more = page.Collection, page.More
		window := page.Titles
		if viewID != "" && !key.IsHomeNetwork() {
			visibility, ok := i.host.Experience.(interface {
				ScheduledVisibility(context.Context, *frontend.Viewer, string, []frontend.Title) (map[frontend.RatingKey]bool, error)
			})
			if !ok {
				i.collectionUnavailable(w, r, frontend.ErrNotAvailable)
				return
			}
			visible, err := visibility.ScheduledVisibility(r.Context(), v, viewID, window)
			if err != nil {
				i.collectionUnavailable(w, r, err)
				return
			}
			for _, title := range window {
				if visible[title.Key] {
					titles = append(titles, title)
				}
			}
		} else {
			titles = append(titles, window...)
		}
		cursor.Offset += page.Consumed
		cursor.After, cursor.Revision = page.Next, page.Revision
		if !more {
			break
		}
	}
	info := map[string]any{"has_more": more}
	if more {
		b, _ := json.Marshal(cursor)
		info["next_cursor"] = base64.RawURLEncoding.EncodeToString(b)
	}
	items := make([]map[string]any, 0, len(titles))
	if personal && !catalog {
		for n, title := range titles {
			items = append(items, map[string]any{"collection_id": id, "media_item_id": ids.RatingKeyGUID(title.Key), "title": title.Title, "position": start + n, "added_at": collectionTime(col.CreatedAt)})
		}
	} else {
		art := i.catalogPageArtwork(r, token, titles)
		keys := make([]frontend.RatingKey, 0, len(titles))
		for _, title := range titles {
			keys = append(keys, title.Key)
		}
		state, err := i.host.Experience.UserData(r.Context(), v, keys)
		if err != nil {
			i.collectionUnavailable(w, r, err)
			return
		}
		editions, _ := i.pageEditions(r, v, keys)
		for _, title := range titles {
			item := i.titleDTO(r, title, state[title.Key])
			i.paintCatalogArtwork(r, art[title.Key], item)
			if summary := bestSiloOverlay(editions[title.Key]); len(summary) > 0 {
				item["overlay_summary"] = summary
			}
			items = append(items, item)
		}
	}
	out := map[string]any{"items": items, "page": info}
	if catalog && sorted {
		out["window_cursor"], out["total_exact"], out["total"] = "", true, sortedTotal
	} else if catalog {
		out["window_cursor"], out["total_exact"] = "", !more && start == 0
		out["total"] = max(col.ChildCount, start+len(items))
		if !more && start == 0 {
			out["total"] = len(items)
		}
	}
	reply(w, 200, out)
}

// allCollectionTitles reads a collection to its end, keeping the titles of the
// wanted type, so it can be filtered and sorted, which the paged member order
// cannot do. A partial read is an error: its total and first page would be wrong.
func (i *instance) allCollectionTitles(r *http.Request, v *frontend.Viewer, reader frontend.CollectionReads, key frontend.RatingKey, personal bool, viewID string, want frontend.MediaType) ([]frontend.Title, frontend.Collection, string, error) {
	var out []frontend.Title
	var col frontend.Collection
	after, offset, revision := int64(-1), 0, ""
	for {
		page, err := reader.CollectionReadItems(r.Context(), v, key, personal, after, offset, 100)
		if err != nil {
			return nil, col, "", err
		}
		if offset > 0 && page.Revision != revision {
			return nil, col, "", frontend.ErrNotAvailable
		}
		col, revision = page.Collection, page.Revision
		window := page.Titles
		if want != "" {
			window = slices.DeleteFunc(slices.Clone(window), func(t frontend.Title) bool { return t.Type != want })
		}
		if viewID != "" && len(window) > 0 {
			visibility, ok := i.host.Experience.(interface {
				ScheduledVisibility(context.Context, *frontend.Viewer, string, []frontend.Title) (map[frontend.RatingKey]bool, error)
			})
			if !ok {
				return nil, col, "", frontend.ErrNotAvailable
			}
			visible, err := visibility.ScheduledVisibility(r.Context(), v, viewID, window)
			if err != nil {
				return nil, col, "", err
			}
			for _, title := range window {
				if visible[title.Key] {
					out = append(out, title)
				}
			}
		} else {
			out = append(out, window...)
		}
		offset += page.Consumed
		after = page.Next
		if !page.More {
			return out, col, revision, nil
		}
		if page.Consumed == 0 {
			return nil, col, "", frontend.ErrNotAvailable
		}
	}
}

// collectionTypeFilter maps a catalog type filter to a media type; empty keeps
// every type.
func collectionTypeFilter(kind string) (frontend.MediaType, error) {
	switch kind {
	case "":
		return "", nil
	case "movie":
		return frontend.TypeMovie, nil
	case "series", "show":
		return frontend.TypeShow, nil
	}
	return "", errors.New("unknown catalog media type")
}

// sortCollectionTitles applies a catalog sort to a collection's members. An
// empty sort keeps the collection's own order.
func sortCollectionTitles(titles []frontend.Title, sortKey, order string) ([]frontend.Title, error) {
	desc := strings.HasPrefix(sortKey, "-")
	sortKey = strings.TrimPrefix(sortKey, "-")
	switch order {
	case "asc":
		desc = false
	case "desc":
		desc = true
	}
	var less func(a, b frontend.Title) int
	switch sortKey {
	case "":
		return titles, nil
	case "title":
		less = func(a, b frontend.Title) int {
			return strings.Compare(strings.ToLower(cmpOr(a.SortTitle, a.Title)), strings.ToLower(cmpOr(b.SortTitle, b.Title)))
		}
	case "year":
		less = func(a, b frontend.Title) int { return a.Year - b.Year }
	case "release_date":
		less = func(a, b frontend.Title) int { return a.Released.Compare(b.Released) }
	case "added_at":
		less = func(a, b frontend.Title) int { return int(a.CatalogAddedAt - b.CatalogAddedAt) }
	case "runtime":
		less = func(a, b frontend.Title) int { return int(a.Runtime - b.Runtime) }
	default:
		return nil, errors.New("unsupported catalog sort")
	}
	slices.SortStableFunc(titles, func(a, b frontend.Title) int {
		if desc {
			return less(b, a)
		}
		return less(a, b)
	})
	return titles, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
