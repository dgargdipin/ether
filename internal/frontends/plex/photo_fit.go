package plex

import (
	"bytes"
	"errors"
	"image"
	"image/jpeg"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
)

func photoDimensions(r *http.Request) (int, int) {
	q := r.URL.Query()
	width, _ := strconv.Atoi(photoQueryValue(q, "width"))
	height, _ := strconv.Atoi(photoQueryValue(q, "height"))
	return max(0, width), max(0, height)
}

type posterPhotoKey struct{}

func (s *Server) transformPhoto(r *http.Request, data []byte, contentType string) ([]byte, string, error) {
	width, height := photoDimensions(r)
	q := r.URL.Query()
	cover, upscale := photoQueryValue(q, "minSize") == "1", photoQueryValue(q, "upscale") == "1"
	poster, _ := r.Context().Value(posterPhotoKey{}).(bool)
	if poster && contentType == "image/jpeg" && width > 0 && !q.Has("minSize") && !upscale {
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
	format := androidPhotoOutputFormat(r)
	cache, _ := s.svc().images.(kitimages.VariantCache)
	out, ct, err := kitimages.RasterVariant(r.Context(), cache, data, contentType, kitimages.RasterTransform{
		Width: width, Height: height, Format: format, Fit: true, Cover: cover, Upscale: upscale, Quality: quality,
	})
	// Opaque provider responses can be proxied as-is when no conversion was requested.
	if format == "" && errors.Is(err, image.ErrFormat) {
		return data, contentType, nil
	}
	return out, ct, err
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

// Retry at original size only if TMDB appears to have resized the source.
// A file smaller than its width bucket already exposes all available pixels.
func largerPhotoSource(r *http.Request, rawURL string, data []byte) string {
	width, height := photoDimensions(r)
	if width == 0 || height == 0 || photoQueryValue(r.URL.Query(), "minSize") != "1" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	segment, ok := strings.CutPrefix(tmdbSizeRe.FindString(u.Path), "/t/p/w")
	if !ok {
		return ""
	}
	bucket, err := strconv.Atoi(strings.TrimSuffix(segment, "/"))
	if err != nil {
		return ""
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < bucket || cfg.Width >= min(width, 4000) && cfg.Height >= min(height, 4000) {
		return ""
	}
	u.Path = tmdbSizeRe.ReplaceAllString(u.Path, "/t/p/original/")
	u.RawPath = ""
	return u.String()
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
