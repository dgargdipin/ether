package plugins

import (
	"context"
	"fmt"
	"io/fs"
	"strings"

	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

// ListedMediaFile contains only facts available from a directory listing.
type ListedMediaFile struct {
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Modified int64  `json:"modified,omitempty"`
}

func (h *host) identifyListing(ctx context.Context, arrFolder string, files []ListedMediaFile, selected []string) (any, error) {
	path := callPathFromContext(ctx)
	if wasm.ViewerRequestPath(path) || wasm.FrontendAdapterPath(path) {
		return nil, ErrPermissionDenied
	}
	if !(wasm.IsBackgroundCall(ctx) || strings.HasPrefix(path, "/ether/job/")) || len(files) > 2000 || len(selected) > 60 || len(arrFolder) > 4096 {
		return nil, ErrPermissionDenied
	}
	if _, err := h.catalogCheck(ctx); err != nil {
		return nil, err
	}
	for _, file := range files {
		if !fs.ValidPath(file.Path) || file.Path == "." || strings.ContainsAny(file.Path, "\\\x00") || len(file.Path) > 4096 || file.Size < 0 {
			return nil, fmt.Errorf("invalid listed file")
		}
	}
	if h.m.deps.Backends.IdentifyListing == nil {
		return nil, ErrUnavailable
	}
	return h.m.deps.Backends.IdentifyListing(ctx, arrFolder, files, selected)
}
