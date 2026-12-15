package silo

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func (i *instance) playlistRoutes() error {
	routes := []struct {
		method, path string
		h            http.HandlerFunc
	}{
		{http.MethodGet, "/api/v2/playlists", i.playlists},
		{http.MethodPost, "/api/v2/playlists", i.createPlaylist},
		{http.MethodGet, "/api/v2/playlists/{id}", i.playlist},
		{http.MethodDelete, "/api/v2/playlists/{id}", i.deletePlaylist},
		{http.MethodGet, "/api/v2/playlists/{id}/items", i.playlistItems},
		{http.MethodPost, "/api/v2/playlists/{id}/items", i.addPlaylistItems},
		{http.MethodDelete, "/api/v2/playlists/{id}/items/{content_id}", i.removePlaylistItem},
		{http.MethodPost, "/api/v2/playlists/{id}/items/{content_id}/move", i.movePlaylistItem},
	}
	for _, route := range routes {
		if err := i.router.Handle(route.method, route.path, route.h); err != nil {
			return err
		}
	}
	return nil
}

func (i *instance) playlistLibrary(r *http.Request) (*frontend.Viewer, string, frontend.PlaylistLibrary, bool) {
	viewer, token, err := i.viewer(r)
	if err != nil || viewer == nil {
		return nil, "", nil, false
	}
	library, _ := i.host.Experience.(frontend.PlaylistLibrary)
	return viewer, token, library, true
}

func (i *instance) playlists(w http.ResponseWriter, r *http.Request) {
	viewer, _, library, ok := i.playlistLibrary(r)
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if library == nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	offset, limit, revision, ok := playlistPageRequest(w, r, true)
	if !ok {
		return
	}
	page, err := library.Playlists(r.Context(), viewer, frontend.PageQuery{Offset: offset, Limit: limit})
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	if revision != "" && revision != page.Revision {
		http.Error(w, "Playlist list changed. Start again.", http.StatusBadRequest)
		return
	}
	items := make([]any, 0, len(page.Items))
	for _, playlist := range page.Items {
		items = append(items, map[string]any{"id": ids.RatingKeyGUID(playlist.Key), "name": playlist.Title, "count": len(playlist.Items), "smart": playlist.Smart})
	}
	reply(w, http.StatusOK, map[string]any{
		"playlists": items,
		"page":      playlistContinuation(offset, len(items), page.Total, page.Revision),
	})
}

func (i *instance) playlist(w http.ResponseWriter, r *http.Request) {
	viewer, _, library, key, ok := i.siloPlaylistKey(w, r)
	if !ok {
		return
	}
	if reader, ok := library.(interface {
		PlaylistSummary(context.Context, *frontend.Viewer, frontend.RatingKey) (*frontend.Playlist, error)
	}); ok {
		playlist, err := reader.PlaylistSummary(r.Context(), viewer, key)
		if errors.Is(err, frontend.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		}
		writePlaylistSummary(w, playlist)
		return
	}
	for offset := 0; ; {
		page, err := library.Playlists(r.Context(), viewer, frontend.PageQuery{Offset: offset, Limit: maxPlaylistPageSize})
		if err != nil {
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		}
		for _, playlist := range page.Items {
			if playlist.Key == key {
				writePlaylistSummary(w, &playlist)
				return
			}
		}
		if len(page.Items) == 0 || len(page.Items) >= page.Total-offset {
			break
		}
		offset += len(page.Items)
	}
	http.NotFound(w, r)
}

func writePlaylistSummary(w http.ResponseWriter, playlist *frontend.Playlist) {
	reply(w, http.StatusOK, map[string]any{"id": ids.RatingKeyGUID(playlist.Key), "name": playlist.Title, "count": len(playlist.Items), "smart": playlist.Smart})
}

func (i *instance) createPlaylist(w http.ResponseWriter, r *http.Request) {
	viewer, _, library, ok := i.playlistLibrary(r)
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if library == nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Name       string   `json:"name"`
		ContentIDs []string `json:"content_ids"`
	}
	if decode(r, &body) != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	keys, err := contentKeys(body.ContentIDs)
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	playlist, err := library.CreatePlaylist(r.Context(), viewer, body.Name, keys)
	if err != nil {
		writeSiloPlaylistError(w, err)
		return
	}
	reply(w, http.StatusOK, map[string]any{"id": ids.RatingKeyGUID(playlist.Key), "name": playlist.Title, "count": len(playlist.Items), "smart": playlist.Smart})
}

func (i *instance) deletePlaylist(w http.ResponseWriter, r *http.Request) {
	viewer, _, library, key, ok := i.siloPlaylistKey(w, r)
	if !ok {
		return
	}
	if err := library.DeletePlaylist(r.Context(), viewer, key); err != nil {
		writeSiloPlaylistError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (i *instance) playlistItems(w http.ResponseWriter, r *http.Request) {
	viewer, token, _, key, ok := i.siloPlaylistKey(w, r)
	if !ok {
		return
	}
	offset, limit, _, ok := playlistPageRequest(w, r, false)
	if !ok {
		return
	}
	r = r.WithContext(frontend.WithRequestMemo(r.Context()))
	page, err := i.host.Experience.Children(r.Context(), viewer, device(r), key, frontend.ItemQuery{Offset: offset, Limit: limit})
	if err != nil {
		writeSiloPlaylistError(w, err)
		return
	}
	keys := make([]frontend.RatingKey, len(page.Items))
	for n, title := range page.Items {
		keys[n] = title.Key
	}
	states, err := i.host.Experience.UserData(r.Context(), viewer, keys)
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	artwork := i.playlistArtwork(r, token, page.Items)
	items := make([]any, 0, len(page.Items))
	for index, title := range page.Items {
		item := i.titleDTO(r, title, states[title.Key])
		if index < len(page.PlaylistItemIDs) && page.PlaylistItemIDs[index] > 0 {
			item["entry_id"] = playlistEntryPrefix + strconv.FormatInt(page.PlaylistItemIDs[index], 10)
		} else if index < len(page.PlaylistOccurrences) {
			item["entry_id"] = ids.RatingKeyGUID(title.Key) + "#" + strconv.Itoa(page.PlaylistOccurrences[index])
		}
		if signed, ok := artwork[title.Key]; ok {
			i.paintCatalogArtwork(r, signed, item)
			var backdrops []string
			for _, grant := range signed {
				if grant.Image.Kind == frontend.ImageBackdrop && grant.Secret != "" {
					backdrops = append(backdrops, siloImageURL(r, i.pathPrefix(r)+"/api/v2/images/"+grant.Secret, grant.Image.Kind))
				}
			}
			if len(backdrops) != 0 {
				item["backdrop_urls"] = backdrops
			}
		} else {
			i.artwork(r, viewer, token, title.Key, item)
		}
		items = append(items, item)
	}
	reply(w, http.StatusOK, map[string]any{"items": items, "page": playlistContinuation(offset, len(items), page.Total, "")})
}

const maxPlaylistPageSize = 500

func playlistPageRequest(w http.ResponseWriter, r *http.Request, withRevision bool) (offset, limit int, revision string, ok bool) {
	query := r.URL.Query()
	limit = maxPlaylistPageSize
	if raw := query.Get("limit"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value <= 0 {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return 0, 0, "", false
		}
		limit = min(value, maxPlaylistPageSize)
	}
	if cursor := query.Get("cursor"); cursor != "" {
		if withRevision {
			cursor, revision, _ = strings.Cut(cursor, ".")
		}
		value, err := strconv.Atoi(cursor)
		if err != nil || value < 0 || value > math.MaxInt-limit {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return 0, 0, "", false
		}
		offset = value
	}
	return offset, limit, revision, true
}

func playlistContinuation(offset, count, total int, revision string) map[string]any {
	page := map[string]any{"has_more": false, "next_cursor": nil}
	if count > 0 && count < total-offset {
		cursor := strconv.Itoa(offset + count)
		if revision != "" {
			cursor += "." + revision
		}
		page["has_more"] = true
		page["next_cursor"] = cursor
	}
	return page
}

func (i *instance) playlistArtwork(r *http.Request, token string, titles []frontend.Title) map[frontend.RatingKey][]frontend.GrantedImage {
	signer, ok := i.host.ImageGrants.(frontend.ImagePageSigner)
	if !ok {
		return nil
	}
	// Episodes carry additional parent artwork and still provenance. Retain
	// their detail projection when the page signer cannot supply those.
	var cards []frontend.Title
	for _, title := range titles {
		if title.Type != frontend.TypeEpisode {
			cards = append(cards, title)
		}
	}
	out := make(map[frontend.RatingKey][]frontend.GrantedImage, len(cards))
	const batchSize = 50
	for start := 0; start < len(cards); start += batchSize {
		images, err := signer.SignPage(r.Context(), frontend.ImagePageRequest{
			Credential: token, Device: device(r), Titles: cards[start:min(start+batchSize, len(cards))],
			Kinds: []string{frontend.ImagePoster, frontend.ImageBackdrop, frontend.ImageLogo}, IncludeVariants: true,
		})
		if err != nil {
			continue
		}
		for _, item := range images {
			if item.Authoritative {
				out[item.Item] = item.Images
			}
		}
	}
	return out
}

func (i *instance) addPlaylistItems(w http.ResponseWriter, r *http.Request) {
	viewer, _, library, key, ok := i.siloPlaylistKey(w, r)
	if !ok {
		return
	}
	var body struct {
		ContentIDs []string `json:"content_ids"`
	}
	if decode(r, &body) != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	keys, err := contentKeys(body.ContentIDs)
	if err != nil || len(keys) == 0 {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	if err = library.AddPlaylistItems(r.Context(), viewer, key, keys); err != nil {
		writeSiloPlaylistError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (i *instance) removePlaylistItem(w http.ResponseWriter, r *http.Request) {
	i.editPlaylistItem(w, r, false)
}

func (i *instance) movePlaylistItem(w http.ResponseWriter, r *http.Request) {
	i.editPlaylistItem(w, r, true)
}

func (i *instance) editPlaylistItem(w http.ResponseWriter, r *http.Request, move bool) {
	viewer, _, _, key, ok := i.siloPlaylistKey(w, r)
	if !ok {
		return
	}
	var body struct {
		Index *int `json:"index"`
	}
	if move && (decode(r, &body) != nil || body.Index == nil || *body.Index < 0) {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	to := body.Index
	editor, ok := i.host.Experience.(frontend.PlaylistEntryEditor)
	if !ok {
		writeSiloPlaylistError(w, frontend.ErrNotAvailable)
		return
	}
	err := editor.EditPlaylistEntries(r.Context(), viewer, key, func(entries []frontend.PlaylistEntry) (frontend.PlaylistMutation, error) {
		from, err := playlistEntryIndex(entries, r.PathValue("content_id"))
		if err != nil {
			return frontend.PlaylistMutation{}, err
		}
		edit := frontend.PlaylistMutation{Operation: "remove", ItemID: entries[from].StorageID}
		if to == nil {
			return edit, nil
		}
		if *to >= len(entries) {
			return frontend.PlaylistMutation{}, frontend.ErrBadPlaylist
		}
		anchor := entries[*to].StorageID
		if anchor == 0 {
			return frontend.PlaylistMutation{}, frontend.ErrNotFound
		}
		edit.Operation = "move"
		if from > *to {
			edit.BeforeID = anchor
		} else {
			edit.AfterID = anchor
		}
		return edit, nil
	})
	if err != nil {
		writeSiloPlaylistError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (i *instance) siloPlaylistKey(w http.ResponseWriter, r *http.Request) (*frontend.Viewer, string, frontend.PlaylistLibrary, frontend.RatingKey, bool) {
	viewer, token, library, ok := i.playlistLibrary(r)
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return nil, "", nil, 0, false
	}
	if library == nil || i.host.Experience == nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return nil, "", nil, 0, false
	}
	key, err := ids.ParseRatingKeyGUID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return nil, "", nil, 0, false
	}
	return viewer, token, library, key, true
}

const playlistEntryPrefix = "entry-"

func playlistEntryIndex(entries []frontend.PlaylistEntry, contentID string) (int, error) {
	if raw, ok := strings.CutPrefix(contentID, playlistEntryPrefix); ok {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			return 0, frontend.ErrBadPlaylist
		}
		for index, entry := range entries {
			if entry.StorageID == id {
				return index, nil
			}
		}
		return 0, frontend.ErrNotFound
	}
	nth := 0
	if cut := strings.LastIndex(contentID, "#"); cut > 0 {
		n, err := strconv.Atoi(contentID[cut+1:])
		if err != nil || n < 0 {
			return 0, frontend.ErrBadPlaylist
		}
		nth = n
		contentID = contentID[:cut]
	}
	key, err := ids.ParseRatingKeyGUID(contentID)
	if err != nil {
		return 0, frontend.ErrBadPlaylist
	}
	for index, entry := range entries {
		if entry.Title.Key == key && entry.Occurrence == nth && entry.StorageID != 0 {
			return index, nil
		}
	}
	return 0, frontend.ErrNotFound
}

func contentKeys(values []string) ([]frontend.RatingKey, error) {
	out := make([]frontend.RatingKey, 0, len(values))
	for _, value := range values {
		key, err := ids.ParseRatingKeyGUID(strings.TrimSpace(value))
		if err != nil {
			return nil, err
		}
		out = append(out, key)
	}
	return out, nil
}

func writeSiloPlaylistError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, frontend.ErrNotFound):
		http.Error(w, "Not Found", http.StatusNotFound)
	case errors.Is(err, frontend.ErrUnauthorized):
		http.Error(w, "Forbidden", http.StatusForbidden)
	case errors.Is(err, frontend.ErrBadPlaylist):
		http.Error(w, "Bad Request", http.StatusBadRequest)
	default:
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
	}
}
