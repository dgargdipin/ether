package mediabrowser

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

const trickplaySheetRoute = "/Videos/{id}/Trickplay/{width}/{name}"

func trickplaySheetIndex(name string) (int, bool) {
	index, err := strconv.Atoi(strings.TrimSuffix(strings.ToLower(name), ".jpg"))
	return index, err == nil && index >= 0
}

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
	width, err := strconv.Atoi(r.PathValue("width"))
	if err != nil || width <= 0 {
		http.NotFound(w, r)
		return
	}
	index, ok := trickplaySheetIndex(r.PathValue("name"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	// A tile can queue extraction, but it must leave time for the client's
	// next tile and for playback. Findroid can still pick up an early frame
	// or use its existing artwork fallback.
	ctx, cancel := context.WithTimeout(i.identityContext(r), 250*time.Millisecond)
	defer cancel()
	r = r.WithContext(ctx)
	key, err := i.resolveItemKey(r, viewer, r.PathValue("id"))
	if ctx.Err() != nil {
		writeTrickplayError(w, r, frontend.ErrNotAvailable)
		return
	}
	if err != nil || key == 0 {
		http.NotFound(w, r)
		return
	}
	title, ok := i.authorizePlaybackItem(r, viewer, key)
	if ctx.Err() != nil {
		writeTrickplayError(w, r, frontend.ErrNotAvailable)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	access := frontend.SessionAccess{Viewer: viewer, Device: device(r), Protocol: i.protocol}
	findroid := findroidTrickplay(access)
	current, ready := tiles.TrickplayOffer(ctx, access, key)
	if ctx.Err() != nil {
		writeTrickplayError(w, r, frontend.ErrNotAvailable)
		return
	}
	offer, ok := current, ready
	if findroid {
		current = frontend.FindroidSheetOffer(current)
		offer = current
		if advertised, found := i.findroidOffers.get(access, key); found {
			offer, ok = advertised, true
		} else if !ready && !current.Failed && !mbDeclaredNonVideo(title) {
			offer, ok = i.catalogTrickplayOffer(ctx, title.Runtime)
			offer = frontend.FindroidSheetOffer(offer)
		}
		ok = ok || offer.Failed
	}
	sheets := offer.SheetCount()
	if !ok || offer.Width != width || offer.Height <= 0 || sheets == 0 {
		http.NotFound(w, r)
		return
	}
	// Findroid includes one request past the end of its advertised grid.
	if findroid && index == sheets {
		index--
	} else if index >= sheets {
		http.NotFound(w, r)
		return
	}
	sheet := func(source frontend.TrickplayOffer) ([]byte, error) {
		window := index
		if findroid {
			if source.Failed {
				return i.findroidFallbackSheet(r, access, key, title, offer)
			}
			if source.Count > 0 {
				sheets := source.SheetCount()
				if !sameTrickplayGrid(source, offer) || sheets == 0 {
					return nil, frontend.ErrNotFound
				}
				// A source can be shorter than the offer made before it opened.
				window = min(index, sheets-1)
			}
		}
		body, err := tiles.TrickplaySheet(ctx, access, key, window)
		if findroid && errors.Is(err, frontend.ErrSeekPreviewFailed) {
			return i.findroidFallbackSheet(r, access, key, title, offer)
		}
		return body, err
	}
	body, err := sheet(current)
	if findroid && errors.Is(err, frontend.ErrNotFound) && !current.Failed {
		latest, available := tiles.TrickplayOffer(ctx, access, key)
		latest = frontend.FindroidSheetOffer(latest)
		changed := latest.SourceRevision != current.SourceRevision || latest.Failed != current.Failed ||
			latest.Count != current.Count || !sameTrickplayGrid(latest, current)
		if (available || latest.Failed) && changed {
			body, err = sheet(latest)
		}
	}
	if !writeTrickplayError(w, r, err) {
		return
	}
	if len(body) == 0 {
		http.NotFound(w, r)
		return
	}
	// Sheets are re-validated, not cached blind: one can still be a partial
	// render. The ETag keeps a scrub from re-downloading unchanged tiles.
	if findroid {
		w.Header().Set("Cache-Control", "no-store")
	} else {
		w.Header().Set("Cache-Control", kitimages.Revalidate)
	}
	if !findroid && kitimages.NotModified(w, r, kitimages.ETag(body, "image/jpeg")) {
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

// Permanently failed preview sources can still display title artwork.
func (i *instance) findroidFallbackSheet(r *http.Request, access frontend.SessionAccess, key frontend.RatingKey, title frontend.Title, offer frontend.TrickplayOffer) ([]byte, error) {
	cell := image.Rect(0, 0, offer.Width, offer.Height)
	canvas := image.NewRGBA(image.Rect(0, 0, cell.Dx()*offer.Columns, cell.Dy()*offer.Rows))
	draw.Draw(canvas, canvas.Bounds(), image.NewUniform(color.RGBA{R: 68, G: 78, B: 94, A: 255}), image.Point{}, draw.Src)
	if img := i.findroidFallbackStill(r, access, key, title, offer); img != nil {
		for row := range offer.Rows {
			for col := range offer.Columns {
				point := image.Pt(col*cell.Dx(), row*cell.Dy()).Add(cell.Max.Sub(img.Bounds().Size()).Div(2))
				draw.Draw(canvas, image.Rectangle{Min: point, Max: point.Add(img.Bounds().Size())}, img, img.Bounds().Min, draw.Over)
			}
		}
	}
	var buf bytes.Buffer
	err := jpeg.Encode(&buf, canvas, &jpeg.Options{Quality: 80})
	return buf.Bytes(), err
}

func (i *instance) findroidFallbackStill(r *http.Request, access frontend.SessionAccess, key frontend.RatingKey, title frontend.Title, offer frontend.TrickplayOffer) image.Image {
	art := i.host.Artwork
	if art == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(frontend.WithoutArtworkMetadata(i.identityContext(r)), 100*time.Millisecond)
	defer cancel()
	req := frontend.ArtworkRequest{Viewer: access.Viewer, Device: access.Device, Item: key}
	transform := frontend.ArtworkTransform{Width: offer.Width, Height: offer.Height, Fit: true, Format: "jpeg"}
	images, _, err := art.List(ctx, req)
	if err == nil {
		for _, kind := range []string{frontend.ImageStill, frontend.ImageBackdrop, frontend.ImageThumb, frontend.ImagePoster} {
			for _, img := range images {
				if img.Kind != kind || ctx.Err() != nil {
					continue
				}
				data, _, err := art.Read(ctx, req, img, transform)
				if err == nil {
					if still, err := kitimages.DecodeRaster(data); err == nil && still.Bounds().Dx() <= offer.Width && still.Bounds().Dy() <= offer.Height {
						return still
					}
				}
			}
		}
	}
	if renderer := art.PosterRenderer(); renderer != nil {
		data, _, err := renderer.Title(r.Context(), frontend.TitlePoster{
			Key: r.PathValue("id"), Title: title.Title, Year: title.Year, Width: max(1, offer.Height*2/3),
		})
		if err == nil {
			if still, err := kitimages.DecodeRaster(data); err == nil && still.Bounds().Dx() <= offer.Width && still.Bounds().Dy() <= offer.Height {
				return still
			}
		}
	}
	return nil
}

// Findroid requests sheets using the geometry it saw on item detail. Keep
// that offer across source open, probe and failover; the URL has no source ID.
type findroidOfferKey struct {
	viewer int64
	device string
	item   frontend.RatingKey
}

type findroidOffers struct {
	mu    sync.Mutex
	cache *lru.Cache[findroidOfferKey, frontend.TrickplayOffer]
}

func (o *findroidOffers) get(access frontend.SessionAccess, item frontend.RatingKey) (frontend.TrickplayOffer, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.cache == nil {
		return frontend.TrickplayOffer{}, false
	}
	return o.cache.Get(findroidOfferKey{access.Viewer.ID, access.Device.ID, item})
}

func (o *findroidOffers) note(access frontend.SessionAccess, item frontend.RatingKey, offer frontend.TrickplayOffer) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.cache == nil {
		o.cache = lru.New(lru.Options[findroidOfferKey, frontend.TrickplayOffer]{MaxEntries: 4096})
	}
	o.cache.Add(findroidOfferKey{access.Viewer.ID, access.Device.ID, item}, offer)
}

func findroidTrickplay(access frontend.SessionAccess) bool {
	return access.Protocol == "jellyfin" && strings.EqualFold(access.Device.Client, "Findroid")
}

func sameTrickplayGrid(a, b frontend.TrickplayOffer) bool {
	return a.Width == b.Width && a.Height == b.Height && a.Columns == b.Columns && a.Rows == b.Rows && a.Interval == b.Interval
}

func (i *instance) catalogTrickplayOffer(ctx context.Context, runtime time.Duration) (frontend.TrickplayOffer, bool) {
	if source, ok := i.host.Sessions.(frontend.SourceTrickplay); ok && source.SourceTrickplay(ctx, nil, false, nil) {
		return frontend.DescribeTrickplay(runtime, frontend.TrickplayDefaultInterval, frontend.TrickplayDefaultWidth)
	}
	return frontend.TrickplayOffer{}, false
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
	access := frontend.SessionAccess{Viewer: viewer, Device: device(r), Protocol: i.protocol}
	offer, ok := tiles.TrickplayOffer(ctx, access, key)
	findroid := findroidTrickplay(access)
	if findroid && !ok {
		if prior, found := i.findroidOffers.get(access, key); found {
			offer, ok = prior, true
		}
	}
	if !ok && !offer.Failed {
		// Some apps fetch item detail only before playing. Advertise the
		// shape from the already-loaded runtime without resolving a release.
		duration, _ := dto["RunTimeTicks"].(int64)
		if duration > 0 && duration <= frontend.TrickplayMaxDuration.Nanoseconds()/100 {
			offer, ok = i.catalogTrickplayOffer(ctx, time.Duration(duration)*100)
		}
	}
	if !ok || offer.Width <= 0 || offer.Height <= 0 || offer.SheetCount() == 0 || offer.Interval <= 0 {
		return
	}
	if findroid {
		offer = frontend.FindroidSheetOffer(offer)
		i.findroidOffers.note(access, key, offer)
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
	var width int
	if raw := r.URL.Query().Get("Width"); raw != "" {
		var err error
		width, err = strconv.Atoi(raw)
		if err != nil || width <= 0 {
			http.NotFound(w, r)
			return
		}
	}
	body, err := indexes.ItemTrickplayBIF(i.identityContext(r), access, title.Key)
	if !writeTrickplayError(w, r, err) {
		return
	}
	// Width is an exact size when supplied. The provider has one cached
	// geometry, which may differ between installations.
	if width != 0 {
		index, err := frontend.ParseBIF(body)
		if err != nil || index.Len() == 0 {
			http.NotFound(w, r)
			return
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(index.Frame(0)))
		if err != nil || cfg.Width != width {
			http.NotFound(w, r)
			return
		}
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
	key, err := i.resolveItemKey(r, viewer, r.PathValue("id"))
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
	if !available && !offer.Failed {
		if capability, supported := i.host.Sessions.(frontend.SourceTrickplay); supported && capability.SourceTrickplay(ctx, nil, false, nil) {
			offer, available = frontend.DescribeTrickplay(title.Runtime, frontend.TrickplayCoarseInterval, frontend.TrickplayDefaultWidth)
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
