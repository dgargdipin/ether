package frontend

import (
	"context"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/kit/rankedstyle"
)

// RankedRowSize is the number of positions in a Top 10 row.
const RankedRowSize = 10

const rankedArtworkPrefix = "ranked-v1:"
const rankedTagVersionPrefix = rankedstyle.QueryParam + "="

// IsRankedArtworkPath reports whether an artwork descriptor wraps a ranked poster.
func IsRankedArtworkPath(path string) bool {
	return strings.HasPrefix(path, rankedArtworkPrefix)
}

// RankedArtwork changes presentation only; the underlying descriptor retains
// its ordinary membership and visibility checks. Callers only issue it for a
// final authorized row position. No provider lookup or raster work occurs here.
func RankedArtwork(img Image, rank int, wide bool) Image {
	if rank < 1 || rank > RankedRowSize || img.Kind != ImagePoster || img.Path == "" || IsRankedArtworkPath(img.Path) {
		return img
	}
	shape := "portrait"
	img.Width, img.Height = 500, 750
	if wide {
		shape = "wide"
		img.Width, img.Height = 960, 540
	}
	prefix := rankedArtworkPrefix + strconv.Itoa(rank) + ":" + shape + ":"
	img.Path = prefix + img.Path
	img.Tag = rankedTagVersionPrefix + rankedstyle.Version + ":" + prefix + img.Tag
	img.BlurHash, img.ThumbHash = "", ""
	return img
}

// UnrankArtwork rejects malformed/nested variants instead of treating them as
// source paths. The returned source is re-enumerated under current policy.
func UnrankArtwork(img Image) (Image, int, bool, error) {
	if !IsRankedArtworkPath(img.Path) {
		return img, 0, false, nil
	}
	parts := strings.SplitN(strings.TrimPrefix(img.Path, rankedArtworkPrefix), ":", 3)
	if len(parts) != 3 || (img.Kind != ImagePoster && img.Kind != ImageThumb) {
		return Image{}, 0, false, ErrUnauthorized
	}
	rank, err := strconv.Atoi(parts[0])
	wide := parts[1] == "wide"
	prefix := rankedArtworkPrefix + parts[0] + ":" + parts[1] + ":"
	tag := img.Tag
	if versioned, ok := strings.CutPrefix(tag, rankedTagVersionPrefix); ok {
		// The version identifies a cached representation. Older grants still
		// authorize the same source and are rendered with the current style.
		version, rest, ok := strings.Cut(versioned, ":")
		if !ok || version == "" || len(version) > 32 {
			return Image{}, 0, false, ErrUnauthorized
		}
		tag = rest
	}
	if err != nil || rank < 1 || rank > RankedRowSize || strconv.Itoa(rank) != parts[0] || (!wide && parts[1] != "portrait") || parts[2] == "" || strings.HasPrefix(parts[2], rankedArtworkPrefix) || !strings.HasPrefix(tag, prefix) {
		return Image{}, 0, false, ErrUnauthorized
	}
	if img.Kind == ImageThumb {
		if !wide {
			return Image{}, 0, false, ErrUnauthorized
		}
		img.Kind = ImagePoster
	}
	img.Path = parts[2]
	img.Tag = strings.TrimPrefix(tag, prefix)
	return img, rank, wide, nil
}

// RankedCardThumb exposes the same authorized poster as a wide Thumb for
// clients that choose landscape card surfaces independently of Primary.
func RankedCardThumb(img Image, rank int) Image {
	out := RankedArtwork(img, rank, true)
	if out.Path != img.Path {
		out.Kind = ImageThumb
	}
	return out
}

type plainRowArtworkKey struct{}

// WithPlainRowArtwork is for clients that reuse posters across rows. Old
// ranked grants can still authorize the underlying plain poster.
func WithPlainRowArtwork(ctx context.Context) context.Context {
	return context.WithValue(ctx, plainRowArtworkKey{}, true)
}

func PlainRowArtwork(ctx context.Context) bool {
	plain, _ := ctx.Value(plainRowArtworkKey{}).(bool)
	return plain
}
