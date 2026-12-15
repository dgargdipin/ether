package remuxdb

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// Match finds the unique probed file a torrent release stands for. fileIdx
// is zero-based, as in Stremio and in Ether's release targets.
func Match(versions []Version, infoHash string, fileIdx *int, filePath string) (Version, bool) {
	return matchSelectedFile(versions, core.SelectedReleaseFile{
		InfoHash:  strings.ToLower(strings.TrimSpace(infoHash)),
		FileIndex: fileIdx,
		Path:      core.NormalizeReleaseFilePath(filePath),
	})
}

func matchSelectedFile(versions []Version, file core.SelectedReleaseFile) (Version, bool) {
	if file.InfoHash == "" {
		return Version{}, false
	}
	found := -1
	for i, v := range versions {
		if !holds(v, file) {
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

func holds(v Version, file core.SelectedReleaseFile) bool {
	for _, s := range v.Sources {
		if s.Kind != "torrent" || !strings.EqualFold(strings.TrimSpace(s.TorrentInfoHash), file.InfoHash) {
			continue
		}
		if file.FileIndex != nil && (s.TorrentFileIdx == nil || *s.TorrentFileIdx != *file.FileIndex) {
			continue
		}
		if file.MatchesPath(core.NormalizeReleaseFilePath(s.Filename), file.FileIndex != nil) {
			return true
		}
	}
	return false
}
