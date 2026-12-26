package app

import (
	"context"
	"path/filepath"

	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/problems"
	"github.com/braedonsaunders/ether/internal/segcache"
)

type cacheDiskSpace struct {
	reclaimable, protected int64
}

func (s cacheDiskSpace) available(total, free int64) int64 {
	return free + min(s.reclaimable, total-free)
}

func (a *App) checkDiskSpace(ctx context.Context) {
	if a == nil || a.eventBus == nil {
		return
	}
	h := a.ensureSystemEvents()
	if h.diskFunc == nil {
		return
	}
	type volume struct {
		id, path string
		usage    segcache.DiskUsageFunc
		sources  []func() (cacheDiskSpace, error)
		trim     []func()
		remote   bool
	}
	var volumes []*volume
	addLocal := func(id, path string) *volume {
		for _, v := range volumes {
			if !v.remote && (v.path == path || datafs.SameVolume(v.path, path)) {
				return v
			}
		}
		v := &volume{id: id, path: path, usage: func() (int64, int64, error) { return h.diskFunc(path) }}
		volumes = append(volumes, v)
		return v
	}
	if a.opts.DataDir != "" {
		addLocal("data", a.opts.DataDir)
	}
	if a.cache != nil {
		path := a.cache.Directory()
		attachSegments := func(v *volume, remote bool) {
			v.sources = append(v.sources, func() (cacheDiskSpace, error) {
				segments, err := a.cache.SegmentDiskSpace(remote)
				return cacheDiskSpace{max(segments.Retained-segments.Protected, 0), segments.Protected}, err
			})
			v.trim = append(v.trim, func() { _ = a.cache.TrimDiskSpace(remote) })
		}
		local := addLocal("cache", path)
		attachSegments(local, false)
		if a.mediaFiles != nil && a.cache.HasDiskBackend() {
			files := addLocal("cache-files", filepath.Join(path, "plugin-media"))
			files.sources = append(files.sources, func() (cacheDiskSpace, error) {
				retained, protected, err := a.mediaFiles.DiskSpace()
				return cacheDiskSpace{max(retained-protected, 0), protected}, err
			})
			if files != local {
				files.trim = append(files.trim, func() { _ = a.cache.TrimDiskSpace(false) })
			}
		}
		if nasDisk := a.cache.NASDiskUsage(); nasDisk != nil {
			nas := &volume{id: "cache-nas", path: "NAS", usage: nasDisk, remote: true}
			attachSegments(nas, true)
			volumes = append(volumes, nas)
		}
	}
	if a.overlays != nil {
		if bytes, _ := a.overlays.DiskUsage(); bytes > 0 {
			postersDir := filepath.Join(a.localCacheRoot(), "overlays")
			v := addLocal("cache-posters", postersDir)
			v.sources = append(v.sources, func() (cacheDiskSpace, error) {
				bytes, _ := a.overlays.DiskUsage()
				return cacheDiskSpace{reclaimable: bytes}, nil
			})
			v.trim = append(v.trim, func() {
				a.overlays.TrimDiskSpace(func() (int64, int64, error) { return h.diskFunc(postersDir) })
			})
		}
	}
	measure := func(v *volume) (total, free int64, space cacheDiskSpace, ok bool) {
		total, free, err := v.usage()
		if err != nil || total <= 0 {
			return 0, 0, space, false
		}
		for _, source := range v.sources {
			part, err := source()
			if err != nil {
				return 0, 0, space, false
			}
			space.reclaimable += part.reclaimable
			space.protected += part.protected
		}
		return total, free, space, true
	}
	checked := make(map[string]bool, len(volumes))
	for _, v := range volumes {
		checked[v.id] = true
		total, free, space, ok := measure(v)
		if ok && free < segcache.MinFreeBytes(total) && space.reclaimable > 0 {
			for _, trim := range v.trim {
				trim()
			}
			// Measure both the filesystem and remaining cache bytes again.
			// Using the old cache tally would count every eviction twice.
			total, free, space, ok = measure(v)
		}
		if ok {
			a.evaluateDiskSpace(ctx, v.id, v.path, total, free, space)
		} else {
			a.setDiskProblem(ctx, v.id, v.path, 0, 0, false, false)
		}
	}

	for _, id := range []string{"data", "cache", "cache-files", "cache-nas", "cache-posters"} {
		if !checked[id] {
			a.setDiskProblem(ctx, id, "", 0, 0, false, false)
		}
	}
}

func (a *App) evaluateDiskVolume(volume, path string, total, free int64) {
	a.evaluateDiskSpace(context.Background(), volume, path, total, free, cacheDiskSpace{})
}

func (a *App) evaluateDiskSpace(ctx context.Context, volume, path string, total, free int64, space cacheDiskSpace) {
	if total <= 0 {
		return
	}
	available := space.available(total, min(max(free, 0), total))
	floor := segcache.MinFreeBytes(total)
	// Attribute pressure to protected cache when freeing that space would
	// restore the reserve. A data-volume warning stays open in either case.
	protected := space.protected > 0 && space.protected >= floor-available
	switch {
	case available < floor:
		a.setDiskProblem(ctx, volume, path, total, available, true, protected)
	case available >= floor+min(256<<20, floor/4):
		a.setDiskProblem(ctx, volume, path, total, available, false, false)
	}
}

func (a *App) setDiskProblem(ctx context.Context, volume, path string, total, free int64, low, protected bool) {
	if a == nil || a.eventBus == nil {
		return
	}
	h := a.ensureSystemEvents()
	h.diskMu.Lock()
	wasLow := h.diskLow[volume]
	wasProtected := h.diskProtected[volume]
	h.diskLow[volume] = low
	h.diskProtected[volume] = protected
	h.diskMu.Unlock()

	component := "disk:" + volume
	svc := a.problemsService()
	if svc != nil {
		svc.RecoverOnPoll(ctx, problems.TypeHealth, component)
	}
	if low {
		if !wasLow || protected != wasProtected {
			a.publishEvent(events.EventSystemDiskLow, events.SystemDiskLowPayload{
				Volume: volume, Path: path, FreeBytes: free, TotalBytes: total,
				CacheBlocked: protected,
				PercentUsed:  float64(total-free) / float64(total) * 100,
			}, events.WithSource("disk"))
			a.observeSystemHealth(component, "degraded", "available disk space below threshold")
		}
		return
	}
	if wasLow {
		a.observeSystemHealth(component, "ok", "disk space recovered")
	}
	// Recover also on the first healthy sample after an upgrade or restart.
	// The in-memory edge tracker cannot know about an existing Problems row.
	if svc != nil {
		svc.RecoverOnPoll(ctx, problems.TypeDiskLow, volume)
	}
}
