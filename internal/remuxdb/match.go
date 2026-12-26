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
	}, false)
}

func matchSelectedFile(versions []Version, file core.SelectedReleaseFile, requireSize bool) (Version, bool) {
	if file.InfoHash == "" || (requireSize && file.Size <= 0) {
		return Version{}, false
	}
	found := -1
	for i, v := range versions {
		if (requireSize && v.Size != file.Size) || !holds(v, file, requireSize) {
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

func holds(v Version, file core.SelectedReleaseFile, exactSize bool) bool {
	for _, s := range v.Sources {
		if s.Kind != "torrent" || !strings.EqualFold(strings.TrimSpace(s.TorrentInfoHash), file.InfoHash) {
			continue
		}
		candidate := core.NormalizeReleaseFilePath(s.Filename)
		indexMatches := file.FileIndex != nil && s.TorrentFileIdx != nil && *s.TorrentFileIdx == *file.FileIndex
		if file.FileIndex != nil && !indexMatches {
			// Some RemuxDB sources have no file index. A full path and
			// the already-checked exact byte count can still prove identity.
			if s.TorrentFileIdx != nil || !exactSize || !strings.Contains(file.Path, "/") || file.Path != candidate {
				continue
			}
		}
		if file.MatchesPath(candidate, indexMatches) {
			return true
		}
	}
	return false
}
