package debrid

import (
	"fmt"
	"path"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func chooseReleaseFile(files []File, rel core.Release) (File, error) {
	return chooseReleaseFileWith(files, rel, ChooseFile)
}

// CachedReleaseFile applies the playback selector to a known torrent inventory.
// A pack's episode must be identified without the single unnumbered video fallback.
func CachedReleaseFile(rel core.Release) (File, bool) {
	files := make([]File, len(rel.TorrentFiles))
	for i, file := range rel.TorrentFiles {
		if file.Index != i {
			return File{}, false
		}
		files[i] = File{Path: file.Path, Size: file.Size}
	}
	chosen, err := chooseReleaseFile(files, rel)
	if err != nil {
		return File{}, false
	}
	if rel.Target != nil && rel.Target.Episode > 0 && (rel.Info.FullSeason || len(files) > 1) {
		strict, err := chooseKeepReleaseFile(files, rel)
		if err != nil || strict.Path != chosen.Path || strict.Size != chosen.Size {
			return File{}, false
		}
	}
	for _, file := range rel.TorrentFiles {
		if file.Path == chosen.Path {
			return chosen, !file.SizeApproximate && chosen.Size > 0
		}
	}
	return File{}, false
}

// chooseKeepReleaseFile is chooseReleaseFile for a Keep add: the same
// rules, with Keep's file chooser, which never takes the unnumbered
// single-video fallback for an episode (Keep's matching refuses that file
// later, so adding and selecting it would be wasted).
func chooseKeepReleaseFile(files []File, rel core.Release) (File, error) {
	return chooseReleaseFileWith(files, rel, ChooseKeepFile)
}

func chooseReleaseFileWith(files []File, rel core.Release, choose func([]File, *core.ReleaseTarget) (File, error)) (File, error) {
	if rel.HasFileOrEpisodeScope() || releaseparse.DiscBackupFormat(rel.Name) == "" {
		return choose(files, rel.Target)
	}

	var images []File
	folder := false
	for _, file := range files {
		name := strings.ToLower(strings.ReplaceAll(file.Path, "\\", "/"))
		if file.Size <= 0 {
			continue
		}
		switch {
		case path.Ext(name) == ".iso" && !isExtra(name):
			images = append(images, file)
		case strings.Contains("/"+name, "/bdmv/"), strings.Contains("/"+name, "/video_ts/"):
			folder = true
		}
	}
	if len(images) == 1 {
		return images[0], nil
	}
	if len(images) > 1 {
		return File{}, fmt.Errorf("debrid: disc release has multiple images and needs an exact file: %w", core.ErrWrongContent)
	}
	if folder {
		// The debrid playback backend opens one file and can expand an ISO.
		// A numbered clip cannot stand in for the disc's authored playlist.
		return File{}, fmt.Errorf("debrid: disc folder needs its authored playlist; this provider path opens one file: %w", core.ErrWrongContent)
	}
	return choose(files, rel.Target)
}
