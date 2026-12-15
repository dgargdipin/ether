package adapters

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/kindstream"
)

func fileProbeKey(ref core.ItemRef, path string, stat os.FileInfo) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q %q %d %d", ref, path, stat.Size(), stat.ModTime().UnixNano()))
	return fmt.Sprintf("plugin-item-file:%x", sum)
}

func (r *KindResolver) openedFileProbe(ctx context.Context, item core.KindItem, bs kindstream.ByteSource) *core.MediaInfo {
	if part, ok := bs.(*partDefaultByteSource); ok {
		bs = part.ByteSource
	}
	file, ok := bs.(*kindLocalFile)
	if !ok || file.resolvedPath == "" || r.probeCache == nil {
		return nil
	}
	stat, err := file.Stat()
	if err != nil || stat.Size() != file.Size() {
		return nil
	}
	key := fileProbeKey(item.Ref, file.resolvedPath, stat)
	value, _, _ := r.fileProbes.Do(key, func() (any, error) {
		if info, ok := r.probeCache.CachedProbeByKeys([]string{key}); ok {
			return &info, nil
		}
		info, err := kindstream.ProbeByteSource(ctx, file, r.probeStream)
		if err != nil || info == nil || !info.HasPlayableMedia() || info.StreamListIncomplete {
			return nil, err
		}
		after, err := file.Stat()
		if err != nil || fileProbeKey(item.Ref, file.resolvedPath, after) != key {
			return nil, err
		}
		info.Size, info.FileSize = stat.Size(), stat.Size()
		r.probeCache.RecordProbeByKeys(ctx, []string{key}, *info)
		return info, nil
	})
	if info, ok := value.(*core.MediaInfo); ok {
		copy := core.CloneMediaInfo(*info)
		return &copy
	}
	return nil
}

// StoredFileMedia reads facts for the saved source or a previously opened
// explicit candidate. It uses cached resolution data and never calls /resolve.
func (r *KindResolver) StoredFileMedia(ctx context.Context, viewer *core.Viewer, key core.RatingKey) *core.MediaInfo {
	if r == nil || r.probeCache == nil || r.items == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	var part *int
	if parent, index, ok := key.PluginPart(); ok {
		key, part = parent, &index
	}
	item, _, rec, err := r.loadAuthorized(ctx, viewer, key)
	if err != nil {
		if stored, parent, _, err := r.items.GetPartByKey(ctx, key); err == nil {
			item, _, rec, err = r.loadAuthorized(ctx, viewer, parent.Key)
			if err != nil {
				return nil
			}
			part = &stored.PartIndex
		} else {
			return nil
		}
	}
	if part == nil {
		var single bool
		part, single = singlePartIndex(item)
		if !single {
			return nil
		}
	}
	// A resolution TTL controls /resolve refresh, independent of whether the
	// last open's on-disk facts still match. Respect a source's own expiry.
	if src, ok, _, err := r.items.GetPartResolutionForOpen(ctx, item.Ref, part); ok && err == nil {
		if src.ExpiresAt == 0 || r.now().Unix() < src.ExpiresAt {
			return r.cachedItemFileProbe(ctx, item.Ref, rec.PluginID, rec.KindKey, src)
		}
	}
	candidates, _, _ := r.items.GetPartCandidatesForMetadata(ctx, item.Ref, part)
	for _, src := range candidates {
		if src.ExpiresAt == 0 || r.now().Unix() < src.ExpiresAt {
			if info := r.cachedItemFileProbe(ctx, item.Ref, rec.PluginID, rec.KindKey, src); info != nil {
				return info
			}
		}
	}
	return nil
}

func (r *KindResolver) cachedItemFileProbe(ctx context.Context, ref core.ItemRef, pluginID, kind string, src core.PlayableSource) *core.MediaInfo {
	if ctx.Err() != nil || inferSourcePattern(src) != kindstream.PatternFile {
		return nil
	}
	var path string
	var stat os.FileInfo
	var err error
	if hk := r.catalog.lookupHostKind(pluginID, kind); hk != nil {
		bs, openErr := openHostFile(hk, src)
		if openErr != nil {
			return nil
		}
		defer bs.Close()
		file := bs.(*kindLocalFile)
		path = file.resolvedPath
		stat, err = file.Stat()
	} else {
		path, stat, err = (&StreamSources{mgr: r.mgr}).validateLocalFile(ctx, pluginID, src.Path)
	}
	if err == nil {
		if info, ok := r.probeCache.CachedProbeByKeys([]string{fileProbeKey(ref, path, stat)}); ok {
			return &info
		}
	}
	return nil
}
