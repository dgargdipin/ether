// Package plexextra maps clip subtypes to Plex extra types and filters.
package plexextra

import "strings"

// Plex extra numbers indexed by their canonical subtype. Clip and teaser
// share their wire numbers with music videos and trailers respectively.
var plexExtraSubtypes = [...]string{
	"", "trailer", "deletedScene", "interview", "musicVideo", "behindTheScenes",
	"sceneOrSample", "liveMusicVideo", "lyricMusicVideo", "concert", "featurette",
	"short", "other",
}

// Subtype interprets a provider subtype, falling back to Discover's
// numeric dialect when the provider omits a recognized subtype.
func Subtype(subtype string, number int) string {
	subtype = strings.TrimSpace(subtype)
	for _, alias := range []string{"teaser", "clip"} {
		if strings.EqualFold(subtype, alias) {
			return alias
		}
	}
	for _, kind := range plexExtraSubtypes[1:] {
		if strings.EqualFold(subtype, kind) {
			return kind
		}
	}
	if number > 0 && number < len(plexExtraSubtypes) {
		return plexExtraSubtypes[number]
	}
	return "clip"
}

// Number encodes a known subtype, or preserves the numeric type
// supplied by an extension for an unrecognized subtype.
func Number(subtype string, fallback int) int {
	switch subtype {
	case "teaser":
		return 1
	case "clip":
		return 4
	}
	for i, kind := range plexExtraSubtypes[1:] {
		if kind == subtype {
			return i + 1
		}
	}
	return fallback
}

// Matches also accepts Ether's legacy client filter aliases.
// Types 3 and 6 still select Discover interviews and scenes, respectively.
func Matches(subtype string, fallback int, wanted map[int]bool) bool {
	return wanted[Number(subtype, fallback)] ||
		(subtype == "behindTheScenes" && wanted[3]) ||
		(subtype == "featurette" && wanted[6])
}
