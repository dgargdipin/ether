package adapters

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/pluginitems"
)

const detailFileBudget = 750 * time.Millisecond

// Resolve a cold detail source only for a hosted folder plugin. Use a
// bounded read separate from playback, so a miss or partial answer cannot
// replace the playback candidate list.
func (r *KindResolver) resolveDetailFiles(ctx context.Context, rec pluginitems.KindRecord, lib core.Library, item core.KindItem, part *int, accept []string) []core.PlayableSource {
	if r.mgr == nil {
		return nil
	}
	fk := flightKeyForItem(item.Ref, part)
	fk.variant = "detail-files"
	if r.detailMissActive(fk) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, detailFileBudget)
	defer cancel()
	plugin, err := r.mgr.Get(ctx, rec.PluginID)
	if err != nil || !plugin.Enabled || plugin.Manifest.Ether == nil || plugin.Manifest.RuntimeKind() != "hosted" {
		return nil
	}
	permissions := plugin.Manifest.Ether.Permissions
	if permissions.Folders != "read" || permissions.Sources == "search" || permissions.Sources == "acquire" {
		return nil
	}
	grants, err := r.mgr.GrantsOf(ctx, rec.PluginID)
	if err != nil || len(grants.Folders) == 0 || slices.Contains(grants.Revoked, "folders") {
		return nil
	}
	if cached, ok := r.cachedCandidates(fk); ok {
		return cached
	}
	ctx = context.WithValue(ctx, kindPriorityProbeKey{}, true)
	ctx = context.WithValue(ctx, resolveCallCapKey{}, detailFileBudget)
	result, err := r.resolveSourcesFlight(ctx, rec, lib, item, part, "", accept, nil)
	if err != nil || result.pendingFallback != nil || len(result.parts) != 0 || len(result.sources) == 0 ||
		slices.ContainsFunc(result.sources, func(src core.PlayableSource) bool {
			return inferSourcePattern(src) != kindstream.PatternFile
		}) {
		r.noteDetailMiss(fk)
		return nil
	}
	// Keep this list separate from the playback winner and the shared cache.
	r.storeCandidates(fk, result.sources)
	return result.sources
}

func (r *KindResolver) probeKindFileVersion(ctx context.Context, pluginID string, item core.KindItem, src core.PlayableSource, path string) *core.MediaInfo {
	if core.LocalResponse(ctx) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, detailFileBudget)
		defer cancel()
	}
	ctx = core.WithLocalResponse(ctx)
	f, err := (&StreamSources{mgr: r.mgr}).openGrantedLocalFile(ctx, pluginID, path)
	if err != nil {
		return nil
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		return nil
	}
	bs := &kindLocalFile{File: f, size: stat.Size(), mime: src.MIME, resolvedPath: path}
	if r.probeCache == nil {
		info, _ := kindstream.ProbeByteSource(ctx, bs, r.probeStream)
		return info
	}
	return r.openedFileProbe(ctx, item, bs)
}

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
	var only *core.PlayableSource
	for _, src := range candidates {
		if src.ExpiresAt > 0 && r.now().Unix() >= src.ExpiresAt {
			continue
		}
		// Without a saved winner, an item-level estimate can safely describe
		// only an unambiguous source. Version rows verify each file separately.
		if only != nil {
			return nil
		}
		only = &src
	}
	if only != nil {
		return r.cachedItemFileProbe(ctx, item.Ref, rec.PluginID, rec.KindKey, *only)
	}
	return nil
}

func (r *KindResolver) cachedItemFileProbe(ctx context.Context, ref core.ItemRef, pluginID, kind string, src core.PlayableSource) *core.MediaInfo {
	key := r.itemFileProbeKey(ctx, ref, pluginID, kind, src, (&StreamSources{mgr: r.mgr}).validateLocalFile)
	if key != "" {
		if info, ok := r.probeCache.CachedProbeByKeys([]string{key}); ok {
			return &info
		}
	}
	return nil
}

func (r *KindResolver) itemFileProbeKey(ctx context.Context, ref core.ItemRef, pluginID, kind string, src core.PlayableSource, validate func(context.Context, string, string) (string, os.FileInfo, error)) string {
	if ctx.Err() != nil || inferSourcePattern(src) != kindstream.PatternFile {
		return ""
	}
	var path string
	var stat os.FileInfo
	var err error
	if hk := r.catalog.lookupHostKind(pluginID, kind); hk != nil {
		bs, openErr := openHostFile(hk, src)
		if openErr != nil {
			return ""
		}
		defer bs.Close()
		file := bs.(*kindLocalFile)
		path = file.resolvedPath
		stat, err = file.Stat()
	} else {
		path, stat, err = validate(ctx, pluginID, src.Path)
	}
	if err == nil {
		return fileProbeKey(ref, path, stat)
	}
	return ""
}

// StoredFileMediaPage reads only previously selected sources and durable probe
// facts. authorize receives the actual parent keys for part cards.
func (r *KindResolver) StoredFileMediaPage(ctx context.Context, viewer *core.Viewer, keys []core.RatingKey, authorize func(context.Context, []core.RatingKey) map[core.RatingKey]bool) map[core.RatingKey]core.MediaInfo {
	reader, ok := r.probeCache.(interface {
		CachedProbesByKeys(context.Context, []string) map[string]core.MediaInfo
	})
	if !ok || r.items == nil || viewer == nil || len(keys) == 0 {
		return nil
	}
	var parents, missing []core.RatingKey
	for _, key := range keys {
		if parent, _, ok := key.PluginPart(); ok {
			parents = append(parents, parent)
		} else {
			parents = append(parents, key)
		}
	}
	items, err := r.items.GetByKeysWithoutArt(ctx, parents)
	if err != nil {
		return nil
	}
	for _, key := range parents {
		if _, found := items[key]; !found {
			missing = append(missing, key)
		}
	}
	parts, err := r.items.GetPartsByKeys(ctx, missing)
	if err != nil {
		return nil
	}
	var refs []core.ItemRef
	for _, part := range parts {
		refs = append(refs, part.ItemRef)
	}
	partParents, err := r.items.GetByRefsWithoutArt(ctx, refs)
	if err != nil {
		return nil
	}
	requests := make(map[core.RatingKey]pluginitems.MetadataSourceKey)
	parentKeys := make(map[core.RatingKey]core.RatingKey)
	parents = parents[:0]
	for _, key := range keys {
		entry := items[key]
		var part *int
		if parent, index, synthetic := key.PluginPart(); synthetic {
			entry, part = items[parent], &index
		} else if stored, found := parts[key]; found {
			entry, part = partParents[stored.ItemRef], &stored.PartIndex
		} else {
			var single bool
			part, single = singlePartIndex(entry.Item)
			if !single {
				continue
			}
		}
		if entry.Item.Key != 0 && viewer.AllowsLibrary(entry.LibraryID) {
			requests[key] = pluginitems.MetadataSourceKey{Ref: entry.Item.Ref, Part: part}
			parentKeys[key] = entry.Item.Key
		}
	}
	sources, err := r.items.MetadataSources(ctx, requests)
	if err != nil {
		return nil
	}
	for key, source := range sources {
		if inferSourcePattern(source) != kindstream.PatternFile {
			delete(sources, key)
			continue
		}
		parents = append(parents, parentKeys[key])
	}
	if len(parents) == 0 {
		return nil
	}
	allowed := authorize(ctx, parents)
	folders := make(map[string][]string)
	validate := func(ctx context.Context, plugin, path string) (string, os.FileInfo, error) {
		roots, checked := folders[plugin]
		if !checked {
			roots, _ = (&StreamSources{mgr: r.mgr}).localFileFolders(ctx, plugin)
			folders[plugin] = roots
		}
		return validateGrantedFile(ctx, plugin, path, roots)
	}
	var probeKeys []string
	byKey := make(map[core.RatingKey]string)
	for key, source := range sources {
		if !allowed[parentKeys[key]] {
			continue
		}
		ref := requests[key].Ref
		if probe := r.itemFileProbeKey(ctx, ref, ref.Plugin(), ref.Kind(), source, validate); probe != "" {
			probeKeys = append(probeKeys, probe)
			byKey[key] = probe
		}
	}
	probes := reader.CachedProbesByKeys(ctx, probeKeys)
	out := make(map[core.RatingKey]core.MediaInfo, len(probes))
	for key, probe := range byKey {
		if info, found := probes[probe]; found {
			out[key] = info
		}
	}
	return out
}
