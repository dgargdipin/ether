package app

import (
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

const (
	pluginArtworkVariantsCap = 1024
	pluginArtworkVariantsTTL = 30 * time.Minute
)

type pluginVariantsEntry struct {
	images  *core.Artwork
	expires time.Time
}

// pluginVariantsCache keeps bounded positive and negative artwork variant
// responses from external image-capable metadata plugins
// so wide-card reads never make synchronous per-item plugin calls.
type pluginVariantsCache struct {
	mu      sync.Mutex
	entries map[core.RatingKey]pluginVariantsEntry
}

func newPluginVariantsCache() *pluginVariantsCache {
	return &pluginVariantsCache{entries: make(map[core.RatingKey]pluginVariantsEntry)}
}

func (c *pluginVariantsCache) get(key core.RatingKey, now time.Time) (*core.Artwork, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if !now.Before(e.expires) {
		delete(c.entries, key)
		return nil, false
	}
	return e.images, true
}

func (c *pluginVariantsCache) put(key core.RatingKey, images *core.Artwork, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= pluginArtworkVariantsCap {
		for k, v := range c.entries {
			if !now.Before(v.expires) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= pluginArtworkVariantsCap {
			var oldest core.RatingKey
			var oldestExp time.Time
			for k, v := range c.entries {
				if oldestExp.IsZero() || v.expires.Before(oldestExp) {
					oldest, oldestExp = k, v.expires
				}
			}
			delete(c.entries, oldest)
		}
	}
	c.entries[key] = pluginVariantsEntry{images: images, expires: now.Add(pluginArtworkVariantsTTL)}
}

func (a *App) externalImageMetadataSources() []core.MetadataSource {
	if a == nil || a.catalog == nil {
		return nil
	}
	sources := a.catalog.MetadataSources()
	if sources == nil {
		return nil
	}
	var out []core.MetadataSource
	// Fanart.tv is an ordered poster provider. The Studio picker has an
	// explicit lookup for its manual variants.
	for _, src := range sources.Configured() {
		if src == nil || src.ID() == core.MetadataTMDB || src.ID() == core.MetadataTVDB || src.ID() == core.MetadataFanart {
			continue
		}
		if src.Capabilities().Images {
			out = append(out, src)
		}
	}
	return out
}

func (a *App) fetchExternalArtworkVariants(ctx context.Context, title *core.Title) *core.Artwork {
	if title == nil {
		return nil
	}
	sources := a.externalImageMetadataSources()
	if len(sources) == 0 {
		return nil
	}
	var merged *core.Artwork
	for _, src := range sources {
		if got := a.sourceArtworkVariants(ctx, title, src); got != nil {
			merged = mergeArtworkImages(merged, got)
		}
	}
	return merged
}

func mergeArtworkImages(primary, extra *frontend.ArtworkImages) *frontend.ArtworkImages {
	if extra == nil {
		return primary
	}
	if primary == nil {
		return extra
	}
	out := &frontend.ArtworkImages{
		Backdrops: make([]core.ArtworkImageFile, 0, len(primary.Backdrops)+len(extra.Backdrops)),
		Posters:   make([]core.ArtworkImageFile, 0, len(primary.Posters)+len(extra.Posters)),
		Logos:     make([]core.ArtworkImageFile, 0, len(primary.Logos)+len(extra.Logos)),
		Still:     make([]core.ArtworkImageFile, 0, len(primary.Still)+len(extra.Still)),
		Thumbs:    make([]core.ArtworkImageFile, 0, len(primary.Thumbs)+len(extra.Thumbs)),
	}
	out.Backdrops = append(out.Backdrops, primary.Backdrops...)
	out.Backdrops = append(out.Backdrops, extra.Backdrops...)
	out.Posters = append(out.Posters, primary.Posters...)
	out.Posters = append(out.Posters, extra.Posters...)
	out.Logos = append(out.Logos, primary.Logos...)
	out.Logos = append(out.Logos, extra.Logos...)
	out.Still = append(out.Still, primary.Still...)
	out.Still = append(out.Still, extra.Still...)
	out.Thumbs = append(out.Thumbs, primary.Thumbs...)
	out.Thumbs = append(out.Thumbs, extra.Thumbs...)
	return out
}
