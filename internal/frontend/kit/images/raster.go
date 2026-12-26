package images

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"math"
	"mime"
	"runtime"
	"sync"

	"github.com/HugoSmits86/nativewebp"
	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

const (
	maxRasterPixels = 40_000_000
	maxRasterEdge   = 4000
)

var (
	rasterSemOnce sync.Once
	rasterSem     chan struct{}
)

// acquireRasterSlot bounds concurrent full-image decode/resize/encode work so
// parallel 4K progressive JPEG backdrops cannot spike transient heap and trigger
// cgroup reclaim stalls on small hosts. Cache hits never acquire a slot.
func acquireRasterSlot(ctx context.Context) (func(), error) {
	rasterSemOnce.Do(func() {
		limit := 1
		if n := runtime.GOMAXPROCS(0); n > 2 {
			limit = max(2, n/2)
		}
		rasterSem = make(chan struct{}, limit)
	})
	select {
	case rasterSem <- struct{}{}:
		return func() { <-rasterSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type rasterFitKey struct{}

// WithRasterFit defers resizing until the caller applies its final transform.
func WithRasterFit(ctx context.Context) context.Context {
	return context.WithValue(ctx, rasterFitKey{}, true)
}

// HasRasterFit reports whether the caller will apply the final transform.
func HasRasterFit(ctx context.Context) bool {
	return ctx.Value(rasterFitKey{}) == true
}

type posterRenderSourceKey struct{}

// WithPosterRenderSource requests a size-specific source for a compositor
// that owns the final resize. The normal artwork cache retains the CDN bytes.
func WithPosterRenderSource(ctx context.Context) context.Context {
	return context.WithValue(WithRasterFit(ctx), posterRenderSourceKey{}, true)
}

// HasPosterRenderSource reports whether the caller owns the final resize.
func HasPosterRenderSource(ctx context.Context) bool {
	return ctx.Value(posterRenderSourceKey{}) == true
}

type portraitCanvasWidthKey struct{}

// WithPortraitCanvasWidth lets a generated poster paint directly at a known
// final portrait size. Source artwork fetching and general raster fits still
// use the caller's usual sizing and transform policies.
func WithPortraitCanvasWidth(ctx context.Context, width int) context.Context {
	return context.WithValue(ctx, portraitCanvasWidthKey{}, width)
}

func PortraitCanvasWidth(ctx context.Context, fallback int) int {
	if width, ok := ctx.Value(portraitCanvasWidthKey{}).(int); ok && width > 0 {
		return min(width, 2666)
	}
	return fallback
}

// DecodeRaster decodes image data within the shared artwork pixel budget.
func DecodeRaster(data []byte) (image.Image, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if !WithinRasterBudget(cfg) {
		return nil, ErrDimensions
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	return img, err
}

// WithinRasterBudget reports whether a decoded image can fit the pixel budget.
func WithinRasterBudget(cfg image.Config) bool {
	return cfg.Width > 0 && cfg.Height > 0 && cfg.Width <= maxRasterPixels/cfg.Height
}

// RasterTransform describes the requested output. Zero dimensions leave an
// axis unconstrained when fitting, and Quality zero uses the encoder default.
type RasterTransform struct {
	Width, Height  int
	Quality        int
	Fit            bool
	Cover, Upscale bool
	Smooth         bool // use bicubic resampling when the output size changes
	Normalize      bool // decode and re-encode even when the source already fits
	Format         string
	Blur           bool
	Filters        RasterFilters
}

func (t RasterTransform) changesRaster(contentType string) bool {
	if t.Normalize || t.Filters.active() {
		return true
	}
	switch contentType {
	case "image/jpeg", "image/png", "image/webp", "image/gif":
		return t.Format != "" || t.Blur || t.Height > 0 || (t.Fit && t.Width > 0) || (t.Quality > 0 && contentType == "image/jpeg")
	default:
		return t.Format != "" || t.Blur
	}
}

// RasterVariant transforms authorized bytes using the shared variant cache.
func RasterVariant(ctx context.Context, cache VariantCache, data []byte, contentType string, transform RasterTransform) ([]byte, string, error) {
	mediaType, _, _ := mime.ParseMediaType(contentType)
	if !transform.changesRaster(mediaType) ||
		(!transform.Normalize && transform.Width == 0 && transform.Height == 0 && transform.Quality == 0 && !transform.Blur && !transform.Filters.active() && mediaType == "image/"+transform.Format) {
		return data, contentType, nil
	}
	plan, unchanged, err := resolveRaster(data, mediaType, transform)
	if unchanged {
		return data, contentType, nil
	}
	var out []byte
	var outType string
	if err == nil {
		render := func(rctx context.Context) ([]byte, string, error) {
			release, semErr := acquireRasterSlot(rctx)
			if semErr != nil {
				return nil, "", semErr
			}
			defer release()
			return transformRaster(data, plan)
		}
		if cache == nil {
			out, outType, err = render(ctx)
		} else {
			key := fmt.Sprintf("raster-transform-v4/%d/%d/%s/%t/%t/%d", plan.Width, plan.Height, plan.Format, plan.autoAlpha, plan.Blur, plan.Quality)
			if plan.Smooth {
				key += "/bicubic"
			}
			if f := plan.Filters; f.active() {
				key += fmt.Sprintf("/filters/%d/%d/%08x", f.Blur, f.Opacity, f.Background)
			}
			out, outType, err = cache.Variant(ctx, data, mediaType, key, render)
		}
	}
	// An undecodable or oversized source can still be served as-is for a fit.
	if err != nil && transform.Fit && transform.Format == "" && !transform.Normalize && !transform.Blur && !transform.Filters.active() && !errors.Is(err, context.Canceled) {
		return data, contentType, nil
	}
	return out, outType, err
}

type resolvedRaster struct {
	RasterTransform
	autoAlpha bool // choose PNG if the rendered WebP or GIF has transparency
}

func resolveRaster(data []byte, mediaType string, transform RasterTransform) (resolvedRaster, bool, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return resolvedRaster{}, false, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return resolvedRaster{}, false, ErrDimensions
	}
	if transform.Normalize {
		mediaType = "image/" + format
	}
	if transform.Format != "jpeg" && mediaType != "image/jpeg" {
		transform.Quality = 0
	}
	width, height := transform.Width, transform.Height
	if transform.Fit && (transform.Cover || transform.Upscale) {
		width, height = scaledSize(cfg, transform)
	} else if transform.Fit {
		width, height = min(cfg.Width, maxRasterEdge), min(cfg.Height, maxRasterEdge)
		if transform.Width > 0 {
			width = min(width, transform.Width)
		}
		if transform.Height > 0 {
			height = min(height, transform.Height)
		}
		if int64(width)*int64(cfg.Height) <= int64(height)*int64(cfg.Width) {
			height = max(1, int(int64(cfg.Height)*int64(width)/int64(cfg.Width)))
		} else {
			width = max(1, int(int64(cfg.Width)*int64(height)/int64(cfg.Height)))
		}
	}
	if transform.Fit && !transform.Normalize && width == cfg.Width && height == cfg.Height &&
		(transform.Format == "" || mediaType == "image/"+transform.Format) &&
		!transform.Blur && !transform.Filters.active() && transform.Quality == 0 {
		return resolvedRaster{}, true, nil
	}
	if !WithinRasterBudget(cfg) || width > maxRasterEdge || height > maxRasterEdge {
		return resolvedRaster{}, false, ErrDimensions
	}
	switch {
	case width == 0 && height > 0:
		width = max(1, cfg.Width*height/cfg.Height)
	case height == 0 && width > 0:
		height = max(1, cfg.Height*width/cfg.Width)
	case width == 0 && height == 0:
		width, height = cfg.Width, cfg.Height
	}
	if (transform.Width != 0 || transform.Height != 0 || transform.Fit) && (width > maxRasterEdge || height > maxRasterEdge) {
		return resolvedRaster{}, false, ErrDimensions
	}
	transform.Width, transform.Height = width, height
	autoAlpha := transform.Fit && transform.Format == "" && (transform.Normalize && mediaType != "image/jpeg" || mediaType == "image/webp" || mediaType == "image/gif")
	if transform.Fit && transform.Format == "" && mediaType == "image/png" {
		transform.Format = "png"
	}
	switch transform.Format {
	case "webp", "png":
		transform.Quality = 0
	default:
		transform.Format = "jpeg"
		transform.Quality = jpegQuality(transform.Quality)
	}
	return resolvedRaster{RasterTransform: transform, autoAlpha: autoAlpha}, false, nil
}

func transformRaster(data []byte, plan resolvedRaster) ([]byte, string, error) {
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", err
	}
	width, height := plan.Width, plan.Height
	if width > 0 && height > 0 && (width != src.Bounds().Dx() || height != src.Bounds().Dy()) {
		if plan.Smooth {
			dst := image.NewNRGBA(image.Rect(0, 0, width, height))
			draw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
			src = dst
		} else {
			src, err = Resize(src, width, height)
			if err != nil {
				return nil, "", err
			}
		}
	}
	if plan.Blur {
		src, err = Blur(src)
		if err != nil {
			return nil, "", err
		}
	}
	if plan.Filters.active() {
		src = plan.Filters.apply(src)
	}
	if plan.autoAlpha {
		if opaque, ok := src.(interface{ Opaque() bool }); ok && !opaque.Opaque() {
			plan.Format = "png"
		}
	}
	return EncodeRaster(src, plan.Format, plan.Quality)
}

func jpegQuality(quality int) int {
	if quality <= 0 || quality > 100 {
		return 90
	}
	return quality
}

// EncodeRaster encodes generated or transformed pixels in the requested format.
func EncodeRaster(src image.Image, format string, quality int) ([]byte, string, error) {
	var contentType string
	var err error
	var out bytes.Buffer
	switch format {
	case "webp":
		err = nativewebp.Encode(&out, src, &nativewebp.Options{CompressionLevel: nativewebp.BestSpeed})
		contentType = "image/webp"
	case "png":
		err = png.Encode(&out, src)
		contentType = "image/png"
	default:
		err = jpeg.Encode(&out, src, &jpeg.Options{Quality: jpegQuality(quality)})
		contentType = "image/jpeg"
	}
	if err != nil {
		return nil, "", err
	}
	return out.Bytes(), contentType, nil
}

// CanvasSize bounds a generated raster. A single requested axis uses the
// default aspect ratio, while two requested axes define an exact canvas.
func CanvasSize(width, height, defaultWidth, defaultHeight int, fit bool) (int, int, error) {
	if width == 0 && height == 0 {
		width, height = defaultWidth, defaultHeight
	}
	if width < 0 || height < 0 || !fit && (width > maxRasterEdge || height > maxRasterEdge) {
		return 0, 0, ErrDimensions
	}
	if fit && (width == 0 || height == 0) {
		w, h := scaledSize(image.Config{Width: defaultWidth, Height: defaultHeight}, RasterTransform{Width: width, Height: height, Upscale: true})
		return w, h, nil
	}
	width, height = min(width, maxRasterEdge), min(height, maxRasterEdge)
	if width == 0 {
		width = max(1, height*defaultWidth/defaultHeight)
	}
	if height == 0 {
		height = max(1, width*defaultHeight/defaultWidth)
	}
	if width > maxRasterEdge || height > maxRasterEdge {
		return 0, 0, ErrDimensions
	}
	return width, height, nil
}

// scaledSize preserves the source aspect ratio. A cover request uses the
// larger scale factor, so either axis can overflow the requested box.
func scaledSize(cfg image.Config, transform RasterTransform) (int, int) {
	ratio := 1.0
	w, h := min(transform.Width, maxRasterEdge), min(transform.Height, maxRasterEdge)
	switch {
	case w > 0 && h > 0:
		x, y := float64(w)/float64(cfg.Width), float64(h)/float64(cfg.Height)
		ratio = min(x, y)
		if transform.Cover {
			ratio = max(x, y)
		}
	case w > 0:
		ratio = float64(w) / float64(cfg.Width)
	case h > 0:
		ratio = float64(h) / float64(cfg.Height)
	}
	if !transform.Upscale {
		ratio = min(1, ratio)
	}
	ratio = min(ratio, maxRasterEdge/float64(max(cfg.Width, cfg.Height)))
	return max(1, min(maxRasterEdge, int(math.Round(float64(cfg.Width)*ratio)))),
		max(1, min(maxRasterEdge, int(math.Round(float64(cfg.Height)*ratio))))
}
