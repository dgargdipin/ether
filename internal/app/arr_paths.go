package app

import (
	"path"
	"path/filepath"
	"strings"

	"github.com/braedonsaunders/ether/internal/collections"
)

// Arr path translation helpers for folder discovery, identity lookup,
// and mount links in Local folders.

func slashArrPath(raw string) string { return strings.ReplaceAll(raw, "\\", "/") }

func normalizeArrPath(raw string) string {
	slashed := slashArrPath(strings.TrimSpace(raw))
	if slashed == "/" {
		return slashed
	}
	return strings.TrimRight(slashed, "/")
}

func arrPathFold(p string) bool {
	// Case sensitivity comes from the Arr path format.
	return arrDrivePath(p) || strings.HasPrefix(p, "//")
}

func sameArrPath(a, b string) bool {
	na, nb := normalizeArrPath(a), normalizeArrPath(b)
	if na == "" || nb == "" {
		return false
	}
	if arrPathFold(na) || arrPathFold(nb) {
		return strings.EqualFold(na, nb)
	}
	return na == nb
}

func relativeArrPath(root, raw string) (string, bool) {
	root = normalizeArrPath(root)
	if root == "" {
		return "", false
	}
	raw = slashArrPath(raw)
	var relative string
	if arrPathFold(root) {
		segments := strings.Count(root, "/") + 2
		parts := strings.SplitN(raw, "/", segments)
		if len(parts) != segments || !strings.EqualFold(strings.Join(parts[:segments-1], "/"), root) {
			return "", false
		}
		relative = parts[segments-1]
	} else {
		var ok bool
		relative, ok = strings.CutPrefix(raw, strings.TrimSuffix(root, "/")+"/")
		if !ok {
			return "", false
		}
	}
	return relative, filepath.IsLocal(filepath.FromSlash(relative)) && path.Clean(relative) == relative
}

func mappedMediaPath(mappings []ArrPathMapping, raw string) string {
	for _, m := range mappings {
		if sameArrPath(raw, m.ArrRoot) {
			return m.EtherRoot
		}
		if rel, ok := relativeArrPath(m.ArrRoot, raw); ok {
			return filepath.Join(m.EtherRoot, filepath.FromSlash(rel))
		}
	}
	return ""
}

func arrDrivePath(raw string) bool {
	return len(raw) > 1 && raw[1] == ':'
}

// arrPlaybackPath names the Arr file for a movie (season and episode
// zero) or one episode, in Arr path terms.
func arrPlaybackPath(item collections.ArrItem, season, episode int) string {
	if episode == 0 && item.HasFile {
		return collections.ArrFilePath(item.Path, item.MovieFile)
	}
	for _, file := range item.EpisodePaths {
		if file.Season == season && file.Episode == episode {
			return file.Path
		}
	}
	return ""
}
