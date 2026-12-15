package core

import (
	"path"
	"strings"
)

// SelectedReleaseFile combines release selectors with metadata from the
// selected payload. Zero size and an empty path represent unknown facts.
type SelectedReleaseFile struct {
	InfoHash  string
	FileIndex *int
	Path      string
	Season    int
	Episode   int
	Size      int64
}

// ResolveSelectedFile returns the file selection and whether the selected
// payload's path agrees with the release. An explicit index overrides the
// index in the source GUID, as it does for release identity.
func (r Release) ResolveSelectedFile(selectedPath string, size int64) (SelectedReleaseFile, bool) {
	season, episode, _ := r.EpisodeScope()
	file := SelectedReleaseFile{
		InfoHash:  strings.ToLower(strings.TrimSpace(r.InfoHash)),
		FileIndex: r.guidFileIndex(),
		Path:      NormalizeReleaseFilePath(selectedPath),
		Season:    season, Episode: episode, Size: size,
	}
	if r.Target != nil {
		if r.Target.FileIndex != nil {
			file.FileIndex = r.Target.FileIndex
		}
		if exact := NormalizeReleaseFilePath(r.Target.ExactFile); exact != "" {
			if file.Path != "" && !file.MatchesPath(exact, true) {
				return file, false
			}
			if !strings.Contains(file.Path, "/") {
				file.Path = exact
			}
		}
	}
	return file, true
}

// NormalizeReleaseFilePath uses portable separators and the torrent-relative
// form for comparing file names from different providers.
func NormalizeReleaseFilePath(name string) string {
	name = path.Clean(strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"), "/"))
	if name == "." {
		return ""
	}
	return strings.ToLower(name)
}

// MatchesPath compares normalized paths. A basename can stand in for a full
// path if it was the only selector or other evidence identifies the file.
func (f SelectedReleaseFile) MatchesPath(candidate string, independentlyVerified bool) bool {
	if f.Path == "" || f.Path == candidate {
		return true
	}
	if !strings.Contains(f.Path, "/") {
		return f.Path == path.Base(candidate)
	}
	return independentlyVerified && f.Path != "" && path.Base(f.Path) == candidate
}

// MatchesSize rejects contradictions between known selected-file sizes.
func (f SelectedReleaseFile) MatchesSize(size int64) bool {
	return f.Size <= 0 || size <= 0 || f.Size == size
}
