package core

import "strings"

const PreparedSubtitleURLPrefix = "ether-subtitle:prepared-"

func IsPreparedSourceTrack(id string) bool { return strings.HasPrefix(id, PreparedSubtitleURLPrefix) }

// PreparedSubtitleWireKey is the copy and provider match seen by Plex.
// Its suffix, when present, identifies the private offer for a source revision.
func PreparedSubtitleWireKey(id string) string {
	if !IsPreparedSourceTrack(id) {
		return ""
	}
	key, _, _ := strings.Cut(id, ".")
	return key
}
