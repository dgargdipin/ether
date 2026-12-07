package mediabrowser

import (
	"errors"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"
)

// versionScope uses the same host-verified network and device policy as playback.
func (i *instance) versionScope(r *http.Request, viewer *frontend.Viewer) (frontend.VersionScope, error) {
	dev := device(r)
	scope := frontend.VersionScope{Viewer: viewer, Device: dev, Protocol: i.protocol}
	if i.host.Capabilities == nil {
		return scope, errors.New("version handles unavailable")
	}
	result, err := i.host.Capabilities.Build(i.identityContext(r), frontend.CapabilityRequest{Viewer: viewer, Device: caps.DeviceInfo{Protocol: i.protocol, ClientID: dev.ID, Product: dev.Client, DeviceName: dev.DeviceName, Version: dev.Version}, UserAgent: r.UserAgent()})
	scope.Caps = result.Client
	return scope, err
}

func (i *instance) resolveSource(r *http.Request, scope frontend.VersionScope, handle string) (frontend.RatingKey, string, string, error) {
	// Item lists hand out version handles. Check those before detail handles so
	// a play does not pay for a detail-source miss on every start.
	var versionErr error
	if i.host.VersionHandles != nil {
		if target, err := i.host.VersionHandles.Resolve(i.identityContext(r), scope, handle); err == nil && target.Item != 0 {
			return target.Item, "version", target.Release, nil
		} else {
			versionErr = err
		}
	}
	if planner, ok := i.host.Sessions.(frontend.DetailPlanner); ok {
		if target, err := planner.ResolveDetailSource(i.identityContext(r), scope, handle); err == nil && target.Item != 0 && target.ETag != "" {
			return target.Item, "detail", target.ETag, nil
		}
	}
	if versionErr != nil {
		return 0, "", "", versionErr
	}
	return 0, "", "", frontend.ErrNotFound
}

func (i *instance) resolveStaleSource(r *http.Request, scope frontend.VersionScope, handle string) (item frontend.RatingKey, version bool) {
	if sr, ok := i.host.VersionHandles.(frontend.StaleVersionResolver); ok {
		if item, err := sr.ResolveStaleParent(i.identityContext(r), scope, handle); err == nil && item != 0 {
			return item, true
		}
	}
	if dr, ok := i.host.Sessions.(frontend.StaleDetailResolver); ok {
		if item, err := dr.ResolveStaleDetailParent(i.identityContext(r), scope, handle); err == nil && item != 0 {
			return item, false
		}
	}
	return 0, false
}

// The broker accepts both dashed and undashed UUID handles.
func sameVersionHandle(a, b string) bool {
	return strings.EqualFold(strings.ReplaceAll(a, "-", ""), strings.ReplaceAll(b, "-", ""))
}
