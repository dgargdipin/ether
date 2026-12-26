package scan

import (
	"path/filepath"
	"strings"

	"golang.org/x/text/unicode/norm"
)

var videoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".m4v": true, ".avi": true, ".mov": true,
	".wmv": true, ".webm": true, ".ts": true, ".m2ts": true, ".mts": true,
	".mpg": true, ".mpeg": true, ".flv": true, ".ogv": true, ".3gp": true,
	".rmvb": true, ".divx": true, ".vob": true,
}
var subtitleExts = map[string]bool{
	".srt": true, ".ass": true, ".ssa": true, ".vtt": true, ".sub": true, ".idx": true, ".sup": true,
}
var imageExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".tbn": true,
}

// kindOf classifies by extension. Other is not emitted.
// ListedFileKind classifies a file by name for listing-only imports.
func ListedFileKind(name string) Kind {
	if isPartialName(name) || isClutter(name) {
		return Other
	}
	return kindOf(name)
}

func kindOf(name string) Kind {
	ext := strings.ToLower(filepath.Ext(name))
	switch {
	case ext == ".strm":
		return Strm
	case ext == ".iso":
		return Disc
	case ext == ".nfo":
		return NFO
	case videoExts[ext]:
		return Video
	case subtitleExts[ext]:
		return Subtitle
	case imageExts[ext]:
		return Image
	}
	return Other
}

// isPartialName reports partial-download and AppleDouble names that are
// always skipped.
func isPartialName(name string) bool {
	lower := strings.ToLower(name)
	if name == ".DS_Store" || strings.HasPrefix(name, "._") {
		return true
	}
	for _, suf := range []string{".part", ".!qb", ".crdownload", ".tmp"} {
		if strings.HasSuffix(lower, suf) {
			return true
		}
	}
	return strings.Contains(lower, ".part.")
}

// isClutter reports NAS and OS clutter folders and files.
func isClutter(name string) bool {
	switch name {
	case "@eaDir", "#recycle", "#snapshot", "$RECYCLE.BIN",
		"System Volume Information", "lost+found", ".@__thumb":
		return true
	}
	return strings.HasPrefix(name, ".Trash")
}

// normName NFC-normalises one path element (macOS returns NFD names).
func normName(name string) string { return norm.NFC.String(name) }

func joinRel(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

// caseInsensitiveFS is set per-OS in fold_*.go.
func fold(p string) string {
	if caseInsensitive {
		return strings.ToLower(p)
	}
	return p
}
