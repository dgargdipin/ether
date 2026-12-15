package plugins

import (
	"context"
	"os"
	"path/filepath"
	"strings"
)

// LocalNFOMatch identifies the movie or series, with episode coordinates when
// the sidecar identified a specific episode.
type LocalNFOMatch struct {
	TMDBID  int64  `json:"tmdbId"`
	Type    string `json:"type"`
	Season  *int   `json:"season,omitempty"`
	Episode int    `json:"episode,omitempty"`
}

func (h *host) MatchFolderNFO(ctx context.Context, root, path, kind string, showID int64) (*LocalNFOMatch, error) {
	if callPathFromContext(ctx) != "/ether/job/scan" || !isBackgroundCall(ctx) {
		return nil, ErrPermissionDenied
	}
	if _, err := h.catalogCheck(ctx); err != nil {
		return nil, err
	}
	if !filepath.IsLocal(path) || !strings.EqualFold(filepath.Ext(path), ".nfo") {
		return nil, ErrPermissionDenied
	}
	if _, err := h.folderCheck(ctx, root, path); err != nil {
		return nil, err
	}
	match := h.m.deps.Backends.LocalNFOMatch
	if match == nil {
		return nil, nil
	}
	fs, err := os.OpenRoot(root)
	if err != nil {
		return nil, nil
	}
	defer fs.Close()
	f, _, err := OpenRegularFolderFile(fs, path)
	if err != nil {
		return nil, nil
	}
	defer f.Close()
	return match(ctx, f, kind, showID)
}
