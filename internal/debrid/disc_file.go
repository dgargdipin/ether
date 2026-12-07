package debrid

import (
	"fmt"
	"path"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func chooseReleaseFile(files []File, rel core.Release) (File, error) {
	if rel.HasFileOrEpisodeScope() || releaseparse.DiscBackupFormat(rel.Name) == "" {
		return ChooseFile(files, rel.Target)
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
	return ChooseFile(files, rel.Target)
}
