package releaseparse

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
)

// TorrentNeedsFileCacheConfirmation identifies releases whose cached hash
// does not establish a playable file or authored disc structure.
func TorrentNeedsFileCacheConfirmation(rel core.Release) bool {
	if rel.Protocol != core.ProtocolTorrent {
		return false
	}
	if DiscBackupFormat(rel.Name) != "" || rel.Info.FullSeason {
		return true
	}
	if len(rel.TorrentFiles) == 0 {
		return rel.FileCount > 1 && rel.HasFileOrEpisodeScope()
	}
	videos := 0
	for _, file := range rel.TorrentFiles {
		info := nzb.Classify(file.Path)
		if info.Sample || info.Extra {
			continue
		}
		if info.Kind == nzb.KindISO {
			return true
		}
		if info.Kind == nzb.KindVideo {
			videos++
			if videos > 1 {
				return true
			}
		}
	}
	return false
}

// DiscBackupFormat requires a full backup marker. A transfer label such as BluRay or a
// DVDRip describes the master and does not establish an authored disc.
func DiscBackupFormat(name string) string {
	name = strings.ToLower(name)
	tokens := Tokens(name)
	if slices.Contains(tokens, "remux") || slices.Contains(tokens, "dvdrip") ||
		slices.Contains(tokens, "bdrip") || slices.Contains(tokens, "brrip") {
		return ""
	}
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
