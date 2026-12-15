package mediabrowser

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
	"github.com/braedonsaunders/ether/internal/frontend/kit/quality"
)

// Listed versions: Jellyfin lists every version of a title in a list row's
// MediaSources, and Infuse builds its movie page and version picker from that
// row (it plays without reading /Items/{id} first). A row with one source
// shows no picker. Rows here carry the owner's configured version menu
// (Auto, then each configured slot), the same cheap projection Plex rows
// already carry: no search, no resolve, no per-row offer check or write. A
// slot's MediaSource Id is the id detail and PlaybackInfo would issue for it;
// PlaybackInfo authorizes it for the played item (resolveSourceFor).

type listVersionScopeKey struct{}

type listVersionScope struct {
	once  sync.Once
	scope frontend.VersionScope
	ok    bool
}

func withListVersionScope(ctx context.Context) context.Context {
	if ctx.Value(listVersionScopeKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, listVersionScopeKey{}, &listVersionScope{})
}

// listScope builds the version scope once per list request.
func (i *instance) listScope(r *http.Request, viewer *frontend.Viewer) (frontend.VersionScope, bool) {
	memo, _ := r.Context().Value(listVersionScopeKey{}).(*listVersionScope)
	if memo == nil {
		scope, err := i.versionScope(r, viewer)
		return scope, err == nil
	}
	memo.once.Do(func() {
		scope, err := i.versionScope(r, viewer)
		memo.scope, memo.ok = scope, err == nil
	})
	return memo.scope, memo.ok
}

// listedVersionSources returns the configured slots after Auto as list-row
// MediaSources, or nil when the menu is Auto alone. auto is the row's
// existing source; it is renamed for the picker only when slots follow it.
func (i *instance) listedVersionSources(r *http.Request, viewer *frontend.Viewer, auto map[string]any, title frontend.Title) []any {
	if r == nil || viewer == nil || auto == nil || title.Key.IsPluginKey() || title.Key.IsLocalPersonalKey() || (title.Type != "movie" && title.Type != "episode") || mbIsBookItem(title) {
		return nil
	}
	if !title.Released.IsZero() && title.Released.After(time.Now()) {
		return nil
	}
	slots, ok := i.host.Editions.(frontend.VersionSlots)
	if !ok {
		return nil
	}
	listed, ok := i.host.VersionHandles.(frontend.ListedVersionHandles)
	if !ok {
		return nil
	}
	scope, ok := i.listScope(r, viewer)
	if !ok {
		return nil
	}
	caps := scope.Caps
	// The menu describes the source, as on Plex rows; bitrate ceilings
	// belong to the output decision at play time.
	caps.MaxBitrateKbps, caps.DefaultRemoteBitrate = 0, false
	t := title
	versions, err := slots.VersionSlots(i.identityContext(r), frontend.ResolveRequest{Title: &t, Client: caps, User: viewer}, frontend.MaxVariants, false)
	if err != nil || len(versions) == 0 {
		return nil
	}
	out := make([]any, 0, len(versions)-1)
	usedLabels := map[string]bool{versions[0].Label: true}
	primary := versions[0]
	if primary.Auto {
		i.applyVersionMediaFacts(auto, ids.RatingKeyGUID(title.Key), primary.Info)
	}
	usedFiles := versionDisplayFiles(title, auto)
	for _, v := range versions {
		if v.Auto || v.ID == "" {
			continue
		}
		selector := v.ID
		if release := frontend.ExactVersionRelease(selector, v); release != "" {
			selector = release
		}
		handle := listed.ListedHandle(scope, title.Key, selector)
		if handle == "" {
			continue
		}
		i.listed.remember(scope, handle, title.Key)
		if offers, ok := i.host.VersionHandles.(frontend.VersionOfferRecorder); ok {
			offers.RememberVersionOffer(scope, handle, v)
		}
		source := i.versionMediaSourceDTO(handle, v)
		label := quality.VariantLabel(v)
		if label == "" {
			label = mediaSourceName(v)
		} else {
			label = versionPickerCodec(v, label)
		}
		if v.ID == frontend.MoreVersionsSelector {
			label = quality.MoreVersionsLabel(scope.Device.Language)
		}
		source["Name"] = quality.DistinctVersionLabel(label, usedLabels)
		i.mediaSourceDialect(source)
		i.jellyfinMediaSourceDTO(source, v.Info, false)
		applyLanguageVersionAudioDefault(source, v.Info, v.ID)
		jellyfinMediaSourceShape(source, title.Title)
		delete(source, "Chapters")
		versionDisplayFile(source, title, quality.FileVersionLabel(v), v.Info, usedFiles)
		i.completeFileSource(r, source, title, "")
		out = append(out, source)
	}
	if len(out) > 0 && primary.Auto && primary.Label != "" {
		auto["Name"] = primary.Label
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// resolveSourceFor is resolveSource for a handle played on a known item. A
// configured version a list row named resolves here the first time it is
// played; the offer check runs for that one item.
func (i *instance) resolveSourceFor(r *http.Request, scope frontend.VersionScope, key frontend.RatingKey, handle string) (frontend.RatingKey, string, string, error) {
	return i.resolveSourceForStored(r, scope, key, handle, false)
}

func (i *instance) resolveSourceForStored(r *http.Request, scope frontend.VersionScope, key frontend.RatingKey, handle string, notStored bool) (frontend.RatingKey, string, string, error) {
	target, kind, tag, err := i.resolveSourceStored(r, scope, handle, notStored)
	if err == nil || key == 0 {
		return target, kind, tag, err
	}
	if listed, ok := i.host.VersionHandles.(frontend.ListedVersionHandles); ok {
		if t, e := listed.ResolveListed(i.identityContext(r), scope, key, handle); e == nil && t.Item == key {
			return t.Item, "version", t.Release, nil
		}
	}
	return target, kind, tag, err
}

// listedParents remembers which title a version id was shown for. Jellyfin
// Web opens a picked version as /Items/{mediaSourceId} before it plays. Ids a
// list row or a GET item page shows are derived or previewed, not stored (a
// GET writes nothing), so that lookup alone cannot name the title. The entry only says where to check: ResolveListed still
// authorizes the id for that title.
type listedParents struct {
	mu      sync.Mutex
	parents *lru.Cache[listedParentKey, frontend.RatingKey]
}

type listedParentKey struct {
	viewer int64
	device string
	handle string
}

func listedParentFor(scope frontend.VersionScope, handle string) (listedParentKey, bool) {
	if scope.Viewer == nil || scope.Device.ID == "" || handle == "" {
		return listedParentKey{}, false
	}
	return listedParentKey{scope.Viewer.ID, scope.Device.ID, strings.ToLower(handle)}, true
}

func (p *listedParents) remember(scope frontend.VersionScope, handle string, key frontend.RatingKey) {
	k, ok := listedParentFor(scope, handle)
	if !ok || key == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.parents == nil {
		p.parents = lru.New(lru.Options[listedParentKey, frontend.RatingKey]{MaxEntries: 4096})
	}
	p.parents.Add(k, key)
}

func (p *listedParents) parent(scope frontend.VersionScope, handle string) frontend.RatingKey {
	k, ok := listedParentFor(scope, handle)
	if !ok {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.parents == nil {
		return 0
	}
	key, _ := p.parents.Get(k)
	return key
}

// resolveListedItem resolves a listed version id opened as an item for the
// title this viewer's device was shown it on.
func (i *instance) resolveListedItem(r *http.Request, scope frontend.VersionScope, handle string) (frontend.VersionTarget, bool) {
	listed, ok := i.host.VersionHandles.(frontend.ListedVersionHandles)
	if !ok {
		return frontend.VersionTarget{}, false
	}
	key := i.listed.parent(scope, handle)
	if key == 0 {
		return frontend.VersionTarget{}, false
	}
	target, err := listed.ResolveListed(i.identityContext(r), scope, key, handle)
	return target, err == nil && target.Item == key
}
