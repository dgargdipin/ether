package frontend

import "strings"

const wideCardArtworkPrefix = "widecard-v1:"

// WideCardArtwork wraps an authorized backdrop or landscape thumb descriptor
// so image reads composite a 16:9 wide card (backdrop + logo or title) while
// preserving the underlying descriptor's visibility and membership checks.
func WideCardArtwork(img Image) Image {
	if (img.Kind != ImageBackdrop && img.Kind != ImageThumb) || img.Path == "" ||
		strings.HasPrefix(img.Path, wideCardArtworkPrefix) || strings.HasPrefix(img.Path, rankedArtworkPrefix) {
		return img
	}
	img.Width, img.Height = 960, 540
	img.Path = wideCardArtworkPrefix + img.Path
	img.Tag = wideCardArtworkPrefix + img.Tag
	img.BlurHash, img.ThumbHash = "", ""
	return img
}

// UnwrapWideCardArtwork removes the wide-card presentation prefix and rejects
// malformed or nested variants so callers always authorize the base descriptor.
func UnwrapWideCardArtwork(img Image) (Image, bool, error) {
	if !strings.HasPrefix(img.Path, wideCardArtworkPrefix) {
		return img, false, nil
	}
	if img.Kind != ImageBackdrop && img.Kind != ImageThumb {
		return Image{}, false, ErrUnauthorized
	}
	rawPath := strings.TrimPrefix(img.Path, wideCardArtworkPrefix)
	if rawPath == "" ||
		strings.HasPrefix(rawPath, wideCardArtworkPrefix) ||
		strings.HasPrefix(rawPath, rankedArtworkPrefix) ||
		!strings.HasPrefix(img.Tag, wideCardArtworkPrefix) {
		return Image{}, false, ErrUnauthorized
	}
	img.Path = rawPath
	img.Tag = strings.TrimPrefix(img.Tag, wideCardArtworkPrefix)
	return img, true, nil
}
