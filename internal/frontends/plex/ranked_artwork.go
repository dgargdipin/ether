package plex

import (
	"bytes"
	"image"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rankedstyle"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// Carry the row's rank presentation when Plex refreshes a hub by its item links.
const rankedShelfParam = "etherRanked"

const rankedStyleParam = rankedstyle.QueryParam

func shelfRanked(query url.Values, sourceRanked bool) bool {
	switch query.Get(rankedShelfParam) {
	case "0":
		return false
	case "1":
		return true
	default:
		return sourceRanked
	}
}

func markRankedShelf(h *model.Hub, wide bool) {
	h.Key = shelfPresentationURL(h.Key, rankedShelfParam)
	h.HubKey = shelfPresentationURL(h.HubKey, rankedShelfParam)
	if wide {
		markWideShelf(h)
	}
}

// Apple TV can use a typed coverArt image for an explicitly wide hub.
func rankedCoverArt(pr *Request) bool {
	if pr == nil || !supportsCoverArtDisplayImage(pr) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(pr.Product)) {
	case "plex for apple tv":
		return true
	case "", "plex":
		return strings.EqualFold(strings.TrimSpace(pr.Platform), "tvOS")
	}
	return false
}

// Plex Web's hero cards read art. Its shelves use thumb and its metadata
// normalization drops typed coverArt images.
func rankedHeroArt(pr *Request) bool {
	return pr != nil && (strings.EqualFold(strings.TrimSpace(pr.Product), "Plex Web") || rankedCoverArt(pr))
}

func rankedMetadataOffset(pr *Request, items []model.Metadata, offset int, wide bool) bool {
	if offset < 0 || offset >= frontend.RankedRowSize || len(items) == 0 || len(items) > frontend.RankedRowSize-offset {
		return false
	}
	for _, m := range items {
		if (m.Type != "movie" && m.Type != "show") || m.RatingKey == "" {
			return false
		}
	}

	wide = wide && rankedHeroArt(pr)
	coverArt := wide && rankedCoverArt(pr)
	for n := range items {
		m := &items[n]
		q := url.Values{
			"ranked":         {strconv.Itoa(offset + n + 1)},
			"rv":             {heroPosterURL(*m)},
			rankedStyleParam: {rankedstyle.Version},
		}
		portrait := "/library/metadata/" + m.RatingKey + "/thumb?" + q.Encode()
		m.Thumb = portrait
		images := make([]model.Image, 0, len(m.Image)+2)
		for _, img := range m.Image {
			if img.Type != "coverPoster" && (!coverArt || img.Type != "coverArt") {
				images = append(images, img)
			}
		}
		m.Image = append(images, model.Image{Type: "coverPoster", URL: portrait})
		if wide {
			q.Set("rankshape", "wide")
			landscape := "/library/metadata/" + m.RatingKey + "/art?" + q.Encode()
			m.Art = landscape
			m.Image = setCardImage(m.Image, model.Image{Type: "background", URL: landscape, Alt: m.Title})
			if coverArt {
				m.Image = append(m.Image, model.Image{Type: "coverArt", URL: landscape})
			}
		}
	}
	return true
}

func plainRankedArtwork(pr *Request) bool {
	return pr != nil && frontend.InfuseJellyfin(pr.Product)
}

// A valid ranked request can fall back to ordinary authorized artwork.
func (s *Server) serveRankedArtwork(w http.ResponseWriter, r *http.Request, key frontend.RatingKey, requestedWidth int, wide bool) bool {
	rank, err := strconv.Atoi(r.URL.Query().Get("ranked"))
	shape := r.URL.Query().Get("rankshape")
	if err != nil || rank < 1 || rank > frontend.RankedRowSize || (shape != "" && shape != "wide") || (key.Kind() != frontend.KindMovie && key.Kind() != frontend.KindShow) {
		writeHTTPError(w, 404)
		return true
	}
	if requestedWidth > 4000 {
		writeHTTPError(w, 404)
		return true
	}
	if !wide {
		r = r.WithContext(portraitPhotoCanvas(r))
	}
	width := min(4000, photoCanvasWidth(r, wide))
	if width == 0 && !wide {
		width = unsizedImageWidth(r, "poster", 500)
	}
	art := s.getHost().Artwork
	discovery := s.discovery()
	if art == nil || discovery == nil || discovery.Overlays == nil {
		return false
	}
	overlays := discovery.Overlays
	pr := FromContext(r.Context())
	req := frontend.ArtworkRequest{Viewer: pr.User, Item: key, Device: frontend.Device{Language: pr.Language, Product: pr.Product, Platform: pr.Platform}}
	images, complete, err := art.List(r.Context(), req)
	if err != nil || !complete {
		// Upcoming titles use collection authorization instead of the
		// released-title artwork list, including canonical Home image URLs.
		return s.serveRankedPlaceholder(w, r, key, overlays, rank, wide, width)
	}
	// Wide cards use the authorized backdrop, never a stretched poster. A
	// missing or unavailable backdrop uses the shared poster-based wide composite.
	if wide {
		for _, img := range images {
			if img.Kind != frontend.ImageBackdrop {
				continue
			}
			data, _, err := art.Read(r.Context(), req, img, frontend.ArtworkTransform{Width: kitimages.PosterWidthBucket(max(960, width))})
			if err != nil || !rankedBackdrop(data) {
				continue
			}
			data, ct, err := overlays.Ranked(r.Context(), data, rank, true, width)
			if err == nil && s.writeRankedImage(w, r, data, ct) {
				return true
			}
		}
	}
	source := frontend.ArtworkTransform{}
	sourceCtx := r.Context()
	if !wide && width > 0 {
		sourceCtx = kitimages.WithPosterRenderSource(sourceCtx)
		source = frontend.ArtworkTransform{Width: kitimages.PortraitCanvasWidth(sourceCtx, width)}
	} else if width > 500 {
		source = frontend.ArtworkTransform{Width: kitimages.PosterWidthBucket(width), Fit: true}
	}
	for _, img := range images {
		if img.Kind != frontend.ImagePoster {
			continue
		}
		data, _, err := art.Read(sourceCtx, req, img, source)
		if err != nil {
			continue
		}
		data, ct, err := rankPlexPoster(r, overlays, data, rank, wide, width)
		if err == nil && len(data) > 0 && s.writeRankedImage(w, r, data, ct) {
			return true
		}
	}

	return false
}

func rankPlexPoster(r *http.Request, overlays frontend.DiscoveryOverlays, poster []byte, rank int, wide bool, width int) ([]byte, string, error) {
	if wide {
		return overlays.Ranked(r.Context(), poster, rank, true, width)
	}
	return overlays.RankedPoster(r.Context(), poster, rank, width)
}

const rankedNoCoverArtDisplayImageQuirk = "plex-no-coverart-display-image"

func supportsCoverArtDisplayImage(pr *Request) bool {
	return pr == nil || !frontend.HasQuirk(pr.Product, pr.Platform, pr.Device, pr.Model, pr.Version, rankedNoCoverArtDisplayImageQuirk)
}

// Only request coverArt when the row includes a supported landscape variant.
func rankedDisplayImageMeta(pr *Request, items []model.Metadata, wide bool) *model.Meta {
	if !wide || !rankedCoverArt(pr) {
		return nil
	}
	meta := &model.Meta{}
	seen := map[string]bool{}
	for _, item := range items {
		if !seen[item.Type] {
			seen[item.Type] = true
			meta.DisplayImage = append(meta.DisplayImage, model.DisplayImage{Type: item.Type, ImageType: "coverArt"})
		}
	}
	return meta
}

func paintRankedCollection(pr *Request, mc *model.MediaContainer, offset int, wide bool) {
	// The Home preview and its numbered artwork stop at ten. The collection
	// or hub has already paged its full membership and set the wire total.
	if offset < 0 || offset >= frontend.RankedRowSize || plainRankedArtwork(pr) {
		return
	}
	ranked := mc.Metadata[:min(len(mc.Metadata), frontend.RankedRowSize-offset)]
	if rankedMetadataOffset(pr, ranked, offset, wide) {
		mc.Meta = rankedDisplayImageMeta(pr, ranked, wide)
	}
}

// serveRankedPlaceholder preserves the existing upcoming-collection artwork
// flow. rv contributes only an optional collection proof, never a fetch URL.
// Home uses canonical URLs: resolve those through the same bounded, viewer-
// authorized membership lookup as ordinary artwork.
func (s *Server) serveRankedPlaceholder(w http.ResponseWriter, r *http.Request, key frontend.RatingKey, overlays frontend.DiscoveryOverlays, rank int, wide bool, width int) bool {
	original, err := url.Parse(r.URL.Query().Get("rv"))
	if err != nil {
		return false
	}
	proof := original.Query().Get("collection")
	title, _, err := s.lookupPlaceholder(r.Context(), FromContext(r.Context()), key, proof)
	if err != nil || title == nil {
		return false
	}
	if wide && title.BackdropPath != "" && s.svc().images != nil {
		img, err := s.svc().images.Get(r.Context(), s.svc().imageURL(title.BackdropPath, tmdbSize(max(1280, width))), s.now())
		if err == nil && rankedBackdrop(img.Data) {
			data, ct, err := overlays.Ranked(r.Context(), img.Data, rank, true, width)
			if err == nil && s.writeRankedImage(w, r, data, ct) {
				return true
			}
		}
	}
	var data []byte
	if original.Query().Get("studio") != "" {
		data, _, _ = s.renderPlaceholderStudio(r, title, width)
	}
	if len(data) == 0 && title.PosterPath != "" && s.svc().images != nil {
		sourceCtx, sourceWidth := r.Context(), kitimages.PosterWidthBucket(width)
		if !wide {
			sourceCtx = kitimages.WithPosterRenderSource(sourceCtx)
			sourceWidth = kitimages.PortraitCanvasWidth(sourceCtx, sourceWidth)
		}
		image, err := s.svc().images.Get(sourceCtx, s.svc().imageURL(title.PosterPath, tmdbSize(sourceWidth)), s.now())
		if err != nil {
			return false
		}
		data = image.Data
	} else if len(data) == 0 {
		generated, _, ok, err := frontend.RenderTitlePoster(r.Context(), s.svc().generatedPosters, title, kitimages.PosterWidthBucket(width))
		if err != nil || !ok {
			return false
		}
		data = generated
	}
	data, ct, err := rankPlexPoster(r, overlays, data, rank, wide, width)
	if err != nil {
		return false
	}
	return s.writeRankedImage(w, r, data, ct)
}

func rankedBackdrop(data []byte) bool {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	return err == nil && cfg.Width > cfg.Height && cfg.Height > 0
}

func (s *Server) writeRankedImage(w http.ResponseWriter, r *http.Request, data []byte, ct string) bool {
	data, ct, err := s.transformPhoto(r, data, ct)
	if err != nil {
		return false
	}
	w.Header().Add("Vary", "X-Plex-Token")
	writeArtworkBytes(w, r, data, ct, kitimages.Revalidate)
	return true
}
