package mediabrowser

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// Jellyfin Web's collection picker sends this unscoped BoxSet query. Its
// choices may also target real libraries, using the library's existing view ID.
func (i *instance) libraryPickChoices(r *http.Request, v *frontend.Viewer) ([]frontend.View, error) {
	picker, ok := i.host.Experience.(frontend.LibraryTitlePicker)
	if !ok || !unscopedLibraryRequest(r) ||
		!strings.EqualFold(firstQuery(r, "Recursive"), "true") ||
		!strings.EqualFold(firstQuery(r, "SortBy"), "SortName") ||
		!strings.EqualFold(firstQuery(r, "EnableTotalRecordCount"), "false") {
		return nil, nil
	}
	_, token, _ := i.viewer(r)
	if frontend.IsAPIKeyCredential(token) {
		return nil, nil
	}
	views, err := picker.PickableLibraries(r.Context(), v)
	slices.SortStableFunc(views, func(a, b frontend.View) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return views, err
}

func (i *instance) addCollectionItems(w http.ResponseWriter, r *http.Request) {
	v, token, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if !v.IsOwner || v.Delegated || frontend.IsAPIKeyCredential(token) || !sameViewer(v, firstQuery(r, "UserId")) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	picker, ok := i.host.Experience.(frontend.LibraryTitlePicker)
	id, err := ids.ParseGUID(ids.View, r.PathValue("collectionId"))
	if !ok || err != nil || id <= 0 || ids.PersonalView(id) {
		http.NotFound(w, r)
		return
	}
	raw := splitCSV(firstQuery(r, "Ids"))
	if len(raw) == 0 && r.ContentLength != 0 {
		var body struct{ Ids idList }
		if err := decode(r, &body); err != nil {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		raw = body.Ids
	}
	keys, err := parseTitleIDs(raw)
	if err != nil || len(keys) == 0 || len(keys) > 100 {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	err = picker.AddLibraryTitles(r.Context(), v, device(r), frontend.LibraryID(id), keys)
	if errors.Is(err, frontend.ErrUnsupported) {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	if err != nil {
		writePlaylistError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func collectionPickLimit(limit, choices int) int {
	if choices == 0 {
		return limit
	}
	if limit <= 0 {
		limit = 50
	}
	return max(1, limit-choices)
}
