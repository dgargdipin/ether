package plex

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
)

func photoDimensions(r *http.Request) (int, int) {
	q := r.URL.Query()
	width, _ := strconv.Atoi(photoQueryValue(q, "width"))
	height, _ := strconv.Atoi(photoQueryValue(q, "height"))
	return max(0, width), max(0, height)
}

// Match ordinary 2:3 portrait boxes. Requests with custom crops keep the
// normal source rendition and final raster fit.
func portraitPhotoCanvas(r *http.Request) context.Context {
	width, height := photoDimensions(r)
	if r.URL.Path == "/photo/:/transcode" && width >= 165 && width <= 2666 &&
		(height == 0 || height == width*3/2 || height == (width*3+1)/2) {
		return kitimages.WithPortraitCanvasWidth(r.Context(), width)
	}
	return r.Context()
}

type posterPhotoKey struct{}
type musicCoverPhotoKey struct{}

type posterPhotoMode uint8

const (
	itemPosterPhoto posterPhotoMode = iota + 1
	discoveryPosterPhoto
)

func (s *Server) transformPhoto(r *http.Request, data []byte, contentType string) ([]byte, string, error) {
	return s.transformPhotoWith(r, data, contentType, androidPhotoOutputFormat(r), kitimages.RasterFilters{})
}

func (s *Server) transformPhotoWith(r *http.Request, data []byte, contentType, format string, filters kitimages.RasterFilters) ([]byte, string, error) {
	width, height := photoDimensions(r)
	q := r.URL.Query()
	cover, upscale := photoQueryValue(q, "minSize") == "1", photoQueryValue(q, "upscale") == "1"
	poster, _ := r.Context().Value(posterPhotoKey{}).(posterPhotoMode)
	pr := FromContext(r.Context())
	normalize := r.Context().Value(musicCoverPhotoKey{}) == true &&
		(r.URL.Path == "/photo/:/transcode" || !plexWebClient(pr))
	if widthLedPosterPhoto(r, q, poster, contentType, width) {
		// A catalogue poster with no explicit fit mode uses the historical
		// width-led resize. Keep nearby CDN widths to avoid re-encoding.
		// The shared raster transform still bounds both output axes.
		height = 0
		if cfg, err := jpeg.DecodeConfig(bytes.NewReader(data)); err == nil && cfg.Width <= min(width, 4000)*115/100 {
			width = max(width, cfg.Width)
		}
	}
	quality, _ := strconv.Atoi(photoQueryValue(q, "quality"))
	if quality < 1 || quality > 100 {
		quality = 0
	}
	cache, _ := s.svc().images.(kitimages.VariantCache)
	if buckets, ok := cache.(frontend.ArtworkSizeBuckets); ok && !cover && !upscale {
		width, height = buckets.Bucket(width), buckets.Bucket(height)
	}
	out, ct, err := kitimages.RasterVariant(r.Context(), cache, data, contentType, kitimages.RasterTransform{
		Width: width, Height: height, Format: format, Fit: true, Cover: cover, Upscale: upscale, Smooth: poster != 0, Normalize: normalize, Quality: quality, Filters: filters,
	})
	// Opaque provider responses can be proxied as-is when no conversion was requested.
	if !normalize && format == "" && errors.Is(err, image.ErrFormat) {
		return data, contentType, nil
	}
	return out, ct, err
}

func widthLedPosterPhoto(r *http.Request, q url.Values, poster posterPhotoMode, contentType string, width int) bool {
	if poster != itemPosterPhoto || r.URL.Path != "/photo/:/transcode" || contentType != "image/jpeg" || width == 0 {
		return false
	}
	return !q.Has("minSize") && photoQueryValue(q, "upscale") != "1"
}

// photoSourceWidth picks a CDN bucket for the final box. For cover requests
// the height can require a larger source than the width alone implies.
func photoSourceWidth(r *http.Request, wide bool) int {
	width, height := photoDimensions(r)
	if width == 0 || height == 0 || photoQueryValue(r.URL.Query(), "minSize") != "1" {
		return width
	}
	height = min(height, 4000)
	if wide {
		return max(width, (height*16+8)/9)
	}
	return max(width, (height*2+2)/3)
}

// Retry at original size when a selected poster rendition cannot supply the
// requested pixels. Its decoded width can also describe a smaller cached
// fallback, so we cannot infer whether we already saw the original pixels.
func largerPhotoSource(r *http.Request, rawURL string, data []byte, contentType string) (string, photoSourceFit) {
	width, height := photoDimensions(r)
	if width == 0 && height == 0 {
		return "", photoSourceFit{}
	}
	poster, _ := r.Context().Value(posterPhotoKey{}).(posterPhotoMode)
	q := r.URL.Query()
	cover := width > 0 && height > 0 && photoQueryValue(q, "minSize") == "1"
	if poster != itemPosterPhoto && !cover {
		return "", photoSourceFit{}
	}
	if widthLedPosterPhoto(r, q, poster, contentType, width) {
		height = 0
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", photoSourceFit{}
	}
	segment, ok := strings.CutPrefix(tmdbSizeRe.FindString(u.Path), "/t/p/w")
	if !ok {
		return "", photoSourceFit{}
	}
	bucket, err := strconv.Atoi(strings.TrimSuffix(segment, "/"))
	if err != nil {
		return "", photoSourceFit{}
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	fit := photoSourceFit{width: min(width, 4000), height: min(height, 4000), cover: cover}
	if err != nil || (poster != itemPosterPhoto && cfg.Width < bucket) {
		return "", photoSourceFit{}
	}
	fit.current = fit.coverage(cfg)
	if fit.current >= 1 {
		return "", photoSourceFit{}
	}
	u.Path = tmdbSizeRe.ReplaceAllString(u.Path, "/t/p/original/")
	u.RawPath = ""
	return u.String(), fit
}

type photoSourceFit struct {
	width, height int
	cover         bool
	current       float64
}

func (f photoSourceFit) improves(data []byte) bool {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	return err == nil && kitimages.WithinRasterBudget(cfg) && f.coverage(cfg) > f.current
}

// A source can render a cover at full resolution when both axes are large
// enough. For an aspect-preserving fit, only the limiting axis needs to fit.
func (f photoSourceFit) coverage(cfg image.Config) float64 {
	if f.width == 0 {
		return float64(cfg.Height) / float64(f.height)
	}
	x := float64(cfg.Width) / float64(f.width)
	if f.height == 0 {
		return x
	}
	y := float64(cfg.Height) / float64(f.height)
	if f.cover {
		return min(x, y)
	}
	return max(x, y)
}

// Generated canvases have a known aspect ratio even when the client sizes
// only their height.
func photoCanvasWidth(r *http.Request, wide bool) int {
	width := photoSourceWidth(r, wide)
	if width != 0 {
		return width
	}
	_, height := photoDimensions(r)
	height = min(height, 4000)
	if wide {
		return min(4000, (height*16+8)/9)
	}
	return (height*2 + 2) / 3
}
