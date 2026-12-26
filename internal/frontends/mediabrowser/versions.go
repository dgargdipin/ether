package mediabrowser

import (
	"errors"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

// versionScope uses the same host-verified network and device policy as playback.
func (i *instance) versionScope(r *http.Request, viewer *frontend.Viewer) (frontend.VersionScope, error) {
	dev := device(r)
	scope := frontend.VersionScope{Viewer: viewer, Device: dev, Protocol: i.protocol}
	if i.host.Capabilities == nil {
		return scope, errors.New("version handles unavailable")
	}
	result, err := i.host.Capabilities.Build(i.identityContext(r), frontend.CapabilityRequest{Viewer: viewer, Device: caps.DeviceInfo{Protocol: i.protocol, ClientID: dev.ID, Product: dev.Client, Platform: dev.Platform, DeviceName: dev.DeviceName, Version: dev.Version}, UserAgent: r.UserAgent()})
	scope.Caps = result.Client
	return scope, err
}

// resolveItem resolves a catalogue ID for an authenticated request. A stale
// version can name its title, but only a current version supplies a release
// for detail pages. Callers still apply the route's own item policy.
func (i *instance) resolveItem(r *http.Request, viewer *frontend.Viewer, id string) (frontend.VersionTarget, bool, error) {
	key, err := ids.ParseRatingKeyGUID(id)
	if err == nil || i.host.VersionHandles == nil || viewer == nil || id == "" {
		return frontend.VersionTarget{Item: key}, false, err
	}
	scope, ok := i.listScope(r, viewer)
	if !ok {
		return frontend.VersionTarget{}, false, err
	}
	if target, ok := i.resolveItemVersion(r, scope, id); ok {
		return target, true, nil
	}
	if stale, ok := i.host.VersionHandles.(frontend.StaleVersionResolver); ok {
		if item, e := stale.ResolveStaleParent(i.identityContext(r), scope, id); e == nil && item != 0 {
			return frontend.VersionTarget{Item: item}, false, nil
		}
	}
	return frontend.VersionTarget{}, false, err
}

func (i *instance) resolveItemKey(r *http.Request, viewer *frontend.Viewer, id string) (frontend.RatingKey, error) {
	target, _, err := i.resolveItem(r, viewer, id)
	return target.Item, err
}

func (i *instance) resolveItemVersion(r *http.Request, scope frontend.VersionScope, handle string) (frontend.VersionTarget, bool) {
	if i.host.VersionHandles == nil {
		return frontend.VersionTarget{}, false
	}
	if target, err := i.host.VersionHandles.Resolve(i.identityContext(r), scope, handle); err == nil && target.Item != 0 {
		return target, true
	}
	return i.resolveListedItem(r, scope, handle)
}

// In resolveSourceStored, notStored reports that this request already
// found no selector for the handle.
func (i *instance) resolveSourceStored(r *http.Request, scope frontend.VersionScope, handle string, notStored bool) (frontend.RatingKey, string, string, error) {
	// Item lists hand out version handles. Check those before detail handles so
	// a play does not pay for a detail-source miss on every start.
	var versionErr error
	if notStored {
		versionErr = frontend.ErrNotFound
	} else if i.host.VersionHandles != nil {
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

// resolvePlaybackSource can recover a previously issued version after it drops
// out of the menu. The broker checks the stored parent and current policy
// again before opening a source.
func (i *instance) resolvePlaybackSource(r *http.Request, scope frontend.VersionScope, key frontend.RatingKey, handle string) (frontend.RatingKey, string, string, error) {
	return i.finishPlaybackSource(r, scope, key, handle, i.lookupStoredSource(r, scope, handle))
}

// storedSourceLookup is the read-only first step of resolvePlaybackSource.
type storedSourceLookup struct {
	looked bool
	target frontend.VersionTarget
	err    error
}

// lookupStoredSource maps the selector without preparing a source. This can
// run alongside item authorization.
func (i *instance) lookupStoredSource(r *http.Request, scope frontend.VersionScope, handle string) storedSourceLookup {
	stored, ok := i.host.VersionHandles.(frontend.StoredVersionLookup)
	if !ok {
		return storedSourceLookup{}
	}
	target, err := stored.LookupStoredVersion(i.identityContext(r), scope, handle)
	return storedSourceLookup{looked: true, target: target, err: err}
}

func (i *instance) finishPlaybackSource(r *http.Request, scope frontend.VersionScope, key frontend.RatingKey, handle string, lookup storedSourceLookup) (frontend.RatingKey, string, string, error) {
	if lookup.looked {
		if prior := lookup.target; lookup.err == nil && prior.Item != 0 && !prior.Item.IsPluginKey() && (key == 0 || prior.Item == key) {
			return prior.Item, "version", prior.Release, nil
		}
	}
	notStored := lookup.looked && errors.Is(lookup.err, frontend.ErrVersionNotStored)
	return i.resolveSourceForStored(r, scope, key, handle, notStored)
}

// resolvedPlaybackSource is one resolvePlaybackSource success.
type resolvedPlaybackSource struct {
	target    frontend.RatingKey
	kind, tag string
}

// startStoredSourceLookup runs lookupStoredSource on its own goroutine, or
// returns nil when the handles have no stored lookup. The channel is
// buffered, so an abandoned lookup never blocks.
func (i *instance) startStoredSourceLookup(r *http.Request, scope frontend.VersionScope, handle string) <-chan storedSourceLookup {
	if _, ok := i.host.VersionHandles.(frontend.StoredVersionLookup); !ok {
		return nil
	}
	out := make(chan storedSourceLookup, 1)
	go func() { out <- i.lookupStoredSource(r, scope, handle) }()
	return out
}

// requestedPlaybackVersion is the version handle PlaybackInfo resolves for a
// catalogue item (no live channel, not an extra, item id not itself a
// handle): MediaSourceId from the query, else the body, unless it names the
// item itself. "" when there is none or the query is malformed (the handler
// rejects that later).
func requestedPlaybackVersion(r *http.Request, bodySource, wireID string, key frontend.RatingKey) string {
	sourceID := bodySource
	if values := route.Query(r.URL.Query(), "MediaSourceId"); len(values) > 1 {
		return ""
	} else if len(values) == 1 {
		sourceID = values[0]
	}
	if sourceID == "" || strings.EqualFold(sourceID, wireID) {
		return ""
	}
	if parsed, err := ids.ParseRatingKeyGUID(sourceID); err == nil && parsed == key {
		return ""
	}
	return sourceID
}
