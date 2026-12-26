package plugins

import (
	"context"
	"encoding/json"
	"strings"
)

type screenViewerKey struct{}

type screenViewer struct {
	pluginID string
	viewerID int64
}

// WithScreenViewer binds a trusted viewer resolved by the screen service.
func WithScreenViewer(ctx context.Context, pluginID string, viewerID int64) context.Context {
	return context.WithValue(ctx, screenViewerKey{}, screenViewer{pluginID, viewerID})
}

func screenSourceViewer(ctx context.Context, pluginID string) int64 {
	scope, _ := ctx.Value(screenViewerKey{}).(screenViewer)
	path := callPathFromContext(ctx)
	_, source, isSource := strings.Cut(path, "/sources/")
	if scope.pluginID == pluginID && isViewerScreenPath(path) && isSource && source != "" && !strings.Contains(source, "/") {
		return scope.viewerID
	}
	return 0
}

func (h *host) ownItemHistory(ctx context.Context, r Record, g Grants, viewerID int64, limit, offset int) (json.RawMessage, error) {
	if err := h.deny(ctx, r, g, "viewers.watch_history", "own_items", func(string) bool {
		return viewerID > 0 && screenSourceViewer(ctx, r.ID) == viewerID
	}); err != nil {
		return nil, err
	}
	if h.m.deps.Backends.OwnItemHistory == nil {
		return nil, ErrUnavailable
	}
	return h.m.deps.Backends.OwnItemHistory(ctx, r.ID, viewerID, limit, offset)
}
