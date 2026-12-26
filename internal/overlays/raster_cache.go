package overlays

import (
	"image"
	"image/color"
	"image/draw"
	"math"
	"sync"

	"github.com/braedonsaunders/ether/internal/lru"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// Cache only immutable overlays. Artwork-dependent tint and blur are still
// composed against the current poster, including layers that precede them.
type posterRasterCache[K comparable, V any] struct {
	mu    sync.Mutex
	items *lru.Cache[K, V]
}

func newPosterRasterCache[K comparable, V any](bytes int64, cost func(V) int64) *posterRasterCache[K, V] {
	return &posterRasterCache[K, V]{items: lru.New(lru.Options[K, V]{
		MaxCost:    bytes,
		MaxEntries: 2048,
		Cost:       func(_ K, value V) int64 { return cost(value) },
	})}
}

func (cache *posterRasterCache[K, V]) get(key K, rasterize func() V) V {
	cache.mu.Lock()
	value, ok := cache.items.Get(key)
	cache.mu.Unlock()
	if ok {
		return value
	}
	value = rasterize()
	cache.mu.Lock()
	cache.items.Add(key, value)
	cache.mu.Unlock()
	return value
}

type roundedRasterKey struct {
	size           image.Point
	radius, stroke int
}

type alphaBands [4]*image.Alpha

var roundedRasters = newPosterRasterCache[roundedRasterKey](1<<20, func(bands alphaBands) int64 {
	var size int64
	for _, mask := range bands {
		if mask != nil {
			size += int64(len(mask.Pix))
		}
	}
	return size
})

func paintRoundedRaster(dst *image.RGBA, rect image.Rectangle, radius, stroke int, ink color.NRGBA) {
	if rect.Empty() || rect.Intersect(dst.Bounds()).Empty() {
		return
	}
	key := roundedRasterKey{rect.Size(), radius, stroke}
	bands := roundedRasters.get(key, func() alphaBands {
		outer := image.Rectangle{Max: key.size}
		inner := outer.Inset(stroke)
		innerRadius := max(0, radius-stroke)
		var regions [4]image.Rectangle
		regions[0] = outer
		// The inner solid area is fully transparent in a frame. Rasterize
		// just the four surrounding bands and skip those pixels when drawing.
		if solid := inner.Inset(innerRadius); stroke > 0 && !solid.Empty() {
			regions = [4]image.Rectangle{
				image.Rect(0, 0, outer.Max.X, solid.Min.Y),
				image.Rect(0, solid.Max.Y, outer.Max.X, outer.Max.Y),
				image.Rect(0, solid.Min.Y, solid.Min.X, solid.Max.Y),
				image.Rect(solid.Max.X, solid.Min.Y, outer.Max.X, solid.Max.Y),
			}
		}
		var bands alphaBands
		for i, region := range regions {
			if region.Empty() {
				continue
			}
			mask := image.NewAlpha(region)
			for y := region.Min.Y; y < region.Max.Y; y++ {
				row := mask.Pix[mask.PixOffset(region.Min.X, y):][:region.Dx()]
				for x := region.Min.X; x < region.Max.X; x++ {
					if stroke > 0 {
						coverage := roundedRectCoverage(outer, radius, x, y) - roundedRectCoverage(inner, innerRadius, x, y)
						row[x-region.Min.X] = uint8(math.Round(255 * max(0, coverage)))
					} else {
						cx := max(radius, min(x, outer.Max.X-radius-1))
						cy := max(radius, min(y, outer.Max.Y-radius-1))
						coverage := math.Max(0, math.Min(1, float64(radius)+0.5-math.Hypot(float64(x-cx), float64(y-cy))))
						row[x-region.Min.X] = uint8(255 * coverage)
					}
				}
			}
			bands[i] = mask
		}
		return bands
	})
	fill := image.NewUniform(ink)
	for _, mask := range bands {
		if mask != nil {
			draw.DrawMask(dst, mask.Rect.Add(rect.Min), fill, image.Point{}, mask, mask.Rect.Min, draw.Over)
		}
	}
}

type posterGlyphKey struct {
	source   *opentype.Font
	options  opentype.FaceOptions
	fraction fixed.Point26_6
	glyph    rune
}

type posterGlyph struct {
	rect    image.Rectangle
	mask    *image.Alpha
	advance fixed.Int26_6
	ok      bool
}

var boldPosterGlyphs = newPosterRasterCache[posterGlyphKey](256<<10, func(glyph posterGlyph) int64 {
	if glyph.mask == nil {
		return 0
	}
	return int64(len(glyph.mask.Pix))
})

type posterFace struct {
	font.Face
	source  *opentype.Font
	options opentype.FaceOptions
}

func (face posterFace) Glyph(dot fixed.Point26_6, r rune) (image.Rectangle, image.Image, image.Point, fixed.Int26_6, bool) {
	origin := image.Pt(dot.X.Floor(), dot.Y.Floor())
	fraction := dot.Sub(fixed.P(origin.X, origin.Y))
	key := posterGlyphKey{face.source, face.options, fraction, r}
	glyph := boldPosterGlyphs.get(key, func() posterGlyph {
		rect, shape, at, advance, ok := face.Face.Glyph(fraction, r)
		entry := posterGlyph{rect: rect, advance: advance, ok: ok}
		// OpenType can return a visible .notdef glyph with ok=false.
		// font.Drawer draws any non-empty rectangle and uses the exact advance.
		if !rect.Empty() {
			entry.mask = image.NewAlpha(image.Rectangle{Max: rect.Size()})
			draw.Draw(entry.mask, entry.mask.Rect, shape, at, draw.Src)
		}
		return entry
	})
	if glyph.mask == nil {
		return glyph.rect.Add(origin), image.Transparent, image.Point{}, glyph.advance, glyph.ok
	}
	return glyph.rect.Add(origin), glyph.mask, image.Point{}, glyph.advance, glyph.ok
}

type posterIconKey struct {
	source image.Image
	size   image.Point
}

var posterIcons = newPosterRasterCache[posterIconKey](256<<10, func(icon *image.RGBA64) int64 {
	return int64(len(icon.Pix))
})

func paintPosterIcon(dst *image.RGBA, rect image.Rectangle, source image.Image) {
	// Cache only the concrete immutable image types returned by the icon
	// loaders. Other sources retain their ordinary scaler.
	switch source.(type) {
	case *image.RGBA, *image.NRGBA, *image.Paletted, *image.RGBA64, *image.NRGBA64:
		key := posterIconKey{source, rect.Size()}
		icon := posterIcons.get(key, func() *image.RGBA64 {
			layer := image.NewRGBA64(image.Rectangle{Max: rect.Size()})
			xdraw.CatmullRom.Scale(layer, layer.Rect, source, source.Bounds(), draw.Src, nil)
			return layer
		})
		draw.Draw(dst, rect, icon, icon.Rect.Min, draw.Over)
	default:
		xdraw.CatmullRom.Scale(dst, rect, source, source.Bounds(), draw.Over, nil)
	}
}
