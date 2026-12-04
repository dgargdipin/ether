package mediabrowser

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

func (i *instance) trickplayImage(w http.ResponseWriter, r *http.Request) {
	tiles, ok := i.host.Sessions.(frontend.TrickplayTiles)
	if !ok {
		http.NotFound(w, r)
		return
	}
	viewer, _, err := i.viewer(r)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	key, err := ids.ParseRatingKeyGUID(r.PathValue("id"))
	if err != nil || key == 0 {
		http.NotFound(w, r)
		return
	}
	width, err := strconv.Atoi(r.PathValue("width"))
	if err != nil || width <= 0 {
		http.NotFound(w, r)
		return
	}
	name := strings.TrimSuffix(strings.ToLower(r.PathValue("name")), ".jpg")
	index, err := strconv.Atoi(name)
	if err != nil || index < 0 {
		http.NotFound(w, r)
		return
	}
	if _, ok := i.authorizePlaybackItem(r, viewer, key); !ok {
		http.NotFound(w, r)
		return
	}
	access := frontend.SessionAccess{Viewer: viewer, Device: device(r), Protocol: i.protocol}
	offer, ok := tiles.TrickplayOffer(r.Context(), access, key)
	if !ok || offer.Width != width {
		http.NotFound(w, r)
		return
	}
	body, err := tiles.TrickplaySheet(r.Context(), access, key, index)
	if errors.Is(err, frontend.ErrNotAvailable) {
		w.Header().Set("Retry-After", "1")
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "Seek preview pending", http.StatusServiceUnavailable)
		return
	}
	if err != nil || len(body) == 0 {
		http.NotFound(w, r)
		return
	}
	// Sheets are re-validated, not cached blind: one can still be a partial
	// render. The ETag keeps a scrub from re-downloading unchanged tiles.
	w.Header().Set("Cache-Control", kitimages.Revalidate)
	if kitimages.NotModified(w, r, kitimages.ETag(body, "image/jpeg")) {
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

func (i *instance) attachTrickplay(r *http.Request, viewer *frontend.Viewer, key frontend.RatingKey, dto map[string]any) {
	if viewer == nil {
		return
	}
	kind, _ := dto["Type"].(string)
	if kind != "Movie" && kind != "Episode" {
		return
	}
	tiles, ok := i.host.Sessions.(frontend.TrickplayTiles)
	if !ok {
		return
	}
	ctx := i.identityContext(r)
	offer, ok := tiles.TrickplayOffer(ctx, frontend.SessionAccess{Viewer: viewer, Device: device(r), Protocol: i.protocol}, key)
	if !ok {
		// Some apps fetch item detail only before playing. Advertise the
		// shape from the already-loaded runtime without resolving a release.
		duration, _ := dto["RunTimeTicks"].(int64)
		if source, configured := i.host.Sessions.(frontend.SourceTrickplay); configured &&
			duration <= frontend.TrickplayMaxDuration.Nanoseconds()/100 && source.SourceTrickplay(ctx, nil, false, nil) {
			offer, ok = frontend.DescribeTrickplay(time.Duration(duration)*100, 10*time.Second, 320)
		}
	}
	if !ok || offer.Width <= 0 || offer.Count <= 0 || offer.Interval <= 0 {
		return
	}
	sourceID := ids.RatingKeyGUID(key)
	if sources, ok := dto["MediaSources"].([]any); ok && len(sources) > 0 {
		if source, ok := sources[0].(map[string]any); ok {
			if id, ok := source["Id"].(string); ok && id != "" {
				sourceID = id
			}
		}
	}
	// Jellyfin BaseItemDto.Trickplay is Dictionary<string, Dictionary<int, TrickplayInfo>>
	// keyed by mediaSourceId -> width (stringified int) -> info.
	dto["Trickplay"] = map[string]any{
		sourceID: map[string]any{
			strconv.Itoa(offer.Width): map[string]any{
				"Width":          offer.Width,
				"Height":         offer.Height,
				"TileWidth":      offer.Columns,
				"TileHeight":     offer.Rows,
				"ThumbnailCount": offer.Count,
				"Interval":       offer.Interval.Milliseconds(),
				"Bandwidth":      offer.Bandwidth,
			},
		},
	}
}

func (i *instance) trickplayBIF(w http.ResponseWriter, r *http.Request) {
	indexes, supported := i.host.Sessions.(frontend.ItemTrickplayBIF)
	if !supported {
		http.NotFound(w, r)
		return
	}
	access, title, ok := i.trickplayItemAccess(w, r)
	if !ok {
		return
	}
	if raw := r.URL.Query().Get("Width"); raw != "" {
		width, err := strconv.Atoi(raw)
		if err != nil || width <= 0 {
			http.NotFound(w, r)
			return
		}
	}
	body, err := indexes.ItemTrickplayBIF(i.identityContext(r), access, title.Key)
	if !writeTrickplayError(w, r, err) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "index.bif", time.Time{}, bytes.NewReader(body))
}

func writeTrickplayError(w http.ResponseWriter, r *http.Request, err error) bool {
	if errors.Is(err, frontend.ErrNotAvailable) {
		w.Header().Set("Retry-After", "1")
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "Seek preview pending", http.StatusServiceUnavailable)
		return false
	}
	if err != nil {
		http.NotFound(w, r)
		return false
	}
	return true
}

func (i *instance) trickplayItemAccess(w http.ResponseWriter, r *http.Request) (frontend.SessionAccess, frontend.Title, bool) {
	viewer, _, err := i.viewer(r)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return frontend.SessionAccess{}, frontend.Title{}, false
	}
	key, err := ids.ParseRatingKeyGUID(r.PathValue("id"))
	if err != nil || key == 0 {
		http.NotFound(w, r)
		return frontend.SessionAccess{}, frontend.Title{}, false
	}
	title, ok := i.authorizePlaybackItem(r, viewer, key)
	if !ok || mbDeclaredNonVideo(title) {
		http.NotFound(w, r)
		return frontend.SessionAccess{}, frontend.Title{}, false
	}
	title.Key = key
	return frontend.SessionAccess{Viewer: viewer, Device: device(r), Protocol: i.protocol}, title, true
}

func (i *instance) thumbnailSet(w http.ResponseWriter, r *http.Request) {
	access, title, ok := i.trickplayItemAccess(w, r)
	if !ok {
		return
	}
	ctx := i.identityContext(r)
	tiles, supported := i.host.Sessions.(frontend.TrickplayTiles)
	if !supported {
		http.NotFound(w, r)
		return
	}
	offer, available := tiles.TrickplayOffer(ctx, access, title.Key)
	if !available {
		if capability, supported := i.host.Sessions.(frontend.SourceTrickplay); supported && capability.SourceTrickplay(ctx, nil, false, nil) {
			offer, available = frontend.DescribeTrickplay(title.Runtime, frontend.TrickplayCoarseInterval, 320)
		}
	}
	if !available || offer.Height <= 0 || offer.Interval <= 0 {
		http.NotFound(w, r)
		return
	}
	type thumbnail struct {
		PositionTicks int64
		ImageTag      string
	}
	var thumbs []thumbnail
	for at := time.Duration(0); at < time.Duration(offer.Count)*offer.Interval; at += frontend.TrickplayCoarseInterval {
		thumbs = append(thumbs, thumbnail{at.Nanoseconds() / 100, fmt.Sprintf("%x-%x-%x", title.Key, at, offer.Revision)})
	}
	w.Header().Set("Cache-Control", "no-store")
	jsonReply(w, map[string]any{"AspectRatio": float64(offer.Width) / float64(offer.Height), "Thumbnails": thumbs})
}

func (i *instance) thumbnailFrame(w http.ResponseWriter, r *http.Request) {
	access, title, ok := i.trickplayItemAccess(w, r)
	if !ok {
		return
	}
	indexes, supported := i.host.Sessions.(frontend.ItemTrickplayBIF)
	ticks := route.Query(r.URL.Query(), "PositionTicks")
	if !supported || len(ticks) != 1 {
		http.NotFound(w, r)
		return
	}
	at, err := strconv.ParseInt(ticks[0], 10, 64)
	if err != nil || at < 0 || at >= frontend.TrickplayMaxDuration.Nanoseconds()/100 {
		http.NotFound(w, r)
		return
	}
	body, err := indexes.ItemTrickplayFrame(i.identityContext(r), access, title.Key, time.Duration(at)*100)
	if !writeTrickplayError(w, r, err) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "image/jpeg")
	http.ServeContent(w, r, "thumbnail.jpg", time.Time{}, bytes.NewReader(body))
}
