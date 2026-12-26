package plugins

import "context"

type localLaunchPrefetchKey struct{}

// WithLocalLaunchPrefetch restricts a hosted launch resolve to local data.
func WithLocalLaunchPrefetch(ctx context.Context) context.Context {
	return context.WithValue(ctx, localLaunchPrefetchKey{}, true)
}

func localLaunchPrefetch(ctx context.Context) bool {
	active, _ := ctx.Value(localLaunchPrefetchKey{}).(bool)
	return active
}

// AllowLaunchRelease applies the source acquisition grant before opening an
// indexed release on a hosted plugin's behalf.
func (m *Manager) AllowLaunchRelease(ctx context.Context, pluginID string) error {
	h := &host{m: m, plugin: pluginID}
	record, grants, err := h.record(ctx)
	if err != nil {
		return err
	}
	if !record.Manifest.HasCapability(CapKindResolver) {
		return ErrPermissionDenied
	}
	return h.deny(ctx, record, grants, "sources", normLevel(record.Manifest.Ether.Permissions.Sources), SourcesPermissionAllowsAcquire)
}
