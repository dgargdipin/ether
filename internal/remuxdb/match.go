package remuxdb

import (
	"path"
	"strings"
)

// Match finds the probed file a torrent release stands for. When the torrent
// holds several probed files (a disc structure, extras, a pack probed per
// episode), the file index or file name has to single one out; without that
// there is no match rather than a guess. fileIdx is zero-based, as in Stremio
// and in Ether's release targets.
func Match(versions []Version, infoHash string, fileIdx *int, filePath string) (Version, bool) {
	hash := strings.ToLower(strings.TrimSpace(infoHash))
	if hash == "" {
		return Version{}, false
	}
	base := strings.ToLower(path.Base(strings.ReplaceAll(filePath, "\\", "/")))
	if filePath == "" {
		base = ""
	}
	found := -1
	for i, v := range versions {
		if !holds(v, hash, fileIdx, base) {
			continue
		}
		if found >= 0 {
			return Version{}, false
		}
		found = i
	}
	if found < 0 {
		return Version{}, false
	}
	return versions[found], true
}

func holds(v Version, hash string, fileIdx *int, base string) bool {
	for _, s := range v.Sources {
		if s.Kind != "torrent" || strings.ToLower(s.TorrentInfoHash) != hash {
			continue
		}
		if fileIdx != nil && (s.TorrentFileIdx == nil || *s.TorrentFileIdx != *fileIdx) {
			continue
		}
		if base != "" && strings.ToLower(path.Base(strings.ReplaceAll(s.Filename, "\\", "/"))) != base {
			continue
		}
		return true
	}
	return false
}
