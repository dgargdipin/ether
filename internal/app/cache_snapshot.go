package app

import (
	"context"
	"encoding/json"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/cachefill"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
)

const (
	cacheSnapshotInterval = 5 * time.Second
	cacheSlowRefreshAfter = time.Second
)

type cacheSnapshots struct {
	mu         sync.Mutex
	generation uint64
	summary    cacheSnapshot
	withFiles  cacheSnapshot
	known      cacheSnapshot
}

// Snapshot state is guarded by cacheSnapshots.mu.
type cacheSnapshot struct {
	refreshDone    chan struct{}
	refreshStarted time.Time
	published      *cacheSnapshotPayload
}

type cacheSnapshotPayload struct {
	body       []byte
	completed  time.Time
	generation uint64
}

func (a *App) invalidateCacheSnapshots() {
	snapshots := &a.cacheSnapshots
	snapshots.mu.Lock()
	snapshots.generation++
	snapshots.mu.Unlock()
}

func (a *App) serveCacheSnapshot(w http.ResponseWriter, r *http.Request, includeFiles bool) {
	last := a.readCacheSnapshot(includeFiles)
	w.Header().Set("Cache-Control", "no-store")
	if last == nil {
		w.Header().Set("Retry-After", "1")
		libJSON(w, http.StatusAccepted, map[string]bool{"pending": true})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(last.body)
}

func (a *App) readCacheSnapshot(includeFiles bool) *cacheSnapshotPayload {
	snapshots := &a.cacheSnapshots
	snapshots.mu.Lock()
	defer snapshots.mu.Unlock()
	snapshot := &snapshots.summary
	if includeFiles {
		snapshot = &snapshots.withFiles
	}
	last := snapshot.published
	if last != nil && last.generation == snapshots.generation && time.Since(last.completed) < cacheSnapshotInterval {
		return last
	}
	if snapshot.refreshDone == nil {
		a.startCacheSnapshotRefresh(snapshot, includeFiles, false)
	}
	if last != nil && time.Since(snapshot.refreshStarted) < cacheSlowRefreshAfter {
		return last
	}

	// One disk-independent sample serves both pages while a volume read
	// is blocked. Keep a previous full sample during ordinary refreshes.
	known := &snapshots.known
	partial := known.published
	if known.refreshDone == nil && (partial == nil || partial.generation != snapshots.generation || time.Since(partial.completed) >= cacheSnapshotInterval) {
		a.startCacheSnapshotRefresh(known, false, true)
	}
	if partial != nil && (last == nil || partial.completed.After(last.completed)) {
		return partial
	}
	return last
}

// startCacheSnapshotRefresh starts at most one build per variant. The caller
// holds cacheSnapshots.mu until the refresh has been registered.
func (a *App) startCacheSnapshotRefresh(snapshot *cacheSnapshot, includeFiles, knownOnly bool) {
	snapshots := &a.cacheSnapshots
	generation := snapshots.generation
	done := make(chan struct{})
	snapshot.refreshDone = done
	snapshot.refreshStarted = time.Now()
	if !a.background.Start(func(ctx context.Context) {
		var payload *cacheSnapshotPayload
		defer func() {
			snapshots.mu.Lock()
			snapshot.refreshDone = nil
			fullRefreshPending := snapshots.summary.refreshDone != nil || snapshots.withFiles.refreshDone != nil
			if payload != nil && ctx.Err() == nil && snapshots.generation == generation && (!knownOnly || fullRefreshPending) {
				snapshot.published = payload
			}
			if !fullRefreshPending {
				snapshots.known.published = nil
			}
			close(done)
			snapshots.mu.Unlock()
		}()
		body, err := a.buildCacheSnapshot(ctx, includeFiles, knownOnly)
		if err != nil {
			a.log.Warn("cache: could not encode console snapshot", "err", err)
			return
		}

		payload = &cacheSnapshotPayload{body: body, completed: time.Now(), generation: generation}
	}) {
		snapshot.refreshDone = nil
		close(done)
	}
}

// Both samples are built off the request path. The known sample uses only
// local accounting and playback state while the full sample reads the volume.
func (a *App) buildCacheSnapshot(ctx context.Context, includeFiles, knownOnly bool) ([]byte, error) {
	policy := a.runningCacheConfig()
	used, budget := int64(0), policy.BudgetBytes
	releases := []segcache.ReleaseUsage{}
	readingDrive := knownOnly || a.cache.AccountingPending()
	if !knownOnly || !a.cache.Shared() {
		used, budget = a.cache.SegmentUsage()
		if accounted := a.cache.Releases(); accounted != nil {
			releases = accounted
		}
	}
	preload := cachefill.Status{State: "waiting"}
	sessions := a.playback.Sessions()
	if !knownOnly {
		preload = a.cachefill.Status()
		sessions = append(sessions, a.playback.RemoteSessions(ctx)...)
	}

	preloadKeys := make(map[string]core.RatingKey, len(preload.Items))
	for _, it := range preload.Items {
		if it.ReleaseID != "" && it.Key != 0 {
			preloadKeys[it.ReleaseID] = it.Key
		}
	}

	live := map[string]*core.PlaySession{}
	for _, session := range sessions {
		if session.Resolution == nil || session.Resolution.Release.ID == "" {
			continue
		}
		id := session.Resolution.Release.ID
		if previous := live[id]; previous == nil || core.SessionActiveStream(session) ||
			(!core.SessionActiveStream(previous) && core.SessionPaused(session)) {
			live[id] = session
		}
	}

	for i := range releases {
		reason := releases[i].Reason
		if reason == nil {
			continue
		}
		id := releases[i].ReleaseID
		// Stored playback causes describe when bytes were fetched. Only the
		// current session snapshot can establish whether they are in use now.
		var played core.CacheCause
		reason.Causes = slices.DeleteFunc(reason.Causes, func(c core.CacheCause) bool {
			if c.Code != core.CacheCausePlaying && c.Code != core.CacheCausePaused {
				return false
			}
			if played.Code == "" || (!c.FirstSeen.IsZero() && (played.FirstSeen.IsZero() || c.FirstSeen.Before(played.FirstSeen))) {
				played = core.CacheCause{Code: core.CacheCausePlayed, FirstSeen: c.FirstSeen}
			}
			return true
		})
		reason.AddCause(played)
		if session, ok := live[id]; ok {
			switch state := core.PlaySessionLiveness(session); state {
			case core.SessionLivenessPlaying, core.SessionLivenessPaused:
				reason.AddCause(core.CacheCause{Code: string(state), FirstSeen: session.StartedAt})
			}
			if reason.Origin == "" && session.Origin != "" {
				reason.Origin = session.Origin
			}
			if session.Resolution != nil {
				if reason.RatingKey == 0 && session.Resolution.Title != 0 {
					reason.RatingKey = session.Resolution.Title
				}
				if reason.Indexer == "" && session.Resolution.Release.Indexer != "" {
					reason.Indexer = session.Resolution.Release.Indexer
				}
				if reason.Source == "" && session.Resolution.Release.Name != "" {
					reason.Source = session.Resolution.Release.Name
				}
				if reason.Info == nil && hasReleaseInfo(session.Resolution.Release.Info) {
					info := session.Resolution.Release.Info
					reason.Info = &info
				}
			}
		}
		if reason.RatingKey == 0 {
			if key, ok := preloadKeys[id]; ok {
				reason.RatingKey = key
			}
		}
		if a.resolver != nil {
			if rel, titleKey, ok := a.resolver.LookupReleaseMeta(id); ok {
				if reason.RatingKey == 0 && titleKey != 0 {
					reason.RatingKey = titleKey
				}
				if reason.Indexer == "" && rel.Indexer != "" {
					reason.Indexer = rel.Indexer
				}
				if reason.Source == "" && rel.Name != "" {
					reason.Source = rel.Name
				}
				if reason.Origin == "" {
					reason.Origin = rel.DeliveryOrigin()
				}
				if reason.Info == nil && hasReleaseInfo(rel.Info) {
					info := rel.Info
					reason.Info = &info
				}
			}
		}
	}
	protected := a.protectedReleases()
	var pinnedBytes int64
	for _, item := range releases {
		if len(item.Pins) > 0 || protected[item.ReleaseID] {
			pinnedBytes += item.Bytes
		}
	}
	var inventory blobcache.FileInventory
	var files []map[string]any
	if !knownOnly && a.mediaFiles != nil {
		var err error
		inventory, err = a.mediaFiles.Inventory(includeFiles)
		readingDrive = readingDrive || err != nil
		used += inventory.Retained
		pinnedBytes += inventory.Protected
		if includeFiles && err == nil {
			files = make([]map[string]any, 0, len(inventory.Files))
		}
	}
	if len(inventory.Files) > 0 {
		names := map[string]string{}
		if a.libraries != nil {
			libs, _ := a.libraries.List(ctx)
			for _, lib := range libs {
				names[lib.Key] = lib.Name
			}
		}
		for _, f := range inventory.Files {
			library := names[f.LibraryKey]
			if library == "" {
				library = f.LibraryKey
			}
			name, _, _ := strings.Cut(f.Name, "?")
			name, _, _ = strings.Cut(name, "#")
			name = path.Base(strings.ReplaceAll(name, "\\", "/"))
			if name == "." || name == "/" || name == "" {
				name = string(f.Ref)
			}
			files = append(files, map[string]any{"libraryKey": f.LibraryKey, "library": library, "ref": f.Ref, "name": name, "size": f.Size, "lastOpen": f.LastOpen, "inUse": f.InUse, "retained": f.Retained})
		}
	}
	var posterBytes int64
	var posterCount int
	if a.overlays != nil {
		posterBytes, posterCount = a.overlays.DiskUsage()
	}
	var storageError string
	if !knownOnly {
		storageError = a.cache.StorageError()
		readingDrive = readingDrive || storageError != ""
	}
	return json.Marshal(map[string]any{"files": files, "policy": admin.RedactCache(policy), "shared": a.cache.Shared(), "clustered": a.clustered(), "storageError": storageError, "restartRequired": a.cacheRestartRequired(), "used": used, "budget": budget, "memory": a.memoryCache.Stats(), "posters": map[string]any{"bytes": posterBytes, "count": posterCount}, "directory": a.cache.Directory(), "protectedBytes": pinnedBytes, "releases": releases, "metrics": a.cache.Metrics(), "prefetch": a.prefetch.Stats(), "preload": preload, "readingDrive": readingDrive})
}
