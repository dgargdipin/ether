package releaseparse

import (
	"slices"
	"strings"
)

// DiscBackupFormat requires a full backup marker. A transfer label such as BluRay or a
// DVDRip describes the master and does not establish an authored disc.
func DiscBackupFormat(name string) string {
	name = strings.ToLower(name)
	tokens := Tokens(name)
	if slices.Contains(tokens, "dvd5") || slices.Contains(tokens, "dvd9") || strings.Contains(name, "video_ts") ||
		(slices.Contains(tokens, "dvd") && (slices.Contains(tokens, "complete") || slices.Contains(tokens, "iso"))) {
		return "dvd"
	}
	if slices.Contains(tokens, "bdmv") || ((slices.Contains(tokens, "complete") || slices.Contains(tokens, "iso")) &&
		(slices.Contains(tokens, "bluray") || strings.Contains(name, "blu-ray") || slices.Contains(tokens, "uhd"))) {
		return "bluray"
	}
	return ""
}
