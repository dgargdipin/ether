package libpath

import (
	"fmt"
	"path"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// MediaFile returns a display path for one version. Playback uses the
// protocol's own stream URL and source identity.
func MediaFile(title *core.Title, library, label, ext string) string {
	var folder, name string
	switch title.Type {
	case core.TypeMovie:
		if library == "" {
			library = "Movies"
		}
		name = MovieName(*title)
		folder = name
	case core.TypeEpisode:
		if library == "" {
			library = "TV Shows"
		}
		show := Safe(title.ShowTitle)
		folder = path.Join(show, fmt.Sprintf("Season %02d", title.Season))
		name = fmt.Sprintf("%s - S%02dE%02d", show, title.Season, title.Episode)
		if title.Title != "" {
			name += " - " + Safe(title.Title)
		}
	default:
		if library == "" {
			library = "Videos"
		}
		name = MovieName(*title)
	}
	if label != "" {
		name += " - " + Safe(label)
	}
	return path.Join("/", Safe(library), folder, name+"."+ext)
}

// DistinctMediaFile reserves a display path among the versions of one title.
// A duplicate gets a short ordinal before the extension.
func DistinctMediaFile(file string, used map[string]bool) string {
	ext := path.Ext(file)
	base := strings.TrimSuffix(file, ext)
	for n := 2; used[file]; n++ {
		file = fmt.Sprintf("%s (%d)%s", base, n, ext)
	}
	used[file] = true
	return file
}

// MediaExtension maps a reported container to a safe display extension.
func MediaExtension(container string, audioOnly bool) string {
	switch ext := strings.ToLower(strings.TrimSpace(container)); ext {
	case "mp4":
		if audioOnly {
			return "m4a"
		}
		return ext
	case "mpegts":
		return "ts"
	case "matroska", "matroska,webm":
		return "mkv"
	default:
		if ext != "" && strings.IndexFunc(ext, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
		}) == -1 {
			return ext
		}
	}
	return "mkv"
}
