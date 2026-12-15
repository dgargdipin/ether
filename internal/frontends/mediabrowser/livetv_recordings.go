package mediabrowser

import (
	"errors"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

func (i *instance) recordings(w http.ResponseWriter, r *http.Request) {
	viewer, _, err := i.viewer(r)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	q := itemQuery(r)
	offset := max(q.Offset, 0)
	empty := func() { i.replyItems(w, r, i.queryResult([]any{}, 0, offset)) }
	rec, ok := i.host.LiveTV.(frontend.LiveRecordingCatalogue)
	if !ok || i.host.Experience == nil {
		empty()
		return
	}

	series := strings.HasSuffix(strings.ToLower(r.URL.Path), "/series")
	groups := strings.HasSuffix(strings.ToLower(r.URL.Path), "/groups")
	groupID := route.Query(r.URL.Query(), "GroupId")
	if len(groupID) == 0 {
		groupID = route.Query(r.URL.Query(), "ParentId")
	}
	// The catalogue contains finished recordings, including partial files.
	status := firstListValue(route.Query(r.URL.Query(), "Status"))
	if liveQueryBool(r, "IsInProgress", false) || status != "" && !strings.EqualFold(status, "Completed") {
		empty()
		return
	}

	ctx := i.host.Experience.NoProviderWait(r.Context())
	r = r.WithContext(ctx)
	limit := min(max(q.Limit, 0), 200)
	// Prefer the catalogue's indexed counts and bound its policy fallback.
	q.NoTotal, q.CheapTotal = true, true
	q.SuppressExpand = true
	q.PluginScanLimit = 500
	if q.Sort == "" {
		q.Sort, q.Desc = frontend.SortReleased, true
	}
	var page frontend.Page
	folders := make([]any, 0, 2)
	// Page over the existing TV and movie catalogues. TV is first, and each
	// catalogue uses its own indexed ordering. Series are catalogue parents,
	// so a show with many recordings occupies one position before paging.
	for _, movie := range []bool{false, true} {
		if movie && series || liveQueryBool(r, "IsMovie", movie) != movie || liveQueryBool(r, "IsSeries", !movie) == movie {
			continue
		}
		lib, err := rec.LiveRecordingLibrary(ctx, viewer, movie)
		if errors.Is(err, frontend.ErrNotFound) || errors.Is(err, frontend.ErrNotAvailable) {
			continue
		}
		if err != nil {
			http.Error(w, "Recordings are unavailable", http.StatusServiceUnavailable)
			return
		}
		id := lib.LibraryID
		viewID, err := ids.GUID(ids.View, int64(id))
		if err != nil || id <= 0 || len(groupID) > 0 && !strings.EqualFold(groupID[0], viewID) {
			continue
		}
		read := q
		read.Offset = max(0, offset-page.Total)
		read.Limit = limit - len(page.Items)
		countOnly := groups || read.Limit <= 0
		if countOnly {
			read.Offset, read.Limit = 0, 1
		}
		read.Level = "episode"
		if movie {
			read.Level = "movie"
		} else if series {
			read.Level = "show"
		}
		part, err := i.host.Experience.LibraryItems(ctx, viewer, device(r), ids.Decimal(int64(id)), read)
		if errors.Is(err, frontend.ErrNotFound) || errors.Is(err, frontend.ErrForbidden) {
			continue
		}
		if err != nil || !groups && (part.ScanTruncated || !part.TotalExact) {
			http.Error(w, "Recordings are unavailable", http.StatusServiceUnavailable)
			return
		}
		if groups {
			if len(part.Items) > 0 {
				kind := "tvshows"
				if movie {
					kind = "movies"
				}
				folder := map[string]any{"Id": viewID, "Name": lib.Name, "Type": "CollectionFolder",
					"CollectionType": kind, "ServerId": i.info.ID, "IsFolder": true}
				if part.TotalExact {
					folder["ChildCount"] = part.Total
				}
				folders = append(folders, folder)
			}
			continue
		}
		page.Total += part.Total
		if !countOnly {
			page.Items = append(page.Items, part.Items...)
		}
	}
	if groups {
		i.replyItems(w, r, i.queryResult(paging.Slice(folders, offset, limit), len(folders), offset))
		return
	}
	page.TotalExact = true
	i.page(w, r, viewer, page, offset)
}
