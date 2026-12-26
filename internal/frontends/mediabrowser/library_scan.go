package mediabrowser

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

func (i *instance) libraryLocations(r *http.Request) map[frontend.LibraryID][]string {
	p, _ := r.Context().Value(principalKey{}).(principal)
	if i.host.LibraryScanner == nil || p.viewer == nil || !p.viewer.IsOwner || p.viewer.Delegated {
		return nil
	}
	locations, err := i.host.LibraryScanner.Locations(r.Context())
	if err != nil && i.host.Log != nil {
		i.host.Log.Warn("library locations unavailable", "err", err)
	}
	return locations
}

func (i *instance) physicalLibraryPaths(w http.ResponseWriter, r *http.Request) {
	if _, ok := i.requireAdmin(w, r, false); !ok {
		return
	}
	paths := []string{}
	for _, roots := range i.libraryLocations(r) {
		paths = append(paths, roots...)
	}
	slices.Sort(paths)
	jsonReply(w, slices.Compact(paths))
}

func viewLocations(locations map[frontend.LibraryID][]string, view frontend.View) []string {
	if paths := locations[view.LibraryID]; len(paths) != 0 {
		return paths
	}
	return []string{}
}

func (i *instance) libraryPathOptions(paths []string) map[string]any {
	pathInfos := make([]map[string]string, 0, len(paths))
	for _, path := range paths {
		pathInfos = append(pathInfos, map[string]string{"Path": path})
	}
	options := map[string]any{}
	if i.protocol == "jellyfin" {
		options = jellyfinLibraryOptions()
	}
	options["PathInfos"] = pathInfos
	return options
}

// Sonarr and Radarr match the title by provider ID or name, then send its
// real path back to Media/Updated. Their listing has no default page size.
// Scope real paths to this API-key projection so playback and WebDAV paths
// retain their existing meaning for other requests.
func (i *instance) writeMediaPathItems(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, q frontend.ItemQuery) bool {
	p, _ := r.Context().Value(principalKey{}).(principal)
	fields := fieldSet(r)
	if !p.apiKey || i.host.LibraryScanner == nil || i.host.Experience == nil ||
		!q.Recursive || len(q.Types) != 1 || (q.Types[0] != frontend.TypeShow && q.Types[0] != frontend.TypeMovie) ||
		len(fields) != 2 || !fields["path"] || !fields["providerids"] {
		return false
	}
	for key := range r.URL.Query() {
		switch strings.ToLower(key) {
		case "recursive", "includeitemtypes", "fields", "years", "limit", "startindex", "api_key",
			"userid", "parentid", "topparentid", "libraryid":
		default:
			return false
		}
	}
	viewID, scoped, valid := parseLibraryParentView(r)
	if !valid || (scoped && (viewID == "" || viewID == ids.Decimal(catchUpViewNumber))) {
		return false
	}
	offset := q.Offset
	countOnly := q.Limit == 0
	if len(route.Query(r.URL.Query(), "Limit")) == 0 {
		q.Limit, countOnly = 0, false
	} else if countOnly {
		q.Limit, q.Offset, q.SeekOnly = 1, 0, false
	}
	ctx := frontend.WithStoredArtwork(frontend.WithPublishedAvailability(i.host.Experience.NoProviderWait(r.Context())))
	page, err := i.host.Experience.LibraryItems(ctx, v, device(r), viewID, q)
	if errors.Is(err, frontend.ErrLibraryPageUnavailable) {
		jsonReply(w, i.queryResult([]any{}, 0, offset))
		return true
	}
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	}
	items := make([]any, 0, len(page.Items))
	if !countOnly && len(page.Items) > 0 {
		keys := make([]frontend.RatingKey, 0, len(page.Items))
		for _, title := range page.Items {
			keys = append(keys, title.Key)
		}
		paths, err := i.host.LibraryScanner.ItemPaths(r.Context(), keys)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		for _, title := range page.Items {
			items = append(items, map[string]any{
				"Id": ids.RatingKeyGUID(title.Key), "Name": title.Title, "Type": mbItemType(title),
				"ProductionYear": title.Year, "Path": paths[title.Key], "ProviderIds": nativeProviderIDs(title.IDs),
			})
		}
	}
	jsonReply(w, i.queryResult(items, page.Total, offset))
	return true
}

func (i *instance) refreshLibrary(w http.ResponseWriter, r *http.Request) {
	if _, ok := i.requireAdmin(w, r, false); ok {
		i.queueLibraryScan(w, true, nil)
	}
}

// Older Arr clients check this endpoint during connection setup. Jellyfin
// and Emby clients can continue submitting these optional notifications.
func (i *instance) adminNotification(w http.ResponseWriter, r *http.Request) {
	if _, ok := i.requireAdmin(w, r, false); ok {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (i *instance) mediaUpdated(w http.ResponseWriter, r *http.Request) {
	if _, ok := i.requireAdmin(w, r, false); !ok {
		return
	}
	var body struct {
		Updates []struct{ Path string }
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
	if err := decoder.Decode(&body); err != nil || body.Updates == nil || len(body.Updates) > 128 ||
		decoder.Decode(new(json.RawMessage)) != io.EOF {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	paths := make([]string, 0, len(body.Updates))
	for _, update := range body.Updates {
		// Arr can include an empty path for a catalogue title and will
		// independently submit its mapped path.
		if update.Path != "" && !strings.ContainsRune(update.Path, 0) {
			paths = append(paths, update.Path)
		}
	}
	if len(paths) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	i.queueLibraryScan(w, false, paths)
}

func (i *instance) queueLibraryScan(w http.ResponseWriter, full bool, paths []string) {
	if i.host.LibraryScanner != nil && !i.host.LibraryScanner.QueueScan(full, paths) {
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
