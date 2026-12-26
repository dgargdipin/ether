package webdav

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/libpath"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

type directoryKey struct {
	viewer             int64
	device, kind       string
	parent             frontend.RatingKey
	fresh              frontend.PageFreshness
	collectionRevision string
}

type directoryIndex struct {
	entries []resource
	byName  map[string]resource
	until   time.Time
}

type directoryBuild struct {
	done  chan struct{}
	index *directoryIndex
	err   error
}

type directoryCache struct {
	ctx      context.Context
	cancel   context.CancelFunc
	work     sync.WaitGroup
	mu       sync.Mutex
	ready    *lru.Cache[directoryKey, *directoryIndex]
	building map[directoryKey]*directoryBuild
}

func (i *instance) directoryKey(ctx context.Context, viewer *frontend.Viewer, device frontend.Device, node resource) (directoryKey, error) {
	key := directoryKey{viewer: viewer.ID, device: device.ID, kind: node.kind, parent: node.key}
	if i.host.PageFreshness != nil {
		key.fresh = i.host.PageFreshness().VirtualPathGeneration()
	} else {
		key.fresh.Catalog = uint64(time.Now().Unix() / 30)
	}
	if i.host.CollectionRevision != nil && (node.kind == "collection" || node.kind == "collections") {
		revision, err := i.host.CollectionRevision(ctx)
		if err != nil {
			return directoryKey{}, err
		}
		key.collectionRevision = revision
	}
	return key, nil
}

func (i *instance) buildDirectory(r *http.Request, viewer *frontend.Viewer, device frontend.Device, node resource) (*directoryIndex, error) {
	entries, err := i.listChildren(r, viewer, device, node)
	if err != nil {
		return nil, err
	}
	index := &directoryIndex{entries: entries, byName: make(map[string]resource, len(entries))}
	for _, child := range entries {
		name := libpath.ComparisonKey(child.name)
		if _, exists := index.byName[name]; exists {
			return nil, frontend.ErrNotAvailable
		}
		index.byName[name] = child
	}
	return index, nil
}

// A cold directory joins one background build. Once published, even a
// missing path component is a map lookup. Never serve a prior policy stamp.
func (i *instance) directory(r *http.Request, viewer *frontend.Viewer, device frontend.Device, node resource) (*directoryIndex, error) {
	if node.kind == "root" || node.kind == "movie" {
		return i.buildDirectory(r, viewer, device, node)
	}
	c := &i.directories
	for range 2 {
		key, err := i.directoryKey(r.Context(), viewer, device, node)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		if c.ctx.Err() != nil {
			c.mu.Unlock()
			return nil, c.ctx.Err()
		}
		if c.ready == nil {
			c.ready = lru.New(lru.Options[directoryKey, *directoryIndex]{MaxEntries: 512, MaxCost: 400000, Cost: func(_ directoryKey, d *directoryIndex) int64 {
				return int64(len(d.entries))
			}})
			c.building = make(map[directoryKey]*directoryBuild)
		}
		if index, ok := c.ready.Get(key); ok {
			if responseexpiry.Valid(index.until, i.host.BrowseClock()) {
				c.mu.Unlock()
				return index, nil
			}
			c.ready.Remove(key)
		}
		build := c.building[key]
		if build == nil {
			if len(c.building) >= 4 {
				c.mu.Unlock()
				return nil, frontend.ErrNotAvailable
			}
			build = &directoryBuild{done: make(chan struct{})}
			c.building[key] = build
			c.work.Add(1)
			go func() {
				defer c.work.Done()
				ctx, cancel := context.WithTimeout(c.ctx, 2*time.Minute)
				defer cancel()
				ctx, expiry, cacheable := i.host.TrackBrowseExpiry(ctx)
				build.index, build.err = i.buildDirectory(r.WithContext(ctx), viewer, device, node)
				if cacheable && build.index != nil {
					build.index.until = expiry.Until()
				}
				current, err := i.directoryKey(ctx, viewer, device, node)
				if build.err == nil {
					build.err = err
				}
				c.mu.Lock()
				if build.err == nil && current == key && cacheable && responseexpiry.Valid(build.index.until, i.host.BrowseClock()) {
					c.ready.Add(key, build.index)
				}
				delete(c.building, key)
				close(build.done)
				c.mu.Unlock()
			}()
		}
		c.mu.Unlock()
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-build.done:
			current, err := i.directoryKey(r.Context(), viewer, device, node)
			if err != nil {
				return nil, err
			}
			if key == current && (build.err != nil || responseexpiry.Valid(build.index.until, i.host.BrowseClock())) {
				return build.index, build.err
			}
		}
	}
	return nil, frontend.ErrNotAvailable
}
