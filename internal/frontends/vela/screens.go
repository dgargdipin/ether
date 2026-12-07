package vela

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
)

const screenLibrarySlotRenderer = 27

func (i *instance) screensGeneration() uint64 {
	if gen, ok := i.host.Screens.(frontend.ScreensGeneration); ok {
		return gen.Generation()
	}
	return 0
}

// screenNavigation lists plugin screens for bootstrap navigation. Only
// clients that draw documents (X-Vela-Screen-Renderer) get any.
func (i *instance) screenNavigation(ctx context.Context, v *frontend.Viewer, c frontend.ScreenClient) ([]object, error) {
	entries := []object{}
	ps, ok := i.pluginScreens()
	if !ok || v == nil || c.Renderer == 0 {
		return entries, nil
	}
	raw, err := ps.ScreenNavigation(ctx, v, c)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, err
	}
	if entries == nil {
		entries = []object{}
	}
	return entries, nil
}

// screenSurfaces lists the surfaces for bootstrap.
func (i *instance) screenSurfaces(r *http.Request, v *frontend.Viewer) (json.RawMessage, error) {
	ps, ok := i.pluginScreens()
	c := screenClient(r)
	if !ok || v == nil || c.Renderer == 0 {
		return json.RawMessage("[]"), nil
	}
	return ps.ScreenSurfaces(r.Context(), v, c)
}
