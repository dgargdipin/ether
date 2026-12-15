package remote

import (
	"context"
	"crypto/rand"
	"net/http"
	"strings"
)

const headerResolveToken = "X-Ether-Resolve-Token"

type resolveCallback struct {
	plugin  string
	resolve context.Context
	attach  func(context.Context) context.Context
}

func isKindResolve(req Request) bool {
	path, ok := strings.CutPrefix(req.Path, "/ether/v1/kinds/")
	kind, route, found := strings.Cut(path, "/")
	return req.Method == http.MethodPost && ok && found && kind != "" && route == "resolve"
}

func (f *Factory) registerResolveCallback(ctx context.Context, pluginID string, attach func(context.Context) context.Context) string {
	token := rand.Text()
	f.resolveCallbacks.Store(token, resolveCallback{plugin: pluginID, resolve: ctx, attach: attach})
	return token
}

// ResolveCallbackContext attaches resolve state for an authenticated plugin's
// active token while preserving cancellation of the callback itself.
func (f *Factory) ResolveCallbackContext(ctx context.Context, pluginID, token string) context.Context {
	token = strings.TrimSpace(token)
	if pluginID == "" || token == "" {
		return ctx
	}
	entry, ok := f.resolveCallbacks.Load(token)
	if !ok {
		return ctx
	}
	call := entry.(resolveCallback)
	if call.plugin != pluginID || call.resolve.Err() != nil {
		return ctx
	}
	return call.attach(ctx)
}
