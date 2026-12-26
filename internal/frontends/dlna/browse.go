package dlna

import (
	"context"
	"encoding/xml"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

var (
	errBrowseFlag     = errors.New("invalid browse flag")
	errSearchCriteria = errors.New("invalid search criteria")
	errSearchPending  = errors.New("search pending")
)

func objectFor(title frontend.Title, parent string) didlObject {
	name, class := objectClass(title)
	id := "item:" + strconv.FormatInt(int64(title.Key), 10) + "@" + parent
	return didlObject{XMLName: xml.Name{Local: name}, ID: id, ParentID: parent, Restricted: "1", Title: title.Title, Class: class}
}

func objectClass(title frontend.Title) (string, string) {
	kind := string(title.Type)
	if title.MediaRole != "" && title.MediaRole != frontend.MediaRoleItem {
		kind = string(title.MediaRole)
	}
	switch kind {
	case "movie":
		return "item", "object.item.videoItem.movie"
	case "episode":
		return "item", "object.item.videoItem.videoBroadcast"
	case "season", "show", "series", "collection":
		return "container", "object.container.storageFolder"
	case "artist":
		return "container", "object.container.person.musicArtist"
	case "album":
		return "container", "object.container.album.musicAlbum"
	case "playlist":
		return "container", "object.container.playlistContainer"
	case "track":
		return "item", "object.item.audioItem.musicTrack"
	case "photo":
		return "item", "object.item.imageItem.photo"
	case "audiobook":
		return "item", "object.item.audioItem.audioBook"
	}
	switch title.MediaClass {
	case frontend.MediaClassVideo:
		return "item", "object.item.videoItem"
	case frontend.MediaClassMusic, frontend.MediaClassAudiobook, frontend.MediaClassPodcast:
		return "item", "object.item.audioItem"
	case frontend.MediaClassPhoto:
		return "item", "object.item.imageItem"
	default:
		return "item", "object.item"
	}
}

func viewObject(view frontend.View) didlObject {
	return didlObject{XMLName: xml.Name{Local: "container"}, ID: "view:" + view.ID, ParentID: "0", Restricted: "1", Title: view.Name, Class: "object.container.storageFolder"}
}

func (i *instance) browse(r *http.Request, viewer *frontend.Viewer, device frontend.Device, actionName, id string, args browseArgs) ([]didlObject, int, error) {
	exp := i.host.Experience
	if viewer == nil || exp == nil {
		return nil, 0, frontend.ErrNotAvailable
	}
	ctx := r.Context()
	if id == "" {
		id = "0"
	}
	if actionName == "Browse" {
		switch args.BrowseFlag {
		case "BrowseMetadata":
			object, err := i.metadata(ctx, viewer, device, id)
			if err != nil {
				return nil, 0, err
			}
			return []didlObject{object}, 1, nil
		case "BrowseDirectChildren":
		default:
			return nil, 0, errBrowseFlag
		}
		if id == "0" {
			views, err := exp.Views(ctx, viewer)
			if err != nil {
				return nil, 0, err
			}
			total := len(views)
			start := min(args.StartingIndex, total)
			end := start + min(args.RequestedCount, total-start)
			out := make([]didlObject, 0, end-start)
			for _, view := range views[start:end] {
				out = append(out, viewObject(view))
			}
			return out, total, nil
		}
	}
	query := frontend.ItemQuery{Offset: args.StartingIndex, Limit: args.RequestedCount, SuppressExpand: true}
	if actionName == "Search" {
		text, wildcard, ok := searchCriteria(args.SearchCriteria)
		if !ok {
			return nil, 0, errSearchCriteria
		}
		query.IndexedOnly = true
		if id == "0" {
			if wildcard {
				return i.matchAll(ctx, viewer, device, query)
			}
			result, err := exp.Search(ctx, viewer, device, text, query)
			if err != nil {
				return nil, 0, err
			}
			// SOAP has no provisional total. Only publish a completed ranked
			// window. The request which finds pending sources can be retried.
			if result.Pending || !result.TotalExact && result.Continuation == frontend.ContinuationUnknown {
				return nil, 0, errSearchPending
			}
			return objectsFor(result.Page.Items, id), result.Page.Total, nil
		}
		viewID, scoped := strings.CutPrefix(id, "view:")
		if !scoped {
			return nil, 0, frontend.ErrNotFound
		}
		view, err := i.view(ctx, viewer, viewID)
		if err != nil {
			return nil, 0, err
		}
		if view.Type != "" {
			query.Types = []frontend.MediaType{view.Type}
		}
		query.Filter.Query = text
		page, err := exp.LibraryItems(ctx, viewer, device, viewID, query)
		return objectsFor(page.Items, id), page.Total, err
	}
	if viewID, ok := strings.CutPrefix(id, "view:"); ok {
		page, err := exp.LibraryItems(ctx, viewer, device, viewID, query)
		return objectsFor(page.Items, id), page.Total, err
	}
	key, err := objectKey(id)
	if err != nil {
		return nil, 0, err
	}
	children, err := exp.Children(ctx, viewer, device, key, query)
	return objectsFor(children.Items, id), children.Total, err
}

func objectsFor(items []frontend.Title, parent string) []didlObject {
	out := make([]didlObject, 0, len(items))
	for _, title := range items {
		out = append(out, objectFor(title, parent))
	}
	return out
}

func (i *instance) view(ctx context.Context, viewer *frontend.Viewer, id string) (frontend.View, error) {
	views, err := i.host.Experience.Views(ctx, viewer)
	if err != nil {
		return frontend.View{}, err
	}
	for _, view := range views {
		if view.ID == id {
			return view, nil
		}
	}
	return frontend.View{}, frontend.ErrNotFound
}

func (i *instance) metadata(ctx context.Context, viewer *frontend.Viewer, device frontend.Device, id string) (didlObject, error) {
	if id == "0" {
		return didlObject{XMLName: xml.Name{Local: "container"}, ID: "0", ParentID: "-1", Restricted: "1", Title: i.serverName(), Class: "object.container.storageFolder"}, nil
	}
	if viewID, ok := strings.CutPrefix(id, "view:"); ok {
		view, err := i.view(ctx, viewer, viewID)
		return viewObject(view), err
	}
	key, err := objectKey(id)
	if err != nil {
		return didlObject{}, err
	}
	// BrowseMetadata opens one object directly: a title the catalogue no
	// longer stores (a tier migration removed it) is fetched and stored
	// before the answer, as every other frontend's direct open does.
	detail, err := i.host.Experience.Item(frontend.WithColdDetail(ctx, key), frontend.ItemRequest{Viewer: viewer, Device: device, Key: key})
	if err != nil {
		return didlObject{}, err
	}
	_, parent, scoped := strings.Cut(id, "@")
	if !scoped {
		// Old clients can still resolve cached item keys. Use the owning
		// library where known, or a matching catalogue view for older titles.
		parent, err = i.legacyParent(ctx, viewer, detail.Title)
		if err != nil {
			return didlObject{}, err
		}
	}
	object := objectFor(detail.Title, parent)
	object.ID = id
	return object, nil
}

func (i *instance) legacyParent(ctx context.Context, viewer *frontend.Viewer, title frontend.Title) (string, error) {
	views, err := i.host.Experience.Views(ctx, viewer)
	if err != nil {
		return "", err
	}
	for _, view := range views {
		if title.LibraryID != 0 && view.LibraryID == title.LibraryID {
			return "view:" + view.ID, nil
		}
	}
	for _, view := range views {
		if view.Type == title.Type && view.KindKey == "" {
			return "view:" + view.ID, nil
		}
	}
	return "0", nil
}

// matchAll pages the concatenation of library occurrences in view ID order.
// The count reads request only cached or cheap totals. For a small untallied
// view, one bounded page can prove the count without a catalogue-wide scan.
func (i *instance) matchAll(ctx context.Context, viewer *frontend.Viewer, device frontend.Device, q frontend.ItemQuery) ([]didlObject, int, error) {
	exp := i.host.Experience
	views, err := exp.Views(ctx, viewer)
	if err != nil {
		return nil, 0, err
	}
	views = slices.Clone(views)
	slices.SortFunc(views, func(a, b frontend.View) int { return strings.Compare(a.ID, b.ID) })
	q.NoTotal, q.CheapTotal = true, true
	offset, total := q.Offset, 0
	out := make([]didlObject, 0, q.Limit)
	for _, view := range views {
		perView := q
		perView.Offset, perView.Limit = offset, max(1, q.Limit-len(out))
		if view.Type != "" {
			perView.Types = []frontend.MediaType{view.Type}
		}
		page, err := exp.LibraryItems(ctx, viewer, device, view.ID, perView)
		if err != nil {
			return nil, 0, err
		}
		items, count := page.Items, page.Total
		if !page.TotalExact && offset == 0 && len(items) < perView.Limit && !page.ScanTruncated && !page.Expanding {
			count = len(items)
		} else if !page.TotalExact {
			const countWindow = 201
			perView.Offset, perView.Limit = 0, countWindow
			prefix, err := exp.LibraryItems(ctx, viewer, device, view.ID, perView)
			if err != nil {
				return nil, 0, err
			}
			switch {
			case prefix.TotalExact:
				count = prefix.Total
			case len(prefix.Items) < countWindow && !prefix.ScanTruncated && !prefix.Expanding:
				count = len(prefix.Items)
				start := min(offset, count)
				items = prefix.Items[start : start+min(q.Limit-len(out), count-start)]
			default:
				return nil, 0, frontend.ErrNotAvailable
			}
		}
		out = append(out, objectsFor(items[:min(len(items), q.Limit-len(out))], "view:"+view.ID)...)
		total += count
		offset = max(0, offset-count)
	}
	return out, total, nil
}

func objectKey(value string) (frontend.RatingKey, error) {
	raw, ok := strings.CutPrefix(value, "item:")
	if !ok {
		return 0, frontend.ErrNotFound
	}
	raw, parent, scoped := strings.Cut(raw, "@")
	if scoped && parent != "0" && !strings.HasPrefix(parent, "view:") && !strings.HasPrefix(parent, "item:") {
		return 0, frontend.ErrNotFound
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != raw {
		return 0, frontend.ErrNotFound
	}
	return frontend.RatingKey(n), nil
}

func searchCriteria(value string) (text string, wildcard, ok bool) {
	value = strings.TrimSpace(value)
	if value == "*" {
		return "", true, true
	}
	prefix := `dc:title contains "`
	if len(value) <= len(prefix) || !strings.HasPrefix(strings.ToLower(value), prefix) || !strings.HasSuffix(value, `"`) {
		return "", false, false
	}
	text = value[len(prefix) : len(value)-1]
	if len(text) > 256 || strings.ContainsAny(text, "\r\n\x00\"") {
		return "", false, false
	}
	return text, false, true
}
